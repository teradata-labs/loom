//go:build !cgo

package sqlitedriver

import (
	"errors"

	"modernc.org/sqlite"
)

// IsBusy reports whether err is an SQLITE_BUSY-family error (database or
// snapshot lock contention). busy_timeout does not resolve SQLITE_BUSY_SNAPSHOT,
// so callers must roll back and retry the whole transaction when this returns
// true.
func IsBusy(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	c := e.Code()
	return c == 5 || c == 517 // SQLITE_BUSY or SQLITE_BUSY_SNAPSHOT
}
