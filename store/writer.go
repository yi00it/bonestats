// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// There is one writer connection, and every beacon goes through it. So
// nothing may hold it for long: large deletes go in chunks of deleteBatch
// rows, each its own transaction, and beacons are stored in between.
var deleteBatch = 5000

// deleteChunks runs query, a DELETE of at most ? rows (its last argument),
// until fewer than deleteBatch rows are left. It returns how many it deleted.
func (s *Store) deleteChunks(ctx context.Context, query string, args ...any) (int64, error) {
	args = append(args[:len(args):len(args)], deleteBatch)
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < int64(deleteBatch) {
			return total, nil
		}
	}
}

// Transient reports whether a failed write may succeed when tried again:
// the database was busy or locked (for example by a bonestats import or
// backup running at the same time), the disk was full or failed to write,
// or the write ran out of time.
func Transient(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff { // the primary result code
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_FULL, sqlite3.SQLITE_IOERR,
			sqlite3.SQLITE_PROTOCOL, sqlite3.SQLITE_INTERRUPT:
			return true
		}
	}
	return false
}
