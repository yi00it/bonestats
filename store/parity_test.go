// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// report runs every dashboard query and returns their results as JSON,
// with floats rounded so that sums added in another order compare equal.
func report(t *testing.T, s *Store, q Query, funnel Funnel) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	put := func(name string, v any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := json.Marshal(v)
		var x any
		json.Unmarshal(b, &x)
		b, _ = json.Marshal(roundAll(x))
		out[name] = string(b)
	}
	sum, err := s.Summary(ctx, q)
	put("summary", sum, err)
	for _, iv := range []Interval{Hour, Day} {
		ts, err := s.Timeseries(ctx, q, iv)
		put("timeseries "+string(iv), ts, err)
	}
	for _, d := range Dimensions {
		if d.Key == "goal" {
			continue
		}
		rows, err := s.Breakdown(ctx, q, d.Key, 50)
		put("breakdown "+d.Key, rows, err)
	}
	goals, err := s.GoalStats(ctx, q)
	put("goals", goals, err)
	events, err := s.CustomEvents(ctx, q, 50)
	put("events", events, err)
	keys, err := s.PropKeys(ctx, q)
	put("prop keys", keys, err)
	values, err := s.PropValues(ctx, q, "plan", 50)
	put("prop values", values, err)
	steps, err := s.FunnelStats(ctx, q, funnel)
	put("funnel", steps, err)
	vitals, err := s.VitalsSummary(ctx, q)
	put("vitals", vitals, err)
	pages, err := s.VitalsByPage(ctx, q, 10)
	put("vitals by page", pages, err)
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

// Every query gives the same results once the days it reads are segments:
// the Go scans give what the SQL gave.
func TestSegmentsMatchRows(t *testing.T) {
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
	query := func(r [2]time.Time, f []Filter) Query {
		return Query{SiteID: site.ID, From: r[0], To: r[1], Location: berlin, Filters: f, Goals: goals}
	}
	var want []map[string]string
	for _, r := range ranges {
		for _, f := range filters {
			want = append(want, report(t, s, query(r, f), funnel))
		}
	}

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
	i := 0
	for _, r := range ranges {
		for _, f := range filters {
			got := report(t, s, query(r, f), funnel)
			for name, w := range want[i] {
				if got[name] != w {
					t.Errorf("%v to %v, %v: %s\n got %s\nwant %s", r[0].Format("02 15h"), r[1].Format("02 15h"), f, name, got[name], w)
				}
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
