// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// report runs every dashboard query and returns their results as JSON,
// with floats rounded so that sums added in another order compare equal.
func report(t *testing.T, s *Store, q Query, funnel Funnel) map[string]string {
	t.Helper()
	return reportIn(t, context.Background(), s, q, funnel, false)
}

// reportIn runs report's queries in ctx, all at once if together, as the
// dashboard does.
func reportIn(t *testing.T, ctx context.Context, s *Store, q Query, funnel Funnel, together bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var failed atomic.Bool
	put := func(name string, f func() (any, error)) {
		run := func() {
			v, err := f()
			if err != nil {
				t.Errorf("%s: %v", name, err)
				failed.Store(true)
				return
			}
			b, _ := json.Marshal(v)
			var x any
			json.Unmarshal(b, &x)
			b, _ = json.Marshal(roundAll(x))
			mu.Lock()
			out[name] = string(b)
			mu.Unlock()
		}
		if together {
			wg.Go(run)
		} else {
			run()
		}
	}
	put("summary", func() (any, error) { return s.Summary(ctx, q) })
	for _, iv := range []Interval{Hour, Day} {
		put("timeseries "+string(iv), func() (any, error) { return s.Timeseries(ctx, q, iv) })
	}
	for _, d := range Dimensions {
		if d.Key == "goal" {
			continue
		}
		put("breakdown "+d.Key, func() (any, error) { return s.Breakdown(ctx, q, d.Key, 50) })
	}
	put("goals", func() (any, error) { return s.GoalStats(ctx, q) })
	put("events", func() (any, error) { return s.CustomEvents(ctx, q, 50) })
	put("prop keys", func() (any, error) { return s.PropKeys(ctx, q) })
	put("prop values", func() (any, error) { return s.PropValues(ctx, q, "plan", 50) })
	put("funnel", func() (any, error) { return s.FunnelStats(ctx, q, funnel) })
	put("vitals", func() (any, error) { return s.VitalsSummary(ctx, q) })
	put("vitals by page", func() (any, error) { return s.VitalsByPage(ctx, q, 10) })
	wg.Wait()
	if failed.Load() {
		t.FailNow()
	}
	return out
}

func roundAll(x any) any {
	switch v := x.(type) {
	case float64:
		if v == 0 {
			return 0.0
		}
		p := math.Pow(10, 9-math.Ceil(math.Log10(math.Abs(v))))
		return math.Round(v*p) / p
	case []any:
		for i := range v {
			v[i] = roundAll(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = roundAll(v[k])
		}
	}
	return x
}

// parity is a site with visits of every kind on four days from start, its
// goals and a funnel, and the filters and ranges compared.
type parity struct {
	s       *Store
	site    Site
	start   time.Time
	goals   []Goal
	funnel  Funnel
	ranges  [][2]time.Time
	filters [][]Filter
}

func newParity(t *testing.T) *parity {
	ctx := context.Background()
	s, site := open(t)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, berlin)
	fillDays(t, s, site, start, 4, 40)
	// Visits of other kinds: direct, with UTM tags, a region and city.
	for i, v := range []Visit{{}, {UTMSource: "newsletter", UTMMedium: "email", Channel: "Email"},
		{Country: "TR", Region: "İstanbul", City: "Kadıköy", Referrer: "Bing", Channel: "Organic Search"}} {
		at := start.Add(time.Duration(30+i) * time.Hour)
		view(t, s, Event{SiteID: site.ID, Time: at, Visitor: int64(90000 + i), Name: "pageview", Path: "/Blog/A", Visit: v})
		// SQLite lowercases A to Z only: "çay" doesn't contain "ÇAY".
		view(t, s, Event{SiteID: site.ID, Time: at.Add(time.Minute), Visitor: int64(90000 + i), Name: "pageview", Path: "/ÇAY", Visit: v})
	}
	for _, g := range []Goal{{EventName: "Purchase", Currency: "EUR"}, {PagePath: "/blog/*"}, {PagePath: "/signup"}} {
		g.SiteID = site.ID
		if err := s.AddGoal(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	goals, _ := s.Goals(ctx, site.ID)
	funnel := Funnel{Steps: []int64{goals[1].ID, goals[2].ID, goals[0].ID}}

	ranges := [][2]time.Time{
		{start.Add(-time.Hour), start.AddDate(0, 0, 5)},
		{start.Add(36 * time.Hour), start.Add(78 * time.Hour)}, // cuts days
	}
	filters := [][]Filter{
		nil,
		{{"country", OpIs, "DE"}},
		{{"country", OpIsNot, "DE"}},
		{{"source", OpIs, DirectSource}},
		{{"source", OpIsNot, DirectSource}},
		{{"source", OpContains, "GOO"}},
		{{"page", OpIs, "/pricing"}},
		{{"page", OpIsNot, "/pricing"}},
		{{"page", OpContains, "BLOG"}},
		{{"page", OpContains, "ılı"}},
		{{"page", OpContains, "çay"}},
		{{"page", OpContains, "Çay"}},
		{{"goal", OpIs, "Visit /blog/*"}},
		{{"goal", OpIsNot, "Purchase"}},
		{{"goal", OpContains, "purch"}},
		{{"prop:plan", OpIs, "p1"}},
		{{"prop:plan", OpIsNot, "p1"}},
		{{"prop:plan", OpContains, "P"}},
		{{"country", OpIs, "DE"}, {"page", OpIs, "/blog/a"}, {"goal", OpIs, "Purchase"}},
	}
	return &parity{s: s, site: site, start: start, goals: goals, funnel: funnel, ranges: ranges, filters: filters}
}

func (p *parity) query(r [2]time.Time, f []Filter) Query {
	return Query{SiteID: p.site.ID, From: r[0], To: r[1], Location: berlin, Filters: f, Goals: p.goals}
}

// reports runs every query of every range and filter.
func (p *parity) reports(t *testing.T) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, r := range p.ranges {
		for _, f := range p.filters {
			out = append(out, report(t, p.s, p.query(r, f), p.funnel))
		}
	}
	return out
}

// compare reports the queries whose results differ from want.
func (p *parity) compare(t *testing.T, stage string, want []map[string]string) {
	t.Helper()
	got := p.reports(t)
	i := 0
	for _, r := range p.ranges {
		for _, f := range p.filters {
			for name, w := range want[i] {
				if got[i][name] != w {
					t.Errorf("%s: %v to %v, %v: %s\n got %s\nwant %s", stage, r[0].Format("02 15h"), r[1].Format("02 15h"), f, name, got[i][name], w)
				}
			}
			i++
		}
	}
}

// Every query gives the same results once the days it reads are segments:
// the Go scans give what the SQL gave.
func TestSegmentsMatchRows(t *testing.T) {
	ctx := context.Background()
	p := newParity(t)
	s, start := p.s, p.start
	s.noHot = true
	want := p.reports(t)
	// Three days become segments, the fourth stays rows.
	if _, err := s.Archive(ctx, start.AddDate(0, 0, 3).Add(time.Hour), berlin); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM segments`); n != 3 {
		t.Fatalf("%d segments, want 3", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM sessions`); n == 0 {
		t.Fatal("no rows left")
	}
	p.compare(t, "segments", want)
	if s.memo.lru.Len() == 0 {
		t.Error("nothing memoized")
	}
	p.compare(t, "memoized", want)

	// In a pass, every query at once, with a cache that holds one day: the
	// same results, and each day read once per pass.
	s.memo = newMemoCache(0)
	s.cache = newSegCache(1)
	i := 0
	for _, r := range p.ranges {
		for _, f := range p.filters {
			q := p.query(r, f)
			before := s.segmentReads.Load()
			pctx, done, err := s.WithPass(ctx, q.SiteID)
			if err != nil {
				t.Fatal(err)
			}
			got := reportIn(t, pctx, s, q, p.funnel, true)
			done()
			for name, w := range want[i] {
				if got[name] != w {
					t.Errorf("pass: %v to %v, %v: %s\n got %s\nwant %s", r[0].Format("02 15h"), r[1].Format("02 15h"), f, name, got[name], w)
				}
			}
			days, err := s.segments(ctx, s.rdb, q.SiteID, q.From.Unix(), q.To.Unix())
			if err != nil {
				t.Fatal(err)
			}
			// Prop values starts after prop keys, so it may read days again alone.
			if n := s.segmentReads.Load() - before; n > 2*int64(len(days)) {
				t.Errorf("pass: %v to %v, %v: %d reads of %d days", r[0].Format("02 15h"), r[1].Format("02 15h"), f, n, len(days))
			}
			i++
		}
	}
}

// p75 is the value SQL's cume_dist gives, with ties and any count.
func TestP75MatchesCumeDist(t *testing.T) {
	s, _ := open(t)
	r := rand.New(rand.NewPCG(3, 4))
	for n := 1; n <= 60; n++ {
		vals := make([]float64, n)
		var values []string
		for i := range vals {
			vals[i] = float64(r.IntN(n/3 + 2)) // many ties
			values = append(values, fmt.Sprintf("(%v)", vals[i]))
		}
		var want float64
		if err := s.rdb.QueryRow(`SELECT MIN(CASE WHEN pr >= 0.75 THEN v END) FROM (
			SELECT column1 AS v, cume_dist() OVER (ORDER BY column1) AS pr FROM (VALUES ` + strings.Join(values, ", ") + `))`).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if got, _ := p75(vals); got != want {
			t.Errorf("n=%d: p75 %v, SQL %v", n, got, want)
		}
	}
}

// Dashboards read segments while others are archived and rewritten.
func TestConcurrentSegmentQueries(t *testing.T) {
	ctx := context.Background()
	s, site := open(t)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, berlin)
	fillDays(t, s, site, start, 6, 20)
	if _, err := s.Archive(ctx, start.AddDate(0, 0, 3).Add(time.Hour), berlin); err != nil {
		t.Fatal(err)
	}
	q := Query{SiteID: site.ID, From: start, To: start.AddDate(0, 0, 7), Location: berlin}
	want, err := s.Summary(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 16)
	done := make(chan struct{})
	for range 8 {
		go func() {
			for {
				select {
				case <-done:
					errs <- nil
					return
				default:
				}
				for _, dim := range []string{"page", "country", "source"} {
					if _, err := s.Breakdown(ctx, q, dim, 10); err != nil {
						errs <- err
						return
					}
				}
				sum, err := s.Summary(ctx, q)
				if err == nil && sum.Visits > want.Visits {
					err = fmt.Errorf("%d visits, more than the %d there are", sum.Visits, want.Visits)
				}
				if err == nil {
					_, err = s.VitalsSummary(ctx, q)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	// The rest of the days, then retention rewriting the first.
	if _, err := s.Archive(ctx, start.AddDate(0, 0, 7), berlin); err != nil {
		t.Error(err)
	}
	if sum, err := s.Summary(ctx, q); err != nil || sum.Visits != want.Visits || sum.Pageviews != want.Pageviews {
		t.Errorf("after archiving: %+v, %v; want %+v", sum, err, want)
	}
	if _, err := s.Prune(ctx, start.Add(12*time.Hour)); err != nil {
		t.Error(err)
	}
	close(done)
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// The rows kept are the first of a full sort, ties broken by label.
func TestSortedRowsTop(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	rows := map[string]*rowAgg{}
	for i := range 500 {
		rows[fmt.Sprint("l", i)] = &rowAgg{visitors: int64(r.IntN(20)), count: int64(r.IntN(20))}
	}
	for _, byCount := range []bool{false, true} {
		all := sortedRows(rows, byCount, -1)
		if len(all) != len(rows) {
			t.Fatalf("%d of %d rows", len(all), len(rows))
		}
		for i := 1; i < len(all); i++ {
			a, b := rows[all[i-1]], rows[all[i]]
			x, y := [3]any{a.visitors, a.count, all[i-1]}, [3]any{b.visitors, b.count, all[i]}
			if byCount {
				x[0], x[1], y[0], y[1] = a.count, a.visitors, b.count, b.visitors
			}
			if x[0].(int64) < y[0].(int64) || x[0] == y[0] && (x[1].(int64) < y[1].(int64) || x[1] == y[1] && all[i-1] > all[i]) {
				t.Fatalf("byCount %v: %v before %v", byCount, x, y)
			}
		}
		for _, limit := range []int{0, 1, 7, 499, 500, 600} {
			top := sortedRows(rows, byCount, limit)
			if want := all[:min(limit, len(all))]; fmt.Sprint(top) != fmt.Sprint(want) {
				t.Errorf("byCount %v, limit %d: %v, want %v", byCount, limit, top, want)
			}
		}
	}
}
