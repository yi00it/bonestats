// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestBurstOfBotsStopsCounting(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddSite(ctx, "example.com")
	site, _ := s.SiteByDomain(ctx, "example.com")
	start := time.Now().Add(-2 * time.Hour)
	bot := Visit{Channel: "Direct", Browser: "Chrome", BrowserVersion: "Chrome 144", OS: "iOS", OSVersion: "iOS 26", Screen: "< 576px"}
	in := func(country string) Visit { v := bot; v.Country = country; return v }

	var visitor int64
	visit := func(at time.Duration, v Visit, path string) (int64, bool) {
		t.Helper()
		visitor++
		now := start.Add(at)
		if err := s.RecordEvent(ctx, Event{SiteID: site.ID, Time: now, Visitor: visitor, Name: "pageview", Path: path, Visit: v}); err != nil {
			t.Fatal(err)
		}
		ms := int64(1500)
		human, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: visitor, Time: now, Path: path, Engaged: &ms})
		if err != nil {
			t.Fatal(err)
		}
		return visitor, human
	}
	visitors := func() int64 {
		t.Helper()
		sum, err := s.Summary(ctx, Query{SiteID: site.ID, From: start.Add(-time.Hour), To: time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return sum.Visitors
	}

	// One build, one screen, three countries, within 19 minutes.
	visit(0, in("US"), "/tv")
	visit(9*time.Minute, in("US"), "/tv")
	if n := visitors(); n != 2 {
		t.Fatalf("visitors = %d before the burst, want 2", n)
	}
	first := visitor - 1
	if _, human := visit(14*time.Minute, in("CO"), "/tv"); human {
		t.Error("the third visit of the burst counts")
	}
	if n := visitors(); n != 0 {
		t.Errorf("visitors = %d after the burst, want 0", n)
	}
	// One more of the same build joins the burst.
	if _, human := visit(19*time.Minute, in("CA"), "/other"); human {
		t.Error("a visit that joins the burst counts")
	}
	// A marked visit stays marked when it reports more time.
	ms := int64(60000)
	if human, err := s.RecordLeave(ctx, Leave{SiteID: site.ID, Visitor: first, Time: start.Add(time.Minute), Path: "/tv", Engaged: &ms}); err != nil || human {
		t.Errorf("RecordLeave of a marked visit = %v, %v; want false", human, err)
	}

	// Not bursts: people in one country with the same phone, a visit of the
	// bots' build with a referrer, and the bots' build an hour later.
	iphone := Visit{Channel: "Direct", Browser: "Safari", BrowserVersion: "Safari 27", OS: "iOS", OSVersion: "iOS 27", Screen: "< 576px", Country: "TR"}
	visit(2*time.Minute, iphone, "/a")
	visit(3*time.Minute, iphone, "/b")
	visit(4*time.Minute, iphone, "/c")
	google := in("DE")
	google.Referrer, google.Channel = "Google", "Organic Search"
	visit(5*time.Minute, google, "/d")
	visit(90*time.Minute, in("NL"), "/e")
	if n := visitors(); n != 5 {
		t.Errorf("visitors = %d, want the 5 that are not in a burst", n)
	}
}
