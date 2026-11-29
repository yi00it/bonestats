// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// archiveDelay is how long after midnight the visits of the day before can
// still change. The collector keeps a day's salt for a session timeout
// after midnight, so a visit in progress continues; after that no beacon
// can reach them, as every visitor hash has changed.
const archiveDelay = SessionTimeout + 10*time.Minute

// segmentCols lists the columns of segments, for loading them.
const segmentCols = `id, site_id, day, first, last, visits, events, first_human`

// segment is a row of segments.
type segment struct {
	id, siteID     int64
	day            string
	first, last    int64 // the earliest and latest start of its visits and time of its events: what queries go by
	visits, events int
	firstHuman     sql.NullInt64 // start of the first visit that counts
}

// archivable picks a site's visits that can go into a segment: those that
// started before the cutoff, unless their import is still running.
func archivable(alias string) string {
	a := ""
	if alias != "" {
		a = alias + "."
	}
	return a + `site_id = ?1 AND ` + a + `started_at >= ?2 AND ` + a + `started_at < ?3 AND (` + a + `import_id IS NULL OR ` + a +
		`import_id IN (SELECT id FROM imports WHERE complete = 1))`
}

// Archive moves every day that can no longer change into segments, one per
// site and day in loc (BONESTATS_TZ, where visitor hashes change at
// midnight), and returns how many visits it moved. Each day goes in one
// transaction: the segment is written, read back and compared with the
// rows, and only then are the rows deleted. Run it regularly; a day of
// visits imported later becomes a segment of its own.
func (s *Store) Archive(ctx context.Context, now time.Time, loc *time.Location) (int64, error) {
	s.SetTimezone(loc)
	cutoff := localMidnight(now.Add(-archiveDelay).In(loc))
	sites, err := s.Sites(ctx)
	if err != nil {
		return 0, err
	}
	var moved int64
	for _, site := range sites {
		for {
			var first sql.NullInt64
			if err := s.db.QueryRowContext(ctx, `SELECT MIN(started_at) FROM sessions WHERE `+archivable(""),
				site.ID, int64(math.MinInt64), cutoff.Unix()).Scan(&first); err != nil {
				return moved, err
			}
			if !first.Valid {
				break
			}
			day := localMidnight(time.Unix(first.Int64, 0).In(loc))
			end := day.AddDate(0, 0, 1)
			if end.After(cutoff) {
				end = cutoff
			}
			n, err := s.archiveDay(ctx, site.ID, day, end)
			for try := 0; errors.Is(err, errRowsChanged) && try < 3; try++ {
				n, err = s.archiveDay(ctx, site.ID, day, end)
			}
			if err != nil {
				return moved, fmt.Errorf("archive %s %s: %w", site.Domain, day.Format("2006-01-02"), err)
			}
			if n == 0 {
				return moved, fmt.Errorf("archive %s %s: no visits moved", site.Domain, day.Format("2006-01-02"))
			}
			moved += n
		}
	}
	return moved, nil
}

func localMidnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// archiveDay moves the archivable visits of a site that started in
// [from, to) into a new segment.
func (s *Store) archiveDay(ctx context.Context, siteID int64, from, to time.Time) (int64, error) {
	// The day can't change any more, so it is read, encoded and checked
	// without holding the writer: beacons keep being stored meanwhile.
	args := []any{siteID, from.Unix(), to.Unix()}
	rtx, err := s.sdb.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}) // held a while: see Store
	if err != nil {
		return 0, err
	}
	visits, events, err := loadVisits(ctx, rtx, archivable("s"), args...)
	var fp fingerprint
	if err == nil {
		fp, err = rowsFingerprint(ctx, rtx, args)
	}
	rtx.Rollback()
	if err != nil {
		return 0, err
	}
	if len(visits) == 0 {
		return 0, nil
	}
	sg, err := buildSegment(visits, events)
	if err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		tx.Rollback()
		s.db.ExecContext(context.WithoutCancel(ctx), `PRAGMA secure_delete = 1`)
	}()
	// Should an import have completed or been deleted in between, the rows
	// differ: leave the day for the next run.
	if now, err := rowsFingerprint(ctx, tx, args); err != nil {
		return 0, err
	} else if now != fp {
		return 0, errRowsChanged
	}
	if err := sg.store(ctx, tx, siteID, from.Format("2006-01-02")); err != nil {
		return 0, err
	}
	// The rows' visitor hashes can't be reversed any more (their day's
	// salt is gone), so the freed pages needn't be overwritten: that would
	// double the writes. The connection overwrites again afterwards.
	if _, err := tx.ExecContext(ctx, `PRAGMA secure_delete = 0`); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE session_id IN (SELECT id FROM sessions s WHERE `+archivable("s")+`)`, args...)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != int64(len(events)) {
		return 0, fmt.Errorf("deleted %d events, archived %d", n, len(events))
	}
	if res, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE `+archivable(""), args...); err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != int64(len(visits)) {
		return 0, fmt.Errorf("deleted %d visits, archived %d", n, len(visits))
	}
	// No query starts between the commit and the copy in memory dropping
	// the archived visits, so none counts them twice or not at all.
	s.hot.mu.Lock()
	defer s.hot.mu.Unlock()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.hot.archived(siteID, visits)
	return int64(len(visits)), nil
}

var errRowsChanged = errors.New("the rows changed while archiving")

// fingerprint sums up the archivable rows of a day, to notice a change.
type fingerprint [10]int64

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func rowsFingerprint(ctx context.Context, q rowQueryer, args []any) (fingerprint, error) {
	var f fingerprint
	err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(id), 0), COALESCE(SUM(last_seen), 0), COALESCE(SUM(engaged), 0),
		COALESCE(SUM(pageviews + human), 0) FROM sessions s WHERE `+archivable("s"), args...).Scan(&f[0], &f[1], &f[2], &f[3], &f[4])
	if err != nil {
		return f, err
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(e.id), 0), COALESCE(SUM(e.ts), 0), COALESCE(SUM(COALESCE(e.engaged, 0)), 0),
		COALESCE(SUM(COALESCE(e.scroll, 0) + COALESCE(e.lcp, 0) + COALESCE(e.cls, 0) + COALESCE(e.inp, 0) + COALESCE(e.fcp, 0) + COALESCE(e.ttfb, 0)), 0)
		FROM events e JOIN sessions s ON s.id = e.session_id WHERE `+archivable("s"), args...).Scan(&f[5], &f[6], &f[7], &f[8], &f[9])
	return f, err
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadVisits reads the visits matching where (on sessions s) in start order
// and their events in time order.
func loadVisits(ctx context.Context, q queryer, where string, args ...any) ([]segVisit, []segEvent, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, started_at, last_seen, visitor, pageviews, engaged, human, COALESCE(import_id, 0), `+
		strings.Join(visitStrCols[:], ", ")+` FROM sessions s WHERE `+where+` ORDER BY started_at, id`, args...)
	if err != nil {
		return nil, nil, err
	}
	var visits []segVisit
	index := map[int64]int{}
	for rows.Next() {
		var v segVisit
		dest := []any{&v.id, &v.start, &v.lastSeen, &v.visitor, &v.pageviews, &v.engaged, &v.human, &v.importID}
		for i := range v.str {
			dest = append(dest, &v.str[i])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return nil, nil, err
		}
		index[v.id] = len(visits)
		visits = append(visits, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = q.QueryContext(ctx, `SELECT e.id, e.session_id, e.ts, e.name, e.path, e.props, e.revenue, e.scroll, e.engaged, `+
		`e.`+strings.Join(segVitals[:], ", e.")+` FROM events e JOIN sessions s ON s.id = e.session_id WHERE `+where+` ORDER BY e.ts, e.id`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var events []segEvent
	for rows.Next() {
		var e segEvent
		var sid int64
		var props sql.NullString
		var rev sql.NullFloat64
		var ints [7]sql.NullInt64
		if err := rows.Scan(&e.id, &sid, &e.ts, &e.name, &e.path, &props, &rev, &ints[0], &ints[1], &ints[2], &ints[3], &ints[4], &ints[5], &ints[6]); err != nil {
			return nil, nil, err
		}
		i, ok := index[sid]
		if !ok {
			return nil, nil, fmt.Errorf("event of visit %d that wasn't read", sid)
		}
		e.visit = i
		if props.Valid {
			e.props = &props.String
		}
		if rev.Valid {
			e.revenue = &rev.Float64
		}
		p := make([]*int64, 7)
		for j, n := range ints {
			if n.Valid {
				p[j] = &n.Int64
			}
		}
		e.scroll, e.engaged = p[0], p[1]
		copy(e.vitals[:], p[2:])
		events = append(events, e)
	}
	return visits, events, rows.Err()
}

// builtSegment is a segment encoded and checked, ready to be stored.
type builtSegment struct {
	blobs                   map[string][]byte
	first, last             int64
	visits, events          int
	firstHuman, firstNative sql.NullInt64
}

// buildSegment encodes visits and events and checks that they read back
// the same, also as queries read them.
func buildSegment(visits []segVisit, events []segEvent) (*builtSegment, error) {
	blobs, err := encodeSegment(visits, events)
	if err != nil {
		return nil, err
	}
	sd := newSegData(len(visits), len(events), blobs)
	gotV, gotE, err := sd.rows()
	if err != nil {
		return nil, fmt.Errorf("reading back: %w", err)
	}
	if err := sameRows(visits, events, gotV, gotE); err != nil {
		return nil, fmt.Errorf("reading back: %w", err)
	}
	if err := sd.fitsQueries(); err != nil {
		return nil, err
	}
	b := &builtSegment{blobs: blobs, first: visits[0].start, last: math.MinInt64, visits: len(visits), events: len(events)}
	for _, v := range visits {
		b.first, b.last = min(b.first, v.start), max(b.last, v.start)
		if v.human && !b.firstHuman.Valid {
			b.firstHuman = sql.NullInt64{Int64: v.start, Valid: true}
		}
		if v.importID == 0 && !b.firstNative.Valid {
			b.firstNative = sql.NullInt64{Int64: v.start, Valid: true}
		}
	}
	for _, e := range events {
		b.first, b.last = min(b.first, e.ts), max(b.last, e.ts)
	}
	return b, nil
}

func (b *builtSegment) store(ctx context.Context, tx *sql.Tx, siteID int64, day string) error {
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO segments(site_id, day, first, last, visits, events, first_human, first_native, format, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		siteID, day, b.first, b.last, b.visits, b.events, b.firstHuman, b.firstNative, segmentFormat, time.Now().Unix()).Scan(&id); err != nil {
		return err
	}
	for name, blob := range b.blobs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO segment_columns(segment_id, name, data) VALUES(?, ?, ?)`, id, name, blob); err != nil {
			return err
		}
	}
	return nil
}

// insertSegment builds and stores a segment.
func insertSegment(ctx context.Context, tx *sql.Tx, siteID int64, day string, visits []segVisit, events []segEvent) error {
	b, err := buildSegment(visits, events)
	if err != nil {
		return err
	}
	return b.store(ctx, tx, siteID, day)
}

// sameRows compares rows with what a segment made of them reads back as.
// Visitor hashes come back as numbers, one for each hash.
func sameRows(wantV []segVisit, wantE []segEvent, gotV []segVisit, gotE []segEvent) error {
	if len(gotV) != len(wantV) || len(gotE) != len(wantE) {
		return fmt.Errorf("%d visits and %d events, want %d and %d", len(gotV), len(gotE), len(wantV), len(wantE))
	}
	hashOf := map[int64]int64{}
	numberOf := map[int64]int64{}
	for i, w := range wantV {
		g := gotV[i]
		if h, ok := hashOf[g.visitor]; ok && h != w.visitor {
			return fmt.Errorf("visit %d: visitor number %d stands for two visitors", i, g.visitor)
		}
		if n, ok := numberOf[w.visitor]; ok && n != g.visitor {
			return fmt.Errorf("visit %d: one visitor has two numbers", i)
		}
		hashOf[g.visitor], numberOf[w.visitor] = w.visitor, g.visitor
		g.id, g.visitor = w.id, w.visitor
		if g != w {
			return fmt.Errorf("visit %d: %+v, want %+v", i, g, w)
		}
	}
	for i, w := range wantE {
		g := gotE[i]
		if g.visit != w.visit || g.ts != w.ts || g.name != w.name || g.path != w.path || !eqPtr(g.props, w.props) ||
			!eqPtr(g.revenue, w.revenue) || !eqPtr(g.scroll, w.scroll) || !eqPtr(g.engaged, w.engaged) {
			return fmt.Errorf("event %d differs", i)
		}
		for j := range w.vitals {
			if !eqPtr(g.vitals[j], w.vitals[j]) {
				return fmt.Errorf("event %d: %s differs", i, segVitals[j])
			}
		}
	}
	return nil
}

func eqPtr[T comparable](a, b *T) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// segments returns a site's segments that overlap [from, to): all of them
// for a zero range.
func (s *Store) segments(ctx context.Context, q queryer, siteID int64, from, to int64) ([]segment, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+segmentCols+` FROM segments
		WHERE site_id = ? AND (? = ? OR (first < ? AND last >= ?)) ORDER BY first, id`, siteID, from, to, to, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []segment
	for rows.Next() {
		var sg segment
		if err := rows.Scan(&sg.id, &sg.siteID, &sg.day, &sg.first, &sg.last, &sg.visits, &sg.events, &sg.firstHuman); err != nil {
			return nil, err
		}
		out = append(out, sg)
	}
	return out, rows.Err()
}

// segmentData loads the given columns of a segment (all of them without
// names).
func segmentData(ctx context.Context, q queryer, sg segment, names ...string) (*segData, error) {
	query := `SELECT name, data FROM segment_columns WHERE segment_id = ?`
	args := []any{sg.id}
	if len(names) > 0 {
		query += ` AND name IN (?` + strings.Repeat(", ?", len(names)-1) + `)`
		for _, n := range names {
			args = append(args, n)
		}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	blobs := map[string][]byte{}
	for rows.Next() {
		var name string
		var b []byte
		if err := rows.Scan(&name, &b); err != nil {
			return nil, err
		}
		blobs[name] = b
	}
	return newSegData(sg.visits, sg.events, blobs), rows.Err()
}

// rewriteSegments keeps, in each segment of a site, only the visits and
// events that keep says to, each segment in a transaction of its own. A
// segment left empty is deleted. An event of a visit that goes, goes too.
// It returns how many visits and events went.
func (s *Store) rewriteSegments(ctx context.Context, siteID int64, skip func(segment) bool,
	keepVisit func(segVisit) bool, keepEvent func(segEvent) bool) (visits, events int64, err error) {
	sgs, err := s.segments(ctx, s.db, siteID, 0, 0)
	if err != nil {
		return 0, 0, err
	}
	for _, sg := range sgs {
		if skip != nil && skip(sg) {
			continue
		}
		v, e, err := s.rewriteSegment(ctx, sg, keepVisit, keepEvent)
		if err != nil {
			return visits, events, fmt.Errorf("segment %s: %w", sg.day, err)
		}
		visits, events = visits+v, events+e
	}
	return visits, events, nil
}

func (s *Store) rewriteSegment(ctx context.Context, sg segment, keepVisit func(segVisit) bool, keepEvent func(segEvent) bool) (int64, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	sd, err := segmentData(ctx, tx, sg)
	if err != nil {
		return 0, 0, err
	}
	visits, events, err := sd.rows()
	if err != nil {
		return 0, 0, err
	}
	newIndex := make([]int, len(visits))
	var keptV []segVisit
	for i, v := range visits {
		newIndex[i] = -1
		if keepVisit == nil || keepVisit(v) {
			newIndex[i] = len(keptV)
			keptV = append(keptV, v)
		}
	}
	var keptE []segEvent
	for _, e := range events {
		if newIndex[e.visit] >= 0 && (keepEvent == nil || keepEvent(e)) {
			e.visit = newIndex[e.visit]
			keptE = append(keptE, e)
		}
	}
	goneV, goneE := int64(len(visits)-len(keptV)), int64(len(events)-len(keptE))
	if goneV == 0 && goneE == 0 {
		return 0, 0, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM segments WHERE id = ?`, sg.id); err != nil {
		return 0, 0, err
	}
	if len(keptV) > 0 {
		if err := insertSegment(ctx, tx, sg.siteID, sg.day, keptV, keptE); err != nil {
			return 0, 0, err
		}
	}
	return goneV, goneE, tx.Commit()
}

// deleteSegments deletes all segments of a site, one by one.
func (s *Store) deleteSegments(ctx context.Context, siteID int64) error {
	for {
		res, err := s.db.ExecContext(ctx, `DELETE FROM segments WHERE id = (SELECT id FROM segments WHERE site_id = ? LIMIT 1)`, siteID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
	}
}

// pruneSegments removes what is older than cut from a site's segments, as
// Prune does from the rows: events before it, and visits that started and
// ended before it. It returns how many events went.
func (s *Store) pruneSegments(ctx context.Context, siteID, cut int64) (int64, error) {
	var whole int64
	for {
		// Segments entirely before cut go without reading them.
		var id, events int64
		err := s.db.QueryRowContext(ctx, `DELETE FROM segments WHERE id = (SELECT id FROM segments WHERE site_id = ? AND last < ? LIMIT 1)
			RETURNING id, events`, siteID, cut).Scan(&id, &events)
		if errors.Is(err, sql.ErrNoRows) {
			break
		} else if err != nil {
			return whole, err
		}
		whole += events
	}
	_, events, err := s.rewriteSegments(ctx, siteID, func(sg segment) bool { return sg.first >= cut },
		func(v segVisit) bool { return v.start >= cut || v.lastSeen >= cut },
		func(e segEvent) bool { return e.ts >= cut })
	return whole + events, err
}

// Compact gives free pages back to the file system when at least half of
// the file and 8 MB are free, as after the first archive of an upgraded
// database. Otherwise SQLite reuses them. It reports whether it compacted.
func (s *Store) Compact(ctx context.Context) (bool, error) {
	var pages, free, size int64
	for q, v := range map[string]*int64{`PRAGMA page_count`: &pages, `PRAGMA freelist_count`: &free, `PRAGMA page_size`: &size} {
		if err := s.db.QueryRowContext(ctx, q).Scan(v); err != nil {
			return false, err
		}
	}
	if free*2 < pages || free*size < 8<<20 {
		return false, nil
	}
	_, err := s.db.ExecContext(ctx, `VACUUM`)
	return err == nil, err
}
