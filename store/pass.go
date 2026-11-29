// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"runtime"
	"sync"
)

// A dashboard runs some thirty queries over the same days. Run at once but
// each on its own, they drift apart: the fast ones reach the end of the
// month while the slow ones are still at its start, and a busy month
// doesn't fit in the cache, so the days the slow ones still need are
// dropped and read again, about seven times each on a site of 100,000
// visits a day. A pass makes queries that share a context go through the
// days together: a day is read once, every query of the pass that needs it
// takes it from there, and once they are all done with it, it is let go
// to make room for the next. Queries wait rather than read ahead of the
// others, so the pass holds only a few days at a time, whatever the range.

// WithPass returns a context whose queries of a site, run at the same time,
// read the archived days together. They also share one snapshot of the
// database, which done ends: each query would otherwise hold a connection
// of the read pool throughout, and only as many as it has would run at
// once.
func (s *Store) WithPass(ctx context.Context, siteID int64) (_ context.Context, done func(), err error) {
	hq, err := s.beginSnapshot(ctx, siteID)
	if err != nil {
		return ctx, nil, err
	}
	p := &pass{
		days:    map[int64]*passDay{},
		walks:   map[*passWalk]struct{}{},
		gone:    map[int64]bool{},
		changed: make(chan struct{}),
		max:     max(2, min(runtime.GOMAXPROCS(0), 4)),
	}
	ctx = context.WithValue(context.WithValue(ctx, snapshotKey{}, hq), passKey{}, p)
	return ctx, func() {
		hq.tx.Rollback()
		hq.conn.Close()
	}, nil
}

type passKey struct{}

type pass struct {
	mu      sync.Mutex
	days    map[int64]*passDay // by segment: those a walk of the pass still needs
	walks   map[*passWalk]struct{}
	gone    map[int64]bool // days read and let go
	loaded  int            // days read or being read, needed or idle
	max     int            // days read ahead of the slowest walk
	changed chan struct{}  // closed, and replaced, when a walk moves on
}

type passDay struct {
	first int64
	need  int           // walks that haven't passed it yet; 0 = idle
	ready chan struct{} // once it is being read; closed when read
	sd    *segData
	err   error
}

// passWalk is one query's way through its segments.
type passWalk struct {
	p     *pass
	parts []coldPart // the segments, oldest first
	next  int
}

// walk joins a pass, if ctx has one, with the segments among parts. A
// walk that starts late, as one that needs another's result first, reads
// the days the pass has let go on its own: they would hold up the others,
// which already passed them.
func walk(ctx context.Context, parts []coldPart) *passWalk {
	p, _ := ctx.Value(passKey{}).(*pass)
	if p == nil {
		return nil
	}
	w := &passWalk{p: p}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, part := range parts {
		if part.sd == nil && !p.gone[part.id] {
			w.parts = append(w.parts, part)
		}
	}
	for _, part := range w.parts {
		d := p.days[part.id]
		if d == nil {
			d = &passDay{first: part.first}
			p.days[part.id] = d
		}
		d.need++
	}
	p.walks[w] = struct{}{}
	return w
}

// data returns a segment's columns. It waits while the pass holds as many
// days as it may, unless no walk is further behind than this one.
func (w *passWalk) data(ctx context.Context, s *Store, part coldPart) (*segData, error) {
	if !w.joined(part) {
		return part.data(ctx, s)
	}
	p := w.p
	for {
		p.mu.Lock()
		d := p.days[part.id]
		if d.ready != nil {
			p.mu.Unlock()
			select {
			case <-d.ready:
				return d.sd, d.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if p.loaded >= p.max {
			p.letGo()
		}
		if p.loaded < p.max || w.behind() {
			d.ready = make(chan struct{})
			p.loaded++
			p.mu.Unlock()
			d.sd, d.err = part.data(ctx, s)
			close(d.ready)
			return d.sd, d.err
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// joined tells whether part is the walk's next segment in the pass.
func (w *passWalk) joined(part coldPart) bool {
	return w != nil && w.next < len(w.parts) && w.parts[w.next].id == part.id
}

// behind tells whether no walk of the pass has an older segment ahead of
// it. Called with p.mu held.
func (w *passWalk) behind() bool {
	first := w.parts[w.next].first
	for v := range w.p.walks {
		if v.next < len(v.parts) && v.parts[v.next].first < first {
			return false
		}
	}
	return true
}

// passed tells the pass the walk is done with a part.
func (w *passWalk) passed(part coldPart) {
	if !w.joined(part) {
		return
	}
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	w.release(part.id)
	w.next++
	w.p.wake()
}

// leave lets go of the segments the walk hasn't passed, as when it failed.
func (w *passWalk) leave() {
	if w == nil {
		return
	}
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	for ; w.next < len(w.parts); w.next++ {
		w.release(w.parts[w.next].id)
	}
	delete(w.p.walks, w)
	w.p.wake()
}

// release drops a walk's need of a day. A day read stays, idle, until
// the pass needs room: queries start one after another, and those just
// behind still find it. Called with p.mu held.
func (w *passWalk) release(id int64) {
	d := w.p.days[id]
	if d.need--; d.need == 0 && d.ready == nil {
		delete(w.p.days, id)
	}
}

// letGo drops the oldest idle day that is read. Called with p.mu held.
func (p *pass) letGo() {
	var oldest int64
	var od *passDay
	for id, d := range p.days {
		if d.need > 0 || d.ready == nil {
			continue
		}
		select {
		case <-d.ready:
		default:
			continue // still being read
		}
		if od == nil || d.first < od.first {
			oldest, od = id, d
		}
	}
	if od != nil {
		delete(p.days, oldest)
		p.gone[oldest] = true
		p.loaded--
	}
}

func (p *pass) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// together runs fns at once and returns their errors. Queries that walk
// the days more than once start the walks together, so that in a pass they
// share the days rather than each reading the month again.
func together(fns ...func() error) error {
	errs := make([]error, len(fns))
	var wg sync.WaitGroup
	for i, f := range fns {
		wg.Go(func() { errs[i] = f() })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
