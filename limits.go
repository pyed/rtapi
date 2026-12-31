package rtapi

import (
	"context"
	"fmt"
	"math"
)

// GlobalLimits returns rTorrent's global download and upload rate limits, in
// bytes per second. Zero means unlimited.
func (r *Rtorrent) GlobalLimits() (down, up uint64, err error) {
	return r.GlobalLimitsContext(context.Background())
}

// GlobalLimitsContext is GlobalLimits with a context.
func (r *Rtorrent) GlobalLimitsContext(ctx context.Context) (down, up uint64, err error) {
	err = r.get(ctx, []methodCall{
		newCall("throttle.global_down.max_rate", ""),
		newCall("throttle.global_up.max_rate", ""),
	}, &down, &up)
	if err != nil {
		return 0, 0, fmt.Errorf("rtapi: get global limits: %w", err)
	}
	return down, up, nil
}

// SetGlobalLimits sets rTorrent's global download and upload rate limits, in
// bytes per second. Zero removes a limit.
func (r *Rtorrent) SetGlobalLimits(down, up uint64) error {
	return r.SetGlobalLimitsContext(context.Background(), down, up)
}

// SetGlobalLimitsContext is SetGlobalLimits with a context.
func (r *Rtorrent) SetGlobalLimitsContext(ctx context.Context, down, up uint64) error {
	if down > math.MaxInt64 || up > math.MaxInt64 {
		return fmt.Errorf("rtapi: rate limit is too large")
	}
	err := r.do(ctx, []methodCall{
		{"throttle.global_down.max_rate.set", []xmlrpcValue{newStringValue(""), newIntValue(int64(down))}},
		{"throttle.global_up.max_rate.set", []xmlrpcValue{newStringValue(""), newIntValue(int64(up))}},
	})
	if err != nil {
		return fmt.Errorf("rtapi: set global limits: %w", err)
	}
	return nil
}

// SetRequestLimit sets how large a request rTorrent accepts, in bytes, which
// is 512 KiB for an rTorrent built with xmlrpc-c until it is raised. The data
// of a .torrent file over some 380 KB, as DownloadRaw sends it, exceeds that,
// and fails with ErrRequestTooLarge. The limit holds for every client, and
// until rTorrent restarts. rTorrent refuses limits of 64 MiB or more, and
// before 0.10 it drops requests over 2 MiB whatever the limit.
func (r *Rtorrent) SetRequestLimit(limit uint64) error {
	return r.SetRequestLimitContext(context.Background(), limit)
}

// SetRequestLimitContext is SetRequestLimit with a context.
func (r *Rtorrent) SetRequestLimitContext(ctx context.Context, limit uint64) error {
	if limit > math.MaxInt64 {
		return fmt.Errorf("rtapi: request limit is too large")
	}
	if _, err := r.call(ctx, "network.xmlrpc.size_limit.set", newStringValue(""), newIntValue(int64(limit))); err != nil {
		return fmt.Errorf("rtapi: set request limit: %w", err)
	}
	return nil
}
