// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"time"

	"github.com/yi00it/bonestats/store"
)

// Warm runs the queries of every site's default dashboard (the last 30
// days, compared with the 30 before) so their results for archived days
// are in the store's memo before anyone opens it: after a restart the
// first load would otherwise scan every day. The memo goes by query, not
// by range, so the same results serve the other ranges over those days.
// Run it in the background; later runs only compute the days archived
// since.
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
	from, to, _ := window("30d", "", "", now, now)
	q := store.Query{SiteID: site.ID, From: from, To: to, Location: now.Location(), Goals: goals}
	pq := q
	pq.From, pq.To, _, _ = previous("", from, to)
	var errs []error
	try := func(_ any, err error) { errs = append(errs, err) }
	try(st.Summary(ctx, q))
	try(st.Summary(ctx, pq))
	try(st.Timeseries(ctx, q, interval(from, to)))
	try(st.Timeseries(ctx, pq, interval(from, to)))
	for _, d := range store.Dimensions {
		if d.Key != "goal" {
			try(st.Breakdown(ctx, q, d.Key, 10))
		}
	}
	try(st.GoalStats(ctx, q))
	try(st.CustomEvents(ctx, q, 20))
	keys, err := st.PropKeys(ctx, q)
	try(keys, err)
	if len(keys) > 0 {
		try(st.PropValues(ctx, q, keys[0], 15))
	}
	for _, f := range funnels {
		try(st.FunnelStats(ctx, q, f))
	}
	try(st.VitalsSummary(ctx, q))
	try(st.VitalsByPage(ctx, q, 10))
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
