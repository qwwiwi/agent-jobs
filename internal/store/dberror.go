package store

import (
	"database/sql"
	"errors"

	"modernc.org/sqlite"
)

// SQLite primary result codes of faults that pass with time: busy, locked, out of memory, an I/O
// fault, a full disk, a file that could not be opened, a locking protocol fault.
var passingSQLiteCodes = map[int]bool{5: true, 6: true, 7: true, 10: true, 13: true, 14: true, 15: true}

// IsDBError reports whether err comes from the database itself (busy, locked, full, an I/O fault, a
// closed connection) and not from a rule of the schema or of a caller: such a failure passes with
// time, so what failed on it may be tried again unchanged. A broken constraint is not one.
func IsDBError(err error) bool {
	var se *sqlite.Error
	if errors.As(err, &se) {
		return passingSQLiteCodes[se.Code()&0xff]
	}
	return errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone)
}
