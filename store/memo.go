// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// A segment never changes, so what a query computes from one is the same
// every time: the memo keeps those results, by segment and query, for the
// segments a query reads whole. A dashboard asks the same thirty questions
// on every load and every refresh; with the memo each day is answered
// once, and only today (in memory) and the days a range cuts are scanned
// again. The results are small next to the columns: totals, or a row per
// label.

// MemoSize is how many bytes of results the memo keeps.
var MemoSize int64 = 128 << 20

// memoHold is how long a result stays once used. A dashboard reads the
// same days in the same order on every load: when they don't all fit, a
// plain LRU would drop each just before it is needed again. Results used
// recently stay, and newer ones aren't kept until they are idle.
const memoHold = time.Minute

type memoKey struct {
	seg int64
	key string
}

type memoEntry struct {
	k    memoKey
	v    any
	size int64
	used time.Time
}

type memoCache struct {
	mu    sync.Mutex
	max   int64
	size  int64
	lru   *list.List // of *memoEntry, most recent first
	byKey map[memoKey]*list.Element
}

func newMemoCache(max int64) *memoCache {
	return &memoCache{max: max, lru: list.New(), byKey: map[memoKey]*list.Element{}}
}

func (m *memoCache) get(k memoKey) (any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.byKey[k]; ok {
		m.lru.MoveToFront(el)
		e := el.Value.(*memoEntry)
		e.used = time.Now()
		return e.v, true
	}
	return nil, false
}

func (m *memoCache) put(k memoKey, v any, size int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byKey[k]; ok || size > m.max/4 {
		return
	}
	now := time.Now()
	for m.size+size > m.max {
		el := m.lru.Back()
		e := el.Value.(*memoEntry)
		if now.Sub(e.used) < memoHold {
			return // everything kept is in use
		}
		m.lru.Remove(el)
		delete(m.byKey, e.k)
		m.size -= e.size
	}
	m.byKey[k] = m.lru.PushFront(&memoEntry{k, v, size, now})
	m.size += size
}

// memoQuery is what a segment's result depends on besides the segment: the
// question (key), the scope, the filters and the goals they name. JSON
// keeps it unambiguous.
func memoQuery(q Query, eventScope bool, key string) string {
	b, _ := json.Marshal(struct {
		K string
		E bool
		F []Filter
		G []Goal
	}{key, eventScope, q.Filters, q.Goals})
	return string(b)
}

// memoEach computes part on each segment of the query and passes it to
// merge, which must not change it. The result of a segment the query
// reads whole comes from the memo when it is there, without reading the
// segment. An empty key memoizes nothing.
func memoEach[P any](s *Store, ctx context.Context, q Query, eventScope bool, key string,
	part func(sc *scan) (P, error), merge func(P), size func(P) int64) error {
	parts, err := s.coldParts(ctx, q)
	if err != nil {
		return err
	}
	defer s.cache.trim()
	w := walk(ctx, parts)
	defer w.leave()
	from, to := q.From.Unix(), q.To.Unix()
	mq := ""
	if key != "" {
		mq = memoQuery(q, eventScope, key)
	}
	for _, p := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		var k memoKey
		whole := mq != "" && p.id != 0 && from <= p.first && p.last < to
		if whole {
			k = memoKey{p.id, mq}
			if v, ok := s.memo.get(k); ok {
				merge(v.(P))
				w.passed(p)
				continue
			}
		}
		sd, err := w.data(ctx, s, p)
		if err != nil {
			return err
		}
		sc, err := q.scan(sd, eventScope)
		if err != nil {
			return err
		}
		v, err := part(sc)
		if err != nil {
			return err
		}
		if whole {
			s.memo.put(k, v, size(v)+int64(len(mq))+64)
		}
		merge(v)
		w.passed(p)
	}
	return nil
}

// labeled is a breakdown row of one segment.
type labeled struct {
	label string
	r     rowAgg
}

// packedRows are a segment's breakdown rows packed for the memo: one
// string of labels, the counts as arrays, the sums only when some row has
// them. A row costs about 20 bytes plus its label, a fifth of []labeled.
type packedRows struct {
	text     string   // the labels one after another
	ends     []uint32 // where each label ends in text
	hints    string   // the same for hints, if any row has one
	hintEnds []uint32
	visitors []int64
	count    []int64
	sums     []float64 // timeSum, timeN, scrollSum, scrollN, revenue per row, or nil
}

func pack(rows []labeled) packedRows {
	var p packedRows
	var text, hints []byte
	withHints, withSums := false, false
	for i := range rows {
		r := &rows[i].r
		withHints = withHints || r.hint != ""
		withSums = withSums || r.timeSum != 0 || r.timeN != 0 || r.scrollSum != 0 || r.scrollN != 0 || r.revenue != 0
	}
	p.ends = make([]uint32, len(rows))
	p.visitors = make([]int64, len(rows))
	p.count = make([]int64, len(rows))
	if withHints {
		p.hintEnds = make([]uint32, len(rows))
	}
	if withSums {
		p.sums = make([]float64, 0, 5*len(rows))
	}
	for i := range rows {
		r := &rows[i].r
		text = append(text, rows[i].label...)
		p.ends[i] = uint32(len(text))
		if withHints {
			hints = append(hints, r.hint...)
			p.hintEnds[i] = uint32(len(hints))
		}
		p.visitors[i], p.count[i] = r.visitors, r.count
		if withSums {
			p.sums = append(p.sums, r.timeSum, r.timeN, r.scrollSum, r.scrollN, r.revenue)
		}
	}
	p.text, p.hints = string(text), string(hints)
	return p
}

func labeledSize(p packedRows) int64 {
	return int64(160 + len(p.text) + len(p.hints) + 4*len(p.ends) + 4*len(p.hintEnds) + 16*len(p.visitors) + 8*len(p.sums))
}

// mergeLabeled adds packed rows to out, by label.
func mergeLabeled(out map[string]*rowAgg) func(packedRows) {
	return func(p packedRows) {
		start, hstart := uint32(0), uint32(0)
		for i, end := range p.ends {
			r := rowAgg{visitors: p.visitors[i], count: p.count[i]}
			if p.hintEnds != nil {
				r.hint = p.hints[hstart:p.hintEnds[i]]
				hstart = p.hintEnds[i]
			}
			if p.sums != nil {
				s := p.sums[5*i : 5*i+5]
				r.timeSum, r.timeN, r.scrollSum, r.scrollN, r.revenue = s[0], s[1], s[2], s[3], s[4]
			}
			label := p.text[start:end]
			start = end
			if a, ok := out[label]; ok {
				a.add(&r)
			} else {
				out[strings.Clone(label)] = &r // not a slice of the memo's text
			}
		}
	}
}

// MemoStats describes the memo, for measuring.
func (s *Store) MemoStats() string {
	s.memo.mu.Lock()
	defer s.memo.mu.Unlock()
	return fmt.Sprintf("memo: %d results, %d MB of %d", s.memo.lru.Len(), s.memo.size>>20, s.memo.max>>20)
}
