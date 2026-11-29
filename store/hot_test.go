// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// setHotNow moves the in-memory window's clock for a test.
func setHotNow(t *testing.T, now time.Time) {
	old := hotNow
	hotNow = func() time.Time { return now }
	t.Cleanup(func() { hotNow = old })
}

// The visits in memory give what SQL gives over the same rows: when they
// are loaded, as beacons change them and once some are archived. Visits
// before the window are read with SQL, older days from segments.
func TestHotMatchesRows(t *testing.T) {
	ctx := context.Background()
	p := newParity(t)
	s, start, site := p.s, p.start, p.site
	// The window starts at midnight two days back: the 3rd and 4th day.
	setHotNow(t, start.AddDate(0, 0, 4).Add(13*time.Hour))
	s.SetTimezone(berlin)

	s.noHot = true
	want := p.reports(t)
	s.noHot = false
	p.compare(t, "loaded", want)
	hot := s.hot.sites[site.ID]
	if hot == nil || len(hot.vIDs) == 0 {
		t.Fatal("no visits in memory")
	}
	if inWindow := count(t, s, fmt.Sprintf(`SELECT COUNT(*) FROM sessions WHERE started_at >= %d`, start.AddDate(0, 0, 2).Unix())); len(hot.vIDs) != inWindow {
		t.Errorf("%d visits in memory, want the %d of the window", len(hot.vIDs), inWindow)
	}

	// The first two days become segments: SQL reads nothing any more.
	if _, err := s.Archive(ctx, start.AddDate(0, 0, 2).Add(time.Hour), berlin); err != nil {
		t.Fatal(err)
	}
	p.compare(t, "archived before the window", want)

	// Beacons: new visits, more pages of current ones, leaves that make
	// visits count and add time, scroll and vitals.
	day4 := start.AddDate(0, 0, 3)
	for i := range 30 {
		visitor := int64(3000 + i%10) // fillDays' visitors of the 4th
		at := day4.Add(time.Duration(10+i) * time.Hour / 2)
		path := []string{"/", "/pricing", "/blog/a", "/signup"}[i%4]
		visit := Visit{Country: "DE", Browser: "Safari", Device: "Mobile", Referrer: "Bing", Channel: "Organic Search"}
		if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at, Visitor: visitor, Name: "pageview", Path: path, Visit: visit}); err != nil {
			t.Fatal(err)
		}
		ms, scroll := int64(5000+i*1000), int64(i*3)
		lcp := float64(900 + i*10)
		if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: visitor, Time: at.Add(time.Minute), Path: path,
			Engaged: &ms, Scroll: &scroll, Vitals: &Vitals{LCP: &lcp}}); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 { // a beacon that is stored after a later one
			if _, err := s.Summary(ctx, p.query(p.ranges[0], nil)); err != nil { // the later one is in memory
				t.Fatal(err)
			}
			if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at.Add(-30 * time.Second), Visitor: visitor, Name: "pageview",
				Path: "/blog/a", Visit: visit}); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 0 {
			rev := float64(i)
			if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at.Add(2 * time.Minute), Visitor: visitor, Name: "Purchase",
				Path: path, Props: map[string]string{"plan": "p9"}, Revenue: &rev}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A visitor whose only visit's events are stored out of order, with a
	// query in between: the funnel goes by time, not arrival.
	late := day4.Add(21 * time.Hour)
	if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: late, Visitor: 7777, Name: "pageview", Path: "/signup"}); err != nil {
		t.Fatal(err)
	}
	ms := int64(20000)
	if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: 7777, Time: late, Path: "/signup", Engaged: &ms}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Summary(ctx, p.query(p.ranges[0], nil)); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{{Time: late.Add(-time.Minute), Name: "pageview", Path: "/blog/b"}, {Time: late.Add(time.Minute), Name: "Purchase", Path: "/signup"}} {
		e.SiteID, e.Visitor = site.ID, 7777
		if err := s.RecordEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	s.noHot = true
	want = p.reports(t)
	s.noHot = false
	p.compare(t, "after beacons", want)
	p.compare(t, "after beacons, memoized", want)

	// The 3rd day is archived out of memory.
	before := len(hot.vIDs)
	if _, err := s.Archive(ctx, start.AddDate(0, 0, 3).Add(time.Hour), berlin); err != nil {
		t.Fatal(err)
	}
	if left := count(t, s, `SELECT COUNT(*) FROM sessions`); len(hot.vIDs) != left || left >= before {
		t.Errorf("%d visits in memory after archiving, %d rows, %d before", len(hot.vIDs), left, before)
	}
	p.compare(t, "archived from memory", want)

	// Deleting the site empties it.
	if err := s.DeleteSite(ctx, site.ID); err != nil {
		t.Fatal(err)
	}
	q := p.query(p.ranges[0], nil)
	if sum, err := s.Summary(ctx, q); err != nil || sum.Visits != 0 {
		t.Errorf("after deleting the site: %+v, %v", sum, err)
	}
}

// Queries sync the copy while beacons are stored and days archived; at
// the end it matches the rows.
func TestHotConcurrent(t *testing.T) {
	ctx := context.Background()
	s, site := open(t)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, berlin)
	setHotNow(t, start.AddDate(0, 0, 3).Add(12*time.Hour))
	s.SetTimezone(berlin)
	fillDays(t, s, site, start, 3, 20)
	q := Query{SiteID: site.ID, From: start, To: start.AddDate(0, 0, 5), Location: berlin}
	errs := make(chan error, 4)
	done := make(chan struct{})
	for range 4 {
		go func() {
			for {
				select {
				case <-done:
					errs <- nil
					return
				default:
				}
				if _, err := s.Summary(ctx, q); err != nil {
					errs <- err
					return
				}
				if _, err := s.Breakdown(ctx, q, "page", 10); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	day3 := start.AddDate(0, 0, 2)
	for i := range 200 {
		at := day3.Add(time.Duration(i) * time.Minute)
		if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: at, Visitor: int64(5000 + i%40), Name: "pageview", Path: fmt.Sprint("/p", i%7)}); err != nil {
			t.Fatal(err)
		}
		ms := int64(4000)
		if _, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: int64(5000 + i%40), Time: at, Path: fmt.Sprint("/p", i%7), Engaged: &ms}); err != nil {
			t.Fatal(err)
		}
		if i == 100 {
			if _, err := s.Archive(ctx, start.AddDate(0, 0, 2).Add(time.Hour), berlin); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(done)
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Summary(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	s.noHot = true
	want, err := s.Summary(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("in memory %+v, rows %+v", got, want)
	}
}
