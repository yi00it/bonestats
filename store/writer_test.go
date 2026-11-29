// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Large deletes go in many small chunks, and remove exactly the data they
// should.
func TestChunkedDeletes(t *testing.T) {
	defer func(n int) { deleteBatch = n }(deleteBatch)
	deleteBatch = 5 // several chunks for a handful of rows
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "a.example")
	s.AddSite(ctx, "b.example")
	a, _ := s.SiteByDomain(ctx, "a.example")
	b, _ := s.SiteByDomain(ctx, "b.example")

	old, recent := time.Now().Add(-48*time.Hour), time.Now()
	fill := func(site Site, at time.Time) {
		for v := range 12 { // 12 visits of 2 pageviews, each with vitals
			for _, path := range []string{"/", "/x"} {
				if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at, Visitor: int64(v), Name: "pageview", Path: path}); err != nil {
					t.Fatal(err)
				}
				lcp := 1000.0
				if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: int64(v), Time: at, Path: path,
					Engaged: new(int64(5000)), Vitals: &Vitals{LCP: &lcp}}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	fill(a, old)
	fill(a, recent)
	fill(b, old)

	// Retention: only the old data of each site goes.
	n, err := s.Prune(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 48 {
		t.Errorf("pruned %d events, want 48", n)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM events WHERE site_id = ?`, a.ID); got != 24 {
		t.Errorf("site a kept %d events, want 24", got)
	}
	for _, table := range []string{"events", "sessions", "vitals_unlinked"} {
		if got := count(t, s, `SELECT COUNT(*) FROM `+table+` WHERE site_id = ?`, b.ID); got != 0 {
			t.Errorf("site b kept %d old %s", got, table)
		}
	}
	if got := count(t, s, `SELECT COUNT(*) FROM sessions WHERE site_id = ?`, a.ID); got != 12 {
		t.Errorf("site a kept %d visits, want 12", got)
	}

	// Deleting a site removes all of it and nothing of another site.
	fill(b, recent)
	if err := s.DeleteSite(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"events", "sessions", "vitals_unlinked"} {
		if got := count(t, s, `SELECT COUNT(*) FROM `+table+` WHERE site_id = ?`, a.ID); got != 0 {
			t.Errorf("deleted site kept %d %s", got, table)
		}
	}
	if got := count(t, s, `SELECT COUNT(*) FROM events WHERE site_id = ?`, b.ID); got != 24 {
		t.Errorf("other site has %d events, want 24", got)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM sites`); got != 1 {
		t.Errorf("%d sites left, want 1", got)
	}
}

// An import is written in several short batches and deleted in chunks.
func TestImportBatchesAndChunkedDelete(t *testing.T) {
	defer func(d, i int) { deleteBatch, importBatch = d, i }(deleteBatch, importBatch)
	deleteBatch, importBatch = 10, 7 // deletes 2 visits per chunk
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")
	s.RecordEvent(ctx, Event{SiteID: site.ID, Time: time.Now(), Visitor: 99, Name: "pageview", Path: "/"}) // not imported

	w, err := s.BeginImport(ctx, site.ID, "umami")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	for v := range 9 {
		at := day.AddDate(0, 0, v)
		if err := w.AddVisit(ImportedVisit{Visitor: int64(v), Events: []ImportedEvent{
			{Time: at, Name: "pageview", Path: "/"}, {Time: at.Add(time.Minute), Name: "pageview", Path: "/x"},
		}}, time.UTC); err != nil {
			t.Fatal(err)
		}
		if err := w.AddRow(ImportedRow{Day: at, Visitors: 1, Visits: 1, Pageviews: 2}); err != nil {
			t.Fatal(err)
		}
		if v == 4 && w.pending >= importBatch {
			t.Errorf("batch of %d rows not written", w.pending)
		}
	}
	im, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if im.Visits != 18 || im.Pageviews != 36 || im.FirstDay != "2025-03-01" || im.LastDay != "2025-03-09" {
		t.Errorf("import = %+v", im)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM events WHERE session_id IN (SELECT id FROM sessions WHERE import_id = ?)`, im.ID); got != 18 {
		t.Errorf("%d imported events, want 18", got)
	}

	if err := s.DeleteImport(ctx, site.ID, im.ID); err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM sessions WHERE import_id IS NOT NULL`); got != 0 {
		t.Errorf("%d imported visits left", got)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM events`); got != 1 {
		t.Errorf("%d events left, want the 1 recorded natively", got)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM imported`) + count(t, s, `SELECT COUNT(*) FROM imports`); got != 0 {
		t.Errorf("%d import rows left", got)
	}
}

// A busy database is worth trying again; a broken constraint isn't.
func TestTransient(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")
	if err := s.AddSite(ctx, "example.com"); err == nil || Transient(err) {
		t.Errorf("duplicate site: err = %v, transient = %v", err, Transient(err))
	}

	other, err := sql.Open("sqlite", "file:"+path) // no busy_timeout: fails at once
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, _ := s.db.Conn(ctx)
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, `ROLLBACK`)
	_, err = other.ExecContext(ctx, `INSERT INTO sites(domain, created_at) VALUES('b.example', 0)`)
	if err == nil || !Transient(err) {
		t.Errorf("locked database: err = %v, transient = %v", err, Transient(err))
	}
	if !Transient(context.DeadlineExceeded) {
		t.Error("deadline exceeded is not transient")
	}
}
