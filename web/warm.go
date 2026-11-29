// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yi00it/bonestats/store"
)

// Warm runs the queries of every site's default dashboard (the last 30
// days, compared with the 30 before) so their results for archived days
// are in the store's memo before anyone opens it: after a restart the
// first load would otherwise scan every day. The memo goes by query, not
// by range, so the same results serve the other ranges over those days.
// The queries run at once, in a pass. Run it in the background; later
// runs only compute the days archived since.
func Warm(ctx context.Context, st *store.Store, loc *time.Location) error {
	sites, err := st.Sites(ctx)
	if err != nil {
		return err
	}
	now := time.Now().In(loc)
	for _, site := range sites {
		if err := warmSite(ctx, st, site, now); err != nil {
			return err
		}
	}
	return nil
}

func warmSite(ctx context.Context, st *store.Store, site store.Site, now time.Time) error {
	goals, err := st.Goals(ctx, site.ID)
	if err != nil {
		return err
	}
	funnels, err := st.Funnels(ctx, site.ID)
	if err != nil {
		return err
	}
	ctx, done, err := st.WithPass(ctx, site.ID) // the queries read each day once
	if err != nil {
		return err
	}
	defer done()
	from, to, _ := window("30d", "", "", now, now)
	q := store.Query{SiteID: site.ID, From: from, To: to, Location: now.Location(), Goals: goals}
	pq := q
	pq.From, pq.To, _, _ = previous("", from, to)
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	try := func(f func() error) {
		wg.Go(func() {
			if err := f(); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	ignore := func(_ any, err error) error { return err }
	try(func() error { return ignore(st.Summary(ctx, q)) })
	try(func() error { return ignore(st.Summary(ctx, pq)) })
	try(func() error { return ignore(st.Timeseries(ctx, q, interval(from, to))) })
	try(func() error { return ignore(st.Timeseries(ctx, pq, interval(from, to))) })
	for _, d := range store.Dimensions {
		if d.Key != "goal" {
			try(func() error { return ignore(st.Breakdown(ctx, q, d.Key, 10)) })
		}
	}
	try(func() error { return ignore(st.GoalStats(ctx, q)) })
	try(func() error { return ignore(st.CustomEvents(ctx, q, 20)) })
	try(func() error {
		keys, err := st.PropKeys(ctx, q)
		if err != nil || len(keys) == 0 {
			return err
		}
		return ignore(st.PropValues(ctx, q, keys[0], 15))
	})
	for _, f := range funnels {
		try(func() error { return ignore(st.FunnelStats(ctx, q, f)) })
	}
	try(func() error { return ignore(st.VitalsSummary(ctx, q)) })
	try(func() error { return ignore(st.VitalsByPage(ctx, q, 10)) })
	wg.Wait()
	return errors.Join(errs...)
}
