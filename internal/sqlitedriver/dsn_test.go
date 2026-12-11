package sqlitedriver

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDSNRendering checks the driver-agnostic properties of DSN: identity
// with zero options, existing query parameters preserved, and the timeout
// value present when requested.
func TestDSNRendering(t *testing.T) {
	t.Run("zero options is identity", func(t *testing.T) {
		assert.Equal(t, "/tmp/x.db", DSN("/tmp/x.db", Options{}))
		assert.Equal(t, ":memory:", DSN(":memory:", Options{}))
	})

	t.Run("empty path stays empty", func(t *testing.T) {
		// "" means a private temporary database to SQLite; appending params
		// would create a literal file named "?_busy_timeout=..." in the cwd.
		assert.Equal(t, "", DSN("", Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	})

	t.Run("existing query params preserved", func(t *testing.T) {
		got := DSN("file:/tmp/x.db?cache=shared&mode=rwc", Options{BusyTimeoutMS: 5000, WAL: true})
		assert.True(t, strings.HasPrefix(got, "file:/tmp/x.db?cache=shared&mode=rwc&"),
			"caller params must survive: %s", got)
		assert.Contains(t, got, "busy_timeout")
		assert.NotContains(t, got[len("file:/tmp/x.db"):], "?cache=shared?", "must not add a second '?'")
	})

	t.Run("plain path gains query separator", func(t *testing.T) {
		got := DSN("/tmp/x.db", Options{BusyTimeoutMS: 5000})
		assert.True(t, strings.HasPrefix(got, "/tmp/x.db?"), got)
		assert.Contains(t, got, "5000")
	})
}

// pinConns acquires n distinct physical connections from db. Holding every
// *sql.Conn while acquiring the next forces the pool to open fresh
// connections rather than reuse one.
func pinConns(t *testing.T, db *sql.DB, n int) []*sql.Conn {
	t.Helper()
	conns := make([]*sql.Conn, n)
	for i := range conns {
		c, err := db.Conn(context.Background())
		require.NoError(t, err, "pin connection %d", i)
		conns[i] = c
	}
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return conns
}

// TestDSNBusyTimeoutOnEveryPooledConn is the regression test for the fleet
// SQLITE_BUSY incident: PRAGMA busy_timeout set via db.Exec on a pooled
// *sql.DB configures only the one connection that runs the statement; every
// other pooled connection keeps the driver default and fails instantly under
// write contention on nocgo builds (modernc's default is 0; the CGO mattn
// fork defaults to 5000, which masked the bug in CGO builds). The tests use
// a non-default value (7500) so the Exec-once approach demonstrably fails
// under BOTH drivers, while the DSN approach configures EVERY connection.
func TestDSNBusyTimeoutOnEveryPooledConn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pool.db")

	t.Run("old Exec-once approach leaves pooled connections unconfigured", func(t *testing.T) {
		db, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)

		// The buggy pattern this fix removes from production code.
		_, err = db.Exec("PRAGMA busy_timeout = 7500")
		require.NoError(t, err)

		configured := 0
		for i, c := range pinConns(t, db, 4) {
			var v int
			require.NoError(t, c.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&v))
			t.Logf("exec-once: conn %d busy_timeout=%d", i, v)
			if v == 7500 {
				configured++
			}
		}
		assert.Less(t, configured, 4,
			"db.Exec(PRAGMA busy_timeout) must not configure all pooled connections; "+
				"if it does, this regression test no longer proves anything")
	})

	t.Run("DSN configures every pooled connection", func(t *testing.T) {
		db, err := sql.Open("sqlite3", DSN(dbPath, Options{BusyTimeoutMS: 7500, WAL: true, ForeignKeys: true}))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)

		for i, c := range pinConns(t, db, 4) {
			var busy int
			require.NoError(t, c.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busy))
			assert.Equal(t, 7500, busy, "conn %d: busy_timeout must be 7500 on every pooled connection", i)

			var fk int
			require.NoError(t, c.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fk))
			assert.Equal(t, 1, fk, "conn %d: foreign_keys must be ON on every pooled connection", i)

			var jm string
			require.NoError(t, c.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&jm))
			assert.Equal(t, "wal", strings.ToLower(jm), "conn %d: journal_mode must be WAL", i)
		}
	})
}

// TestDSNMemoryPath ensures ":memory:" DSNs built by the helper open and work.
func TestDSNMemoryPath(t *testing.T) {
	db, err := sql.Open("sqlite3", DSN(":memory:", Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	// Single connection: a pooled :memory: DB is a different database per
	// connection, which is not what this test is probing.
	db.SetMaxOpenConns(1)

	_, err = db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO t (v) VALUES ('x')")
	require.NoError(t, err)

	var busy int
	require.NoError(t, db.QueryRow("PRAGMA busy_timeout").Scan(&busy))
	assert.Equal(t, 5000, busy)

	var jm string
	require.NoError(t, db.QueryRow("PRAGMA journal_mode").Scan(&jm))
	assert.Equal(t, "memory", strings.ToLower(jm), ":memory: databases report journal_mode=memory")
}

// TestDSNConcurrentWritersSurviveContention proves the production fix:
// concurrent writers on a WAL database opened through DSN with a busy
// timeout survive a write-contention burst that produced SQLITE_BUSY under
// the old Exec-once approach (busy_timeout=0 on most pooled connections).
func TestDSNConcurrentWritersSurviveContention(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "contention.db")
	db, err := sql.Open("sqlite3", DSN(dbPath, Options{BusyTimeoutMS: 5000, WAL: true}))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)

	_, err = db.Exec("CREATE TABLE burst (id INTEGER PRIMARY KEY AUTOINCREMENT, writer INT, seq INT)")
	require.NoError(t, err)

	const (
		writers = 4
		perGoro = 50
	)
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for seq := 0; seq < perGoro; seq++ {
				if _, err := db.Exec("INSERT INTO burst (writer, seq) VALUES (?, ?)", writer, seq); err != nil {
					errCh <- fmt.Errorf("writer %d seq %d: %w", writer, seq, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent write failed (SQLITE_BUSY regression): %v", err)
	}

	var n int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM burst").Scan(&n))
	assert.Equal(t, writers*perGoro, n, "every write must land")
}

// TestEncryptedDSNValidation covers the input checks, which behave the same
// in both builds.
func TestEncryptedDSNValidation(t *testing.T) {
	_, err := EncryptedDSN("", "key", Options{})
	assert.Error(t, err, "empty path must be rejected")

	_, err = EncryptedDSN("/tmp/x.db", "", Options{})
	assert.Error(t, err, "empty key must be rejected")

	if !EncryptionSupported {
		_, err := EncryptedDSN("/tmp/x.db", "key", Options{})
		assert.ErrorContains(t, err, "requires CGO",
			"without SQLCipher the helper must fail loudly rather than hand back an unkeyed DSN")
	}
}

// TestEncryptedDSNRoundTrip is the regression test for the PRAGMA key half of
// the pooled-connection defect: `db.Exec("PRAGMA key = ...")` keys only the
// connection that runs it, so every other pooled connection to an encrypted
// database fails with "file is not a database".
//
// It also pins the quoting contract with go-sqlcipher, which applies
// _pragma_key by running PRAGMA key = "<value>" — double quotes, hence the
// doubling escape in EncryptedDSN. Each case creates the database with the
// OLD single-quoted Exec form and reopens it through EncryptedDSN, so a
// change in either quoting rule shows up as a database that no longer opens.
func TestEncryptedDSNRoundTrip(t *testing.T) {
	if !EncryptionSupported {
		t.Skip("SQLCipher requires CGO")
	}

	keys := []struct {
		name string
		key  string
	}{
		{"plain", "passphrase-1234"},
		{"double quote", `dquote"key`},
		{"url metacharacters", "space key&amp=1?x"},
		{"unicode", "ünïcøde-key-🔑"},
	}

	for _, tc := range keys {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "encrypted.db")
			opts := Options{BusyTimeoutMS: 5000, ForeignKeys: true}

			// Create the database the way the pre-fix code did, on a pool of
			// exactly one so the single keyed connection is the one used.
			seed, err := sql.Open("sqlite3", DSN(dbPath, opts))
			require.NoError(t, err)
			seed.SetMaxOpenConns(1)
			_, err = seed.Exec("PRAGMA key = '" + tc.key + "'")
			require.NoError(t, err)
			_, err = seed.Exec("CREATE TABLE secret (id INTEGER PRIMARY KEY, v TEXT)")
			require.NoError(t, err)
			_, err = seed.Exec("INSERT INTO secret (v) VALUES ('classified')")
			require.NoError(t, err)
			require.NoError(t, seed.Close())

			// Reopen through EncryptedDSN with a pool wide enough to expose
			// unkeyed connections.
			dsn, err := EncryptedDSN(dbPath, tc.key, opts)
			require.NoError(t, err)
			db, err := sql.Open("sqlite3", dsn)
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			db.SetMaxOpenConns(4)
			db.SetMaxIdleConns(4)

			for i, c := range pinConns(t, db, 4) {
				var v string
				require.NoError(t,
					c.QueryRowContext(context.Background(), "SELECT v FROM secret WHERE id = 1").Scan(&v),
					"conn %d: every pooled connection must be keyed", i)
				assert.Equal(t, "classified", v, "conn %d", i)

				var busy int
				require.NoError(t, c.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busy))
				assert.Equal(t, 5000, busy, "conn %d: opts must survive alongside the key", i)
			}

			// The database really is encrypted: a wrong key must not open it.
			wrongDSN, err := EncryptedDSN(dbPath, "definitely-the-wrong-key", opts)
			require.NoError(t, err)
			wrong, err := sql.Open("sqlite3", wrongDSN)
			require.NoError(t, err)
			defer func() { _ = wrong.Close() }()
			var n int
			assert.Error(t, wrong.QueryRow("SELECT COUNT(*) FROM secret").Scan(&n),
				"a wrong key must be rejected; if it is not, the database is not encrypted")
		})
	}
}

// TestReadOnlyPathRendering checks the URI ReadOnlyPath renders for each
// shape of path, the Windows shapes included (fileURI takes a path with
// forward slashes, so they are checked on every platform).
func TestReadOnlyPathRendering(t *testing.T) {
	t.Parallel()
	uris := []struct {
		name      string
		slashPath string
		want      string
	}{
		{"absolute", "/var/lib/loom/loom.db", "file:///var/lib/loom/loom.db"},
		{"relative", "data/loom.db", "file:data/loom.db"},
		{"space is kept", "/tmp/my data/loom.db", "file:///tmp/my data/loom.db"},
		{"URI metacharacters are escaped", "/tmp/a?b#c%d.db", "file:///tmp/a%3fb%23c%25d.db"},
		{"windows drive", "C:/Users/me/loom.db", "file:///C:/Users/me/loom.db"},
		{"windows UNC", "//server/share/loom.db", "file:////server/share/loom.db"},
		{"colon that is no drive letter", "1:/loom.db", "file:1:/loom.db"},
	}
	for _, tc := range uris {
		t.Run("fileURI/"+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, fileURI(tc.slashPath), "URI of %q", tc.slashPath)
		})
	}

	paths := []struct {
		name    string
		path    string
		want    string
		wantErr string
	}{
		{name: "plain path", path: "/tmp/loom.db", want: "file:///tmp/loom.db?mode=ro"},
		{name: "file URI without parameters", path: "file:/tmp/loom.db", want: "file:/tmp/loom.db?mode=ro"},
		{name: "file URI with an empty query", path: "file:/tmp/loom.db?", want: "file:/tmp/loom.db?mode=ro"},
		{name: "file URI keeps its parameters", path: "file:/tmp/loom.db?cache=shared", want: "file:/tmp/loom.db?cache=shared&mode=ro"},
		{name: "file URI that is read-only already", path: "file:/tmp/loom.db?mode=ro", want: "file:/tmp/loom.db?mode=ro"},
		{name: "file URI with a write mode", path: "file:/tmp/loom.db?mode=rwc", wantErr: "mode=rwc"},
		{name: "file URI with two modes", path: "file:/tmp/loom.db?mode=ro&mode=rw", wantErr: "mode="},
		{name: "in-memory URI", path: "file:x?mode=memory&cache=shared", wantErr: "mode=memory"},
		{name: "empty path", path: "", wantErr: "path of a database file"},
		{name: "in-memory database", path: ":memory:", wantErr: "path of a database file"},
	}
	for _, tc := range paths {
		t.Run("ReadOnlyPath/"+tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ReadOnlyPath(tc.path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "ReadOnlyPath(%q) must refuse the path", tc.path)
				assert.Empty(t, got, "a refused path must render nothing")
				return
			}
			require.NoError(t, err, "ReadOnlyPath(%q)", tc.path)
			assert.Equal(t, tc.want, got, "ReadOnlyPath(%q)", tc.path)
		})
	}
}

// TestReadOnlyPathOpensWithoutWriting opens databases through ReadOnlyPath
// with the registered driver. The connection must read, must refuse a write,
// must not create a missing file, and must leave the database file as it
// was. The file names hold the characters that fileURI escapes.
func TestReadOnlyPathOpensWithoutWriting(t *testing.T) {
	t.Parallel()
	// Windows refuses "?" in a file name, so the name there keeps the other
	// characters that fileURI escapes.
	names := []string{"plain.db", "with space.db", "q?h#p%25.db"}
	if runtime.GOOS == "windows" {
		names[2] = "h#p%25.db"
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, name)
			opts := Options{BusyTimeoutMS: 5000, ForeignKeys: true}

			// A plain DSN ends at the first "?", so the seed is written under
			// a plain name and then renamed.
			seedPath := filepath.Join(dir, "seed.db")
			seed, err := sql.Open("sqlite3", DSN(seedPath, Options{BusyTimeoutMS: 5000, WAL: true}))
			require.NoError(t, err)
			_, err = seed.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t (v) VALUES ('kept')")
			require.NoError(t, err, "the seed database must be written")
			require.NoError(t, seed.Close())
			require.NoError(t, os.Rename(seedPath, dbPath), "the seed must move to the name under test")
			before, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			require.NotEmpty(t, before, "the seed must hold the table")

			roPath, err := ReadOnlyPath(dbPath)
			require.NoError(t, err)
			db, err := sql.Open("sqlite3", DSN(roPath, opts))
			require.NoError(t, err)
			db.SetMaxOpenConns(4)
			for i, c := range pinConns(t, db, 4) {
				var v string
				require.NoError(t, c.QueryRowContext(context.Background(), "SELECT v FROM t").Scan(&v),
					"conn %d must read through the read-only URI", i)
				assert.Equal(t, "kept", v, "conn %d must read the seeded row", i)
				_, err := c.ExecContext(context.Background(), "INSERT INTO t (v) VALUES ('new')")
				require.Error(t, err, "conn %d must refuse a write", i)
				assert.Contains(t, err.Error(), "readonly", "conn %d: the refusal must be SQLite's read-only error", i)
				_, err = c.ExecContext(context.Background(), "CREATE TABLE u (id INTEGER)")
				require.Error(t, err, "conn %d must refuse a schema change", i)
			}
			require.NoError(t, db.Close())

			after, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			assert.Equal(t, before, after, "a read-only connection must leave the database file byte-identical")
		})
	}

	t.Run("missing file is not created", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "absent.db")
		roPath, err := ReadOnlyPath(dbPath)
		require.NoError(t, err)
		db, err := sql.Open("sqlite3", DSN(roPath, Options{BusyTimeoutMS: 5000}))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		require.Error(t, db.Ping(), "a read-only open of a missing file must fail")
		_, statErr := os.Stat(dbPath)
		assert.ErrorIs(t, statErr, os.ErrNotExist, "a read-only open must not create the file")
	})
}
