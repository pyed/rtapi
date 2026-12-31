package rtapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	trackerDHT   = 3 // the t.type of DHT, which is not told that a torrent stops
	eventStopped = 3 // the t.latest_event of a tracker that is, or was, told so
)

// toldWait is how long to wait at most for trackers to be told that torrents
// stopped, and toldPause how long before looking for the first time. rTorrent
// tells them in other threads, so right after d.stop it may not have begun.
var toldWait, toldPause = 5 * time.Second, 100 * time.Millisecond

// resumeTimeout is how long torrents may take to start again that were stopped
// for nothing.
const resumeTimeout = 5 * time.Second

// DeleteMetadata removes torrents from rTorrent, which leaves their data where
// it is.
//
// It stops them first, and waits up to 5 seconds for rTorrent to tell their
// trackers, also those of torrents that were stopped just before. That is how
// trackers learn what was uploaded since the announcement before it, and rTorrent
// 0.16 drops it for a torrent that is removed while it runs. Up to 0.16.18, that
// can even make it crash. Torrents that are not removed after all, as when ctx
// ends or rTorrent refuses, run on; only when rTorrent does not answer may some be
// left stopped.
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
		r.resume(ctx, slices.DeleteFunc(ran, func(hash string) bool {
			return batch.Failed[hash] == nil && !slices.Contains(batch.Unconfirmed, hash)
		}))
	}
	return err
}

// stopAndTell stops torrents, and returns those that ran once rTorrent has told
// their trackers, or after toldWait. It fails when rTorrent does not answer or
// ctx is done, and then has started again those it knows to have run. A torrent
// that cannot be stopped is one that is gone, which is no failure.
func (r *Rtorrent) stopAndTell(ctx context.Context, hashes []string) (ran []string, err error) {
	const each = 3
	calls := make([]methodCall, 0, each*len(hashes))
	for _, hash := range hashes {
		calls = append(calls, newCall("d.is_active", hash), trackersOf(hash), newCall("d.stop", hash))
	}
	answers, err := r.multicall(ctx, calls)
	var telling []string
	for i := range len(answers) / each {
		runs := answers[each*i].number() != 0
		if runs {
			ran = append(ran, hashes[i])
		}
		if answers[each*i+1].untold(runs) {
			telling = append(telling, hashes[i])
		}
	}
	if err == nil {
		r.waitTold(ctx, telling)
		err = ctx.Err()
	}
	if err != nil {
		r.resume(ctx, ran)
		return nil, err
	}
	return ran, nil
}

// waitTold waits until rTorrent has told the trackers of stopped torrents that
// they are, but no longer than toldWait, nor when it does not say.
func (r *Rtorrent) waitTold(ctx context.Context, telling []string) {
	ctx, cancel := context.WithTimeout(ctx, toldWait)
	defer cancel()
	for pause := toldPause; len(telling) > 0; pause *= 2 {
		if !sleep(ctx, pause) {
			return
		}
		calls := make([]methodCall, len(telling))
		for i, hash := range telling {
			calls[i] = trackersOf(hash)
		}
		answers, err := r.multicall(ctx, calls)
		if err != nil {
			return
		}
		untold := telling[:0]
		for i, hash := range telling {
			if answers[i].untold(true) {
				untold = append(untold, hash)
			}
		}
		telling = untold
	}
}

// sleep waits, and reports whether ctx lasted that long.
func sleep(ctx context.Context, pause time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

type resumeContextKey struct{}

// WithResumeContext returns a copy of ctx that lets cleanup bound the attempt
// to restart torrents after a failed DeleteMetadataContext or MoveDataContext.
// By default that attempt has five seconds even if ctx has ended. A program
// shutting down can supply a cleanup context that ends sooner.
func WithResumeContext(ctx, cleanup context.Context) context.Context {
	return context.WithValue(ctx, resumeContextKey{}, cleanup)
}

// resume starts torrents that were stopped for something that did not come
// about, even if that is because ctx is done.
func (r *Rtorrent) resume(ctx context.Context, hashes []string) {
	cleanup, ok := ctx.Value(resumeContextKey{}).(context.Context)
	if !ok {
		cleanup = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(cleanup, resumeTimeout)
	defer cancel()
	torrents := make([]*Torrent, len(hashes))
	for i, hash := range hashes {
		torrents[i] = &Torrent{Hash: hash}
	}
	_ = r.change(ctx, torrents, newCall("d.start")) // the caller has an error to return
}

// trackersOf asks for a torrent's trackers, as untold reads them.
func trackersOf(hash string) methodCall {
	return newCall("t.multicall", hash, "", "t.is_enabled=", "t.type=", "t.success_counter=", "t.latest_event=", "t.is_busy=")
}

// untold reports whether a torrent, by the answer to trackersOf, has a tracker
// that is yet to be told that it stopped, or, unless it ran until now, one that is
// being told: somebody stopped it a moment ago. rTorrent tells those that
// answered it since the torrent started.
func (a answer) untold(ran bool) bool {
	for _, row := range a.rows() {
		var fields [5]uint64
		for i, value := range row {
			if i < len(fields) {
				fields[i], _ = value.uint64Value()
			}
		}
		enabled, kind, answered, event, busy := fields[0] != 0, fields[1], fields[2] != 0, fields[3], fields[4] != 0
		if enabled && kind != trackerDHT && answered && (busy && event == eventStopped || ran && event != eventStopped) {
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
