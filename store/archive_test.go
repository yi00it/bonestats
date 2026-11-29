// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"bytes"
	"compress/flate"
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

var berlin = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return loc
}()

// fillDays records visits of every kind on days from start: visits that
// count and bots, several pageviews, custom events with properties and
// revenue, scroll, time and vitals, some missing.
func fillDays(t *testing.T, s *Store, site Site, start time.Time, days, perDay int) {
	t.Helper()
	ctx := context.Background()
	r := rand.New(rand.NewPCG(1, 2))
	paths := []string{"/", "/pricing", "/blog/a", "/blog/b", "/yazılım", "/signup"}
	countries := []string{"DE", "TR", "US", ""}
	for d := range days {
		for v := range perDay {
			at := start.AddDate(0, 0, d).Add(time.Duration(r.IntN(23*3600)) * time.Second)
			visitor := int64(d*1000 + v%(perDay-2)) // a few visitors come back the same day
			visit := Visit{Country: countries[r.IntN(len(countries))], Browser: "Firefox", Device: "Desktop", Referrer: "google.com", Channel: "Organic Search"}
			for p := range 1 + r.IntN(3) {
				path := paths[r.IntN(len(paths))]
				if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at, Visitor: visitor, Name: "pageview", Path: path, Visit: visit}); err != nil {
					t.Fatal(err)
				}
				if r.IntN(4) == 0 {
					continue // a bot, or a beacon lost: no leave
				}
				ms, scroll := int64(r.IntN(60000)), int64(r.IntN(101))
				l := Leave{SiteID: site.ID, Visitor: visitor, Time: at.Add(20 * time.Second), Path: path, Engaged: &ms, Scroll: &scroll}
				if p == 0 {
					lcp, cls := float64(500+r.IntN(4000)), float64(r.IntN(300))/1000
					l.Vitals = &Vitals{LCP: &lcp, CLS: &cls}
				}
				if _, err := s.RecordLeave(ctx, l); err != nil {
					t.Fatal(err)
				}
				at = at.Add(time.Minute)
			}
			if r.IntN(3) == 0 {
				rev := float64(r.IntN(10000)) / 100
				if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at, Visitor: visitor, Name: "Purchase",
					Path: "/signup", Props: map[string]string{"plan": fmt.Sprint("p", r.IntN(3))}, Revenue: &rev}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// Finished days move into one segment each, which read back exactly as the
// rows were; today and yesterday until half past midnight stay.
func TestArchive(t *testing.T) {
	ctx := context.Background()
	s, site := open(t)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, berlin)
	fillDays(t, s, site, start, 4, 30)
	before, beforeE, err := loadVisits(ctx, s.db, `s.site_id = ?`, site.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 00:20 on the 5th: the 4th can still change.
	n, err := s.Archive(ctx, time.Date(2026, 3, 5, 0, 20, 0, 0, berlin), berlin)
	if err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM segments`); got != 3 {
		t.Errorf("%d segments, want 3", got)
	}
	left := count(t, s, `SELECT COUNT(*) FROM sessions`)
	if int(n)+left != len(before) || left == 0 {
		t.Errorf("moved %d visits, %d left, of %d", n, left, len(before))
	}
	if _, err := s.Archive(ctx, time.Date(2026, 3, 5, 0, 20, 0, 0, berlin), berlin); err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM segments`); got != 3 {
		t.Errorf("archiving again made %d segments, want 3", got)
	}
	if _, err := s.Archive(ctx, time.Date(2026, 3, 5, 0, 45, 0, 0, berlin), berlin); err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM sessions`) + count(t, s, `SELECT COUNT(*) FROM events`); got != 0 {
		t.Errorf("%d rows left", got)
	}

	// Every visit and event, in the order of the rows.
	sgs, err := s.segments(ctx, s.db, site.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var afterV []segVisit
	var afterE []segEvent
	for i, sg := range sgs {
		if want := start.AddDate(0, 0, i).Format("2006-01-02"); sg.day != want {
			t.Errorf("segment %d is of %s, want %s", i, sg.day, want)
		}
		sd, err := segmentData(ctx, s.db, sg)
		if err != nil {
			t.Fatal(err)
		}
		v, e, err := sd.rows()
		if err != nil {
			t.Fatal(err)
		}
		for j := range e {
			e[j].visit += len(afterV)
		}
		for j := range v { // numbers within the segment; keep them apart
			v[j].visitor += int64(i) << 32
		}
		afterV, afterE = append(afterV, v...), append(afterE, e...)
	}
	for i := range before {
		afterV[i].id = before[i].id
	}
	// Events come back in time order per day, the rows in time order
	// overall: the same, as days don't overlap.
	if err := sameRows(before, beforeE, afterV, afterE); err != nil {
		t.Error(err)
	}
	if first, ok := s.FirstVisit(ctx, site.ID); !ok || first.Before(start) || first.After(start.Add(24*time.Hour)) {
		t.Errorf("first visit %v, %v", first, ok)
	}
	// Imports still stop before the first day bonestats recorded.
	if native, ok, err := s.NativeStart(ctx, site.ID); err != nil || !ok || native.Unix() != before[0].start {
		t.Errorf("native start %v, %v, %v; want %v", native, ok, err, time.Unix(before[0].start, 0))
	}

	// Retention reaches into segments: half of the 2nd goes.
	cut := time.Date(2026, 3, 2, 12, 0, 0, 0, berlin).Unix()
	var wantEvents int64
	for _, e := range beforeE {
		if e.ts < cut {
			wantEvents++
		}
	}
	pruned, err := s.Prune(ctx, time.Unix(cut, 0))
	if err != nil {
		t.Fatal(err)
	}
	if pruned != wantEvents {
		t.Errorf("pruned %d events, want %d", pruned, wantEvents)
	}
	sgs, _ = s.segments(ctx, s.db, site.ID, 0, 0)
	if len(sgs) != 3 || sgs[0].day != "2026-03-02" || sgs[0].first < cut-int64(SessionTimeout.Seconds()) {
		t.Errorf("segments after pruning: %+v", sgs)
	}

	if err := s.DeleteSite(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM segments`) + count(t, s, `SELECT COUNT(*) FROM segment_columns`); got != 0 {
		t.Errorf("%d segment rows left after deleting the site", got)
	}
}

// Imported visits wait until their import is complete, and deleting the
// import takes them out of their segments.
func TestArchiveImports(t *testing.T) {
	ctx := context.Background()
	s, site := open(t)
	fillDays(t, s, site, time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC), 1, 5)
	native := int64(count(t, s, `SELECT COUNT(*) FROM sessions`))
	w, err := s.BeginImport(ctx, site.ID, "umami")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	for v := range 4 {
		at := day.AddDate(0, 0, v%2)
		if err := w.AddVisit(ImportedVisit{Visitor: int64(v), Events: []ImportedEvent{{Time: at, Name: "pageview", Path: "/"}}}, time.UTC); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
	if n, err := s.Archive(ctx, now, time.UTC); err != nil || n != native {
		t.Errorf("archived %d, %v; want the %d visits that weren't imported", n, err, native)
	}
	im, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.Archive(ctx, now, time.UTC); err != nil || n != 4 {
		t.Errorf("archived %d, %v; want the 4 imported", n, err)
	}
	if got := count(t, s, `SELECT COUNT(*) FROM segments`); got != 3 {
		t.Errorf("%d segments, want 3: the 1st, its imported visits, the 2nd", got)
	}
	if err := s.DeleteImport(ctx, site.ID, im.ID); err != nil {
		t.Fatal(err)
	}
	sgs, _ := s.segments(ctx, s.db, site.ID, 0, 0)
	if len(sgs) != 1 || int64(sgs[0].visits) != native {
		t.Errorf("segments after deleting the import: %+v", sgs)
	}
}

// Every value a column can hold survives the encoding.
func TestSegmentEncoding(t *testing.T) {
	neg, zero, big := int64(-5), int64(0), int64(1)<<62
	rev, negZero := 12.34, -1.0
	negZero *= 0
	str := "{\"a\":\"b\"}"
	empty := ""
	visits := []segVisit{
		{start: -100, lastSeen: 50, visitor: 1 << 60, pageviews: 0, engaged: big, human: true, importID: 7},
		{start: 1 << 40, lastSeen: 1 << 40, visitor: -3},
		{start: 1 << 40, lastSeen: 1<<40 + 1, visitor: 1 << 60, str: [nVisitStr]string{"/é", "", "x"}},
	}
	events := []segEvent{
		{visit: 2, ts: -1, name: "pageview", path: "/é", props: &str, revenue: &rev, scroll: &neg, engaged: &zero},
		{visit: 0, ts: 0, name: "", path: "", props: &empty, revenue: &negZero, vitals: [5]*int64{&big, nil, &zero}},
		{visit: 1, ts: 1 << 50},
	}
	blobs, err := encodeSegment(visits, events)
	if err != nil {
		t.Fatal(err)
	}
	v, e, err := newSegData(len(visits), len(events), blobs).rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := sameRows(visits, events, v, e); err != nil {
		t.Error(err)
	}
	// Format 1, deflated, reads the same.
	old := map[string][]byte{}
	for name, b := range blobs {
		if !bytes.HasPrefix(b, zstdMagic) {
			t.Fatalf("%s is not zstd", name)
		}
		raw, err := inflate(b)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		w, _ := flate.NewWriter(&buf, flate.BestCompression)
		w.Write(raw)
		w.Close()
		old[name] = buf.Bytes()
	}
	v1, e1, err := newSegData(len(visits), len(events), old).rows()
	if err != nil {
		t.Fatal(err)
	}
	if err := sameRows(visits, events, v1, e1); err != nil {
		t.Errorf("format 1: %v", err)
	}
	if v[0].visitor != v[2].visitor || v[0].visitor == v[1].visitor {
		t.Errorf("visitor numbers %d %d %d", v[0].visitor, v[1].visitor, v[2].visitor)
	}
	if _, err := encodeSegment([]segVisit{{start: 2}, {start: 1}}, nil); err == nil {
		t.Error("visits out of order were encoded")
	}
	if _, err := newSegData(3, 2, map[string][]byte{"e.ts": blobs["v.start"]}).col("e.ts"); err != nil {
		t.Logf("a column of the wrong length fails: %v", err)
	} else {
		t.Error("a column of the wrong length was read")
	}
}

// A rewritten segment is read anew: deleting an import out of the newest
// segment, which a reused id would have hidden behind the cache.
func TestRewrittenSegmentNotCached(t *testing.T) {
	ctx := context.Background()
	s, site := open(t)
	day := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	view(t, s, Event{SiteID: site.ID, Time: day.Add(2 * time.Hour), Visitor: 99, Name: "pageview", Path: "/"})
	w, err := s.BeginImport(ctx, site.ID, "umami")
	if err != nil {
		t.Fatal(err)
	}
	for v := range 5 {
		if err := w.AddVisit(ImportedVisit{Visitor: int64(v), Events: []ImportedEvent{{Time: day, Name: "pageview", Path: "/"}}}, time.UTC); err != nil {
			t.Fatal(err)
		}
	}
	im, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive(ctx, day.AddDate(0, 0, 2), time.UTC); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM segments`); n != 1 {
		t.Fatalf("%d segments, want 1", n)
	}
	q := Query{SiteID: site.ID, From: day.Add(-time.Hour), To: day.Add(5 * time.Hour), Location: time.UTC, noImported: true}
	if sum, err := s.Summary(ctx, q); err != nil || sum.Visits != 6 {
		t.Fatalf("before deleting: %+v, %v", sum, err)
	}
	if err := s.DeleteImport(ctx, site.ID, im.ID); err != nil {
		t.Fatal(err)
	}
	if sum, err := s.Summary(ctx, q); err != nil || sum.Visits != 1 {
		t.Errorf("after deleting the import: %+v, %v", sum, err)
	}
}

// Dashboards that each hold a pass still get answers from reads outside
// it, however many there are: a pass's snapshot holding a connection the
// others wait for hung every dashboard and the login.
func TestPassesDontStarveReads(t *testing.T) {
	s, site := open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const n = readers + 2
	held := make(chan struct{}, n)
	release := make(chan struct{})
	errs := make(chan error, n)
	for range n {
		go func() {
			pctx, done, err := s.WithPass(ctx, site.ID)
			if err != nil {
				errs <- err
				return
			}
			defer done()
			held <- struct{}{}
			select { // until as many as there are readers hold a pass
			case <-release:
			case <-ctx.Done():
			}
			if _, err := s.HasImportedTotals(pctx, site.ID, time.Now().AddDate(0, 0, -30), time.Now()); err != nil {
				errs <- err
				return
			}
			_, err = s.Sites(pctx)
			errs <- err
		}()
	}
	for range readers {
		select {
		case <-held:
		case <-ctx.Done():
			t.Fatal("passes didn't start")
		}
	}
	if _, err := s.Sites(ctx); err != nil { // as a login or another page would
		t.Fatalf("a read outside the passes: %v", err)
	}
	close(release)
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}
