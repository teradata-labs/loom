//go:build cgo

package sqlitedriver

import (
	"errors"

	sqlite3 "github.com/mutecomm/go-sqlcipher/v4"
)

// IsBusy reports whether err is an SQLITE_BUSY-family error (database or
// snapshot lock contention). busy_timeout does not resolve SQLITE_BUSY_SNAPSHOT,
// so callers must roll back and retry the whole transaction when this returns
// true.
func IsBusy(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.Code == sqlite3.ErrBusy
}
