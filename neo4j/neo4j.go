package neo4j

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/auth"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"
)

// ErrClosed is returned by every operation attempted after Close.
var ErrClosed = errors.New("neo4j: storage is closed")

// Storage interface that is implemented by storage providers
type Storage struct {
	db         neo4j.DriverWithContext
	ownsDB     bool
	gcInterval time.Duration
	done       chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	// closeMu serialises Close alone; operations read the latch atomically.
	closeMu sync.Mutex
	closed  atomic.Bool

	cypherMatch  string
	cypherMerge  string
	cypherDelete string
	cypherReset  string
	cypherGC     string
}

type model struct {
	Key string `json:"k"`
	Val []byte `json:"v"`
	Exp int64  `json:"e"`
}

type neo4jConnConfig struct {
	URI            string
	Auth           auth.TokenManager
	Configurations []func(*config.Config)
}

func newDriverWithContext(cfg neo4jConnConfig) (neo4j.DriverWithContext, error) {
	return neo4j.NewDriverWithContext(cfg.URI, cfg.Auth, cfg.Configurations...)
}

// closeTimeout bounds the cleanup close performed when initialization fails.
const closeTimeout = 10 * time.Second

// New creates a new Neo4j storage using context.Background() for initialization.
func New(config ...Config) *Storage {
	return NewWithContext(context.Background(), config...)
}

// NewFromConnection creates a new Neo4j storage on an existing driver, which stays the caller's to
// close, using context.Background() for initialization. It is the same as setting Config.DB.
func NewFromConnection(db neo4j.DriverWithContext, config ...Config) *Storage {
	return NewFromConnectionWithContext(context.Background(), db, config...)
}

// NewFromConnectionWithContext creates a new Neo4j storage on an existing driver, which stays the
// caller's to close, using ctx for the initialization operations (connectivity check, optional reset,
// and constraint creation).
func NewFromConnectionWithContext(ctx context.Context, db neo4j.DriverWithContext, config ...Config) *Storage {
	if db == nil {
		panic("neo4j: nil driver")
	}

	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg.DB = db

	return NewWithContext(ctx, cfg)
}

// NewWithContext creates a new Neo4j storage, using ctx for the initialization
// operations (connectivity check, optional reset, and constraint creation).
func NewWithContext(ctx context.Context, config ...Config) *Storage {
	// Set default config
	cfg := configDefault(config...)

	// A caller-supplied driver stays theirs to close; their application may still be using it.
	var err error
	db := cfg.DB
	ownsDB := db == nil
	if ownsDB {
		db, err = newDriverWithContext(neo4jConnConfig{
			URI:            cfg.URI,
			Auth:           cfg.Auth,
			Configurations: cfg.Configurations,
		})
		if err != nil {
			log.Panicf("Unable to create connection pool: %v\n", err)
		}
	}

	// Closing runs on its own bounded context: the caller's may be what failed, and an unbounded one would hang.
	closeOwned := func() {
		if !ownsDB {
			return
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := db.Close(closeCtx); err != nil {
			log.Printf("Error closing storage: %v\n", err)
		}
	}

	if err := db.VerifyConnectivity(ctx); err != nil {
		closeOwned()
		log.Panicf("Unable to verify connection: %v\n", err)
	}

	// delete all nodes if reset set to true
	if cfg.Reset {
		if _, err := neo4j.ExecuteQuery(ctx, db, fmt.Sprintf("MATCH (n:%s) DELETE n FINISH", cfg.Node), nil, neo4j.EagerResultTransformer); err != nil {
			closeOwned()
			log.Panicf("Unable to reset storage: %v\n", err)
		}
	}

	// A plain index would not do: only a uniqueness constraint makes the MERGE of Set lock the key, so
	// that concurrent Sets of an absent key store one node. The constraint brings its own index.
	if err := ensureUniqueKey(ctx, db, cfg.Node); err != nil {
		closeOwned()
		log.Panicf("Unable to create constraint on key: %v\n", err)
	}

	store := &Storage{
		db:         db,
		ownsDB:     ownsDB,
		gcInterval: cfg.GCInterval,
		done:       make(chan struct{}),
		stopped:    make(chan struct{}),

		cypherMatch:  fmt.Sprintf("OPTIONAL MATCH (n:%s{ k: $key }) RETURN n { .* } AS data", cfg.Node),
		cypherMerge:  fmt.Sprintf("MERGE (n:%s{ k: $key }) SET n.v = $val, n.e = $exp FINISH", cfg.Node),
		cypherDelete: fmt.Sprintf("MATCH (n:%s{ k: $key }) DELETE n FINISH", cfg.Node),
		cypherReset:  fmt.Sprintf("MATCH (n:%s) DELETE n FINISH", cfg.Node),
		// Reads take no lock, so a Set can refresh a matched node while the sweep waits for its lock: the
		// write to _LOCK_ takes that lock first, and the deadline is then read again before the delete.
		cypherGC: fmt.Sprintf("MATCH (n:%s) WHERE n.e <= $exp AND n.e <> 0 "+
			"SET n._LOCK_ = true REMOVE n._LOCK_ "+
			"WITH n WHERE properties(n).e <= $exp AND properties(n).e <> 0 DELETE n FINISH", cfg.Node),
	}

	go store.gcTicker()

	return store
}

// plainLabel returns the label that node names in Cypher: without the backticks that may enclose it, and with
// the backticks doubled inside them made single again.
func plainLabel(node string) string {
	if len(node) >= 2 && node[0] == '`' && node[len(node)-1] == '`' {
		return strings.ReplaceAll(node[1:len(node)-1], "``", "`")
	}
	return node
}

// ensureUniqueKey creates the uniqueness constraint on the key of the node label.
func ensureUniqueKey(ctx context.Context, db neo4j.DriverWithContext, node string) error {
	// Unnamed: a fixed name would make IF NOT EXISTS skip the constraint of a storage with another Node.
	create := fmt.Sprintf("CREATE CONSTRAINT IF NOT EXISTS FOR (n:%s) REQUIRE n.k IS UNIQUE", node)
	_, err := neo4j.ExecuteQuery(ctx, db, create, nil, neo4j.EagerResultTransformer)
	if err == nil {
		return nil
	}

	// A database set up by an earlier version has a plain index on the key, which Neo4j refuses to put a
	// constraint next to, and may hold a key as several nodes, which the constraint refuses. Only for these
	// two refusals are both removed as far as possible, and the second attempt then reports whatever is still
	// in the way; any other failure, a missing privilege for one, is returned before anything is dropped.
	// The index is looked up by label: its fixed name may belong to a storage with another Node.
	neoErr, ok := errors.AsType[*neo4j.Neo4jError](err)
	if !ok || (neoErr.Code != "Neo.ClientError.Schema.IndexAlreadyExists" &&
		neoErr.Code != "Neo.DatabaseError.Schema.ConstraintCreationFailed") {
		return err
	}
	label := plainLabel(node)
	if res, err := neo4j.ExecuteQuery(ctx, db,
		"SHOW RANGE INDEXES YIELD name, entityType, labelsOrTypes, properties, owningConstraint "+
			"WHERE entityType = 'NODE' AND labelsOrTypes = [$label] AND properties = ['k'] AND owningConstraint IS NULL "+
			"RETURN name",
		map[string]any{"label": label}, neo4j.EagerResultTransformer); err == nil {
		for _, record := range res.Records {
			name, _, _ := neo4j.GetRecordValue[string](record, "name")
			drop := fmt.Sprintf("DROP INDEX `%s` IF EXISTS", strings.ReplaceAll(name, "`", "``"))
			_, _ = neo4j.ExecuteQuery(ctx, db, drop, nil, neo4j.EagerResultTransformer)
		}
	}
	// Of a key's copies the first one in this order stays: one without an expiration, then the live one that
	// expires last, and an expired one only when no copy is live. The others are counted, and logged.
	dedupe := fmt.Sprintf("MATCH (n:%s) WHERE n.k IS NOT NULL "+
		"WITH n ORDER BY CASE WHEN n.e = 0 THEN 0 WHEN n.e > $now THEN 1 ELSE 2 END, n.e DESC "+
		"WITH n.k AS k, collect(n) AS copies UNWIND tail(copies) AS copy DELETE copy RETURN count(copy) AS removed", node)
	if res, err := neo4j.ExecuteQuery(ctx, db, dedupe, map[string]any{"now": time.Now().Unix()},
		neo4j.EagerResultTransformer); err == nil && len(res.Records) > 0 {
		if removed, _, _ := neo4j.GetRecordValue[int64](res.Records[0], "removed"); removed > 0 {
			log.Printf("neo4j: removed %d duplicate copies of keys of label %q to create the uniqueness constraint", removed, label)
		}
	}

	_, err = neo4j.ExecuteQuery(ctx, db, create, nil, neo4j.EagerResultTransformer)
	return err
}

func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	if len(key) <= 0 {
		return nil, nil
	}

	res, err := neo4j.ExecuteQuery(
		ctx, s.db, s.cypherMatch,
		map[string]any{"key": key},
		neo4j.EagerResultTransformer,
	)
	if err != nil {
		return nil, err
	}

	data, _, _ := neo4j.GetRecordValue[map[string]any](res.Records[0], "data")

	if data == nil {
		return nil, nil
	}

	val, exp, err := parseData(data)
	if err != nil {
		return nil, fmt.Errorf("error parsing result data: %v", err)
	}

	// If the expiration time has already passed, then return nil
	if exp != 0 && exp <= time.Now().Unix() {
		return nil, nil
	}

	return val, nil
}

// parseData returns the value and the expiration held by the properties of a node.
func parseData(data map[string]any) ([]byte, int64, error) {
	// The types Set stores. The driver made the bytes for this result alone, so they need no copy.
	val, valOK := data["v"].([]byte)
	exp, expOK := data["e"].(int64)
	if valOK && expOK {
		return val, exp, nil
	}

	// A node written by something else: anything that converts to the model by way of JSON will do.
	var m model
	bt, err := json.Marshal(data)
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal(bt, &m); err != nil {
		return nil, 0, err
	}
	return m.Val, m.Exp, nil
}

func (s *Storage) Get(key string) ([]byte, error) {
	return s.GetWithContext(context.Background(), key)
}

// SetWithContext key with value and expiration time with context
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 || len(val) <= 0 {
		return nil
	}
	var expireAt int64
	if exp > 0 {
		// Round the one-second deadline up: truncating expires early, and a sub-second expiration would be stored as past.
		deadline := time.Now().Add(exp)
		expireAt = deadline.Unix()
		if deadline.Nanosecond() != 0 {
			expireAt++
		}
	}

	_, err := neo4j.ExecuteQuery(
		ctx, s.db, s.cypherMerge,
		map[string]any{"key": key, "val": val, "exp": expireAt},
		neo4j.EagerResultTransformer,
	)

	return err
}

// Set key with value
func (s *Storage) Set(key string, val []byte, exp time.Duration) error {
	return s.SetWithContext(context.Background(), key, val, exp)
}

// DeleteWithContext value by key with context
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error {
	if s.isClosed() {
		return ErrClosed
	}
	if len(key) <= 0 {
		return nil
	}

	_, err := neo4j.ExecuteQuery(ctx, s.db, s.cypherDelete, map[string]any{"key": key}, neo4j.EagerResultTransformer)
	return err
}

// Delete value by key
func (s *Storage) Delete(key string) error {
	return s.DeleteWithContext(context.Background(), key)
}

// ResetWithContext all keys with context. Remove all nodes
func (s *Storage) ResetWithContext(ctx context.Context) error {
	if s.isClosed() {
		return ErrClosed
	}
	_, err := neo4j.ExecuteQuery(
		ctx, s.db, s.cypherReset,
		nil,
		neo4j.EagerResultTransformer,
	)

	return err
}

// Reset all keys. Remove all nodes
func (s *Storage) Reset() error {
	return s.ResetWithContext(context.Background())
}

// isClosed reports whether Close ran; a borrowed driver stays open, so the latch is the only signal.
func (s *Storage) isClosed() bool {
	return s.closed.Load()
}

// Close stops the collector and closes the driver unless it came from Config.DB; a failed close is reported so it can be retried.
func (s *Storage) Close() error {
	s.stopOnce.Do(func() {
		close(s.done)
		<-s.stopped
	})

	s.closeMu.Lock()
	defer s.closeMu.Unlock()

	// Idempotent: only the first Close tears anything down.
	if s.closed.Load() {
		return nil
	}

	if !s.ownsDB {
		s.closed.Store(true)
		return nil
	}

	// Bounded so a stuck connection cannot hang the caller; a timeout is transient, so it is not latched.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()

	if err := s.db.Close(ctx); err != nil {
		return err
	}

	s.closed.Store(true)
	return nil
}

// Return database client
func (s *Storage) Conn() neo4j.DriverWithContext {
	return s.db
}

// gcTicker starts the gc ticker
func (s *Storage) gcTicker() {
	defer close(s.stopped)

	// A sweep is abandoned on Close, so a stalled query cannot hold Close open indefinitely.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-s.done
		cancel()
	}()

	ticker := time.NewTicker(s.gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case t := <-ticker.C:
			s.gc(ctx, t)
		}
	}
}

// gc deletes all expired entries
func (s *Storage) gc(ctx context.Context, t time.Time) {
	_, _ = neo4j.ExecuteQuery(ctx, s.db, s.cypherGC, map[string]any{"exp": t.Unix()}, neo4j.EagerResultTransformer)
}
