package rtapi

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	trackerDHT   = 3 // the t.type of DHT, which is not told that a torrent stops
	eventStopped = 3 // the t.latest_event of a tracker that is, or was, told so
)

// toldWait is how long DeleteMetadata waits for trackers to be told, and
// toldPause how long before it looks for the first time. rTorrent tells them in
// other threads, so right after d.stop it may not have begun.
var toldWait, toldPause = 5 * time.Second, 100 * time.Millisecond

// DeleteMetadata removes torrents from rTorrent, which leaves their data where
// it is.
//
// It stops them first, and waits up to 5 seconds for rTorrent to tell their
// trackers. That is how trackers learn what was uploaded since the announcement
// before it, and rTorrent 0.16 drops it for a torrent that is removed while it
// runs. Up to 0.16.18, that can even make it crash. Torrents that it refuses to
// remove run on, but some may be left stopped when it does not answer.
func (r *Rtorrent) DeleteMetadata(ts ...*Torrent) error {
	return r.DeleteMetadataContext(context.Background(), ts...)
}

// DeleteMetadataContext is DeleteMetadata with a context.
func (r *Rtorrent) DeleteMetadataContext(ctx context.Context, ts ...*Torrent) error {
	hashes, err := torrentHashes(ts)
	if err != nil || len(hashes) == 0 {
		return err
	}
	ran, err := r.stopAndTell(ctx, hashes)
	if err != nil {
		return &BatchError{Err: fmt.Errorf("rtapi: d.stop: %w", err), Failed: make(map[string]error), Unconfirmed: hashes}
	}
	err = r.change(ctx, ts, newCall("d.erase"))
	var batch *BatchError
	if errors.As(err, &batch) {
		var refused []*Torrent
		for _, hash := range ran {
			if why := batch.Failed[hash]; why != nil && !errors.Is(why, ErrNotFound) {
				refused = append(refused, &Torrent{Hash: hash})
			}
		}
		_ = r.change(ctx, refused, newCall("d.start")) // err says what went wrong
	}
	return err
}

// stopAndTell stops torrents, and waits until rTorrent has told the trackers of
// those that ran, which it returns, or for toldWait. It fails only when rTorrent
// does not answer: a torrent that cannot be stopped is one that is gone.
func (r *Rtorrent) stopAndTell(ctx context.Context, hashes []string) (ran []string, err error) {
	const each = 3
	calls := make([]methodCall, 0, each*len(hashes))
	for _, hash := range hashes {
		calls = append(calls, newCall("d.is_active", hash), trackersOf(hash), newCall("d.stop", hash))
	}
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return nil, err
	}
	var telling []string
	for i, hash := range hashes {
		if answers[each*i].number() == 0 {
			continue
		}
		ran = append(ran, hash)
		if answers[each*i+1].untold() {
			telling = append(telling, hash)
		}
	}

	waiting, cancel := context.WithTimeout(ctx, toldWait)
	defer cancel()
	for pause := toldPause; len(telling) > 0; pause *= 2 {
		select {
		case <-waiting.Done():
			return ran, nil
		case <-time.After(pause):
		}
		calls = calls[:0]
		for _, hash := range telling {
			calls = append(calls, trackersOf(hash))
		}
		answers, err := r.multicall(waiting, calls)
		if err != nil {
			return ran, nil // whether rTorrent still answers shows when they are removed
		}
		untold := telling[:0]
		for i, hash := range telling {
			if answers[i].untold() {
				untold = append(untold, hash)
			}
		}
		telling = untold
	}
	return ran, nil
}

// trackersOf asks for a torrent's trackers, as untold reads them.
func trackersOf(hash string) methodCall {
	return newCall("t.multicall", hash, "", "t.is_enabled=", "t.type=", "t.success_counter=", "t.latest_event=", "t.is_busy=")
}

// untold reports whether a torrent, by the answer to trackersOf, has a tracker
// that is yet to be told that it stopped. rTorrent tells those that answered it
// since the torrent started.
func (a answer) untold() bool {
	for _, row := range a.rows() {
		var fields [5]uint64
		for i, value := range row {
			if i < len(fields) {
				fields[i], _ = value.uint64Value()
			}
		}
		enabled, kind, answered, event, busy := fields[0] != 0, fields[1], fields[2] != 0, fields[3], fields[4] != 0
		if enabled && kind != trackerDHT && answered && (event != eventStopped || busy) {
			return true
		}
	}
	return false
}

// number is an answer that is a number, or 0.
func (a answer) number() uint64 {
	if a.err != nil {
		return 0
	}
	value, err := a.value.firstArrayValue()
	if err != nil {
		return 0
	}
	number, _ := value.uint64Value()
	return number
}

// rows are the rows of an answer that is a table, such as that of t.multicall.
func (a answer) rows() [][]xmlrpcValue {
	if a.err != nil {
		return nil
	}
	table, err := a.value.firstArrayValue()
	if err != nil {
		return nil
	}
	values, _ := table.arrayValues()
	rows := make([][]xmlrpcValue, len(values))
	for i, value := range values {
		rows[i], _ = value.arrayValues()
	}
	return rows
}
