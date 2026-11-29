// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Queries read two parts: the rows in SQLite (today, and what isn't
// archived yet) with SQL, and the segments in Go, scanning their columns.
// Each part yields totals that add up: a visitor hash belongs to one day,
// and a day is either still rows or a segment, so unique visitors add up
// too. This file is the segment side; queries.go adds the parts up.

// SegmentCacheSize is how many bytes of recently read segments, with their
// unpacked columns, stay in memory.
var SegmentCacheSize int64 = 256 << 20

// segCache keeps recently used segments. Segments never change (a rewrite
// makes a new one), so an entry never goes stale.
type segCache struct {
	mu   sync.Mutex
	max  int64
	lru  *list.List // of *cached, most recent first
	byID map[int64]*list.Element
}

type cached struct {
	id int64
	sd *segData
}

func newSegCache(max int64) *segCache {
	return &segCache{max: max, lru: list.New(), byID: map[int64]*list.Element{}}
}

func (c *segCache) get(id int64) *segData {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byID[id]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*cached).sd
	}
	return nil
}

func (c *segCache) put(id int64, sd *segData) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byID[id]; !ok {
		c.byID[id] = c.lru.PushFront(&cached{id, sd})
	}
}

// trim drops the least recently used segments while the cache is too big.
// Segments grow as queries unpack their columns, so it runs after queries.
func (c *segCache) trim() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var total int64
	for el := c.lru.Front(); el != nil; el = el.Next() {
		total += el.Value.(*cached).sd.bytes()
	}
	for total > c.max && c.lru.Len() > 1 {
		el := c.lru.Back()
		e := el.Value.(*cached)
		total -= e.sd.bytes()
		c.lru.Remove(el)
		delete(c.byID, e.id)
	}
}

// coldParts returns the segments of the query's site that overlap its range.
func (s *Store) coldParts(ctx context.Context, q Query) ([]*segData, error) {
	if !q.From.Before(q.To) {
		return nil, nil
	}
	r := s.reader(ctx)
	sgs, err := s.segments(ctx, r, q.SiteID, q.From.Unix(), q.To.Unix())
	if err != nil {
		return nil, err
	}
	out := make([]*segData, 0, len(sgs))
	for _, sg := range sgs {
		sd := s.cache.get(sg.id)
		if sd == nil {
			if sd, err = segmentData(ctx, r, sg); err != nil {
				return nil, err
			}
			if len(sd.blobs) == 0 && sg.visits > 0 {
				return nil, fmt.Errorf("segment %d has no columns", sg.id)
			}
			s.cache.put(sg.id, sd)
		}
		out = append(out, sd)
	}
	if hq, ok := ctx.Value(snapshotKey{}).(*hotQuery); ok && hq.sd != nil && hq.siteID == q.SiteID {
		out = append(out, hq.sd)
	}
	return out, nil
}

type snapshotKey struct{}

// snapshot makes the reads of a query, in SQL and of segments, see the
// database as of one moment, so a day that is being archived counts once:
// in the rows or in its segment. Queries called within one share it. done
// ends it.
//
// It also syncs the in-memory copy of the site's recent visits (see
// hot.go) and returns q with the rows SQL reads limited to the others.
func (s *Store) snapshot(ctx context.Context, q Query) (context.Context, Query, func(), error) {
	hq, ok := ctx.Value(snapshotKey{}).(*hotQuery)
	done := func() {}
	if !ok {
		var err error
		if hq, err = s.beginSnapshot(ctx, q.SiteID); err != nil {
			return ctx, q, nil, err
		}
		ctx = context.WithValue(ctx, snapshotKey{}, hq)
		done = func() {
			hq.tx.Rollback()
			hq.conn.Close()
		}
	} else if hq.siteID != q.SiteID {
		return ctx, q, nil, fmt.Errorf("store: a query of site %d in a snapshot of site %d", q.SiteID, hq.siteID)
	}
	q.rowsTo, q.eventsTo = hq.from, hq.eventsTo
	return ctx, q, done, nil
}

// reader is the query's snapshot, or the read pool outside one.
func (s *Store) reader(ctx context.Context) interface {
	queryer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
} {
	if hq, ok := ctx.Value(snapshotKey{}).(*hotQuery); ok {
		return hq.tx
	}
	return s.rdb
}

// asciiLower lowercases A-Z only, as SQLite's lower() does.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if c := b[j]; 'A' <= c && c <= 'Z' {
					b[j] = c + 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// strMatch is opCond in Go.
func strMatch(op, value string) func(string) bool {
	switch op {
	case OpIsNot:
		return func(s string) bool { return s != value }
	case OpContains:
		lv := asciiLower(value)
		return func(s string) bool { return strings.Contains(asciiLower(s), lv) }
	default:
		return func(s string) bool { return s == value }
	}
}

// dictMask evaluates a predicate once per string of a column's dictionary.
func dictMask(sd *segData, column string, pred func(string) bool) ([]bool, error) {
	d, err := sd.dict(column)
	if err != nil {
		return nil, err
	}
	m := make([]bool, len(d))
	for i, s := range d {
		m[i] = pred(s)
	}
	return m, nil
}

// propsOf parses a props dictionary: each entry's JSON object.
func propsOf(sd *segData) ([]map[string]any, error) {
	d, err := sd.dict("e.props")
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(d))
	for i, s := range d {
		json.Unmarshal([]byte(s), &out[i]) // not an object: no properties
	}
	return out, nil
}

// propText is CAST(json_extract(props, key) AS TEXT): ok is false for a
// missing key or a JSON null.
func propText(props map[string]any, key string) (string, bool) {
	v, ok := props[key]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		if x {
			return "1", true
		}
		return "0", true
	case float64:
		return fmt.Sprint(x), true
	default:
		b, _ := json.Marshal(x)
		return string(b), true
	}
}

// scan is a query's view of one segment.
type scan struct {
	sd      *segData
	visitOK []bool // the visit counts and passes every visit-level filter
	pathOK  []bool // per page: passes the page filters that apply to events; nil = all
}

// scan evaluates the filters on a segment, as conds does in SQL. With
// eventScope, "page is" and "page contains" apply to the events themselves.
func (q Query) scan(sd *segData, eventScope bool) (*scan, error) {
	human, err := sd.int32s("v.human")
	if err != nil {
		return nil, err
	}
	sc := &scan{sd: sd, visitOK: make([]bool, sd.visits)}
	for i, h := range human {
		sc.visitOK[i] = h == 1
	}
	type existsCond struct {
		not  bool
		cond func(name, path, props int32) bool
	}
	var exists []existsCond
	var names, paths []string
	var props []map[string]any
	dicts := func() error {
		if names != nil || paths != nil {
			return nil
		}
		var err error
		if names, err = sd.dict("e.name"); err != nil {
			return err
		}
		if paths, err = sd.dict("e.path"); err != nil {
			return err
		}
		if names == nil {
			names = []string{}
		}
		props, err = propsOf(sd)
		return err
	}
	for _, f := range q.Filters {
		d, _ := DimensionByKey(f.Dim)
		switch {
		case d.Col != "":
			v := f.Value
			if f.Dim == "source" && v == DirectSource && f.Op != OpContains {
				v = ""
			}
			m, err := dictMask(sd, "v."+d.Col, strMatch(f.Op, v))
			if err != nil {
				return nil, err
			}
			ids, err := sd.int32s("v." + d.Col)
			if err != nil {
				return nil, err
			}
			for i, id := range ids {
				sc.visitOK[i] = sc.visitOK[i] && m[id]
			}
		case f.Dim == "page" && eventScope && f.Op != OpIsNot:
			m, err := dictMask(sd, "e.path", strMatch(f.Op, f.Value))
			if err != nil {
				return nil, err
			}
			if sc.pathOK == nil {
				sc.pathOK = m
			} else {
				for i := range m {
					sc.pathOK[i] = sc.pathOK[i] && m[i]
				}
			}
		default:
			if err := dicts(); err != nil {
				return nil, err
			}
			op := f.Op
			if op == OpIsNot {
				op = OpIs // NOT EXISTS of the match
			}
			match := strMatch(op, f.Value)
			var cond func(name, path, props int32) bool
			switch {
			case f.Dim == "page":
				cond = func(n, p, _ int32) bool { return names[n] == "pageview" && match(paths[p]) }
			case f.Dim == "goal" && f.Op == OpContains:
				cond = func(n, _, _ int32) bool { return match(names[n]) }
			case f.Dim == "goal":
				g := GoalMatcher(q.resolveGoal(f.Value))
				cond = func(n, p, _ int32) bool { return g(names[n], paths[p]) }
			default: // prop:<name>
				key := strings.TrimPrefix(f.Dim, "prop:")
				cond = func(_, _, pr int32) bool {
					if pr == null32 {
						return false
					}
					v, ok := propText(props[pr], key)
					return ok && match(v)
				}
			}
			exists = append(exists, existsCond{f.Op == OpIsNot, cond})
		}
	}
	if len(exists) > 0 {
		cols, err := sd.cols3("e.visit", "e.name", "e.path")
		if err != nil {
			return nil, err
		}
		pr, err := sd.int32s("e.props")
		if err != nil {
			return nil, err
		}
		found := make([][]bool, len(exists))
		for i := range found {
			found[i] = make([]bool, sd.visits)
		}
		for i, v := range cols[0] {
			for j, c := range exists {
				if !found[j][v] && c.cond(cols[1][i], cols[2][i], pr[i]) {
					found[j][v] = true
				}
			}
		}
		for j, c := range exists {
			for v := range sc.visitOK {
				sc.visitOK[v] = sc.visitOK[v] && found[j][v] != c.not
			}
		}
	}
	return sc, nil
}

// cols3 returns three columns.
func (sd *segData) cols3(a, b, c string) ([3][]int32, error) {
	var out [3][]int32
	for i, name := range []string{a, b, c} {
		v, err := sd.int32s(name)
		if err != nil {
			return out, err
		}
		out[i] = v
	}
	return out, nil
}

// visits calls fn for every visit of the session scope: counted, filtered,
// started in [from, to) and with a pageview.
func (sc *scan) visits(from, to int64, fn func(i int)) error {
	start, err := sc.sd.timesOf("v.start")
	if err != nil {
		return err
	}
	pv, err := sc.sd.int32s("v.pageviews")
	if err != nil {
		return err
	}
	for i, st := range start {
		if sc.visitOK[i] && st >= from && st < to && pv[i] > 0 {
			fn(i)
		}
	}
	return nil
}

// events calls fn for every event of the event scope: in [from, to), of a
// counted, filtered visit, and passing the page filters on events.
func (sc *scan) events(from, to int64, fn func(i int, visit int32)) error {
	ts, err := sc.sd.timesOf("e.ts")
	if err != nil {
		return err
	}
	visit, err := sc.sd.int32s("e.visit")
	if err != nil {
		return err
	}
	var path []int32
	if sc.pathOK != nil {
		if path, err = sc.sd.int32s("e.path"); err != nil {
			return err
		}
	}
	for i, t := range ts {
		if t >= from && t < to && sc.visitOK[visit[i]] && (path == nil || sc.pathOK[path[i]]) {
			fn(i, visit[i])
		}
	}
	return nil
}

// distinct counts the unique visitors of a segment per key (a dictionary
// number or a bucket): it collects the pairs and sorts them, which is much
// faster than a set. Keys and visitor numbers of a segment fit 32 bits.
type distinct []uint64

func (d *distinct) add(key, visitor int32) {
	*d = append(*d, uint64(uint32(key))<<32|uint64(uint32(visitor)))
}

// counts returns the number of unique visitors per key.
func (d distinct) counts() map[int64]int64 {
	slices.Sort(d)
	out := map[int64]int64{}
	for i, p := range d {
		if i == 0 || p != d[i-1] {
			out[int64(p>>32)]++
		}
	}
	return out
}

// coldEach runs fn on every segment of the query, with its scan.
func (s *Store) coldEach(ctx context.Context, q Query, eventScope bool, fn func(sc *scan) error) error {
	parts, err := s.coldParts(ctx, q)
	if err != nil {
		return err
	}
	defer s.cache.trim()
	for _, sd := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		sc, err := q.scan(sd, eventScope)
		if err != nil {
			return err
		}
		if err := fn(sc); err != nil {
			return err
		}
	}
	return nil
}

// coldSummary adds the segments' totals to a.
func (s *Store) coldSummary(ctx context.Context, q Query, a *totals) error {
	from, to := q.From.Unix(), q.To.Unix()
	if err := s.coldEach(ctx, q, false, func(sc *scan) error {
		visitor, err := sc.sd.int32s("v.visitor")
		if err != nil {
			return err
		}
		pv, _ := sc.sd.int32s("v.pageviews")
		engaged, err := sc.sd.int32s("v.engaged")
		if err != nil {
			return err
		}
		var seen distinct
		err = sc.visits(from, to, func(i int) {
			a.visits++
			seen.add(0, visitor[i])
			if pv[i] == 1 {
				a.bounces++
			}
			a.engaged += int64(engaged[i])
		})
		a.visitors += seen.counts()[0]
		return err
	}); err != nil {
		return err
	}
	return s.coldEach(ctx, q, true, func(sc *scan) error {
		name, err := sc.sd.int32s("e.name")
		if err != nil {
			return err
		}
		pageview := dictID(sc.sd, "e.name", "pageview")
		return sc.events(from, to, func(i int, _ int32) {
			if name[i] == pageview {
				a.pageviews++
			}
		})
	})
}

// dictID is the number of s in a column's dictionary, -1 if absent.
func dictID(sd *segData, column, s string) int32 {
	d, _ := sd.dict(column)
	for i, v := range d {
		if v == s {
			return int32(i)
		}
	}
	return -1
}

// bucketOf returns the index of the bucket holding t, -1 if none: buckets
// start at starts and the last ends at end.
func bucketOf(starts []int64, end, t int64) int {
	if t >= end {
		return -1
	}
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > t }) - 1
	return i
}

// coldTimeseries adds the segments' totals per bucket to got.
func (s *Store) coldTimeseries(ctx context.Context, q Query, starts []int64, got []totals) error {
	from, to := q.From.Unix(), q.To.Unix()
	if err := s.coldEach(ctx, q, false, func(sc *scan) error {
		start, _ := sc.sd.timesOf("v.start")
		visitor, err := sc.sd.int32s("v.visitor")
		if err != nil {
			return err
		}
		pv, _ := sc.sd.int32s("v.pageviews")
		engaged, err := sc.sd.int32s("v.engaged")
		if err != nil {
			return err
		}
		var seen distinct
		err = sc.visits(from, to, func(i int) {
			b := bucketOf(starts, to, start[i])
			if b < 0 {
				return
			}
			g := &got[b]
			g.visits++
			seen.add(int32(b), visitor[i])
			if pv[i] == 1 {
				g.bounces++
			}
			g.engaged += int64(engaged[i])
		})
		for b, n := range seen.counts() {
			got[b].visitors += n
		}
		return err
	}); err != nil {
		return err
	}
	return s.coldEach(ctx, q, true, func(sc *scan) error {
		ts, _ := sc.sd.timesOf("e.ts")
		name, err := sc.sd.int32s("e.name")
		if err != nil {
			return err
		}
		pageview := dictID(sc.sd, "e.name", "pageview")
		return sc.events(from, to, func(i int, _ int32) {
			if name[i] == pageview {
				if b := bucketOf(starts, to, ts[i]); b >= 0 {
					got[b].pageviews++
				}
			}
		})
	})
}

// coldBreakdown adds the segments' rows of a dimension to rows, by label.
func (s *Store) coldBreakdown(ctx context.Context, q Query, dim string, rows map[string]*rowAgg) error {
	from, to := q.From.Unix(), q.To.Unix()
	if dim == "page" {
		return s.coldEach(ctx, q, true, func(sc *scan) error {
			name, err := sc.sd.int32s("e.name")
			if err != nil {
				return err
			}
			path, err := sc.sd.int32s("e.path")
			if err != nil {
				return err
			}
			paths, err := sc.sd.dict("e.path")
			if err != nil {
				return err
			}
			visitor, err := sc.sd.int32s("v.visitor")
			if err != nil {
				return err
			}
			engaged, err := sc.sd.int32s("e.engaged")
			if err != nil {
				return err
			}
			scroll, err := sc.sd.int32s("e.scroll")
			if err != nil {
				return err
			}
			pageview := dictID(sc.sd, "e.name", "pageview")
			var seen distinct
			byPath := make([]rowAgg, len(paths))
			if err := sc.events(from, to, func(i int, v int32) {
				if name[i] != pageview {
					return
				}
				r := &byPath[path[i]]
				r.count++
				seen.add(path[i], visitor[v])
				if e := engaged[i]; e != null32 {
					r.timeSum += float64(e)
					r.timeN++
				}
				if sv := scroll[i]; sv != null32 {
					r.scrollSum += float64(sv)
					r.scrollN++
				}
			}); err != nil {
				return err
			}
			for id, n := range seen.counts() {
				byPath[id].visitors = n
			}
			for id := range byPath {
				if byPath[id].count > 0 {
					rows[paths[id]] = rows[paths[id]].add(&byPath[id])
				}
			}
			return nil
		})
	}
	d, ok := DimensionByKey(dim)
	if !ok || d.Col == "" {
		return fmt.Errorf("invalid breakdown dimension %q", dim)
	}
	return s.coldEach(ctx, q, false, func(sc *scan) error {
		ids, err := sc.sd.int32s("v." + d.Col)
		if err != nil {
			return err
		}
		labels, err := sc.sd.dict("v." + d.Col)
		if err != nil {
			return err
		}
		visitor, err := sc.sd.int32s("v.visitor")
		if err != nil {
			return err
		}
		var country []int32
		var countries []string
		if dim == "region" || dim == "city" {
			if country, err = sc.sd.int32s("v.country"); err != nil {
				return err
			}
			if countries, err = sc.sd.dict("v.country"); err != nil {
				return err
			}
		}
		var seen distinct
		byID := make([]rowAgg, len(labels))
		if err := sc.visits(from, to, func(i int) {
			id := ids[i]
			r := &byID[id]
			r.count++
			seen.add(id, visitor[i])
			if country != nil && countries[country[i]] > r.hint {
				r.hint = countries[country[i]]
			}
		}); err != nil {
			return err
		}
		for id, n := range seen.counts() {
			byID[id].visitors = n
		}
		for id := range byID {
			r := &byID[id]
			if r.count == 0 {
				continue
			}
			label := labels[id]
			if dim == "source" && label == "" {
				label = DirectSource
			} else if label == "" {
				continue // unknown
			}
			rows[label] = rows[label].add(r)
		}
		return nil
	})
}

// coldEvents adds the visitors, count and revenue of events to out, under
// every label that labels emits for an event of the event scope.
func (s *Store) coldEvents(ctx context.Context, q Query, labels func(sd *segData) (func(i int, emit func(string)), error), out map[string]*rowAgg) error {
	from, to := q.From.Unix(), q.To.Unix()
	return s.coldEach(ctx, q, true, func(sc *scan) error {
		each, err := labels(sc.sd)
		if err != nil {
			return err
		}
		visitor, err := sc.sd.int32s("v.visitor")
		if err != nil {
			return err
		}
		revenue, err := sc.sd.revenue()
		if err != nil {
			return err
		}
		var seen distinct
		index := map[string]int64{}
		var local []rowAgg
		var names []string
		var v int32
		i := 0
		emit := func(label string) {
			id, ok := index[label]
			if !ok {
				id = int64(len(local))
				index[label] = id
				local = append(local, rowAgg{})
				names = append(names, label)
			}
			r := &local[id]
			r.count++
			seen.add(int32(id), visitor[v])
			if rv := revenue[i]; !math.IsNaN(rv) {
				r.revenue += rv
			}
		}
		if err := sc.events(from, to, func(e int, visit int32) {
			i, v = e, visit
			each(e, emit)
		}); err != nil {
			return err
		}
		for id, n := range seen.counts() {
			local[id].visitors = n
		}
		for id := range local {
			out[names[id]] = out[names[id]].add(&local[id])
		}
		return nil
	})
}

// coldFunnel adds the visitors who reached each step to reached.
func (s *Store) coldFunnel(ctx context.Context, q Query, match []func(name, path string) bool, reached []int64) error {
	from, to := q.From.Unix(), q.To.Unix()
	return s.coldEach(ctx, q, false, func(sc *scan) error {
		cols, err := sc.sd.cols3("e.visit", "e.name", "e.path")
		if err != nil {
			return err
		}
		names, err := sc.sd.dict("e.name")
		if err != nil {
			return err
		}
		paths, err := sc.sd.dict("e.path")
		if err != nil {
			return err
		}
		visitor, err := sc.sd.int32s("v.visitor")
		if err != nil {
			return err
		}
		in := make([]bool, sc.sd.visits)
		if err := sc.visits(from, to, func(i int) { in[i] = true }); err != nil {
			return err
		}
		// Events are in time order, so each visit's are too.
		step := make([]int, sc.sd.visits)
		var seen distinct
		for i, v := range cols[0] {
			if !in[v] || step[v] >= len(match) {
				continue
			}
			if match[step[v]](names[cols[1][i]], paths[cols[2][i]]) {
				seen.add(int32(step[v]), visitor[v])
				step[v]++
			}
		}
		for st, n := range seen.counts() {
			reached[st] += n
		}
		return nil
	})
}

// coldVitals adds the vitals of the segments' page loads to out.
func (s *Store) coldVitals(ctx context.Context, q Query, out *[]vitalsRow) error {
	from, to := q.From.Unix(), q.To.Unix()
	var pageFilters []Filter
	rest := q
	rest.Filters = nil
	for _, f := range q.Filters {
		if f.Dim == "page" {
			pageFilters = append(pageFilters, f)
		} else {
			rest.Filters = append(rest.Filters, f)
		}
	}
	return s.coldEach(ctx, rest, false, func(sc *scan) error {
		ts, _ := sc.sd.timesOf("e.ts")
		visit, err := sc.sd.int32s("e.visit")
		if err != nil {
			return err
		}
		name, err := sc.sd.int32s("e.name")
		if err != nil {
			return err
		}
		path, err := sc.sd.int32s("e.path")
		if err != nil {
			return err
		}
		paths, err := sc.sd.dict("e.path")
		if err != nil {
			return err
		}
		var m [5][]int32
		for j, c := range segVitals {
			if m[j], err = sc.sd.int32s("e." + c); err != nil {
				return err
			}
		}
		pathOK := make([]bool, len(paths))
		for i, p := range paths {
			pathOK[i] = true
			for _, f := range pageFilters {
				pathOK[i] = pathOK[i] && strMatch(f.Op, f.Value)(p)
			}
		}
		pageview := dictID(sc.sd, "e.name", "pageview")
		for i, t := range ts {
			if t < from || t >= to || name[i] != pageview || !sc.visitOK[visit[i]] || !pathOK[path[i]] {
				continue
			}
			r := newVitalsRow(paths[path[i]])
			any := false
			for j, c := range segVitals {
				if v := m[j][i]; v != null32 {
					f := float64(v)
					if c == "cls" {
						f /= 1000
					}
					r.set(c, f)
					any = true
				}
			}
			if any {
				*out = append(*out, r)
			}
		}
		return nil
	})
}
