package sqlitedriver

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// Options selects per-connection SQLite settings rendered into a DSN by DSN.
//
// PRAGMA busy_timeout and PRAGMA foreign_keys are per-connection settings:
// executing them with db.Exec on a pooled *sql.DB configures only the single
// connection that happens to run the statement, leaving every other pooled
// connection at the SQLite defaults (busy_timeout=0, so writers fail
// instantly with SQLITE_BUSY under contention; foreign_keys=OFF). Rendering
// them into the DSN is the only way to guarantee every connection
// database/sql opens gets them.
type Options struct {
	// BusyTimeoutMS sets PRAGMA busy_timeout in milliseconds on every
	// connection. 0 leaves the driver default (no busy handler: lock
	// contention fails immediately with SQLITE_BUSY).
	BusyTimeoutMS int

	// WAL sets PRAGMA journal_mode=WAL. journal_mode is a persistent,
	// database-level setting (stored in the file header), so unlike the
	// other options a one-time post-open Exec also works; carrying it in
	// the DSN keeps the intent with the open call and covers fresh files
	// without a follow-up statement. Ignored by ":memory:" databases
	// (the PRAGMA reports "memory" and does not error).
	WAL bool

	// ForeignKeys sets PRAGMA foreign_keys=ON on every connection
	// (per-connection setting, default OFF).
	ForeignKeys bool
}

// DSN renders path plus opts into a DSN for the registered "sqlite3" driver.
//
// The query-parameter syntax differs between the two drivers this package can
// register (mattn-style "_busy_timeout=5000" for go-sqlcipher under CGO,
// "_pragma=busy_timeout(5000)" for modernc.org/sqlite without CGO); the
// build-tagged dsnParams in driver_cgo.go / driver_nocgo.go supplies the
// correct one, so callers never spell driver-specific parameters themselves.
//
// Query parameters already present in path (e.g. "file:x.db?cache=shared")
// are preserved. ":memory:" paths work with both drivers.
//
// An empty path is returned unchanged: to SQLite it means a private temporary
// database, and appending parameters would turn it into a literal file named
// "?_busy_timeout=..." in the working directory.
func DSN(path string, opts Options) string {
	if path == "" {
		return path
	}
	params := dsnParams(opts)
	if len(params) == 0 {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + strings.Join(params, "&")
}

// ReadOnlyPath renders the path of an existing database file as a "file:"
// URI with mode=ro, for DSN or EncryptedDSN. A connection opened from it
// cannot write: SQLite opens the file read-only, so every statement that
// would change the database fails with "attempt to write a readonly
// database", and the connection does not checkpoint the write-ahead log when
// it closes. It does not create a missing file; the open fails instead.
//
// agent.OpenDBReadOnly uses it for `looms upgrade --dry-run`, which must
// inspect a database that a server may have open without a change to it.
//
// Both drivers this package can register take the same URI, so the result
// needs no build tag. Do not add WAL to the Options of such a DSN: setting
// the journal mode is a write.
//
// For a database in WAL mode SQLite creates the "-wal" (empty) and "-shm"
// files beside the database for the read when they are not there, as it does
// for every reader of such a database. The database file is not written.
//
// A path that is a "file:" URI already keeps its parameters and gains
// mode=ro. ReadOnlyPath returns an error for a path that names no file ("",
// ":memory:") and for a URI that sets another mode.
func ReadOnlyPath(path string) (string, error) {
	if path == "" || path == ":memory:" {
		return "", errors.New("sqlitedriver: a read-only open needs the path of a database file")
	}
	if !strings.HasPrefix(path, "file:") {
		return fileURI(filepath.ToSlash(path)) + "?mode=ro", nil
	}

	base, query, hasQuery := strings.Cut(path, "?")
	if !hasQuery || query == "" {
		return base + "?mode=ro", nil
	}
	params, err := url.ParseQuery(query)
	if err != nil {
		return "", fmt.Errorf("sqlitedriver: cannot read the parameters of the database URI: %w", err)
	}
	switch mode := params.Get("mode"); {
	case !params.Has("mode"):
		return path + "&mode=ro", nil
	case mode == "ro" && len(params["mode"]) == 1:
		return path, nil
	default:
		return "", fmt.Errorf("sqlitedriver: the database URI sets mode=%s; a read-only open needs mode=ro or no mode", mode)
	}
}

// fileURIEscaper escapes the three characters that end or alter the path
// part of a SQLite URI. SQLite decodes %HH in the path, so "%" is escaped
// too.
var fileURIEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// fileURI renders a file path with forward slashes as a SQLite "file:" URI
// (https://www.sqlite.org/uri.html). An absolute path gets an empty
// authority ("file:///abs/x.db"), so a path that starts with two slashes (a
// UNC path) keeps both. A path with a drive letter gets the form SQLite
// documents for Windows ("file:///C:/dir/x.db"). A relative path stays
// relative ("file:dir/x.db").
func fileURI(slashPath string) string {
	escaped := fileURIEscaper.Replace(slashPath)
	switch {
	case strings.HasPrefix(slashPath, "/"):
		return "file://" + escaped
	case len(slashPath) >= 2 && slashPath[1] == ':' && isASCIILetter(slashPath[0]):
		return "file:///" + escaped
	default:
		return "file:" + escaped
	}
}

// isASCIILetter reports whether b can be a Windows drive letter.
func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
