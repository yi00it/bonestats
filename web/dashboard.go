// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yi00it/bonestats/store"
)

// ---- links that keep the dashboard state ----

// nav builds dashboard URLs that keep the current site, range, filters, etc.
// base is the dashboard's path: "/" or a shared link's.
type nav struct {
	v    url.Values
	base string
}

// Base is the path that the dashboard's forms submit to.
func (n nav) Base() string {
	if n.base == "" {
		return "/"
	}
	return n.base
}

func (n nav) with(mod func(url.Values)) string {
	v := url.Values{}
	for k, vs := range n.v {
		v[k] = append([]string{}, vs...)
	}
	mod(v)
	return n.Base() + "?" + v.Encode()
}

// Set returns the current URL with one parameter replaced ("" removes it).
func (n nav) Set(key, value string) string {
	return n.with(func(v url.Values) {
		if value == "" {
			v.Del(key)
		} else {
			v.Set(key, value)
		}
	})
}

// AddFilter adds "dim is value", replacing other filters on the same dimension.
func (n nav) AddFilter(dim, value string) string {
	return n.with(func(v url.Values) {
		var keep []string
		for _, f := range v["f"] {
			if pf, ok := store.ParseFilter(f); ok && pf.Dim != dim {
				keep = append(keep, f)
			}
		}
		v["f"] = append(keep, store.Filter{Dim: dim, Op: store.OpIs, Value: value}.String())
	})
}

// RemoveFilter drops the i-th filter.
func (n nav) RemoveFilter(i int) string {
	return n.with(func(v url.Values) {
		fs := v["f"]
		if i < len(fs) {
			v["f"] = append(append([]string{}, fs[:i]...), fs[i+1:]...)
		}
	})
}

type hidden struct{ Name, Value string }

// Hidden lists the current state as form fields, minus the given keys, so
// GET forms (range picker, filter form) keep everything else.
func (n nav) Hidden(skip ...string) []hidden {
	var out []hidden
	for k, vs := range n.v {
		skipped := false
		for _, s := range skip {
			skipped = skipped || s == k
		}
		if skipped {
			continue
		}
		for _, v := range vs {
			out = append(out, hidden{k, v})
		}
	}
	return out
}

// ---- date ranges ----

type rangeOpt struct{ Key, Label string }

var ranges = []rangeOpt{
	{"today", "Today"}, {"yesterday", "Yesterday"}, {"7d", "Last 7 days"}, {"28d", "Last 28 days"},
	{"30d", "Last 30 days"}, {"91d", "Last 91 days"}, {"month", "Month to date"}, {"lastmonth", "Last month"},
	{"year", "Year to date"}, {"12mo", "Last 12 months"}, {"all", "All time"}, {"custom", "Custom range"},
}

const dateLayout = "2006-01-02"

// window resolves the range parameters into [from, to) aligned to local
// midnight. For "custom", fromS and toS are inclusive dates.
func window(key, fromS, toS string, now, firstVisit time.Time) (from, to time.Time, label string) {
	loc := now.Location()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	tomorrow := midnight.AddDate(0, 0, 1)
	days := func(n int) time.Time { return midnight.AddDate(0, 0, -(n - 1)) }
	for _, r := range ranges {
		if r.Key == key {
			label = r.Label
		}
	}
	switch key {
	case "yesterday":
		return midnight.AddDate(0, 0, -1), midnight, label
	case "7d":
		return days(7), tomorrow, label
	case "28d":
		return days(28), tomorrow, label
	case "30d":
		return days(30), tomorrow, label
	case "91d":
		return days(91), tomorrow, label
	case "month":
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc), tomorrow, label
	case "lastmonth":
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		return first.AddDate(0, -1, 0), first, label
	case "year":
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc), tomorrow, label
	case "12mo":
		return time.Date(now.Year()-1, now.Month()+1, 1, 0, 0, 0, 0, loc), tomorrow, label
	case "all":
		f := firstVisit.In(loc)
		return time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, loc), tomorrow, label
	case "custom":
		f, err1 := time.ParseInLocation(dateLayout, fromS, loc)
		t, err2 := time.ParseInLocation(dateLayout, toS, loc)
		if err1 == nil && err2 == nil && !t.Before(f) && t.Sub(f) < 5*366*24*time.Hour {
			return f, t.AddDate(0, 0, 1), f.Format("Jan 2, 2006") + " – " + t.Format("Jan 2, 2006")
		}
	}
	return midnight, tomorrow, "Today"
}

func interval(from, to time.Time) store.Interval {
	switch d := to.Sub(from); {
	case d <= 49*time.Hour:
		return store.Hour
	case d <= 92*24*time.Hour:
		return store.Day
	default:
		return store.Month
	}
}

// previous returns the comparison window for a compare mode.
func previous(mode string, from, to time.Time) (time.Time, time.Time, string, bool) {
	switch mode {
	case "year":
		return from.AddDate(-1, 0, 0), to.AddDate(-1, 0, 0), "Previous year", true
	case "off":
		return time.Time{}, time.Time{}, "", false
	default:
		days := int(math.Round(to.Sub(from).Hours() / 24))
		return from.AddDate(0, 0, -days), from, "Previous period", true
	}
}

// ---- view models ----

type card struct {
	Title, Dim, Head string // Head names the count column
	Rows             []store.Row
	Total            int64 // all visitors in the period, for each row's share
	Pages            bool  // show time on page and scroll depth
	HasCR            bool
}

type tabs struct {
	Name, Title string
	Cards       []card
}

type kpi struct {
	Key, Label, Value string
	Change, Trend     string // Trend: "good", "bad" or ""
	Was               string // the comparison period's value
	Link              string
	Active            bool
}

type metricMeta struct{ Key, Label, Kind string }

var metricInfo = []metricMeta{
	{"visitors", "Unique visitors", "number"}, {"visits", "Visits", "number"},
	{"pageviews", "Pageviews", "number"}, {"views_per_visit", "Views / visit", "decimal"},
	{"bounce_rate", "Bounce rate", "percent"}, {"visit_duration", "Visit duration", "duration"},
}

type chip struct {
	Key, Dim, Op, Value, Remove string
}

var opLabels = map[string]string{store.OpIs: "is", store.OpIsNot: "is not", store.OpContains: "contains"}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	s.renderDashboard(w, r, s.store(r), nil)
}

// shared is the view of a shared link: one site, read-only.
type shared struct {
	site  store.Site
	token string
}

// renderDashboard serves the dashboard, or with sh, a shared link's
// read-only view of one site.
// dashboardTimeout is as long as the server waits to write a response
// (main's WriteTimeout): a dashboard not done by then can't be sent, and
// would hold its snapshot and the cores for nothing.
const dashboardTimeout = 30 * time.Second

func (s *Server) renderDashboard(w http.ResponseWriter, r *http.Request, st *store.Store, sh *shared) {
	ctx, cancel := context.WithTimeout(r.Context(), dashboardTimeout)
	defer cancel()
	qs := r.URL.Query()
	base := "/"
	if sh != nil {
		base = "/share/" + sh.token
		qs.Set("site", sh.site.Domain)
	}

	// The "add filter" form submits fdim/fop/fval; fold them into f and redirect.
	if dim := qs.Get("fdim"); dim != "" {
		if f, ok := store.ParseFilter(dim + "|" + qs.Get("fop") + "|" + strings.TrimSpace(qs.Get("fval"))); ok {
			qs.Add("f", f.String())
		}
		qs.Del("fdim")
		qs.Del("fop")
		qs.Del("fval")
		http.Redirect(w, r, base+"?"+qs.Encode(), http.StatusSeeOther)
		return
	}

	v, err := s.resolveView(ctx, st, qs)
	if errors.Is(err, errNoSites) {
		http.Redirect(w, r, "/sites", http.StatusSeeOther)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	qs = v.qs
	n := nav{qs, base}
	sites, site, goals, funnels, now := v.sites, v.site, v.goals, v.funnels, v.now
	if sh != nil {
		if site.ID != sh.site.ID {
			http.NotFound(w, r) // the site was deleted
			return
		}
		sites = []store.Site{site}
	}
	from, to, label, q := v.from, v.to, v.label, v.q
	iv := interval(from, to)

	var chips []chip
	for i, raw := range qs["f"] {
		f, ok := store.ParseFilter(raw)
		if !ok {
			continue
		}
		d, _ := store.DimensionByKey(f.Dim)
		chips = append(chips, chip{f.Dim, d.Label, opLabels[f.Op], f.Value, n.RemoveFilter(i)})
	}

	// Every query starts at once, in one pass: they read the same days, and
	// go through them together, so each day is read and unpacked once for
	// all of them (and every core is used).
	ctx, endPass, err := st.WithPass(ctx, site.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	defer endPass()
	d := &dashData{ctx: ctx, st: st, q: q, n: n, rowsOf: map[string]func() ([]store.Row, error){}}
	compare := qs.Get("compare")
	if qs.Get("range") == "all" {
		compare = "off" // nothing exists before the first visit
	}
	pFrom, pTo, prevLabel, comparing := previous(compare, from, to)
	pq, kq := q, q
	if comparing {
		pq.From, pq.To = pFrom, pTo
		kq = pq
		if to.After(now) {
			kq.To = pFrom.Add(now.Sub(from))
		}
	}
	summaryF := later(func() (store.Summary, error) { return st.Summary(ctx, q) })
	prevSummaryF := later(func() (store.Summary, error) {
		if !comparing {
			return store.Summary{}, nil
		}
		return st.Summary(ctx, kq)
	})
	seriesF := later(func() (store.Series, error) { return st.Timeseries(ctx, q, iv) })
	prevSeriesF := later(func() (store.Series, error) {
		if !comparing {
			return store.Series{}, nil
		}
		return st.Timeseries(ctx, pq, iv)
	})
	for _, c := range []struct {
		dim   string
		limit int
	}{{"page", 15}, {"entry_page", 15}, {"exit_page", 15}, {"channel", 15}, {"source", 15}, {"referrer", 15},
		{"utm_source", 10}, {"utm_medium", 10}, {"utm_campaign", 10}, {"utm_term", 10}, {"utm_content", 10},
		{"region", 15}, {"city", 15}, {"browser", 10}, {"browser_version", 10}, {"os", 10}, {"os_version", 10},
		{"device", 10}, {"screen", 10}} {
		d.rowsOf[c.dim] = later(func() ([]store.Row, error) { return st.Breakdown(ctx, q, c.dim, c.limit) })
	}
	// The map's countries are the card's too.
	countriesF := later(func() ([]store.Row, error) { return st.Breakdown(ctx, q, "country", 300) })
	d.rowsOf["country"] = func() ([]store.Row, error) {
		rows, err := countriesF()
		return rows[:min(len(rows), 15)], err
	}
	goalStatsF := later(func() ([]store.GoalStat, error) { return st.GoalStats(ctx, q) })
	eventsF := later(func() ([]store.Row, error) { return st.CustomEvents(ctx, q, 20) })
	type props struct {
		keys []string
		key  string
		rows []store.Row
	}
	propsF := later(func() (props, error) {
		var p props
		var err error
		if p.keys, err = st.PropKeys(ctx, q); err != nil {
			return p, err
		}
		p.key = qs.Get("prop")
		if len(p.keys) > 0 && !contains(p.keys, p.key) {
			p.key = p.keys[0]
		}
		if p.key != "" {
			p.rows, err = st.PropValues(ctx, q, p.key, 15)
		}
		return p, err
	})
	var funnel *store.Funnel
	for i := range funnels {
		f := &funnels[i]
		if funnel == nil || strconv.FormatInt(f.ID, 10) == qs.Get("funnel") {
			funnel = f
		}
	}
	funnelF := later(func() ([]store.FunnelStep, error) {
		if funnel == nil {
			return nil, nil
		}
		return st.FunnelStats(ctx, q, *funnel)
	})
	// Imported daily totals can't be filtered, so filtered views leave them out.
	importedLeftOutF := later(func() (bool, error) {
		if len(q.Filters) == 0 {
			return false, nil
		}
		return st.HasImportedTotals(ctx, site.ID, from, to)
	})
	currentF := later(func() (int64, error) { return st.CurrentVisitors(ctx, site.ID) })
	vitalsF := later(func() (map[string]store.VitalStat, error) { return st.VitalsSummary(ctx, q) })
	vitalPagesF := later(func() ([]store.PageVitals, error) { return st.VitalsByPage(ctx, q, 10) })

	// KPIs, compared with the previous period up to the same point in time.
	summary := get(d, summaryF)
	prevSummary := get(d, prevSummaryF)
	metric := qs.Get("metric")
	if !contains(store.Metrics, metric) {
		metric = "visitors"
	}
	d.total = int64(summary.Metric("visitors"))
	var kpis []kpi
	for _, m := range metricInfo {
		k := kpi{Key: m.Key, Label: m.Label, Value: formatMetric(m.Kind, summary.Metric(m.Key)),
			Link: n.Set("metric", m.Key), Active: m.Key == metric}
		if comparing {
			k.Change, k.Trend = change(m.Key, summary.Metric(m.Key), prevSummary.Metric(m.Key))
			k.Was = formatMetric(m.Kind, prevSummary.Metric(m.Key))
		}
		kpis = append(kpis, k)
	}

	// Chart: the selected metric, plus the comparison period.
	series := get(d, seriesF)
	chart := map[string]any{"t": series.Times, "cur": series.Values[metric], "interval": iv,
		"label": metricLabel(metric), "kind": metricKind(metric)}
	if comparing {
		ps := get(d, prevSeriesF)
		prev := make([]float64, len(series.Times))
		for i := range prev {
			if i < len(ps.Values[metric]) {
				prev[i] = ps.Values[metric][i]
			}
		}
		chart["prev"], chart["prevLabel"] = prev, prevLabel
	}
	chartJSON, _ := json.Marshal(chart)

	// Breakdowns.
	pages := tabs{"pages", "Pages", []card{
		d.card("Top pages", "page", "Views", 15),
		d.card("Entry pages", "entry_page", "Entrances", 15),
		d.card("Exit pages", "exit_page", "Exits", 15),
	}}
	pages.Cards[0].Pages = true
	sources := tabs{"sources", "Sources", []card{
		d.card("Channels", "channel", "Visits", 15),
		d.card("Sources", "source", "Visits", 15),
		d.card("Referrer URLs", "referrer", "Visits", 15),
	}}
	campaigns := tabs{"utm", "Campaigns", []card{
		d.card("UTM source", "utm_source", "Visits", 10), d.card("UTM medium", "utm_medium", "Visits", 10),
		d.card("UTM campaign", "utm_campaign", "Visits", 10), d.card("UTM term", "utm_term", "Visits", 10),
		d.card("UTM content", "utm_content", "Visits", 10),
	}}
	locations := tabs{"geo", "Locations", []card{
		d.card("Countries", "country", "Visits", 15), d.card("Regions", "region", "Visits", 15),
		d.card("Cities", "city", "Visits", 15),
	}}
	tech := tabs{"tech", "Devices", []card{
		d.card("Browser", "browser", "Visits", 10), d.card("Browser version", "browser_version", "Visits", 10),
		d.card("OS", "os", "Visits", 10), d.card("OS version", "os_version", "Visits", 10),
		d.card("Device", "device", "Visits", 10), d.card("Screen size", "screen", "Visits", 10),
	}}
	mapRows := get(d, countriesF)
	mapData := map[string]int64{}
	for _, row := range mapRows {
		mapData[row.Label] = row.Visitors
	}
	mapJSON, _ := json.Marshal(mapData)

	// Goals, events, properties, funnels.
	goalStats := get(d, goalStatsF)
	for i := range goalStats {
		goalStats[i].Link = n.AddFilter("goal", goalStats[i].Goal.Name())
	}
	events := get(d, eventsF)
	for i := range events {
		events[i].Link = n.AddFilter("goal", events[i].Label)
	}
	p := get(d, propsF)
	propKeys, propKey, propRows := p.keys, p.key, p.rows
	for i := range propRows {
		propRows[i].Link = n.AddFilter("prop:"+propKey, propRows[i].Label)
	}
	type propTab struct {
		Key, Link string
		Active    bool
	}
	var propTabs []propTab
	for _, k := range propKeys {
		propTabs = append(propTabs, propTab{k, n.Set("prop", k), k == propKey})
	}
	type funnelTab struct {
		Name, Link string
		Active     bool
	}
	var funnelTabs []funnelTab
	for _, f := range funnels {
		funnelTabs = append(funnelTabs, funnelTab{f.Name, n.Set("funnel", strconv.FormatInt(f.ID, 10)), funnel.ID == f.ID})
	}
	funnelSteps := get(d, funnelF)
	importedLeftOut := get(d, importedLeftOutF)
	current := get(d, currentF)
	vitals := get(d, vitalsF)
	vitalPages := get(d, vitalPagesF)
	if d.err != nil {
		serverError(w, d.err)
		return
	}

	var insights []insight
	for _, in := range []*insight{spikeInsight(series, iv, s.Location, n), funnelInsight(funnel, funnelSteps), slowPagesInsight(vitalPages)} {
		if in != nil {
			insights = append(insights, *in)
		}
	}
	var quick []quickRange
	rangeQuick := false
	for _, r := range [][2]string{{"today", "Today"}, {"7d", "7D"}, {"30d", "30D"}, {"12mo", "12M"}} {
		active := qs.Get("range") == r[0]
		rangeQuick = rangeQuick || active
		quick = append(quick, quickRange{r[1], n.with(func(v url.Values) {
			v.Set("range", r[0])
			v.Del("from")
			v.Del("to")
		}), active})
	}
	funnelRate := ""
	if len(funnelSteps) > 1 && funnelSteps[0].Visitors > 0 {
		funnelRate = strconv.FormatFloat(funnelSteps[len(funnelSteps)-1].Percent, 'f', 1, 64) + "% complete it"
	}

	goalFilter, hasGoalFilter := q.GoalFilter()
	currency := ""
	if hasGoalFilter {
		currency = goalFilter.Currency
	}
	hasRevenue := false
	for _, g := range goals {
		hasRevenue = hasRevenue || g.Currency != ""
	}

	s.render(w, "dashboard", map[string]any{
		"Title":           site.Domain,
		"Nav":             n,
		"Sites":           sites,
		"Site":            site,
		"Ranges":          ranges,
		"Range":           qs.Get("range"),
		"RangeLabel":      label,
		"From":            from.Format(dateLayout),
		"To":              to.AddDate(0, 0, -1).Format(dateLayout),
		"Compare":         compare,
		"Chips":           chips,
		"Dimensions":      store.Dimensions,
		"KPIs":            kpis,
		"Headline":        newHeadline(qs.Get("range"), label, compare, comparing, summary, prevSummary),
		"Insights":        insights,
		"QuickRanges":     quick,
		"RangeQuick":      rangeQuick,
		"FunnelRate":      funnelRate,
		"VitalsNote":      vitalsNote(vitals),
		"Current":         current,
		"Chart":           template.JS(chartJSON), // json.Marshal escapes <, > and &
		"ChartStyle":      s.chartStyle(ctx, st),
		"Map":             template.JS(mapJSON),
		"Pages":           pages,
		"Sources":         sources,
		"Campaigns":       campaigns,
		"Locations":       locations,
		"Tech":            tech,
		"Goals":           goalStats,
		"HasRevenue":      hasRevenue,
		"Events":          events,
		"PropKey":         propKey,
		"PropTabs":        propTabs,
		"PropRows":        propRows,
		"Currency":        currency,
		"Funnel":          funnel,
		"FunnelTabs":      funnelTabs,
		"FunnelSteps":     funnelSteps,
		"Vitals":          vitals,
		"VitalPages":      vitalPages,
		"VitalInfo":       vitalInfo,
		"GeoEnabled":      s.GeoEnabled,
		"MultiDay":        to.Sub(from) > 24*time.Hour,
		"ExportURL":       "/export?" + qs.Encode(),
		"ImportedLeftOut": importedLeftOut,
		"Shared":          sh != nil,
	})
}

// dashData collects the first error so the handler can run many queries
// without checking each one.
type dashData struct {
	ctx    context.Context
	st     *store.Store
	q      store.Query
	n      nav
	total  int64                                  // all visitors in the period
	rowsOf map[string]func() ([]store.Row, error) // the cards' rows, started early
	err    error
}

// later runs f in the background; the function it returns waits for the
// result. A panic in f comes back as an error, as the handler's own would
// have been caught by the server.
func later[T any](f func() (T, error)) func() (T, error) {
	var v T
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			}
		}()
		v, err = f()
	}()
	return func() (T, error) {
		<-done
		return v, err
	}
}

// get waits for a result started with later, noting its error.
func get[T any](d *dashData, f func() (T, error)) T {
	v, err := f()
	d.check(err)
	return v
}

func (d *dashData) check(err error) {
	if d.err == nil {
		d.err = err
	}
}

func (d *dashData) rows(rows []store.Row, err error) []store.Row {
	d.check(err)
	return rows
}

func (d *dashData) summary(q store.Query) store.Summary {
	s, err := d.st.Summary(d.ctx, q)
	d.check(err)
	return s
}

func (d *dashData) series(q store.Query, iv store.Interval) store.Series {
	s, err := d.st.Timeseries(d.ctx, q, iv)
	d.check(err)
	return s
}

func (d *dashData) card(title, dim, head string, limit int) card {
	rows := d.rowsOf[dim]
	if rows == nil {
		rows = func() ([]store.Row, error) { return d.st.Breakdown(d.ctx, d.q, dim, limit) }
	}
	c := card{Title: title, Dim: dim, Head: head, Rows: d.rows(rows()), Total: d.total}
	for i := range c.Rows {
		c.Rows[i].Link = d.n.AddFilter(dim, c.Rows[i].Label)
		c.HasCR = c.HasCR || c.Rows[i].CR != nil
	}
	return c
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func metricLabel(key string) string {
	for _, m := range metricInfo {
		if m.Key == key {
			return m.Label
		}
	}
	return key
}

func metricKind(key string) string {
	for _, m := range metricInfo {
		if m.Key == key {
			return m.Kind
		}
	}
	return "number"
}

func formatMetric(kind string, v float64) string {
	switch kind {
	case "decimal":
		return strconv.FormatFloat(v, 'f', 1, 64)
	case "percent":
		return strconv.FormatFloat(v, 'f', 0, 64) + "%"
	case "duration":
		return formatDur(time.Duration(v) * time.Second)
	default:
		return formatNum(int64(v))
	}
}

// change formats the difference to the comparison period. Bounce rate is
// compared in percentage points and going down is good.
func change(key string, cur, prev float64) (string, string) {
	var diff float64
	unit := "%"
	if key == "bounce_rate" {
		diff, unit = cur-prev, " pp"
	} else {
		if prev == 0 {
			if cur == 0 {
				return "0%", ""
			}
			return "new", "good"
		}
		diff = (cur - prev) / prev * 100
	}
	r := math.Round(diff)
	if r == 0 {
		return "0" + unit, ""
	}
	good := r > 0
	if key == "bounce_rate" {
		good = !good
	}
	trend := "bad"
	if good {
		trend = "good"
	}
	arrow := "↑"
	if r < 0 {
		arrow = "↓"
	}
	return fmt.Sprintf("%s %.0f%s", arrow, math.Abs(r), unit), trend
}

// money formats an amount with its currency symbol where it is well known.
func money(amount float64, currency string) string {
	sym := map[string]string{"EUR": "€", "USD": "$", "GBP": "£", "TRY": "₺", "JPY": "¥", "CHF": "CHF "}[currency]
	n := strconv.FormatFloat(math.Abs(amount), 'f', 2, 64)
	// thousands separators
	intPart, frac, _ := strings.Cut(n, ".")
	for i := len(intPart) - 3; i > 0; i -= 3 {
		intPart = intPart[:i] + "," + intPart[i:]
	}
	sign := ""
	if amount < 0 {
		sign = "-"
	}
	if sym == "" {
		return sign + intPart + "." + frac + " " + currency
	}
	return sign + sym + intPart + "." + frac
}

// ---- web vitals display ----

type vitalMeta struct {
	Key, Name, Desc string
	Good, Poor      float64 // thresholds from web.dev
	Unitless        bool
}

var vitalInfo = []vitalMeta{
	{"lcp", "LCP", "Largest Contentful Paint: loading speed", 2500, 4000, false},
	{"inp", "INP", "Interaction to Next Paint: responsiveness", 200, 500, false},
	{"cls", "CLS", "Cumulative Layout Shift: visual stability", 0.1, 0.25, true},
	{"fcp", "FCP", "First Contentful Paint", 1800, 3000, false},
	{"ttfb", "TTFB", "Time to First Byte: server response", 800, 1800, false},
}

// vitalPos places a value on a gauge whose thirds are good, needs
// improvement and poor, for the marker on each web vitals tile.
func vitalPos(key string, v float64) float64 {
	m := metaFor(key)
	switch {
	case v <= m.Good:
		return v / m.Good * 100 / 3
	case v <= m.Poor:
		return 100.0/3 + (v-m.Good)/(m.Poor-m.Good)*100/3
	default:
		return 200.0/3 + math.Min(1, (v-m.Poor)/m.Poor)*100/3
	}
}

func metaFor(key string) vitalMeta {
	for _, m := range vitalInfo {
		if m.Key == key {
			return m
		}
	}
	return vitalMeta{}
}

// ---- the brief: a headline sentence and what stands out ----

type quickRange struct {
	Label, Link string
	Active      bool
}

// headline says the period's result in one sentence, above the numbers.
type headline struct {
	Count, Noun, Period string
	Change, Trend       string   // e.g. "37% more than the previous period"; Trend: "good", "bad" or ""
	Facts               []string // the other metrics, as a line below
}

var periodPhrases = map[string]string{
	"today": "today", "yesterday": "yesterday", "7d": "in the last 7 days", "28d": "in the last 28 days",
	"30d": "in the last 30 days", "91d": "in the last 91 days", "month": "this month", "lastmonth": "last month",
	"year": "this year", "12mo": "in the last 12 months", "all": "since the first visit",
}

func newHeadline(rangeKey, label, compare string, comparing bool, cur, prev store.Summary) headline {
	visitors := int64(cur.Metric("visitors"))
	h := headline{Count: formatNum(visitors), Noun: "visitors", Period: periodPhrases[rangeKey]}
	if visitors == 1 {
		h.Noun = "visitor"
	}
	switch {
	case label == "Today": // also what an invalid range falls back to
		h.Period = "today"
	case rangeKey == "custom":
		from, to, _ := strings.Cut(label, " – ")
		h.Period = "from " + from + " to " + to
	}
	if comparing {
		than := "the previous period"
		if compare == "year" {
			than = "the same period last year"
		}
		p := prev.Metric("visitors")
		switch diff := math.Round((float64(visitors) - p) / math.Max(p, 1) * 100); {
		case p == 0 && visitors == 0:
		case p == 0:
			h.Change, h.Trend = "up from none in "+than, "good"
		case diff > 0:
			h.Change, h.Trend = fmt.Sprintf("%.0f%% more than %s", diff, than), "good"
		case diff < 0:
			h.Change, h.Trend = fmt.Sprintf("%.0f%% fewer than %s", -diff, than), "bad"
		default:
			h.Change = "about the same as " + than
		}
	}
	if cur.Metric("visits") > 0 {
		h.Facts = []string{
			formatNum(int64(cur.Metric("pageviews"))) + " pageviews",
			formatMetric("decimal", cur.Metric("views_per_visit")) + " views per visit",
			formatMetric("percent", cur.Metric("bounce_rate")) + " bounce rate",
			formatMetric("duration", cur.Metric("visit_duration")) + " average visit",
		}
	}
	return h
}

// insight is one line of "What stands out": something in the period's data
// that is worth a look, with a link to where it shows.
type insight struct {
	Tag, Text, Link, Action string
}

// spikeInsight finds a day with far more visitors than a typical one.
func spikeInsight(series store.Series, iv store.Interval, loc *time.Location, n nav) *insight {
	vals := series.Values["visitors"]
	if iv != store.Day || len(vals) < 7 || len(vals) != len(series.Times) {
		return nil
	}
	sorted := append([]float64{}, vals...)
	sort.Float64s(sorted)
	median := math.Max(sorted[len(sorted)/2], 1)
	peak := 0
	for i, v := range vals {
		if v > vals[peak] {
			peak = i
		}
	}
	if vals[peak] < 10 || vals[peak] < 2.5*median {
		return nil
	}
	day := time.Unix(series.Times[peak], 0).In(loc)
	times := strconv.FormatFloat(vals[peak]/median, 'f', 1, 64)
	return &insight{
		Tag:  "Spike",
		Text: fmt.Sprintf("%s had %s visitors, %s× a typical day.", day.Format("Jan 2"), formatNum(int64(vals[peak])), strings.TrimSuffix(times, ".0")),
		Link: n.with(func(v url.Values) {
			v.Set("range", "custom")
			v.Set("from", day.Format(dateLayout))
			v.Set("to", day.Format(dateLayout))
		}),
		Action: "View that day",
	}
}

// funnelInsight points at the step of the funnel that loses the most visitors.
func funnelInsight(f *store.Funnel, steps []store.FunnelStep) *insight {
	if f == nil || len(steps) < 2 || steps[0].Visitors == 0 {
		return nil
	}
	worst := 0
	for i := 1; i < len(steps); i++ {
		if steps[i-1].Visitors > 0 && (worst == 0 || steps[i].DropOff > steps[worst].DropOff) {
			worst = i
		}
	}
	if worst == 0 || steps[worst].DropOff <= 0 {
		return nil
	}
	return &insight{
		Tag: "Funnel",
		Text: fmt.Sprintf("%.1f%% of visitors leave between %s and %s, the biggest drop in %s.",
			steps[worst].DropOff, steps[worst-1].Name, steps[worst].Name, f.Name),
		Link:   "#funnel",
		Action: "View funnel",
	}
}

// slowPagesInsight names the busiest pages whose LCP is not good.
func slowPagesInsight(pages []store.PageVitals) *insight {
	var slow []store.PageVitals
	for _, p := range pages {
		if v := p.P75["lcp"]; v != nil && vitalRating("lcp", *v) != "good" {
			slow = append(slow, p)
		}
	}
	if len(slow) == 0 {
		return nil
	}
	sort.SliceStable(slow, func(i, j int) bool { return *slow[i].P75["lcp"] > *slow[j].P75["lcp"] })
	text := fmt.Sprintf("%s loads slowly: its LCP is %s.", slow[0].Path, formatVital("lcp", *slow[0].P75["lcp"]))
	if len(slow) > 1 {
		text = fmt.Sprintf("%d pages load slowly. The slowest is %s, with an LCP of %s.", len(slow), slow[0].Path, formatVital("lcp", *slow[0].P75["lcp"]))
	}
	return &insight{Tag: "Performance", Text: text, Link: "#performance", Action: "View pages"}
}

// vitalsNote sums up the web vitals tiles in a few words.
func vitalsNote(vitals map[string]store.VitalStat) string {
	measured, good := 0, 0
	for _, m := range vitalInfo {
		if st := vitals[m.Key]; st.Samples > 0 {
			measured++
			if vitalRating(m.Key, st.P75) == "good" {
				good++
			}
		}
	}
	switch {
	case measured == 0:
		return ""
	case good == measured:
		return "all pass"
	default:
		return fmt.Sprintf("%d of %d need attention", measured-good, measured)
	}
}
