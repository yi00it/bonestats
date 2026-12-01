// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"time"
)

// Some bots run the tracking script and wait long enough to pass
// MinEngaged. Those seen so far send no referrer, look at one page and come
// in bursts: one browser build, rotated through proxies in several countries
// within minutes. People who share a browser build and screen size are
// common within one country, but a handful from different countries that
// all arrive with no referrer at once are not. A burst's visits are marked
// as bots and stop counting.
const (
	burstWindow    = 30 * time.Minute
	burstVisits    = 3 // visits in the burst, the new one included
	burstCountries = 2 // different countries among them
)

// burstMatch is the condition for visits that can be part of a burst with
// the visit ?1 (bound as its id).
const burstMatch = `s.site_id = o.site_id AND s.import_id IS NULL
	AND s.started_at BETWEEN o.started_at - ?2 AND o.started_at + ?2
	AND (s.human = 1 OR s.bot = 1) AND s.channel = 'Direct' AND s.pageviews <= 1
	AND s.browser_version = o.browser_version AND s.os_version = o.os_version AND s.screen = o.screen`

// markBurst checks whether the visit that just started to count belongs to
// a burst of bots. If so it marks every visit of the burst and returns their
// ids, else it returns nil.
func markBurst(ctx context.Context, tx *sql.Tx, siteID, id int64) ([]int64, error) {
	win := int64(burstWindow.Seconds())
	var visits, countries int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT NULLIF(s.country, ''))
		FROM sessions o JOIN sessions s ON `+burstMatch+`
		WHERE o.id = ?1 AND o.site_id = ?3 AND o.channel = 'Direct' AND o.pageviews <= 1
			AND o.browser_version != '' AND o.screen != ''`, id, win, siteID).Scan(&visits, &countries)
	if err != nil || visits < burstVisits || countries < burstCountries {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		UPDATE sessions SET human = 0, bot = 1 WHERE id IN (
			SELECT s.id FROM sessions o JOIN sessions s ON `+burstMatch+` WHERE o.id = ?1)
		RETURNING id`, id, win)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		ids = append(ids, v)
	}
	return ids, rows.Err()
}
