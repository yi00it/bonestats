// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type Summary struct {
	Visitors      int64
	Visits        int64
	Pageviews     int64
	BounceRate    float64 // 0..100
	AvgDuration   time.Duration
	ViewsPerVisit float64
}

// Metric returns a summary value by metric key (see Metrics).
func (s Summary) Metric(key string) float64 {
	switch key {
	case "visits":
		return float64(s.Visits)
	case "pageviews":
		return float64(s.Pageviews)
	case "views_per_visit":
		return s.ViewsPerVisit
	case "bounce_rate":
		return s.BounceRate
	case "visit_duration":
		return s.AvgDuration.Seconds()
	default:
		return float64(s.Visitors)
	}
}

// Metrics that can be charted, in display order.
var Metrics = []string{"visitors", "visits", "pageviews", "views_per_visit", "bounce_rate", "visit_duration"}

// totals are counts that add up across the parts of a query.
type totals struct {
	visitors, visits, bounces, pageviews int64
	engaged                              int64 // ms, summed over visits
	importedDur                          int64 // seconds, summed over imported visits
}

func (t *totals) add(o totals) {
	t.visitors += o.visitors
	t.visits += o.visits
	t.bounces += o.bounces
	t.pageviews += o.pageviews
	t.engaged += o.engaged
	t.importedDur += o.importedDur
}

// dur is the visible time of all visits in seconds.
func (t totals) dur() float64 { return float64(t.engaged)/1000 + float64(t.importedDur) }

func (s *Store) Summary(ctx context.Context, q Query) (Summary, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return Summary{}, err
	}
	defer done()
	var t totals
	from, args := q.sessionScope()
	if err := s.reader(ctx).QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT s.visitor), COUNT(*), COALESCE(SUM(s.pageviews = 1), 0), COALESCE(SUM(s.engaged), 0) `+from,
		args...).Scan(&t.visitors, &t.visits, &t.bounces, &t.engaged); err != nil {
		return Summary{}, err
	}
	from, args = q.eventScope()
	if err := s.reader(ctx).QueryRowContext(ctx, `SELECT COUNT(*) `+from+` AND e.name = 'pageview'`, args...).Scan(&t.pageviews); err != nil {
		return Summary{}, err
	}
	if q.withImported() {
		var i totals
		if err := s.reader(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(visitors), 0), COALESCE(SUM(visits), 0), COALESCE(SUM(pageviews), 0),
			COALESCE(SUM(bounces), 0), COALESCE(SUM(duration), 0) FROM imported WHERE site_id = ? AND dim = '' AND ts >= ? AND ts < ?`,
			q.SiteID, q.From.Unix(), q.To.Unix()).Scan(&i.visitors, &i.visits, &i.pageviews, &i.bounces, &i.importedDur); err != nil {
			return Summary{}, err
		}
		t.add(i)
	}
	var c totals
	if err := s.coldSummary(ctx, q, &c); err != nil {
		return Summary{}, err
	}
	t.add(c)
	sum := Summary{Visitors: t.visitors, Visits: t.visits, Pageviews: t.pageviews}
	if sum.Visits > 0 {
		sum.BounceRate = float64(t.bounces) * 100 / float64(sum.Visits)
		sum.ViewsPerVisit = float64(sum.Pageviews) / float64(sum.Visits)
		sum.AvgDuration = time.Duration(t.dur()/float64(sum.Visits)) * time.Second
	}
	return sum, nil
}

// CurrentVisitors counts visitors seen in the last five minutes whose visit
// counts.
func (s *Store) CurrentVisitors(ctx context.Context, siteID int64) (int64, error) {
	var n int64
	err := s.reader(ctx).QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT visitor) FROM sessions WHERE site_id = ? AND last_seen >= ? AND human = 1`,
		siteID, time.Now().Add(-5*time.Minute).Unix()).Scan(&n)
	return n, err
}

// ---- time series ----

type Interval string

const (
	Hour  Interval = "hour"
	Day   Interval = "day"
	Week  Interval = "week"
	Month Interval = "month"
)

// starts returns the start of every bucket overlapping [from, to). Buckets
// follow the local calendar of loc, so days stay aligned across DST changes.
func (iv Interval) starts(from, to time.Time, loc *time.Location) []time.Time {
	if loc == nil {
		loc = time.UTC
	}
	f := from.In(loc)
	midnight := time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, loc)
	var t time.Time
	var next func(time.Time) time.Time
	switch iv {
	case Hour:
		t = time.Date(f.Year(), f.Month(), f.Day(), f.Hour(), 0, 0, 0, loc)
		next = func(t time.Time) time.Time { return t.Add(time.Hour) }
	case Week: // weeks start on Monday
		t = midnight.AddDate(0, 0, -((int(midnight.Weekday()) + 6) % 7))
		next = func(t time.Time) time.Time { return t.AddDate(0, 0, 7) }
	case Month:
		t = time.Date(f.Year(), f.Month(), 1, 0, 0, 0, 0, loc)
		next = func(t time.Time) time.Time { return t.AddDate(0, 1, 0) }
	default:
		t = midnight
		next = func(t time.Time) time.Time { return t.AddDate(0, 0, 1) }
	}
	var out []time.Time
	for ; t.Before(to); t = next(t) {
		out = append(out, t)
	}
	return out
}

// bucketTable is the CTE b(k, lo, hi) listing the buckets as [lo, hi) unix
// ranges; k is the bucket's index in starts.
const bucketTable = `WITH b AS (SELECT CAST(key AS INTEGER) AS k, json_extract(value, '$[0]') AS lo,
	json_extract(value, '$[1]') AS hi FROM json_each(?)) `

func bucketRanges(starts []time.Time, to time.Time) string {
	r := make([][2]int64, len(starts))
	for i, t := range starts {
		end := to
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		r[i] = [2]int64{t.Unix(), end.Unix()}
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// Series holds chart data: bucket start times and one value list per metric.
type Series struct {
	Times  []int64
	Values map[string][]float64
}

func (s *Store) Timeseries(ctx context.Context, q Query, iv Interval) (Series, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return Series{}, err
	}
	defer done()
	starts := iv.starts(q.From, q.To, q.Location)
	got := make([]totals, len(starts))
	ranges := bucketRanges(starts, q.To)

	from, args := q.sessionScope()
	from = strings.Replace(from, "FROM sessions s WHERE ",
		"FROM b CROSS JOIN sessions s WHERE s.started_at >= b.lo AND s.started_at < b.hi AND ", 1)
	rows, err := s.reader(ctx).QueryContext(ctx, bucketTable+`
		SELECT b.k, COUNT(DISTINCT s.visitor), COUNT(*), COALESCE(SUM(s.pageviews = 1), 0),
			COALESCE(SUM(s.engaged), 0) `+from+` GROUP BY b.k`, append([]any{ranges}, args...)...)
	if err != nil {
		return Series{}, err
	}
	for rows.Next() {
		var k int
		var a totals
		if err := rows.Scan(&k, &a.visitors, &a.visits, &a.bounces, &a.engaged); err != nil {
			rows.Close()
			return Series{}, err
		}
		got[k].add(a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Series{}, err
	}

	from, args = q.eventScope()
	from = strings.Replace(from, "FROM events e ", "FROM b CROSS JOIN events e ", 1)
	from = strings.Replace(from, " WHERE ", " WHERE e.ts >= b.lo AND e.ts < b.hi AND ", 1)
	rows, err = s.reader(ctx).QueryContext(ctx, bucketTable+`SELECT b.k, COUNT(*) `+from+` AND e.name = 'pageview' GROUP BY b.k`,
		append([]any{ranges}, args...)...)
	if err != nil {
		return Series{}, err
	}
	for rows.Next() {
		var k int
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return Series{}, err
		}
		got[k].pageviews += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Series{}, err
	}

	if q.withImported() {
		rows, err = s.reader(ctx).QueryContext(ctx, bucketTable+`SELECT b.k, SUM(i.visitors), SUM(i.visits), SUM(i.bounces), SUM(i.duration), SUM(i.pageviews)
			FROM b CROSS JOIN imported i WHERE i.ts >= b.lo AND i.ts < b.hi AND i.site_id = ? AND i.dim = '' GROUP BY b.k`, ranges, q.SiteID)
		if err != nil {
			return Series{}, err
		}
		for rows.Next() {
			var k int
			var a totals
			if err := rows.Scan(&k, &a.visitors, &a.visits, &a.bounces, &a.importedDur, &a.pageviews); err != nil {
				rows.Close()
				return Series{}, err
			}
			got[k].add(a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Series{}, err
		}
	}

	unix := make([]int64, len(starts))
	for i, t := range starts {
		unix[i] = t.Unix()
	}
	if err := s.coldTimeseries(ctx, q, string(iv)+" "+q.Location.String(), unix, got); err != nil {
		return Series{}, err
	}

	ratio := func(x, y float64) float64 {
		if y == 0 {
			return 0
		}
		return x / y
	}
	out := Series{Values: map[string][]float64{}}
	for i, a := range got {
		visits := float64(a.visits)
		out.Times = append(out.Times, unix[i])
		out.Values["visitors"] = append(out.Values["visitors"], float64(a.visitors))
		out.Values["visits"] = append(out.Values["visits"], visits)
		out.Values["pageviews"] = append(out.Values["pageviews"], float64(a.pageviews))
		out.Values["views_per_visit"] = append(out.Values["views_per_visit"], ratio(float64(a.pageviews), visits))
		out.Values["bounce_rate"] = append(out.Values["bounce_rate"], 100*ratio(float64(a.bounces), visits))
		out.Values["visit_duration"] = append(out.Values["visit_duration"], ratio(a.dur(), visits))
	}
	return out, nil
}

// ---- breakdowns ----

type Row struct {
	Label      string
	Hint       string // e.g. the country of a city
	Visitors   int64
	Count      int64 // visits, pageviews, entrances, exits or events
	Percent    float64
	CR         *float64 // conversion rate, when a goal filter is active
	TimeOnPage *time.Duration
	Scroll     *float64
	Revenue    *float64
	Link       string // filled in by the web layer
}

// Breakdown groups by a dimension, ordered by visitors (pages by pageviews).
// When a goal filter is active, rows get a conversion rate.
func (s *Store) Breakdown(ctx context.Context, q Query, dim string, limit int) ([]Row, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := s.breakdown(ctx, q, dim, limit)
	if err != nil {
		return nil, err
	}
	if _, ok := q.GoalFilter(); ok && len(rows) > 0 {
		base, err := s.breakdown(ctx, q.WithoutGoalFilters(), dim, 1000)
		if err != nil {
			return nil, err
		}
		totals := map[string]int64{}
		for _, r := range base {
			totals[r.Label] = r.Visitors
		}
		for i := range rows {
			if t := totals[rows[i].Label]; t > 0 {
				cr := float64(rows[i].Visitors) * 100 / float64(t)
				rows[i].CR = &cr
			}
		}
	}
	return rows, nil
}

// rowAgg is a row of a breakdown while its parts are added up.
type rowAgg struct {
	hint                               string
	visitors, count                    int64
	timeSum, timeN, scrollSum, scrollN float64
	revenue                            float64
}

// add returns r plus o; a nil r is an empty row.
func (r *rowAgg) add(o *rowAgg) *rowAgg {
	if r == nil {
		c := *o
		return &c
	}
	r.hint = max(r.hint, o.hint)
	r.visitors += o.visitors
	r.count += o.count
	r.timeSum += o.timeSum
	r.timeN += o.timeN
	r.scrollSum += o.scrollSum
	r.scrollN += o.scrollN
	r.revenue += o.revenue
	return r
}

// scanRows adds the rows of a query yielding label, hint, visitors, count
// and the sums and counts behind time on page and scroll depth to out.
func (s *Store) scanRows(ctx context.Context, out map[string]*rowAgg, query string, args ...any) error {
	rs, err := s.reader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rs.Close()
	for rs.Next() {
		var label string
		var r rowAgg
		var timeSum, timeN, scrollSum, scrollN sql.NullFloat64
		if err := rs.Scan(&label, &r.hint, &r.visitors, &r.count, &timeSum, &timeN, &scrollSum, &scrollN); err != nil {
			return err
		}
		r.timeSum, r.timeN, r.scrollSum, r.scrollN = timeSum.Float64, timeN.Float64, scrollSum.Float64, scrollN.Float64
		out[label] = out[label].add(&r)
	}
	return rs.Err()
}

// sortedRows orders rows by the first count, then the second (byCount:
// count before visitors), then label, and keeps the first limit (all for
// a negative limit). Long ranges have many labels and a card shows a few,
// so only those are kept in order.
func sortedRows(rows map[string]*rowAgg, byCount bool, limit int) []string {
	type key struct {
		label  string
		x1, x2 int64
	}
	before := func(a, b *key) bool {
		if a.x1 != b.x1 {
			return a.x1 > b.x1
		}
		if a.x2 != b.x2 {
			return a.x2 > b.x2
		}
		return a.label < b.label
	}
	if limit < 0 || limit > len(rows) {
		limit = len(rows)
	}
	top := make([]key, 0, limit+1)
	for l, r := range rows {
		k := key{l, r.visitors, r.count}
		if byCount {
			k.x1, k.x2 = r.count, r.visitors
		}
		if len(top) == limit && (limit == 0 || !before(&k, &top[limit-1])) {
			continue
		}
		i := sort.Search(len(top), func(i int) bool { return before(&k, &top[i]) })
		top = append(top, key{})
		copy(top[i+1:], top[i:])
		top[i] = k
		if len(top) > limit {
			top = top[:limit]
		}
	}
	out := make([]string, len(top))
	for i := range top {
		out[i] = top[i].label
	}
	return out
}

func (s *Store) breakdown(ctx context.Context, q Query, dim string, limit int) ([]Row, error) {
	agg := map[string]*rowAgg{}
	if dim == "page" {
		from, args := q.eventScope()
		if err := s.scanRows(ctx, agg, `SELECT e.path, '', COUNT(DISTINCT s.visitor), COUNT(*),
			SUM(e.engaged), COUNT(e.engaged), SUM(e.scroll), COUNT(e.scroll) `+from+` AND e.name = 'pageview' GROUP BY e.path`, args...); err != nil {
			return nil, err
		}
	} else {
		d, ok := DimensionByKey(dim)
		if !ok || d.Col == "" {
			return nil, fmt.Errorf("invalid breakdown dimension %q", dim)
		}
		hint := "''"
		if dim == "region" || dim == "city" {
			hint = "MAX(s.country)"
		}
		// Every visit has a source: one without a referrer is direct.
		label, known := "s."+d.Col, " AND s."+d.Col+" <> ''"
		if dim == "source" {
			label, known = "CASE WHEN s.referrer = '' THEN '"+DirectSource+"' ELSE s.referrer END", ""
		}
		from, args := q.sessionScope()
		if err := s.scanRows(ctx, agg, fmt.Sprintf(`SELECT %s, %s, COUNT(DISTINCT s.visitor), COUNT(*), 0, 0, 0, 0
			%s%s GROUP BY 1`, label, hint, from, known), args...); err != nil {
			return nil, err
		}
	}
	if q.withImported() {
		if err := s.scanRows(ctx, agg, `SELECT value, MAX(hint), SUM(visitors), SUM(count), SUM(time_total), SUM(time_n),
			SUM(scroll_total), SUM(scroll_n) FROM imported WHERE site_id = ? AND dim = ? AND ts >= ? AND ts < ? AND value <> ''
			GROUP BY value`, q.SiteID, dim, q.From.Unix(), q.To.Unix()); err != nil {
			return nil, err
		}
	}
	if err := s.coldBreakdown(ctx, q, dim, agg); err != nil {
		return nil, err
	}
	var out []Row
	for _, label := range sortedRows(agg, dim == "page", limit) {
		a := agg[label]
		r := Row{Label: label, Hint: a.hint, Visitors: a.visitors, Count: a.count}
		if dim == "page" {
			if a.timeN > 0 {
				d := time.Duration(a.timeSum/a.timeN) * time.Millisecond
				r.TimeOnPage = &d
			}
			if a.scrollN > 0 {
				sc := a.scrollSum / a.scrollN
				r.Scroll = &sc
			}
		}
		out = append(out, r)
	}
	return withPercent(out), nil
}

func withPercent(rows []Row) []Row {
	var max int64
	for _, r := range rows {
		max = maxInt(max, r.Visitors)
	}
	for i := range rows {
		if max > 0 {
			rows[i].Percent = float64(rows[i].Visitors) * 100 / float64(max)
		}
	}
	return rows
}

// ---- goals, events, properties, funnels ----

type GoalStat struct {
	Goal       Goal
	Visitors   int64 // unique conversions
	Count      int64 // total conversions
	CR         float64
	Revenue    float64
	AvgRevenue float64
	Percent    float64
	Link       string
}

// GoalStats returns conversions for every configured goal. The conversion
// rate is relative to all visitors matching the filters except goal filters.
// GoalStats returns conversions for every configured goal. The conversion
// rate is relative to all visitors matching the filters except goal filters.
func (s *Store) GoalStats(ctx context.Context, q Query) ([]GoalStat, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	from, args := q.eventScope()
	out := make([]GoalStat, len(q.Goals))
	var base Summary
	// The goals and the base walk the days together.
	fns := []func() error{func() (err error) {
		base, err = s.Summary(ctx, q.WithoutGoalFilters())
		return err
	}}
	for i, g := range q.Goals {
		fns = append(fns, func() error { return s.goalStat(ctx, q, from, args, g, &out[i]) })
	}
	if err := together(fns...); err != nil {
		return nil, err
	}
	for i := range out {
		st := &out[i]
		if base.Visitors > 0 {
			st.CR = float64(st.Visitors) * 100 / float64(base.Visitors)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Visitors > out[j].Visitors })
	var max int64
	for _, st := range out {
		max = maxInt(max, st.Visitors)
	}
	for i := range out {
		if max > 0 {
			out[i].Percent = float64(out[i].Visitors) * 100 / float64(max)
		}
	}
	return out, nil
}

// goalStat counts one goal's conversions into st, all but the rate.
func (s *Store) goalStat(ctx context.Context, q Query, from string, args []any, g Goal, st *GoalStat) error {
	cond, cargs := GoalCond(g, "e")
	*st = GoalStat{Goal: g}
	var rev sql.NullFloat64
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT COUNT(DISTINCT s.visitor), COUNT(*), SUM(e.revenue) `+from+` AND `+cond,
		append(append([]any{}, args...), cargs...)...).Scan(&st.Visitors, &st.Count, &rev)
	if err != nil {
		return err
	}
	st.Revenue = rev.Float64
	if q.withImported() {
		dim, cond, arg := "event", "value = ?", any(g.EventName)
		if g.PagePath != "" {
			dim, cond, arg = "page", "value GLOB ?", any(globPattern(g.PagePath))
		}
		var v, n int64
		if err := s.reader(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(visitors), 0), COALESCE(SUM(count), 0) FROM imported
			WHERE site_id = ? AND dim = ? AND ts >= ? AND ts < ? AND `+cond, q.SiteID, dim, q.From.Unix(), q.To.Unix(), arg).Scan(&v, &n); err != nil {
			return err
		}
		st.Visitors += v
		st.Count += n
	}
	cold := map[string]*rowAgg{}
	gk, _ := json.Marshal(g)
	if err := s.coldEvents(ctx, q, "goal "+string(gk), func(sd *segData) (func(int, func(string)), error) {
		ok, err := eventMask(sd, g)
		if err != nil {
			return nil, err
		}
		return func(i int, emit func(string)) {
			if ok(i) {
				emit("")
			}
		}, nil
	}, cold); err != nil {
		return err
	}
	if c := cold[""]; c != nil {
		st.Visitors += c.visitors
		st.Count += c.count
		st.Revenue += c.revenue
	}
	if st.Count > 0 {
		st.AvgRevenue = st.Revenue / float64(st.Count)
	}
	return nil
}

// eventMask returns a test of whether event i of a segment is of goal g:
// it matches the goal against each event name or page once.
func eventMask(sd *segData, g Goal) (func(i int) bool, error) {
	cols, err := sd.cols3("e.name", "e.path", "e.name")
	if err != nil {
		return nil, err
	}
	match := GoalMatcher(g)
	if g.PagePath == "" {
		names, err := dictMask(sd, "e.name", func(n string) bool { return match(n, "") })
		if err != nil {
			return nil, err
		}
		return func(i int) bool { return names[cols[0][i]] }, nil
	}
	pages, err := dictMask(sd, "e.path", func(p string) bool { return match("pageview", p) })
	if err != nil {
		return nil, err
	}
	pageview := dictID(sd, "e.name", "pageview")
	return func(i int) bool { return cols[0][i] == pageview && pages[cols[1][i]] }, nil
}

// CustomEvents lists all custom events, configured as goals or not.
// CustomEvents lists all custom events, configured as goals or not.
func (s *Store) CustomEvents(ctx context.Context, q Query, limit int) ([]Row, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	agg := map[string]*rowAgg{}
	from, args := q.eventScope()
	if err := s.scanRows(ctx, agg, `SELECT e.name, '', COUNT(DISTINCT s.visitor), COUNT(*), 0, 0, 0, 0 `+from+
		` AND e.name <> 'pageview' GROUP BY e.name`, args...); err != nil {
		return nil, err
	}
	if q.withImported() {
		if err := s.scanRows(ctx, agg, `SELECT value, '', SUM(visitors), SUM(count), 0, 0, 0, 0 FROM imported
			WHERE site_id = ? AND dim = 'event' AND ts >= ? AND ts < ? GROUP BY value`, q.SiteID, q.From.Unix(), q.To.Unix()); err != nil {
			return nil, err
		}
	}
	if err := s.coldEvents(ctx, q, "custom", func(sd *segData) (func(int, func(string)), error) {
		name, err := sd.int32s("e.name")
		if err != nil {
			return nil, err
		}
		names, err := sd.dict("e.name")
		if err != nil {
			return nil, err
		}
		return func(i int, emit func(string)) {
			if n := names[name[i]]; n != "pageview" {
				emit(n)
			}
		}, nil
	}, agg); err != nil {
		return nil, err
	}
	return labeledRows(agg, limit), nil
}

// labeledRows are rows of label, visitors and count, by count.
func labeledRows(agg map[string]*rowAgg, limit int) []Row {
	var out []Row
	for _, label := range sortedRows(agg, true, limit) {
		out = append(out, Row{Label: label, Visitors: agg[label].visitors, Count: agg[label].count})
	}
	return withPercent(out)
}

// coldProps emits, for each event of the property scope (with properties,
// and of the filtered goal), what each returns for its properties.
func coldProps(q Query, each func(props map[string]any, emit func(string))) func(sd *segData) (func(int, func(string)), error) {
	return func(sd *segData) (func(int, func(string)), error) {
		pr, err := sd.int32s("e.props")
		if err != nil {
			return nil, err
		}
		props, err := propsOf(sd)
		if err != nil {
			return nil, err
		}
		goal := func(int) bool { return true }
		if g, ok := q.GoalFilter(); ok {
			if goal, err = eventMask(sd, g); err != nil {
				return nil, err
			}
		}
		return func(i int, emit func(string)) {
			if pr[i] != null32 && goal(i) {
				each(props[pr[i]], emit)
			}
		}, nil
	}
}

// propScope restricts property queries to the filtered goal's events.
func (q Query) propScope() (string, []any) {
	from, args := q.eventScope()
	from += " AND e.props IS NOT NULL"
	if g, ok := q.GoalFilter(); ok {
		c, a := GoalCond(g, "e")
		from += " AND " + c
		args = append(args, a...)
	}
	return from, args
}

// PropKeys lists custom property names seen in the window, most used first.
// PropKeys lists custom property names seen in the window, most used first.
func (s *Store) PropKeys(ctx context.Context, q Query) ([]string, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	agg := map[string]*rowAgg{}
	from, args := q.propScope()
	from = strings.Replace(from, " WHERE ", ", json_each(e.props) j WHERE ", 1)
	if err := s.scanRows(ctx, agg, `SELECT j.key, '', 0, COUNT(*), 0, 0, 0, 0 `+from+` GROUP BY j.key`, args...); err != nil {
		return nil, err
	}
	if err := s.coldEvents(ctx, q, "prop keys", coldProps(q, func(props map[string]any, emit func(string)) {
		for k := range props {
			emit(k)
		}
	}), agg); err != nil {
		return nil, err
	}
	for _, a := range agg {
		a.visitors = 0 // ordered by events only
	}
	return sortedRows(agg, true, 20), nil
}

// PropValues breaks a property down by value; Count is the number of events.
// PropValues breaks a property down by value; Count is the number of events.
func (s *Store) PropValues(ctx context.Context, q Query, key string, limit int) ([]Row, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	if !ValidPropKey(key) {
		return nil, fmt.Errorf("invalid property %q", key)
	}
	path := `$."` + key + `"`
	from, args := q.propScope()
	agg := map[string]*rowAgg{}
	if err := s.scanRows(ctx, agg, `SELECT CAST(json_extract(e.props, ?) AS TEXT) AS v, '', COUNT(DISTINCT s.visitor), COUNT(*),
		SUM(e.revenue), 0, 0, 0 `+from+` AND v IS NOT NULL GROUP BY v`, append([]any{path}, args...)...); err != nil {
		return nil, err
	}
	for _, a := range agg { // the revenue came in timeSum
		a.revenue, a.timeSum = a.timeSum, 0
	}
	pk, _ := json.Marshal(key)
	if err := s.coldEvents(ctx, q, "prop values "+string(pk), coldProps(q, func(props map[string]any, emit func(string)) {
		if v, ok := propText(props, key); ok {
			emit(v)
		}
	}), agg); err != nil {
		return nil, err
	}
	var rows []Row
	for _, label := range sortedRows(agg, false, limit) {
		rows = append(rows, Row{Label: label, Visitors: agg[label].visitors, Count: agg[label].count})
	}
	rows = withPercent(rows)
	// revenue per value, when the filtered goal is a revenue goal
	if g, ok := q.GoalFilter(); ok && g.Currency != "" {
		for i := range rows {
			r := agg[rows[i].Label].revenue
			rows[i].Revenue = &r
		}
	}
	return rows, nil
}

type FunnelStep struct {
	Name     string
	Visitors int64
	Percent  float64 // of the first step
	DropOff  float64 // percent lost since the previous step
}

// FunnelStats counts visitors who completed each step in order within a
// single visit.
// FunnelStats counts visitors who completed each step in order within a
// single visit.
func (s *Store) FunnelStats(ctx context.Context, q Query, f Funnel) ([]FunnelStep, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	byID := map[int64]Goal{}
	for _, g := range q.Goals {
		byID[g.ID] = g
	}
	var match []func(name, path string) bool
	var steps []FunnelStep
	for _, id := range f.Steps {
		g, ok := byID[id]
		if !ok {
			continue
		}
		match = append(match, GoalMatcher(g))
		steps = append(steps, FunnelStep{Name: g.Name()})
	}
	if len(match) == 0 {
		return nil, nil
	}

	where, args := q.sessionScope()
	where = where[len("FROM sessions s "):]
	rs, err := s.reader(ctx).QueryContext(ctx, `SELECT e.session_id, s.visitor, e.name, e.path
		FROM sessions s JOIN events e ON e.session_id = s.id `+where+` ORDER BY e.session_id, e.ts, e.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	reached := make([]map[int64]bool, len(match))
	for i := range reached {
		reached[i] = map[int64]bool{}
	}
	var cur int64 = -1
	step := 0
	for rs.Next() {
		var sid, visitor int64
		var name, path string
		if err := rs.Scan(&sid, &visitor, &name, &path); err != nil {
			return nil, err
		}
		if sid != cur {
			cur, step = sid, 0
		}
		if step < len(match) && match[step](name, path) {
			reached[step][visitor] = true
			step++
		}
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	counts := make([]int64, len(match))
	for i := range counts {
		counts[i] = int64(len(reached[i]))
	}
	if err := s.coldFunnel(ctx, q, fmt.Sprint(f.Steps), match, counts); err != nil {
		return nil, err
	}
	for i := range steps {
		steps[i].Visitors = counts[i]
		if first := counts[0]; first > 0 {
			steps[i].Percent = float64(steps[i].Visitors) * 100 / float64(first)
		}
		if i > 0 && steps[i-1].Visitors > 0 {
			steps[i].DropOff = 100 - float64(steps[i].Visitors)*100/float64(steps[i-1].Visitors)
		}
	}
	return steps, nil
}

func maxInt(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ---- web vitals ----

// VitalMetrics are the vitals columns, in display order.
var VitalMetrics = []string{"lcp", "inp", "cls", "fcp", "ttfb"}

type VitalStat struct {
	P75     float64
	Samples int64
}

type PageVitals struct {
	Path    string
	Samples int64
	P75     map[string]*float64
}

// vitalsScope is the FROM/WHERE over the page loads with vitals, as rows
// v(path, lcp, cls, inp, fcp, ttfb) as stored: CLS times 1000. The page
// filter applies to the load's own path, every other filter to its visit.
// Vitals that older versions stored without a pageview have only a path and
// a device, so they are left out by any other filter.
func (q Query) vitalsScope() (string, []any) {
	// Vitals are only stored on pageviews of visits that count, so the
	// visit is only joined for its filters.
	loads := `SELECT e.path, e.lcp, e.cls, e.inp, e.fcp, e.ttfb FROM events e %s
		WHERE e.site_id = ? AND e.ts >= ? AND e.ts < ? AND e.name = 'pageview'
		AND (e.lcp IS NOT NULL OR e.cls IS NOT NULL OR e.inp IS NOT NULL OR e.fcp IS NOT NULL OR e.ttfb IS NOT NULL)`
	args := []any{q.SiteID, q.From.Unix(), q.eventsBefore()}
	unlinked := `SELECT u.path, u.lcp, u.cls, u.inp, u.fcp, u.ttfb FROM vitals_unlinked u
		WHERE u.site_id = ? AND u.ts >= ? AND u.ts < ?`
	uargs := []any{q.SiteID, q.From.Unix(), q.To.Unix()}
	var rest []Filter
	withUnlinked := true
	for _, f := range q.Filters {
		switch f.Dim {
		case "page":
			loads += " AND " + opCond("e.path", f.Op)
			args = append(args, f.Value)
			unlinked += " AND " + opCond("u.path", f.Op)
			uargs = append(uargs, f.Value)
		case "device":
			rest = append(rest, f)
			unlinked += " AND " + opCond("u.device", f.Op)
			uargs = append(uargs, f.Value)
		default:
			rest = append(rest, f)
			withUnlinked = false
		}
	}
	join := ""
	if len(rest) > 0 || q.rowsTo != 0 {
		join = "JOIN sessions s ON s.id = e.session_id"
	}
	if q.rowsTo != 0 {
		loads += " AND s.started_at < ?"
		args = append(args, q.rowsTo)
	}
	q.Filters = rest
	c, a := q.conds(false)
	loads, args = fmt.Sprintf(loads, join)+c, append(args, a...)
	if withUnlinked {
		loads, args = loads+" UNION ALL "+unlinked, append(args, uargs...)
	}
	return `FROM (` + loads + `) v WHERE TRUE`, args
}

// vitalSeg are the page loads with vitals of a part (the rows, a
// segment), column by column: path indexes paths, vals[m][i] is the value
// of VitalMetrics[m] as stored (CLS times 1000), null32 if not reported.
// Integers take a fraction of the memory, and the order of the values is
// that of what they stand for, so p75 picks the same load.
type vitalSeg struct {
	index map[string]int32 // while it is built
	paths []string
	path  []int32
	vals  [5][]int32
}

func (v *vitalSeg) pathID(p string) int32 {
	if v.index == nil {
		v.index = map[string]int32{}
	}
	id, ok := v.index[p]
	if !ok {
		id = int32(len(v.paths))
		v.index[p] = id
		v.paths = append(v.paths, p)
	}
	return id
}

func (v *vitalSeg) size() int64 {
	n := int64(len(v.path)) * 24
	for _, p := range v.paths {
		n += int64(len(p)) + 16
	}
	return n + 128
}

// vitalLoads are the page loads of a query, part by part as they came:
// segments' come from the memo, which they stay in.
type vitalLoads struct {
	index map[string]int32
	paths []string
	parts []vitalPart
	n     int
}

type vitalPart struct {
	seg *vitalSeg
	ids []int32 // the part's path → the query's
}

func (l *vitalLoads) add(v *vitalSeg) {
	if l.index == nil {
		l.index = map[string]int32{}
	}
	ids := make([]int32, len(v.paths))
	for i, p := range v.paths {
		id, ok := l.index[p]
		if !ok {
			id = int32(len(l.paths))
			l.index[p] = id
			l.paths = append(l.paths, p)
		}
		ids[i] = id
	}
	l.parts = append(l.parts, vitalPart{v, ids})
	l.n += len(v.path)
}

// vitalValue is a stored vital as reported.
func vitalValue(metric string, v int32) float64 {
	if metric == "cls" {
		return float64(v) / 1000
	}
	return float64(v)
}

// vitalStat is p75 of vals, which it reorders, for metric m.
func vitalStat(m int, vals []int32) (float64, bool) {
	p, ok := p75(vals)
	return vitalValue(VitalMetrics[m], p), ok
}

// vitalLoadsOf returns the page loads of the query with their vitals.
func (s *Store) vitalLoadsOf(ctx context.Context, q Query) (*vitalLoads, error) {
	from, args := q.vitalsScope()
	rs, err := s.reader(ctx).QueryContext(ctx, `SELECT v.path, v.`+strings.Join(VitalMetrics, ", v.")+` `+from, args...)
	if err != nil {
		return nil, err
	}
	rows := &vitalSeg{}
	for rs.Next() {
		var path string
		var m [5]sql.NullInt64
		if err := rs.Scan(&path, &m[0], &m[1], &m[2], &m[3], &m[4]); err != nil {
			rs.Close()
			return nil, err
		}
		rows.path = append(rows.path, rows.pathID(path))
		for i, v := range m {
			n := int32(null32)
			if v.Valid {
				n = clamp32(v.Int64)
			}
			rows.vals[i] = append(rows.vals[i], n)
		}
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	out := &vitalLoads{}
	out.add(rows)
	return out, s.coldVitals(ctx, q, out)
}

// p75 is the 75th percentile as Google computes it, and as SQL's cume_dist
// gives it: the smallest value that at least 75% of the values are at or
// below. ok is false without values.
//
// That is the k-th smallest value for k = ceil(0.75 n) - 1: at least k+1
// values are at or below it, and any smaller value has at most k below it.
// It is found without sorting; vals is reordered.
func p75[T cmp.Ordered](vals []T) (T, bool) {
	if len(vals) == 0 {
		var zero T
		return zero, false
	}
	return nth(vals, int(math.Ceil(0.75*float64(len(vals))))-1), true
}

// nth returns the k-th smallest of vals (from 0), reordering them.
func nth[T cmp.Ordered](vals []T, k int) T {
	lo, hi := 0, len(vals)-1
	for lo < hi {
		// Median of three as the pivot, then a three-way partition, so
		// runs of equal values (common in vitals) don't slow it down.
		mid := lo + (hi-lo)/2
		a, b, c := vals[lo], vals[mid], vals[hi]
		p := max(min(a, b), min(max(a, b), c))
		lt, i, gt := lo, lo, hi
		for i <= gt {
			switch {
			case vals[i] < p:
				vals[lt], vals[i] = vals[i], vals[lt]
				lt++
				i++
			case vals[i] > p:
				vals[gt], vals[i] = vals[i], vals[gt]
				gt--
			default:
				i++
			}
		}
		switch {
		case k < lt:
			hi = lt - 1
		case k > gt:
			lo = gt + 1
		default:
			return p
		}
	}
	return vals[k]
}

// VitalsSummary returns the 75th percentile of each metric (the value Google
// uses to assess Core Web Vitals).
func (s *Store) VitalsSummary(ctx context.Context, q Query) (map[string]VitalStat, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	loads, err := s.vitalLoadsOf(ctx, q)
	if err != nil {
		return nil, err
	}
	out := map[string]VitalStat{}
	vals := make([]int32, 0, loads.n)
	for m, name := range VitalMetrics {
		vals = vals[:0]
		for _, p := range loads.parts {
			for _, v := range p.seg.vals[m] {
				if v != null32 {
					vals = append(vals, v)
				}
			}
		}
		n := int64(len(vals))
		v, _ := vitalStat(m, vals)
		out[name] = VitalStat{P75: v, Samples: n}
	}
	return out, nil
}

// VitalsByPage returns p75 of every metric for the pages with the most samples.
func (s *Store) VitalsByPage(ctx context.Context, q Query, limit int) ([]PageVitals, error) {
	ctx, q, done, err := s.snapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	defer done()
	loads, err := s.vitalLoadsOf(ctx, q)
	if err != nil {
		return nil, err
	}
	samples := make([]int64, len(loads.paths))
	for _, p := range loads.parts {
		for _, id := range p.seg.path {
			samples[p.ids[id]]++
		}
	}
	paths := make([]int32, len(loads.paths))
	for i := range paths {
		paths[i] = int32(i)
	}
	sort.Slice(paths, func(i, j int) bool {
		a, b := samples[paths[i]], samples[paths[j]]
		if a != b {
			return a > b
		}
		return loads.paths[paths[i]] < loads.paths[paths[j]]
	})
	if len(paths) > limit {
		paths = paths[:limit]
	}
	// One pass gathers the values of the pages shown.
	slot := make([]int32, len(loads.paths))
	for i := range slot {
		slot[i] = -1
	}
	vals := make([][5][]int32, len(paths))
	for i, p := range paths {
		slot[p] = int32(i)
	}
	for _, p := range loads.parts {
		for i, id := range p.seg.path {
			if k := slot[p.ids[id]]; k >= 0 {
				for m := range VitalMetrics {
					if v := p.seg.vals[m][i]; v != null32 {
						vals[k][m] = append(vals[k][m], v)
					}
				}
			}
		}
	}
	var pages []PageVitals
	for k, p := range paths {
		pv := PageVitals{Path: loads.paths[p], Samples: samples[p], P75: map[string]*float64{}}
		for m, name := range VitalMetrics {
			if v, ok := vitalStat(m, vals[k][m]); ok {
				pv.P75[name] = &v
			}
		}
		pages = append(pages, pv)
	}
	return pages, nil
}
