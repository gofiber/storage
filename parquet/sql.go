package parquet

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	datafusion "github.com/datafusion-contrib/datafusion-go"
)

// dsn makes the driver's own catalog the one where DataFusion looks for a table, and
// leaves out that of DataFusion, in which SQL could create and drop tables.
//
// It also makes a cast to text, as in CAST(value AS VARCHAR), give the type of key. The
// default is a view, which arrow-go cannot write to a Parquet file, and after a sort each
// batch of views points into the text of all rows.
const dsn = "?datafusion.catalog.default_catalog=fiber&datafusion.catalog.default_schema=public" +
	"&datafusion.catalog.create_default_catalog_and_schema=false" +
	"&datafusion.sql_parser.map_string_types_to_utf8view=false"

// Conn returns a database whose table "storage" holds the live entries, with the columns
// key, value, size, created_at and expires_at and those of Config.Columns. It is the same
// one every time, and Close closes it.
//
// The first query loads DataFusion, and downloads its native library if that is missing.
// Queries wait for this until their context ends or the storage is closed. If it fails,
// they return the reason until the app is restarted.
func (s *Storage) Conn() *sql.DB {
	return s.db
}

// connector opens DataFusion when the first query asks for a connection. That runs in
// the background, because it can take minutes and heeds neither a context nor Close.
type connector struct {
	table  *table
	once   sync.Once
	closed chan struct{}
	loaded chan struct{} // closed once inner or err is set
	inner  *datafusion.Connector
	err    error
}

func newConnector(t *table) *connector {
	return &connector{table: t, closed: make(chan struct{}), loaded: make(chan struct{})}
}

func (c *connector) Driver() driver.Driver { return datafusion.Driver{} }

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	c.once.Do(func() { go c.load() })
	select {
	case <-c.loaded:
	case <-c.closed:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, fmt.Errorf("parquet: DataFusion is still loading: %w", ctx.Err())
	}
	if c.err != nil {
		return nil, c.err
	}
	return c.inner.Connect(ctx)
}

func (c *connector) load() {
	defer close(c.loaded)

	c.inner, c.err = openDataFusion(catalog{c.table})
	if c.err != nil {
		// datafusion-go loads its library once in a process and keeps the first error.
		c.err = fmt.Errorf("parquet: load DataFusion: %w; SQL stays off until the app is restarted", c.err)
	}
}

// Close is called by sql.DB.Close. Connections that are in use stay open, so queries
// that are running finish. Those that wait for DataFusion are refused at once.
func (c *connector) Close() error {
	close(c.closed)
	c.once.Do(func() { // if no query has asked for DataFusion, none loads it any more
		c.err = ErrClosed
		close(c.loaded)
	})
	// To close DataFusion can take long: it has to be loaded first, and it waits until a
	// cancelled query has stopped, which some joins of a large store only do after hours.
	// The last file write must not wait with it. In all other cases this takes milliseconds.
	// Not to wait at all would leave DataFusion's folder for temporary files behind if the
	// app ends right after Close.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if <-c.loaded; c.inner != nil {
			_ = c.inner.Close() // never fails
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return nil
}

// openDataFusion makes tables the catalog of all connections, which share one session.
func openDataFusion(tables catalog) (*datafusion.Connector, error) {
	inner, err := datafusion.NewConnectorWithInitContext(dsn, nil)
	if err != nil {
		return nil, err
	}
	// RegisterCatalog needs a connection of database/sql. Closing a sql.DB also closes its
	// connector if that has a Close, so the struct hides it.
	db := sql.OpenDB(struct{ driver.Connector }{inner})
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(context.Background())
	if err == nil {
		err = datafusion.RegisterCatalog(context.Background(), conn, "fiber", tables)
		_ = conn.Close()
	}
	if err != nil {
		_ = inner.Close()
		return nil, err
	}
	return inner, nil
}

// catalog tells DataFusion which tables there are. It is asked for every query, and no
// statement can change it.
type catalog struct {
	table *table
}

// datafusion-go finds out by itself whether a catalog can list its tables. If this one
// could not, information_schema and SHOW TABLES would leave them out.
var _ datafusion.DiscoverableCatalogProvider = catalog{}

func (catalog) SchemaNames(context.Context) ([]string, error) {
	return []string{"public"}, nil
}

func (catalog) TableNames(context.Context, string) ([]string, error) {
	return []string{"storage"}, nil
}

func (c catalog) ResolveTable(_ context.Context, schema, name string) (datafusion.TableProvider, error) {
	if schema != "public" || name != "storage" {
		return nil, nil // means that there is none
	}
	return c.table, nil
}

// table is the SQL table of the live entries. Every scan copies them anew, so a query
// that reads the table twice, as a join with itself does, may see two states. One copy
// for each query would avoid that. But a view or a PREPARE keeps the table that it was
// made with, and would show the same old entries for good.
type table struct {
	entries *entries
	cols    []column
	schema  *arrow.Schema
}

// datafusion-go finds out by itself whether a table can leave out columns. If this
// one could not, every query would build them all.
var _ datafusion.PushdownTableProvider = (*table)(nil)

func newTable(e *entries, cols []Column) *table {
	t := &table{entries: e, cols: tableColumns(cols)}
	t.schema = schemaOf(t.cols)
	return t
}

func (t *table) Schema() *arrow.Schema { return t.schema }

func (t *table) Scan(ctx context.Context) (array.RecordReader, error) {
	return t.ScanWithOptions(ctx, datafusion.ScanOptions{Limit: -1})
}

// ScanWithOptions returns a reader of the entries that has the columns in
// o.Projection. The filters and the limit are hints: DataFusion applies them again to
// what it gets.
//
// All entries are copied now, not when the reader gets to them. The app may change the
// store while it reads a result, and must not meet its own changes in there.
func (t *table) ScanWithOptions(ctx context.Context, o datafusion.ScanOptions) (array.RecordReader, error) {
	cols, schema := t.cols, t.schema
	if o.Projection != nil { // an empty one asks for no column, only for the number of rows
		cols = make([]column, len(o.Projection))
		for i, col := range o.Projection {
			cols[i] = t.cols[col]
		}
		schema = schemaOf(cols)
	}

	total := 0
	for i := range partCount {
		total += t.entries.size(i)
	}
	// Lists for one batch each. A part alone has only a few rows for a batch, and a single
	// list is copied when the store grows meanwhile. That is slow and makes so much garbage
	// that Get and Set have to wait for the collector.
	var lists [][]row
	var rows []row
	for i := range partCount {
		// datafusion-go lets this run on when the query is cancelled, and Close waits for it.
		if ctx.Err() != nil {
			break
		}
		if size := t.entries.size(i); cap(rows)-len(rows) < size {
			lists = append(lists, rows)
			rows = make([]row, 0, max(size, min(total, maxBatchRows)))
		}
		rows = t.entries.part(rows, i, time.Now().UnixMicro())
	}
	lists = append(lists, rows)

	return newReader(schema, func() (arrow.RecordBatch, error) {
		// An error, not just an end: some of the rows must not pass for all of them.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for len(lists) > 0 && len(lists[0]) == 0 {
			lists = lists[1:]
		}
		if len(lists) == 0 {
			return nil, io.EOF
		}
		n, _ := fits(lists[0])
		batch := buildBatch(schema, cols, lists[0][:n])
		lists[0] = lists[0][n:]
		return batch, nil
	}, func() {}), nil
}

// reader is an array.RecordReader made of two functions. next returns the next batch, or
// io.EOF behind the last one. close runs once, when next has returned an error or at the
// last Release. After that, the reader holds nothing any more that the two have kept.
type reader struct {
	schema *arrow.Schema
	next   func() (arrow.RecordBatch, error) // nil once closed
	close  func()
	batch  arrow.RecordBatch
	err    error
	refs   atomic.Int64
}

func newReader(schema *arrow.Schema, next func() (arrow.RecordBatch, error), atEnd func()) *reader {
	r := &reader{schema: schema, next: next, close: atEnd}
	r.refs.Store(1)
	return r
}

func (r *reader) Schema() *arrow.Schema          { return r.schema }
func (r *reader) RecordBatch() arrow.RecordBatch { return r.batch }
func (r *reader) Err() error                     { return r.err }
func (r *reader) Retain()                        { r.refs.Add(1) }

// Record is the old name of RecordBatch, which array.RecordReader still asks for.
func (r *reader) Record() arrow.RecordBatch { return r.batch }

func (r *reader) Next() bool {
	r.releaseBatch()
	if r.next == nil {
		return false
	}
	if r.batch, r.err = r.next(); r.err == nil {
		return true
	}
	r.end()
	if errors.Is(r.err, io.EOF) {
		r.err = nil
	}
	return false
}

func (r *reader) Release() {
	if r.refs.Add(-1) == 0 {
		r.releaseBatch()
		r.end()
	}
}

func (r *reader) releaseBatch() {
	if r.batch != nil {
		r.batch.Release()
		r.batch = nil
	}
}

func (r *reader) end() {
	if r.next != nil {
		r.close()
		r.next, r.close = nil, nil
	}
}

// QueryArrow runs a query on the database of Conn and returns the result as Arrow record
// batches. ctx covers the whole result, not only the call. The reader holds one of the
// connections until Next has returned false or its last Release, so release it also if you
// do not read it to the end. Check Err once Next has returned false.
//
// A batch is valid until the next call of Next, or longer if retained. Its memory is Go
// memory, so what was taken from it, such as a string, never changes.
func (s *Storage) QueryArrow(ctx context.Context, query string, args ...any) (array.RecordReader, error) {
	// life is not held here: the wait for DataFusion can be long, and Close must not
	// share it.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		s.life.RLock()
		defer s.life.RUnlock()

		if s.closed { // Close may have closed the database, which has an error of its own for that
			return nil, ErrClosed
		}
		return nil, err
	}
	src, err := datafusion.QueryArrowContext(ctx, conn, query, args...)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("parquet: query %s: %w", s.path, err)
	}
	var stream bytes.Buffer
	return newReader(src.Schema(), func() (arrow.RecordBatch, error) {
		batch, err := src.Read()
		if err == nil {
			batch, err = goBatch(&stream, batch)
		}
		if err != nil {
			return nil, fmt.Errorf("parquet: query %s: %w", s.path, err)
		}
		return batch, nil
	}, func() {
		_ = src.Close()
		_ = conn.Close()
	}), nil
}

// goBatch returns a copy of batch that is all in Go memory and holds only its rows. It
// releases batch, which frees the memory of DataFusion. The copy shares nothing with
// stream, so the next batch can use that again.
func goBatch(stream *bytes.Buffer, batch arrow.RecordBatch) (arrow.RecordBatch, error) {
	defer batch.Release()

	// Arrow's own format for streams cuts out the rows. The buffers of a batch can hold far
	// more: after a GROUP BY, each batch brings along the text of those ahead of it.
	stream.Reset()
	w := ipc.NewWriter(stream, ipc.WithSchema(batch.Schema()))
	if err := errors.Join(w.Write(batch), w.Close()); err != nil {
		return nil, err
	}
	r, err := ipc.NewReader(stream, ipc.WithBodySizeLimit(0)) // the default is 256 MB, but a batch can have more
	if err != nil {
		return nil, err
	}
	defer r.Release()

	out, err := r.Read()
	if err != nil {
		return nil, err
	}
	out.Retain()
	return out, nil
}
