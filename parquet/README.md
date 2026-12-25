---
id: parquet
title: Parquet
---

![Release](https://img.shields.io/github/v/tag/gofiber/storage?filter=parquet*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://img.shields.io/github/actions/workflow/status/gofiber/storage/test-parquet.yml?label=Tests)

A storage driver that you can query with SQL. It keeps all entries in memory, puts every change on disk before the call
returns, and saves the entries as one [Parquet](https://parquet.apache.org) file. Parquet is a format for tables that
many data tools can read.

```sql
SELECT country, sum(total) FROM storage WHERE status = 'paid' GROUP BY country
```

A query sees every entry that your app has stored, and can use the fields of JSON values that you list as columns. It
runs inside your app, on the SQL engine [Apache DataFusion](https://datafusion.apache.org), so there is no database to
install.

Check these first:

- All entries must fit in memory, with [room to spare](#memory-and-file-writes).
- Only one process can use the store. Several instances of an app cannot share it, and Fiber's prefork mode does not
  work.
- SQL needs cgo and a native library of about 130 MB, and does not work on Alpine Linux. The rest of the driver needs
  neither. See [What SQL Needs](#what-sql-needs).
- Your binary grows by about 35 MB, or 45 MB if it is not stripped.

The time for a small value, compared with two other drivers:

| | Parquet | Memory | Pebble |
|---|---|---|---|
| `Get` | 0.07 µs | 0.03 µs | 0.38 µs |
| `Set` | 0.09 ms | 0.05 µs | 0.11 ms |
| `Set`, 64 at the same time | 0.45 ms | | 0.18 ms |
| `Set` with [`DisableWriteThrough`](#what-a-crash-can-lose) | 0.14 µs | | |

Times and sizes in this document are from one Linux machine with 4 processors and a disk that is faster than most. By
default a `Set` mostly waits for the disk, as with Pebble: if yours needs 5 ms for a sync, so does every `Set`. Calls
that arrive together share a sync. Pebble is faster with many at once: 64 at a time made 280,000 `Set`s a second there
and 130,000 here, where each sync also has to save the new size of the log.

### Table of Contents

- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)
- [Querying With SQL](#querying-with-sql)
- [What SQL Needs](#what-sql-needs)
- [What a Crash Can Lose](#what-a-crash-can-lose)
- [When New Panics](#when-new-panics)
- [Backups and Other Tools](#backups-and-other-tools)
- [Memory and File Writes](#memory-and-file-writes)
- [SQL Details](#sql-details)
- [Platforms](#platforms)

### Signatures

```go
func New(config ...Config) *Storage
func (s *Storage) Get(key string) ([]byte, error)
func (s *Storage) GetWithContext(ctx context.Context, key string) ([]byte, error)
func (s *Storage) Set(key string, val []byte, exp time.Duration) error
func (s *Storage) SetWithContext(ctx context.Context, key string, val []byte, exp time.Duration) error
func (s *Storage) Delete(key string) error
func (s *Storage) DeleteWithContext(ctx context.Context, key string) error
func (s *Storage) Reset() error
func (s *Storage) ResetWithContext(ctx context.Context) error
func (s *Storage) Close() error
func (s *Storage) Flush() error
func (s *Storage) Conn() *sql.DB
func (s *Storage) QueryArrow(ctx context.Context, query string, args ...any) (array.RecordReader, error)
```

**Note:** `Conn` and `QueryArrow` are for [SQL](#querying-with-sql). `Flush` writes the Parquet file now, for example
before a [backup](#backups-and-other-tools).

**Note:** The context methods return an error if the context has already ended, but do not interrupt a call that has
begun. The call of an SQL query does return when its context ends.

**Note:** After `Close`, the other methods return `ErrClosed`, and the database of `Conn` is closed too.

### Installation

Parquet is tested on the last 2 [Go versions](https://go.dev/dl/). If your project is not a Go module yet, make it one:

```bash
go mod init github.com/<user>/<repo>
```

And then install the parquet implementation:

```bash
go get github.com/gofiber/storage/parquet
```

### Examples

Import the storage package.

```go
import "github.com/gofiber/storage/parquet"
```

You can use the following possibilities to create a storage:

```go
// Initialize default config
store := parquet.New()

// Initialize custom config
store := parquet.New(parquet.Config{
	Path: "./data/app.parquet",
})

// Close it when your app stops
defer store.Close()
```

To query fields of JSON values, list them as columns:

```go
store := parquet.New(parquet.Config{
	Path: "./data/shop.parquet",
	Columns: []parquet.Column{
		{Name: "status"},
		{Name: "total", Type: parquet.Float},
		{Name: "country", Path: "customer.country"},
	},
})
defer store.Close()

order := []byte(`{"status":"paid","total":45.1,"customer":{"country":"ES"}}`)
if err := store.Set("order:1", order, 0); err != nil {
	return err
}

var orders int
err := store.Conn().QueryRow("SELECT count(*) FROM storage WHERE country = 'ES' AND total > 40").Scan(&orders)
if err != nil {
	return err
}
fmt.Println(orders) // 1
```

When you change `Columns`, the entries that are stored already get the new columns too.

### Config

```go
type Config struct {
	// Path is the Parquet file the entries are saved to. Missing parent folders
	// are created. The lock file and the logs live beside it.
	//
	// Optional. Default is "./fiber.parquet"
	Path string

	// DisableWriteThrough keeps writes in memory until the Parquet file is next
	// written. When false, Set, Delete and Reset return once the change is
	// synced to a log, and a crash loses nothing that was confirmed. When true,
	// a crash loses the Sets and Deletes since the last file write, so a deleted
	// entry, such as a session, can come back. Reset writes the file before it
	// returns, so it is not undone.
	//
	// Optional. Default is false
	DisableWriteThrough bool

	// FlushInterval is how often the Parquet file is written, if something
	// changed. A negative value means the default.
	//
	// Optional. Default is 10 * time.Second
	FlushInterval time.Duration

	// GCInterval is how often expired entries are removed from memory. A negative
	// value means the default.
	//
	// Optional. Default is 10 * time.Second
	GCInterval time.Duration

	// MaxEntrySize is how many bytes an entry can have, key and value together. Set
	// returns an error for a larger one. Entries that are stored already stay when the
	// limit is lowered. Large values are expensive: while the file is written, one
	// needs about ten times its size in memory, and other calls wait while it is
	// copied. A negative value means the default, and more than 1 GB counts as 1 GB.
	//
	// Optional. Default is 1 << 20, which is 1 MB
	MaxEntrySize int

	// Columns are fields of JSON values that become columns of their own, in SQL
	// and in the file.
	//
	// Optional. Default is nil
	Columns []Column

	// Reset removes every stored entry when the storage is opened, as calling
	// Reset right after New would.
	//
	// Optional. Default is false
	Reset bool
}

// Column is a field of a JSON value that becomes a column. The column is null
// unless the value is a valid JSON object with that field and type.
type Column struct {
	// Name is the column's name in SQL and in the file. It must differ from the
	// other names and from those of the built-in columns: key, value, size,
	// created_at, expires_at and key_bytes. Names are compared without case. It
	// must be valid UTF-8 without a NUL byte.
	//
	// Required.
	Name string

	// Path is where the field is, with dots between the names of nested objects.
	// It does not index arrays.
	//
	// Optional. Default is Name
	Path string

	// Type is the type the field must have.
	//
	// Optional. Default is String
	Type ColumnType
}

const (
	// String takes JSON strings.
	String ColumnType = iota
	// Int takes JSON numbers with a whole value that fits an int64.
	Int
	// Float takes JSON numbers in the range of a float64.
	Float
	// Bool takes true and false.
	Bool
)
```

### Default Config

```go
var ConfigDefault = Config{
	Path:          "./fiber.parquet",
	FlushInterval: 10 * time.Second,
	GCInterval:    10 * time.Second,
	MaxEntrySize:  1 << 20,
}
```

### Querying With SQL

`Conn` returns a [`*sql.DB`](https://pkg.go.dev/database/sql#DB) with one table, `storage`. DataFusion's
[SQL reference](https://datafusion.apache.org/user-guide/sql/index.html) describes what a query can do. The table has a
row for every entry that has not expired, including those that are not in the file yet:

| Column | Go type | Content |
|---|---|---|
| `key` | `string` | The key |
| `value` | `[]byte` | The value |
| `size` | `int64` | The length of the value in bytes |
| `created_at` | `time.Time` | When the entry was last set, in UTC |
| `expires_at` | `time.Time` | When it expires, in UTC. Null if it never does |
| Those in `Columns` | `string`, `int64`, `float64` or `bool` | The field of the JSON value. Null if the value has no such field of that type |

Sessions, and most of what Fiber's other middlewares store, are binary data. SQL can count such entries and add up their
sizes, but it cannot look inside them.

Put user input into parameters, never into the text of a query. SQL can read and write files with the rights of your
app, for example with `COPY ... TO`.

```go
rows, err := store.Conn().Query("SELECT key, size FROM storage WHERE status = $1 ORDER BY size DESC LIMIT 10", status)
if err != nil {
	return err
}
defer rows.Close()

for rows.Next() {
	var key string
	var size int64
	if err := rows.Scan(&key, &size); err != nil {
		return err
	}
	fmt.Println(key, size)
}
return rows.Err()
```

Keep in mind:

- Every query reads all entries. With 100,000 entries of 1 KB that took 10 to 20 ms, or 140 to 200 ms with a column from
  `Columns`, because then the JSON has to be read too. Use SQL for reports and to look into your data, but not in every
  request. To find an entry by its key, use `Get`.
- SQL turns names into lower case unless they are in double quotes. A column whose name has capitals or spaces needs
  them: `SELECT "userID" FROM storage`.
- `value` is binary. `TRY_CAST(value AS VARCHAR)` gives it as text, or null if it is not text.
- SQL cannot change entries. To delete what a query finds, call `Delete` with each `key`. You can do that while you read
  the rows. It does not work for keys that are not valid UTF-8, because SQL shows them differently.

#### Results as Arrow

[Apache Arrow](https://arrow.apache.org) is a memory format for tables that many data tools share. `QueryArrow` returns
a result in this format, in batches of many rows, so you can hand it on without converting every value:

```go
reader, err := store.QueryArrow(ctx, "SELECT key, size FROM storage WHERE status = $1", "paid")
if err != nil {
	return err
}
defer reader.Release() // it holds a connection until then

for reader.Next() {
	batch := reader.RecordBatch()
	keys := batch.Column(0).(*array.String) // from github.com/apache/arrow-go/v18/arrow/array
	sizes := batch.Column(1).(*array.Int64)
	for i := range keys.Len() {
		fmt.Println(keys.Value(i), sizes.Value(i))
	}
}
return reader.Err()
```

#### Limiting the Memory of Queries

By default a query takes as much memory as it needs. Sorting 200 MB of values took about 550 MB, for example. To set a
limit, run this after every `New`:

```go
for _, set := range []string{
	"SET datafusion.runtime.memory_limit = '512M'",
	"SET datafusion.runtime.max_temp_directory_size = '0'",
} {
	if _, err := store.Conn().Exec(set); err != nil {
		return err
	}
}
store.Conn().SetMaxOpenConns(4)
```

- All running queries share the limit. A query that needs more than is left fails.
- Without the second `SET`, DataFusion writes what does not fit to temporary files. They can contain your entries, and
  stay on disk if the app is killed.
- The limit does not count the list of entries that each running query keeps, 64 bytes for each entry in the store.
  `SetMaxOpenConns(4)` lets four queries run at a time, and the others wait.

### What SQL Needs

`Get`, `Set` and the file work without any of this. A query needs:

- cgo. Build with `CGO_ENABLED=1` and a C compiler. Go turns cgo off by itself if it finds no C compiler, or if you
  compile for another platform.
- A system that DataFusion's library is made for: Linux on amd64 or arm64 with glibc 2.34 or newer and libgcc, as in
  Debian 12 or Ubuntu 22.04; macOS on amd64 or arm64; or Windows on amd64. Alpine Linux has no glibc.
- The library itself, about 130 MB. The first query downloads it from GitHub, verifies its checksum, and keeps it in the
  user's cache folder.

If one of these is missing, every query returns the reason until the app is restarted. That includes a download that
failed once. An app that relies on SQL should therefore try it when it starts:

```go
if err := store.Conn().Ping(); err != nil {
	log.Fatal(err)
}
```

In production, ship the library with your app instead of downloading it:

1. Print the version that your app uses: `go list -m github.com/datafusion-contrib/datafusion-go`.
2. Download the `.so`, `.dylib` or `.dll` file for your platform from the
   [release](https://github.com/datafusion-contrib/datafusion-go/releases) of that version.
3. Set the environment variable `DATAFUSION_GO_LIBRARY` to the absolute path of the file.

Repeat this when the version changes. Where that variable is not set, `DATAFUSION_GO_NO_DOWNLOAD=1` keeps SQL from
downloading anything. Queries fail there then, even with the library in the cache folder. The README of datafusion-go
has [more on finding the library](https://github.com/datafusion-contrib/datafusion-go#native-runtime).

### What a Crash Can Lose

By default nothing: `Set`, `Delete` and `Reset` return once their change is on disk. With `DisableWriteThrough`, `Set`
and `Delete` do not wait for that, which makes them much faster, but a crash loses the latest changes:

| | Default | `DisableWriteThrough: true` |
|---|---|---|
| `Set` and `Delete` return once the change is | on disk, in a log | in memory |
| A crash loses | no change whose call had returned | the changes since the last [file write](#memory-and-file-writes), which is every 10 seconds by default |
| A deleted entry, such as a session, can come back | no | yes |

The log is beside the Parquet file and has the same name with `.wal` behind it. During a file write there is a second
one, `.wal.prev`. They hold the changes that the Parquet file does not have yet. `New` reads them after a crash, so do
not delete them. In a container, mount the folder of the file and not the file alone. A mounted file cannot be replaced,
so it would never get a change, and all of them would go with the container.

`Close` writes the Parquet file and deletes the log. With `DisableWriteThrough`, the latest changes depend on it:

- Go ends a program on Ctrl+C or `SIGTERM` without running deferred calls. Handle the signal, and let `main` return.
- Check its error, which `defer store.Close()` drops.
- Give it time. It takes as long as a file write, or as two if one has just begun. With 600 MB of entries that was 6.6
  and 12.7 seconds. `docker stop` kills an app after 10 seconds, unless you set another limit.

#### If the Disk Is Full

If the log cannot be written, `Set`, `Delete` and `Reset` return an error. Within about 10 seconds the driver tries to
write a new Parquet file, and once that succeeds, they work again. `Flush` tries it at once. `Get` and SQL are not
affected.

A change whose call failed may be kept or not. If the app also stops before writes work again, a `Reset` that had failed
may have removed some entries and not others.

With `DisableWriteThrough`, only `Reset` fails. For the others, the driver reports with Go's standard `log` package that
the file cannot be written, and tries again after `FlushInterval`.

### When New Panics

`New` panics if it cannot open the file, and the message says why. For the reasons in this table it leaves all files as
they are, also with `Reset: true`.

| The message contains | Reason | What to do |
|---|---|---|
| `in use by another storage` | Another process has the file open, or this one has it open already. With Fiber's prefork mode this always happens | Use one process, or a `Path` for each. In a deployment, stop the old version first: `New` does not wait for it |
| `is damaged, or was not written by this version of the driver` | The disk failed, another program has changed or rewritten the Parquet file, `Path` is another kind of file, or a later version of the driver has written it. A crash does not cause this | Correct `Path`, or update the driver. Otherwise see below |
| `a confirmed record is damaged` | The disk failed, or another program has changed the log | See below |
| `written by a newer version` | A later version of the driver has left a log | Update the driver |

Other messages say what is wrong with `Path` or a column in `Config`, or give the reason of the system, such as
`no space left on device`. `Path` is a file here, not a folder as in the Pebble driver.

Do not delete the `.lock` file to get around the first message. It stays after your app has ended, and blocks nothing by
itself. If you delete it while an app runs, a second process can open the file, and changes are lost.

If a file is damaged, first copy the Parquet file and the `.tmp`, `.wal` and `.wal.prev` files beside it to another
place. Once `New` works again, it writes a new Parquet file from what it finds and deletes the others.

If the message says that the Parquet file is damaged, take the first of these that works. Leave `.wal` and `.wal.prev`
where they are, because `New` adds the changes since the last file write from them.

1. If there is a `.tmp` file beside it that is not empty, put that in its place. A write that was interrupted can leave
   it behind complete, and then nothing is lost. If it is not complete, `New` refuses it too.
2. Put a backup in its place. The changes between the backup and the last file write are lost, so a deleted entry can
   come back.
3. Move the damaged file away. Only the changes in `.wal` and `.wal.prev` are left.

If the message names `.wal` or `.wal.prev`, move only that file away. The changes in it are lost, so a deleted entry can
come back. Without `.wal`, changes that were made during the last file write can be lost as well, even if the Parquet
file already had them, because `New` applies the older `.wal.prev` to it. Your copy of the file still has them.

### Backups and Other Tools

For a backup, call `Flush`, which writes the latest changes to the Parquet file, and copy that. The copy is complete
even if the app goes on writing, because a new file takes the place of the old one in a single step. Before the
first change there may be no file yet. `os.ReadFile` then returns `fs.ErrNotExist`, and there is nothing to back up.

```go
if err := store.Flush(); err != nil {
	return err
}
data, err := os.ReadFile("./data/shop.parquet")
if err != nil {
	return err
}
name := "shop-" + time.Now().Format("20060102-150405") + ".parquet"
return os.WriteFile(filepath.Join("./backup", name), data, 0o600)
```

To go back to a backup, stop the app and put the copy in place of the Parquet file. If there are `.wal` files beside it,
delete them, because `New` would add the changes in them.

Other programs, such as DuckDB or pandas, can read the file while your app runs. In DuckDB:

```sql
SELECT key, status, total FROM 'shop.parquet' WHERE expires_at IS NULL OR expires_at > now();
```

- Check `expires_at` as in this query. The file can still have entries that have expired since it was written.
- Only read the file. `New` refuses one that another program has rewritten.
- The file has one more column than the SQL table, `key_bytes`. It has the exact key if that is not valid UTF-8, and is
  null otherwise.
- Only the user that runs your app can open a new file, or a folder that `New` creates for it, because the entries can
  be sessions. If you change the mode of the file, it stays. The group does not.

### Memory and File Writes

All entries are in memory. Each takes about 150 bytes besides its key and value.

A Parquet file cannot be changed in place. So every `FlushInterval`, if anything has changed, the driver writes all
entries to a new file. With entries of 1 KB that takes about 1.1 seconds for each 100 MB, and twice as long with entries
of 200 bytes. It keeps about one processor busy. `Get` and `Set` go on meanwhile. For a large store, raise
`FlushInterval`. By default this loses nothing: only the file gets older, and the log longer. While the log is larger
than 64 MB and larger than the file, the file is written every 10 seconds, however long the interval is.

With `Columns`, the file is also written once after every start, because it may not have these columns yet.

`New` reads the whole file, which takes 1.7 seconds for 600 MB of entries. After a crash it can take 9, because it also
writes a new one if the log has changes.

The disk needs room for a second Parquet file during a write, and for the log, which goes on growing meanwhile. With 32
callers that set these entries again all the time, everything together took up to 1.5 GB.

Writing the file needs memory too. With Go's default settings that grows with the store: an app with 600 MB of entries
took up to 1.7 GB in total, and one with 2.4 GB up to 6.4 GB. Set
[`GOMEMLIMIT`](https://pkg.go.dev/runtime#hdr-Environment_Variables) to keep it lower. With `GOMEMLIMIT=1GiB`, the first
app stayed at 1.1 GB, and writing the file took 7.7 instead of 6.7 seconds.

#### Large Values

By default an entry can have up to 1 MB, key and value together. For a larger one, `Set` returns an error.

Two of Fiber's middlewares store whole responses. If one is over the limit:

- The idempotency middleware returns an error although the handler has run, and a repeated request runs the handler
  again. A streamed response over 1 MB or of unknown size, such as a large file, is sent without an error. It is never
  stored, whatever the limit is.
- The cache middleware serves the response without storing it. To store larger ones, raise its `MaxBytes` as well as the
  limit.

If your responses or other values can be that large, raise `MaxEntrySize`, for example to `16 << 20` for 16 MB. It can
be 1 GB at most. But values of many MB are expensive:

- While the file is written, a value needs about ten times its size in memory: 2.6 GB for one of 256 MB. `GOMEMLIMIT`
  can halve that. If the system kills the app for that, it needs nearly as much again when it starts.
- Copying them holds up other calls, for example each time the file is written. Calls waited up to 0.4 seconds with
  values of 64 MB, and up to 1.4 seconds with one of 256 MB. With values of 1 MB there was no such wait.

If you lower `MaxEntrySize` later, larger entries that are stored already stay. You can still read and delete them.

### SQL Details

- DataFusion cannot stop every query. A join with very many matches whose rows are then counted or added up, such as
  `SELECT count(*) FROM storage a JOIN storage b ON a.key < b.key`, goes on after the call has returned with the error
  of its context. Until it is done, it keeps all processors busy, and other queries of the store can hang.
- All connections of `Conn` share their settings. A `SET` on one of them holds for every query until the store is
  closed.
- A condition with more than about 120 parts joined by `OR` can fail with `recursion limit exceeded`. For many values of
  one column, use `IN`. In other cases, write `(...) IS TRUE` around the condition.
- If a name repeats in a JSON object, the first one that has the field counts.
- Bytes that are not valid UTF-8 are replaced in `key` and in text columns. `value` is always exact.
- Other calls go on while a query copies the entries. A `Reset`, or two `Set`s that belong together, can then give a
  count or a sum that never existed. A query that joins the table with itself copies the entries twice. If an entry
  changes in between, the query sees both states.
- `CREATE VIEW` and `CREATE TABLE` need a database of your own. Without one they fail with
  `failed to resolve schema: public`. Run `CREATE DATABASE app` and `CREATE SCHEMA app.public`, and then for example
  `CREATE VIEW app.public.paid AS SELECT ...`. If you make that database the default, write `fiber.public.storage`
  instead of `storage`.

### Platforms

The driver is tested on Linux. For Windows and macOS it is only compiled.

On Windows, the Parquet file cannot be replaced while another program has it open. The driver reports this with `log`
and tries again after `FlushInterval`. By default no entry is at risk, because the log has the changes.
