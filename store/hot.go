// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The visits of the last two days are also kept in memory, column by
// column as in a segment, so queries scan them with the same Go code
// instead of SQL. The rows in SQLite stay what counts: memory only mirrors
// them. Each write notes which visit it changed, and the next query reloads
// those visits from SQL, so the copy can't drift from the rows. Visits
// that started before the window (an upgraded database's backlog, an old
// day imported) are read with SQL until they are archived.

// hotSpan is how far back the in-memory window reaches when it is loaded:
// yesterday is archived 40 minutes after midnight, so it covers yesterday
// and today in any timezone.
const hotSpan = 48 * time.Hour

type hotStore struct {
	// loc is where visitor hashes change at midnight (BONESTATS_TZ). The
	// window starts at a midnight there, so no visitor has visits on both
	// sides of it and counts twice.
	loc *time.Location

	// mu orders changes to the copy against queries: a query starts its
	// read transaction and syncs the copy while holding it, and archiving
	// commits and drops the archived visits from memory while holding it.
	mu    sync.Mutex
	sites map[int64]*hotSite

	// commit is held around a write's commit and noting what it changed,
	// and around a query starting its read transaction. So a query either
	// sees a write in its snapshot and finds it noted, or neither: a write
	// it doesn't see stays noted for the next query.
	commit sync.Mutex
	dirty  map[int64]map[int64]bool // site → visits changed, of loaded sites
	stale  map[int64]bool           // site → reload all, after bulk changes
}

func newHotStore() *hotStore {
	return &hotStore{loc: time.Local, sites: map[int64]*hotSite{}, dirty: map[int64]map[int64]bool{}, stale: map[int64]bool{}}
}

// committed commits tx and notes the visits it changed. With no ids it
// marks the whole site to be reloaded.
func (h *hotStore) committed(tx *sql.Tx, siteID int64, ids ...int64) error {
	h.commit.Lock()
	defer h.commit.Unlock()
	if err := tx.Commit(); err != nil {
		return err
	}
	h.noteLocked(siteID, ids)
	return nil
}

func (h *hotStore) noteLocked(siteID int64, ids []int64) {
	d, loaded := h.dirty[siteID]
	if !loaded {
		return // the site is loaded in full when it is first queried
	}
	if len(ids) == 0 {
		h.stale[siteID] = true
		return
	}
	for _, id := range ids {
		d[id] = true
	}
}

// changed marks a site to be reloaded, after changes that committed in
// several steps.
func (h *hotStore) changed(siteID int64) {
	h.commit.Lock()
	defer h.commit.Unlock()
	h.noteLocked(siteID, nil)
}

// hotSite is the in-memory copy of a site's visits that started from from.
type hotSite struct {
	from     int64
	visitIdx map[int64]int32 // session id → visit
	eventIdx map[int64]int32 // event id → event
	visitors map[int64]int32 // visitor hash → number
	vIDs     []int64
	eIDs     []int64
	vStart   []int64
	eTS      []int64
	vInt     map[string][]int32
	eInt     map[string][]int32
	money    []float64
	dicts    map[string]*hotDict
	snap     *segData // what queries read, nil after a change
}

type hotDict struct {
	ids  map[string]int32
	list []string
}

var (
	hotVisitInts = append([]string{"v.length", "v.visitor", "v.pageviews", "v.engaged", "v.human", "v.import"}, prefixed("v.", visitStrCols[:])...)
	hotEventInts = append([]string{"e.visit", "e.name", "e.path", "e.props", "e.scroll", "e.engaged"}, prefixed("e.", segVitals[:])...)
)

func prefixed(p string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = p + n
	}
	return out
}

func newHotSite(from int64) *hotSite {
	h := &hotSite{from: from, visitIdx: map[int64]int32{}, eventIdx: map[int64]int32{}, visitors: map[int64]int32{},
		vInt: map[string][]int32{}, eInt: map[string][]int32{}, dicts: map[string]*hotDict{}}
	return h
}

func (h *hotSite) str(column, s string) int32 {
	name := dictOf(column)
	d := h.dicts[name]
	if d == nil {
		d = &hotDict{ids: map[string]int32{}}
		h.dicts[name] = d
	}
	id, ok := d.ids[s]
	if !ok {
		id = int32(len(d.list))
		d.ids[s] = id
		d.list = append(d.list, s)
	}
	return id
}

// clamp32 fits a count into a query column. Only absurd values (a visit
// of more than 24 days on the page) don't fit as they are.
func clamp32(v int64) int32 {
	return int32(min(max(v, math.MinInt32+1), math.MaxInt32))
}

func ptr32(p *int64) int32 {
	if p == nil {
		return null32
	}
	return clamp32(*p)
}

func set32(m map[string][]int32, name string, i int, v int32) {
	c := m[name]
	if i == len(c) {
		m[name] = append(c, v)
	} else {
		c[i] = v
	}
}

// putVisit adds a visit or updates it in place.
func (h *hotSite) putVisit(v segVisit) int32 {
	h.snap = nil
	i, ok := h.visitIdx[v.id]
	if !ok {
		i = int32(len(h.vIDs))
		h.visitIdx[v.id] = i
		h.vIDs = append(h.vIDs, v.id)
		h.vStart = append(h.vStart, v.start)
	}
	h.vStart[i] = v.start
	n, ok := h.visitors[v.visitor]
	if !ok {
		n = int32(len(h.visitors))
		h.visitors[v.visitor] = n
	}
	vals := [6]int32{clamp32(v.lastSeen - v.start), n, clamp32(v.pageviews), clamp32(v.engaged), int32(b2i(v.human)), clamp32(v.importID)}
	for j, name := range hotVisitInts[:6] {
		set32(h.vInt, name, int(i), vals[j])
	}
	for j, c := range visitStrCols {
		set32(h.vInt, "v."+c, int(i), h.str("v."+c, v.str[j]))
	}
	return i
}

// putEvent adds an event of visit or updates it in place.
func (h *hotSite) putEvent(e segEvent, visit int32) {
	h.snap = nil
	i, ok := h.eventIdx[e.id]
	if !ok {
		i = int32(len(h.eIDs))
		h.eventIdx[e.id] = i
		h.eIDs = append(h.eIDs, e.id)
		h.eTS = append(h.eTS, e.ts)
		h.money = append(h.money, 0)
	}
	h.eTS[i] = e.ts
	h.money[i] = math.NaN()
	if e.revenue != nil {
		h.money[i] = *e.revenue
	}
	props := int32(null32)
	if e.props != nil {
		props = h.str("e.props", *e.props)
	}
	vals := [6]int32{visit, h.str("e.name", e.name), h.str("e.path", e.path), props, ptr32(e.scroll), ptr32(e.engaged)}
	for j, name := range hotEventInts[:6] {
		set32(h.eInt, name, int(i), vals[j])
	}
	for j, c := range segVitals {
		set32(h.eInt, "e."+c, int(i), ptr32(e.vitals[j]))
	}
}

// put adds or updates visits and their events, as loadVisits read them.
func (h *hotSite) put(visits []segVisit, events []segEvent) {
	idx := make([]int32, len(visits))
	for i, v := range visits {
		idx[i] = h.putVisit(v)
	}
	for _, e := range events {
		h.putEvent(e, idx[e.visit])
	}
}

// remove drops visits and their events.
func (h *hotSite) remove(ids map[int64]bool) {
	if len(ids) == 0 {
		return
	}
	h.snap = nil
	keep := make([]int32, len(h.vIDs)) // old visit → new, -1 = gone
	n := int32(0)
	for i, id := range h.vIDs {
		if ids[id] {
			keep[i] = -1
			delete(h.visitIdx, id)
			continue
		}
		keep[i] = n
		h.visitIdx[id] = n
		n++
	}
	h.vIDs = compact(h.vIDs, keep)
	h.vStart = compact(h.vStart, keep)
	for name, c := range h.vInt {
		h.vInt[name] = compact(c, keep)
	}
	visit := h.eInt["e.visit"]
	ekeep := make([]int32, len(h.eIDs))
	n = 0
	for i, id := range h.eIDs {
		if keep[visit[i]] < 0 {
			ekeep[i] = -1
			delete(h.eventIdx, id)
			continue
		}
		visit[i] = keep[visit[i]]
		ekeep[i] = n
		h.eventIdx[id] = n
		n++
	}
	h.eIDs = compact(h.eIDs, ekeep)
	h.eTS = compact(h.eTS, ekeep)
	h.money = compact(h.money, ekeep)
	for name, c := range h.eInt {
		h.eInt[name] = compact(c, ekeep)
	}
}

// compact keeps the values whose keep isn't negative, in place.
func compact[T any](vals []T, keep []int32) []T {
	n := 0
	for i, k := range keep {
		if k >= 0 {
			vals[n] = vals[i]
			n++
		}
	}
	return vals[:n]
}

// segData returns what queries read: a copy, as the columns change in
// place. It is made once per change.
func (h *hotSite) segData() *segData {
	if h.snap != nil {
		return h.snap
	}
	sd := newSegData(len(h.vIDs), len(h.eIDs), nil)
	sd.times["v.start"] = append([]int64(nil), h.vStart...)
	for name, c := range h.vInt {
		sd.ints[name] = append([]int32(nil), c...)
	}
	// Events are in time order, as in a segment: funnels follow it. They
	// arrive about in order, so this rarely sorts.
	order := h.eventOrder()
	sd.times["e.ts"] = pick(h.eTS, order)
	sd.money = pick(h.money, order)
	for name, c := range h.eInt {
		sd.ints[name] = pick(c, order)
	}
	for _, name := range append(hotVisitInts, hotEventInts...) {
		if sd.ints[name] == nil { // no rows yet
			sd.ints[name] = []int32{}
		}
	}
	for name, d := range h.dicts {
		// Dictionaries only grow: the copy is the list so far.
		sd.dicts[name] = d.list[:len(d.list):len(d.list)]
	}
	for _, col := range append(prefixed("v.", visitStrCols[:]), "e.name", "e.path", "e.props") {
		if name := dictOf(col); sd.dicts[name] == nil {
			sd.dicts[name] = []string{}
		}
	}
	sd.size = 0
	h.snap = sd
	return sd
}

// eventOrder returns the events' indexes in the order of their time and
// row, nil if they are in that order.
func (h *hotSite) eventOrder() []int32 {
	before := func(i, j int32) bool {
		return h.eTS[i] < h.eTS[j] || h.eTS[i] == h.eTS[j] && h.eIDs[i] < h.eIDs[j]
	}
	sorted := true
	for i := 1; i < len(h.eIDs) && sorted; i++ {
		sorted = !before(int32(i), int32(i-1))
	}
	if sorted {
		return nil
	}
	order := make([]int32, len(h.eIDs))
	for i := range order {
		order[i] = int32(i)
	}
	sort.Slice(order, func(a, b int) bool { return before(order[a], order[b]) })
	return order
}

// pick copies vals in order, or as they are for a nil order.
func pick[T any](vals []T, order []int32) []T {
	if order == nil {
		return append([]T(nil), vals...)
	}
	out := make([]T, len(order))
	for i, j := range order {
		out[i] = vals[j]
	}
	return out
}

// hotQuery is what a query's snapshot holds of the copy.
type hotQuery struct {
	tx       *sql.Tx
	conn     *sql.Conn
	siteID   int64
	from     int64    // visits from here on are in sd, earlier ones in SQL
	eventsTo int64    // the events of the earlier ones are before this
	sd       *segData // nil: the site has no visits in the window
}

// hotNow is the clock of the window; tests set it.
var hotNow = time.Now

// beginSnapshot starts a query's read transaction and syncs the site's
// copy to it.
func (s *Store) beginSnapshot(ctx context.Context, siteID int64) (*hotQuery, error) {
	conn, err := s.sdb.Conn(ctx) // not rdb: see Store
	if err != nil {
		return nil, err
	}
	hq := &hotQuery{conn: conn, siteID: siteID, from: math.MaxInt64, eventsTo: math.MaxInt64}
	fail := func(err error) (*hotQuery, error) {
		if hq.tx != nil {
			hq.tx.Rollback()
		}
		conn.Close()
		return nil, err
	}
	h := s.hot
	if s.noHot {
		if hq.tx, err = conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}); err != nil {
			return fail(err)
		}
		return hq, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	h.commit.Lock()
	hq.tx, err = conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	var one int
	if err == nil {
		// BEGIN is deferred: the snapshot is taken by the first read.
		err = hq.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sites`).Scan(&one)
	}
	site := h.sites[siteID]
	dirty := h.dirty[siteID]
	stale := h.stale[siteID]
	if err == nil {
		h.dirty[siteID], h.stale[siteID] = map[int64]bool{}, false
	}
	h.commit.Unlock()
	if err != nil {
		return fail(err)
	}

	if site == nil || stale {
		from := localMidnight(hotNow().Add(-hotSpan).In(h.loc)).Unix()
		if site != nil {
			from = site.from
		}
		visits, events, err := loadVisits(ctx, hq.tx, `s.site_id = ? AND s.started_at >= ?`, siteID, from)
		if err != nil {
			h.dropLocked(siteID)
			return fail(err)
		}
		site = newHotSite(from)
		site.put(visits, events)
		h.sites[siteID] = site
	} else if len(dirty) > 0 {
		if err := site.reload(ctx, hq.tx, siteID, dirty); err != nil {
			h.dropLocked(siteID)
			return fail(err)
		}
	}
	hq.from = site.from
	// Events of visits that started before the window are no later than
	// those visits' last activity: SQL reads only up to there.
	var last sql.NullInt64
	if err := hq.tx.QueryRowContext(ctx, `SELECT MAX(last_seen) FROM sessions WHERE site_id = ? AND started_at < ?`,
		siteID, site.from).Scan(&last); err != nil {
		return fail(err)
	}
	hq.eventsTo = math.MinInt64
	if last.Valid {
		hq.eventsTo = last.Int64 + 1
	}
	if len(site.vIDs) > 0 {
		hq.sd = site.segData()
	}
	return hq, nil
}

// dropLocked forgets a site's copy, after a failed sync: the next query
// loads it again.
func (h *hotStore) dropLocked(siteID int64) {
	h.commit.Lock()
	defer h.commit.Unlock()
	delete(h.sites, siteID)
	delete(h.dirty, siteID)
	delete(h.stale, siteID)
}

// reload reads the changed visits again. Visits that are no longer rows
// (archived or deleted) leave the copy.
func (h *hotSite) reload(ctx context.Context, q queryer, siteID int64, ids map[int64]bool) error {
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
	for len(list) > 0 {
		chunk := list[:min(len(list), 500)]
		list = list[len(chunk):]
		in := make([]string, len(chunk))
		for i, id := range chunk {
			in[i] = strconv.FormatInt(id, 10)
		}
		visits, events, err := loadVisits(ctx, q, fmt.Sprintf(`s.site_id = ? AND s.started_at >= ? AND s.id IN (%s)`, strings.Join(in, ",")), siteID, h.from)
		if err != nil {
			return err
		}
		gone := map[int64]bool{}
		for _, id := range chunk {
			gone[id] = true
		}
		for _, v := range visits {
			delete(gone, v.id)
		}
		for id := range gone {
			if _, ok := h.visitIdx[id]; !ok {
				delete(gone, id)
			}
		}
		h.remove(gone)
		h.put(visits, events)
	}
	return nil
}

// archived drops archived visits from the copy. The caller holds mu, so
// no query starts between the commit and this.
func (h *hotStore) archived(siteID int64, visits []segVisit) {
	site := h.sites[siteID]
	if site == nil {
		return
	}
	ids := map[int64]bool{}
	for _, v := range visits {
		if _, ok := site.visitIdx[v.id]; ok {
			ids[v.id] = true
		}
	}
	site.remove(ids)
}

// SetTimezone sets where days begin for the visitor hashes, BONESTATS_TZ.
// Call it before the first query; Archive sets it too.
func (s *Store) SetTimezone(loc *time.Location) {
	s.hot.mu.Lock()
	defer s.hot.mu.Unlock()
	if s.hot.loc.String() != loc.String() {
		s.hot.loc = loc
		clear(s.hot.sites) // reload from the new midnight
		s.hot.commit.Lock()
		clear(s.hot.dirty)
		clear(s.hot.stale)
		s.hot.commit.Unlock()
	}
}
