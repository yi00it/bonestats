// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"
)

// An Import is data brought in from another analytics tool.
type Import struct {
	ID                int64
	SiteID            int64
	Source            string // "plausible" or "umami"
	FirstDay, LastDay string // YYYY-MM-DD, inclusive; empty if nothing was imported
	Visits, Pageviews int64
	Complete          bool
	CreatedAt         time.Time
}

// ErrImportOverlap is returned when imported days overlap an earlier import.
var ErrImportOverlap = errors.New("these days were already imported")

func (s *Store) Imports(ctx context.Context, siteID int64) ([]Import, error) {
	rows, err := s.rdb.QueryContext(ctx, `SELECT id, site_id, source, first_day, last_day, visits, pageviews, complete, created_at
		FROM imports WHERE site_id = ? ORDER BY first_day, id`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Import
	for rows.Next() {
		var im Import
		var created int64
		if err := rows.Scan(&im.ID, &im.SiteID, &im.Source, &im.FirstDay, &im.LastDay, &im.Visits, &im.Pageviews, &im.Complete, &created); err != nil {
			return nil, err
		}
		im.CreatedAt = time.Unix(created, 0)
		out = append(out, im)
	}
	return out, rows.Err()
}

// HasImportedTotals reports whether the site has imported daily totals in
// [from, to), which unfiltered views include and filtered views leave out.
func (s *Store) HasImportedTotals(ctx context.Context, siteID int64, from, to time.Time) (bool, error) {
	var n int
	err := s.rdb.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM imported WHERE site_id = ? AND dim = '' AND ts >= ? AND ts < ?)`,
		siteID, from.Unix(), to.Unix()).Scan(&n)
	return n > 0, err
}

// DeleteImport removes an import and everything it brought in, in chunks
// (see deleteBatch). The import is marked incomplete first, so if the
// delete is cut short it is listed as incomplete and can be deleted again.
func (s *Store) DeleteImport(ctx context.Context, siteID, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE imports SET complete = 0 WHERE id = ? AND site_id = ?`, id, siteID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	// A visit and its events go in the same transaction. Visits have a few
	// events each, so a chunk of visits is smaller than deleteBatch.
	visits := max(1, deleteBatch/5)
	for {
		n, err := s.deleteImportedVisits(ctx, id, visits)
		if err != nil {
			return err
		}
		if n < int64(visits) {
			break
		}
	}
	s.hot.changed(siteID)
	if _, _, err := s.rewriteSegments(ctx, siteID, nil, func(v segVisit) bool { return v.importID != id }, nil); err != nil {
		return err
	}
	if _, err := s.deleteChunks(ctx, `DELETE FROM imported WHERE rowid IN (SELECT rowid FROM imported WHERE import_id = ? LIMIT ?)`, id); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM imports WHERE id = ?`, id)
	return err
}

// deleteImportedVisits deletes up to n visits of an import with their
// events, and returns how many visits it deleted.
func (s *Store) deleteImportedVisits(ctx context.Context, importID int64, n int) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Both statements pick the same visits: the first ones by id, within
	// one transaction.
	const chunk = `SELECT id FROM sessions WHERE import_id = ?1 ORDER BY id LIMIT ?2`
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE session_id IN (`+chunk+`)`, importID, n); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id IN (`+chunk+`)`, importID, n)
	if err != nil {
		return 0, err
	}
	deleted, _ := res.RowsAffected()
	return deleted, tx.Commit()
}

// NativeStart returns when the site's first visit recorded by bonestats
// itself started. Imports stop before it, so no day is counted twice.
func (s *Store) NativeStart(ctx context.Context, siteID int64) (time.Time, bool, error) {
	var ts sql.NullInt64
	err := s.rdb.QueryRowContext(ctx, `SELECT MIN(t) FROM (
		SELECT MIN(started_at) AS t FROM sessions WHERE site_id = ?1 AND import_id IS NULL
		UNION ALL SELECT MIN(first_native) FROM segments WHERE site_id = ?1)`, siteID).Scan(&ts)
	return time.Unix(ts.Int64, 0), ts.Valid, err
}

// ImportedVisit is one visit from another tool, with its events in order.
type ImportedVisit struct {
	Visitor int64
	Visit   Visit
	Events  []ImportedEvent
}

type ImportedEvent struct {
	Time    time.Time
	Name    string // "pageview" or a custom event name
	Path    string
	Props   map[string]string
	Engaged *int64 // ms the page was visible, pageviews only
}

// ImportedRow is one day's totals for one value of a dimension (Dim ""
// for the day's overall totals). Day is the calendar day in the dashboard's
// timezone.
type ImportedRow struct {
	Day                                    time.Time
	Dim, Value, Hint                       string
	Visitors, Visits, Pageviews, Bounces   int64
	Duration                               int64 // seconds, summed over visits
	Count                                  int64
	TimeTotal, TimeN, ScrollTotal, ScrollN int64
}

// An ImportWriter writes one import in batches, so incoming beacons aren't
// held up for long: a batch is collected in memory while the file is read,
// and only then written, in one short transaction. Call Finish when done,
// or Abort to remove what was written.
type ImportWriter struct {
	s                 *Store
	ctx               context.Context
	id, siteID        int64
	batchVisits       []ImportedVisit
	batchRows         []ImportedRow
	pending           int // rows the batch will insert
	first, last       string
	visits, pageviews int64
}

// importBatch is how many rows one batch inserts.
var importBatch = 2000

// BeginImport starts an import for the site.
func (s *Store) BeginImport(ctx context.Context, siteID int64, source string) (*ImportWriter, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO imports(site_id, source, created_at) VALUES(?, ?, ?)`, siteID, source, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &ImportWriter{s: s, ctx: ctx, id: id, siteID: siteID}, nil
}

func (w *ImportWriter) ID() int64 { return w.id }

// add counts n rows into the batch and writes it once it is full.
func (w *ImportWriter) add(n int) error {
	w.pending += n
	if w.pending < importBatch {
		return nil
	}
	return w.flush()
}

// flush writes the batch.
func (w *ImportWriter) flush() error {
	if w.pending == 0 {
		return nil
	}
	tx, err := w.s.db.BeginTx(w.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids := make([]int64, 0, len(w.batchVisits))
	for _, v := range w.batchVisits {
		id, err := w.insertVisit(tx, v)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	for _, r := range w.batchRows {
		if err := w.insertRow(tx, r); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		ids = append(ids, 0) // rows of totals only: nothing in memory changed
	}
	if err := w.s.hot.committed(tx, w.siteID, ids...); err != nil {
		return err
	}
	w.batchVisits, w.batchRows, w.pending = w.batchVisits[:0], w.batchRows[:0], 0
	return nil
}

func (w *ImportWriter) seen(day string) {
	if w.first == "" || day < w.first {
		w.first = day
	}
	if day > w.last {
		w.last = day
	}
}

// AddVisit stores a visit as if bonestats had recorded it. Imported visits
// count without the visible-time check, which the other tool's bot
// filtering replaces.
func (w *ImportWriter) AddVisit(v ImportedVisit, loc *time.Location) error {
	if len(v.Events) == 0 {
		return nil
	}
	var pageviews int64
	for _, e := range v.Events {
		if e.Name == "pageview" {
			pageviews++
		}
	}
	if pageviews > 0 {
		w.visits++
	}
	w.pageviews += pageviews
	w.seen(v.Events[0].Time.In(loc).Format("2006-01-02"))
	w.seen(v.Events[len(v.Events)-1].Time.In(loc).Format("2006-01-02"))
	w.batchVisits = append(w.batchVisits, v)
	return w.add(1 + len(v.Events))
}

func (w *ImportWriter) insertVisit(tx *sql.Tx, v ImportedVisit) (int64, error) {
	var pageviews, engaged int64
	entry, exit := "", ""
	for _, e := range v.Events {
		if e.Name != "pageview" {
			continue
		}
		pageviews++
		if entry == "" {
			entry = e.Path
		}
		exit = e.Path
		if e.Engaged != nil {
			engaged += *e.Engaged
		}
	}
	start, end := v.Events[0].Time, v.Events[len(v.Events)-1].Time
	a := v.Visit
	res, err := tx.ExecContext(w.ctx, `
		INSERT INTO sessions(site_id, visitor, started_at, last_seen, pageviews, entry_path, exit_path,
			referrer, referrer_url, channel, utm_source, utm_medium, utm_campaign, utm_term, utm_content,
			country, region, city, browser, browser_version, os, os_version, device, screen, human, engaged, import_id)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		w.siteID, v.Visitor, start.Unix(), end.Unix(), pageviews, entry, exit,
		a.Referrer, a.ReferrerURL, a.Channel, a.UTMSource, a.UTMMedium, a.UTMCampaign, a.UTMTerm, a.UTMContent,
		a.Country, a.Region, a.City, a.Browser, a.BrowserVersion, a.OS, a.OSVersion, a.Device, a.Screen, engaged, w.id)
	if err != nil {
		return 0, err
	}
	sid, _ := res.LastInsertId()
	for _, e := range v.Events {
		var props any
		if len(e.Props) > 0 {
			b, _ := json.Marshal(e.Props)
			props = string(b)
		}
		if _, err := tx.ExecContext(w.ctx, `INSERT INTO events(site_id, ts, session_id, name, path, props, engaged)
			VALUES(?, ?, ?, ?, ?, ?, ?)`, w.siteID, e.Time.Unix(), sid, e.Name, e.Path, props, e.Engaged); err != nil {
			return 0, err
		}
	}
	return sid, nil
}

// AddRow stores one row of daily totals.
func (w *ImportWriter) AddRow(r ImportedRow) error {
	if r.Dim == "" {
		w.visits += r.Visits
		w.pageviews += r.Pageviews
		w.seen(r.Day.Format("2006-01-02"))
	}
	w.batchRows = append(w.batchRows, r)
	return w.add(1)
}

func (w *ImportWriter) insertRow(tx *sql.Tx, r ImportedRow) error {
	noon := time.Date(r.Day.Year(), r.Day.Month(), r.Day.Day(), 12, 0, 0, 0, r.Day.Location())
	_, err := tx.ExecContext(w.ctx, `INSERT INTO imported(import_id, site_id, ts, dim, value, hint, visitors, visits, pageviews,
		bounces, duration, count, time_total, time_n, scroll_total, scroll_n) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.id, w.siteID, noon.Unix(), r.Dim, r.Value, r.Hint, r.Visitors, r.Visits, r.Pageviews, r.Bounces, r.Duration, r.Count,
		r.TimeTotal, r.TimeN, r.ScrollTotal, r.ScrollN)
	return err
}

// Finish commits the rest and marks the import complete. It fails if the
// imported days overlap an earlier import of the site, and then removes
// this one.
func (w *ImportWriter) Finish() (Import, error) {
	if err := w.flush(); err != nil {
		w.Abort()
		return Import{}, err
	}
	var overlap int
	err := w.s.db.QueryRowContext(w.ctx, `SELECT COUNT(*) FROM imports WHERE site_id = ? AND id <> ? AND complete = 1
		AND first_day <> '' AND first_day <= ? AND last_day >= ?`, w.siteID, w.id, w.last, w.first).Scan(&overlap)
	if err == nil && overlap > 0 && w.first != "" {
		err = ErrImportOverlap
	}
	if err == nil {
		_, err = w.s.db.ExecContext(w.ctx, `UPDATE imports SET first_day = ?, last_day = ?, visits = ?, pageviews = ?, complete = 1 WHERE id = ?`,
			w.first, w.last, w.visits, w.pageviews, w.id)
	}
	if err != nil {
		w.Abort()
		return Import{}, err
	}
	return Import{ID: w.id, SiteID: w.siteID, FirstDay: w.first, LastDay: w.last, Visits: w.visits, Pageviews: w.pageviews, Complete: true}, nil
}

// Abort removes everything this import wrote.
func (w *ImportWriter) Abort() {
	w.batchVisits, w.batchRows, w.pending = nil, nil, 0
	// The request may be gone; clean up regardless.
	ctx := context.WithoutCancel(w.ctx)
	if err := w.s.DeleteImport(ctx, w.siteID, w.id); err != nil {
		log.Printf("abort import %d: %v", w.id, err)
	}
}
