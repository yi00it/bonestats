// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yi00it/bonestats/store"
)

// Warming runs the default dashboard's queries over archived days, so
// their results are kept for the first load.
func TestWarm(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.AddSite(ctx, "w.example")
	site, _ := st.SiteByDomain(ctx, "w.example")
	st.AddGoal(ctx, store.Goal{SiteID: site.ID, PagePath: "/a"})
	goals, _ := st.Goals(ctx, site.ID)
	st.AddFunnel(ctx, store.Funnel{SiteID: site.ID, Name: "f", Steps: []int64{goals[0].ID, goals[0].ID}})
	loc := time.UTC
	start := time.Now().In(loc).Truncate(24*time.Hour).AddDate(0, 0, -10)
	for d := range 10 {
		at := start.AddDate(0, 0, d).Add(9 * time.Hour)
		for v := range 5 {
			e := store.Event{SiteID: site.ID, Time: at.Add(time.Duration(v) * time.Minute), Visitor: int64(d*100 + v), Name: "pageview", Path: "/a"}
			if err := st.RecordEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
			ms := int64(20000)
			if _, err := st.RecordLeave(ctx, store.Leave{SiteID: site.ID, Visitor: e.Visitor, Time: e.Time, Path: "/a", Engaged: &ms}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := st.Archive(ctx, time.Now(), loc); err != nil {
		t.Fatal(err)
	}
	if err := Warm(ctx, st, loc); err != nil {
		t.Fatal(err)
	}
	if stats := st.MemoStats(); strings.HasPrefix(stats, "memo: 0 ") {
		t.Errorf("nothing kept: %s", stats)
	}
}
