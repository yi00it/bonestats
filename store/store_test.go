// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionsAndSummary(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddSite(ctx, "https://www.Example.com/"); err != nil {
		t.Fatal(err)
	}
	site, err := s.SiteByDomain(ctx, "example.com")
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	pv := func(visitor int64, at time.Time, path string) {
		t.Helper()
		view(t, s, Event{SiteID: site.ID, Time: at, Visitor: visitor, Name: "pageview", Path: path})
	}
	// Visitor 1: two pages in one visit, then returns after the timeout.
	pv(1, t0, "/")
	pv(1, t0.Add(2*time.Minute), "/pricing")
	pv(1, t0.Add(2*time.Hour), "/")
	// Visitor 2: a single bounce.
	pv(2, t0, "/blog")

	sum, err := s.Summary(ctx, Query{SiteID: site.ID, From: t0.Add(-time.Hour), To: t0.Add(24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Visitors != 2 || sum.Pageviews != 4 || sum.Visits != 3 {
		t.Fatalf("got %+v", sum)
	}
	if want := 200.0 / 3; sum.BounceRate < want-0.01 || sum.BounceRate > want+0.01 {
		t.Errorf("bounce rate = %.2f, want %.2f", sum.BounceRate, want)
	}
	// The duration of a visit is the time its pages were visible: view
	// reports MinEngaged for each of the four pageviews in three visits.
	if want := 4 * MinEngaged / 3; sum.AvgDuration != want.Truncate(time.Second) {
		t.Errorf("avg duration = %v, want %v", sum.AvgDuration, want)
	}
}

func TestVitalsP75(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")
	now := time.Now()
	for i, v := range []float64{100, 200, 300.4, 400} {
		v := v
		visitor := int64(i + 1)
		if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: now, Visitor: visitor, Name: "pageview", Path: "/"}); err != nil {
			t.Fatal(err)
		}
		ms := int64(2000)
		if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: visitor, Time: now, Path: "/", Engaged: &ms,
			Vitals: &Vitals{LCP: &v}}); err != nil {
			t.Fatal(err)
		}
	}
	q := Query{SiteID: site.ID, From: now.Add(-time.Minute), To: now.Add(time.Minute)}
	sum, err := s.VitalsSummary(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if sum["lcp"].P75 != 300 || sum["lcp"].Samples != 4 { // stored in whole ms
		t.Errorf("lcp = %+v, want p75 300 of 4", sum["lcp"])
	}
	if sum["inp"].Samples != 0 {
		t.Errorf("inp = %+v, want no samples", sum["inp"])
	}
	pages, err := s.VitalsByPage(ctx, q, 10)
	if err != nil || len(pages) != 1 || pages[0].P75["lcp"] == nil || *pages[0].P75["lcp"] != 300 {
		t.Errorf("by page = %+v, %v", pages, err)
	}
}

// A dashboard query in progress must not hold up writes from the collector.
func TestReadsDoNotBlockWrites(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")

	rows, err := s.rdb.QueryContext(ctx, `SELECT id FROM sites`) // left open, like a slow query
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.RecordEvent(wctx, Event{SiteID: site.ID, Time: time.Now(), Visitor: 1, Name: "pageview", Path: "/"}); err != nil {
		t.Fatalf("write blocked by an open read: %v", err)
	}
	if _, err := s.rdb.ExecContext(ctx, `DELETE FROM sites`); err == nil {
		t.Error("read-only pool accepted a write")
	}
}

// Dashboards that hold every connection of the read pool must not hold up
// the collector's lookups: beacons wait at most 10 seconds and are then lost.
func TestBusyDashboardDoesNotBlockCollector(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")

	for range readers { // every dashboard connection busy, like slow queries
		rows, err := s.rdb.QueryContext(ctx, `SELECT id FROM sites`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
	}

	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	site, err := s.SiteByDomain(cctx, "example.com")
	if err != nil {
		t.Fatalf("site lookup blocked by busy dashboards: %v", err)
	}
	if _, err := s.HasCurrentVisit(cctx, site.ID, 1, time.Now()); err != nil {
		t.Fatalf("visit lookup blocked by busy dashboards: %v", err)
	}
	if err := s.RecordEvent(cctx, Event{SiteID: site.ID, Time: time.Now(), Visitor: 1, Name: "pageview", Path: "/"}); err != nil {
		t.Fatalf("write blocked by busy dashboards: %v", err)
	}
	if _, err := s.cdb.ExecContext(ctx, `DELETE FROM sites`); err == nil {
		t.Error("collector's read-only pool accepted a write")
	}
}

func TestDatabaseIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	os.WriteFile(path, nil, 0o644) // an existing, world-readable file is tightened too
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DailySalt(context.Background(), "2026-01-01"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s has mode %o, want 600", filepath.Base(p), mode)
		}
	}
}

func TestAddSiteValidatesDomain(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, ok := range []string{"example.com", "https://www.shop.example.co.uk/path", "localhost", "xn--bcher-kva.example", "192.168.1.5:8080"} {
		if err := s.AddSite(ctx, ok); err != nil {
			t.Errorf("AddSite(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "exa mple.com", `"><script>`, "-example.com", "example..com", "bücher.example", "*.example.com"} {
		if err := s.AddSite(ctx, bad); !errors.Is(err, ErrInvalidDomain) {
			t.Errorf("AddSite(%q) = %v, want ErrInvalidDomain", bad, err)
		}
	}
}

func TestPurgeSalts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, _ := s.DailySalt(ctx, "2026-01-01")
	if err := s.PurgeSalts(ctx, "2026-01-02"); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM salts`).Scan(&n)
	if n != 0 {
		t.Errorf("%d salts left after the day changed", n)
	}
	if again, _ := s.DailySalt(ctx, "2026-01-01"); string(again) == string(old) {
		t.Error("purged salt came back")
	}
}

// view records an event the way a browser does: a pageview is followed by a
// leave beacon that reports time on the page, so the visit counts.
func view(t *testing.T, s *Store, e Event) {
	t.Helper()
	ctx := context.Background()
	if err := s.RecordEvent(ctx, e); err != nil {
		t.Fatal(err)
	}
	if e.Name != "pageview" {
		return
	}
	ms := MinEngaged.Milliseconds()
	if _, err := s.RecordLeave(ctx, Leave{SiteID: e.SiteID, Visitor: e.Visitor, Time: e.Time, Path: e.Path, Engaged: &ms}); err != nil {
		t.Fatal(err)
	}
}

// Upgrading a version 3 database counts the visits that already have a page
// seen for MinEngaged and hides the rest.
func TestMigrateV3(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	view(t, s, Event{SiteID: site.ID, Time: t0, Visitor: 1, Name: "pageview", Path: "/read"})
	if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: t0, Visitor: 2, Name: "pageview", Path: "/bot"}); err != nil {
		t.Fatal(err)
	}
	downgradeToV8(t, s)
	for _, q := range []string{`ALTER TABLE sessions DROP COLUMN human`, `ALTER TABLE sessions DROP COLUMN engaged`,
		`DROP INDEX vitals_event`, `ALTER TABLE vitals DROP COLUMN event_id`, `PRAGMA user_version = 3`} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sum, err := s.Summary(ctx, Query{SiteID: site.ID, From: t0.Add(-time.Hour), To: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Visits != 1 || sum.Pageviews != 1 {
		t.Errorf("visits = %d, pageviews = %d, want 1/1", sum.Visits, sum.Pageviews)
	}
}

// downgradeToV8 gives a database the layout of version 8, the starting
// point of tests that upgrade older versions: vitals in their own table,
// linked to the pageview, and the visitor hash on every event.
func downgradeToV8(t *testing.T, s *Store) {
	t.Helper()
	stmts := []string{
		`ALTER TABLE events ADD COLUMN visitor INTEGER NOT NULL DEFAULT 0`,
		`UPDATE events SET visitor = (SELECT visitor FROM sessions WHERE id = events.session_id)`,
		`CREATE TABLE vitals (id INTEGER PRIMARY KEY, site_id INTEGER NOT NULL, ts INTEGER NOT NULL, path TEXT NOT NULL,
			device TEXT NOT NULL DEFAULT '', lcp REAL, cls REAL, inp REAL, fcp REAL, ttfb REAL, event_id INTEGER)`,
		`CREATE INDEX vitals_site_ts ON vitals(site_id, ts)`,
		`CREATE UNIQUE INDEX vitals_event ON vitals(event_id)`,
		`INSERT INTO vitals(site_id, ts, path, device, lcp, cls, inp, fcp, ttfb, event_id)
			SELECT e.site_id, e.ts, e.path, s.device, e.lcp, e.cls / 1000.0, e.inp, e.fcp, e.ttfb, e.id
			FROM events e JOIN sessions s ON s.id = e.session_id
			WHERE COALESCE(e.lcp, e.cls, e.inp, e.fcp, e.ttfb) IS NOT NULL`,
		`DROP TABLE vitals_unlinked`,
	}
	for _, m := range VitalMetrics {
		stmts = append(stmts, `ALTER TABLE events DROP COLUMN `+m)
	}
	for _, q := range append(stmts, `PRAGMA user_version = 8`) {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Upgrading a version 8 database moves the vitals onto their pageviews,
// keeps the ones without a pageview, and drops the events' visitor hash.
func TestMigrateV8(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i, country := range []string{"DE", "FR"} {
		visitor := int64(i + 1)
		if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: t0, Visitor: visitor, Name: "pageview", Path: "/",
			Visit: Visit{Country: country, Device: "Desktop"}}); err != nil {
			t.Fatal(err)
		}
		ms, lcp, cls := int64(2000), 1000.0+float64(i)*1000, 0.05
		if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: visitor, Time: t0, Path: "/", Engaged: &ms,
			Vitals: &Vitals{LCP: &lcp, CLS: &cls}}); err != nil {
			t.Fatal(err)
		}
	}
	downgradeToV8(t, s)
	// Unlinked: stored by an old version, and one whose pageview is gone.
	for _, q := range []string{
		`INSERT INTO vitals(site_id, ts, path, device, lcp, cls) VALUES(1, ?, '/old', 'Mobile', 2999.6, 0.1234)`,
		`INSERT INTO vitals(site_id, ts, path, device, inp, event_id) VALUES(1, ?, '/gone', 'Desktop', 80, 9999)`,
	} {
		if _, err := s.db.Exec(q, t0.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM sqlite_master WHERE name = 'vitals'`:                0,
		`SELECT COUNT(*) FROM pragma_table_info('events') WHERE name = 'visitor'`: 0,
		`SELECT COUNT(*) FROM vitals_unlinked`:                                    2,
		`SELECT COUNT(*) FROM events WHERE lcp IS NOT NULL AND cls = 50`:          2,
		`SELECT lcp FROM vitals_unlinked WHERE path = '/old'`:                     3000,
		`SELECT cls FROM vitals_unlinked WHERE path = '/old'`:                     123,
		`PRAGMA user_version`:   schemaVersion,
		`PRAGMA freelist_count`: 0, // compacted
	} {
		if got := count(t, s, q); got != want {
			t.Errorf("%s = %d, want %d", q, got, want)
		}
	}

	q := Query{SiteID: site.ID, From: t0.Add(-time.Hour), To: t0.Add(time.Hour)}
	vitals := func(filters ...Filter) map[string]VitalStat {
		t.Helper()
		q.Filters = filters
		sum, err := s.VitalsSummary(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	if sum := vitals(); sum["lcp"].Samples != 3 || sum["lcp"].P75 != 3000 || sum["inp"].Samples != 1 || sum["cls"].P75 != 0.123 {
		t.Errorf("all: lcp %+v, inp %+v, cls %+v", sum["lcp"], sum["inp"], sum["cls"])
	}
	if sum := vitals(Filter{Dim: "country", Op: OpIs, Value: "FR"}); sum["lcp"].Samples != 1 || sum["lcp"].P75 != 2000 {
		t.Errorf("FR: lcp %+v, want the one load of the FR visit", sum["lcp"])
	}
	if sum := vitals(Filter{Dim: "device", Op: OpIs, Value: "Mobile"}); sum["lcp"].Samples != 1 || sum["lcp"].P75 != 3000 {
		t.Errorf("Mobile: lcp %+v, want the unlinked load", sum["lcp"])
	}
	if sum := vitals(Filter{Dim: "page", Op: OpIs, Value: "/"}); sum["lcp"].Samples != 2 || sum["cls"].P75 != 0.05 {
		t.Errorf("page /: lcp %+v, cls %+v", sum["lcp"], sum["cls"])
	}
	if sum, err := s.Summary(ctx, Query{SiteID: site.ID, From: q.From, To: q.To}); err != nil || sum.Visitors != 2 || sum.Pageviews != 2 {
		t.Errorf("summary = %+v, %v", sum, err)
	}
}
