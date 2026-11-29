// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yi00it/bonestats/store"
)

// lockDB takes the database's write lock from another connection, as a
// bonestats import or a backup in another process would. unlock releases it.
func lockDB(t *testing.T, path string) (unlock func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	return func() {
		conn.ExecContext(context.Background(), `COMMIT`)
		conn.Close()
		db.Close()
	}
}

func queueSite(t *testing.T) (*store.Store, store.Site, *Collector, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.AddSite(context.Background(), "example.com")
	site, _ := st.SiteByDomain(context.Background(), "example.com")
	geo, _ := OpenGeo("")
	return st, site, &Collector{Store: st, Geo: geo, Location: time.UTC}, path
}

// send posts a beacon and returns how long the handler took.
func send(c *Collector, body string) time.Duration {
	r := httptest.NewRequest("POST", "/api/event", strings.NewReader(body))
	r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Gecko/20100101 Firefox/131.0")
	r.RemoteAddr = "203.0.113.9:5000"
	start := time.Now()
	c.ServeHTTP(httptest.NewRecorder(), r)
	return time.Since(start)
}

func pageviews(t *testing.T, st *store.Store, site store.Site) int64 {
	t.Helper()
	now := time.Now()
	sum, err := st.Summary(context.Background(), store.Query{SiteID: site.ID, From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return sum.Pageviews
}

const visible = `{"d":"example.com","n":"leave","p":"/","et":5000}` // makes the visit count

// A database locked for longer than SQLite waits (busy_timeout) delays
// beacons, but loses none, and the handler answers at once all the same.
func TestBeaconWaitsOutLockedDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("holds the database lock for 6 seconds")
	}
	st, site, c, path := queueSite(t)
	unlock := lockDB(t, path)
	for _, body := range []string{`{"d":"example.com","n":"pageview","p":"/","w":1200}`, visible} {
		if d := send(c, body); d > time.Second {
			t.Errorf("handler took %v while the database was locked", d)
		}
	}
	time.Sleep(6 * time.Second) // past the 5 s busy_timeout: the first attempt fails
	unlock()
	c.Flush()
	if n := pageviews(t, st, site); n != 1 {
		t.Errorf("pageviews = %d, want 1", n)
	}
}

// Shutting down stores every beacon still in the queue, in order.
func TestCloseStoresQueuedBeacons(t *testing.T) {
	st, site, c, path := queueSite(t)
	unlock := lockDB(t, path)
	for i := range 50 {
		send(c, fmt.Sprintf(`{"d":"example.com","n":"pageview","p":"/p%d","w":1200}`, i))
	}
	send(c, `{"d":"example.com","n":"leave","p":"/p49","et":5000}`) // makes the visit count
	time.AfterFunc(500*time.Millisecond, unlock)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := pageviews(t, st, site); n != 50 {
		t.Errorf("pageviews = %d, want 50", n)
	}
	if send(c, `{"d":"example.com","n":"pageview","p":"/late","w":1200}`) > time.Second {
		t.Error("a beacon after Close waited")
	}
}

// When the queue is full, a beacon waits for room, and only then is
// dropped.
func TestFullQueueDrops(t *testing.T) {
	defer func(d time.Duration) { enqueueWait = d }(enqueueWait)
	enqueueWait = 50 * time.Millisecond
	_, _, c, path := queueSite(t)
	c.QueueSize = 1
	unlock := lockDB(t, path)
	defer unlock()

	j := job{at: time.Now(), p: payload{Domain: "example.com", Name: "pageview", Path: "/"}}
	if !c.enqueue(j) {
		t.Fatal("first beacon dropped")
	}
	// The writer takes the first beacon and waits for the lock; the second
	// fills the queue.
	deadline := time.Now().Add(2 * time.Second)
	for len(c.queue) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !c.enqueue(j) {
		t.Fatal("second beacon dropped")
	}
	start := time.Now()
	if c.enqueue(j) {
		t.Fatal("third beacon queued in a full queue")
	}
	if d := time.Since(start); d < enqueueWait {
		t.Errorf("dropped after %v, before waiting %v", d, enqueueWait)
	}
}

// A beacon that waited in the queue across midnight belongs to the day that
// ended. Storing it must not replace today's salt, or every visitor of the
// day would be counted twice.
func TestQueuedAcrossMidnightKeepsTodaysSalt(t *testing.T) {
	st, _, c, _ := queueSite(t)
	ctx := context.Background()
	midnight := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	before, after := midnight.Add(-10*time.Second), midnight.Add(time.Minute)

	yesterday, _, err := c.dailySalt(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	today, _, err := c.dailySalt(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	late, _, err := c.dailySalt(ctx, before) // stored after midnight
	if err != nil {
		t.Fatal(err)
	}
	if string(late) != string(yesterday) {
		t.Error("a late beacon of yesterday didn't get yesterday's salt")
	}
	again, _, _ := c.dailySalt(ctx, after.Add(time.Minute))
	if string(again) != string(today) {
		t.Error("today's salt changed after a late beacon")
	}
	if stored, _ := st.DailySalt(ctx, "2026-03-02"); string(stored) != string(today) {
		t.Error("the store lost today's salt")
	}

	// Once yesterday's salt is gone, a late beacon counts under today's.
	c.RotateSalt(ctx, midnight.Add(store.SessionTimeout+time.Minute))
	if late, _, _ := c.dailySalt(ctx, before); string(late) != string(today) {
		t.Error("a beacon of yesterday after its salt was dropped didn't get today's")
	}
}
