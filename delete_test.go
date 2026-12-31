package rtapi

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Trackers, as untold reads them: whether one is enabled, its type, how often it
// answered, the latest event it is told of, and whether it is being told.
const (
	knowsItRuns  = "1 1 7 2 0"
	beingTold    = "1 1 7 3 1"
	knowsItStops = "1 1 8 3 0"
)

// trackerTable is the answer to trackersOf for trackers, each like knowsItRuns.
func trackerTable(trackers ...string) string {
	rows := make([]string, len(trackers))
	for i, tracker := range trackers {
		var row []string
		for _, field := range strings.Fields(tracker) {
			row = append(row, "<i8>"+field+"</i8>")
		}
		rows[i] = arrayValue(row...)
	}
	return arrayValue(rows...)
}

// A farewell is an rTorrent that is asked to remove torrents.
type farewell struct {
	mu sync.Mutex
	// active are the torrents that run. trackers are the trackers of each, which
	// change every time it is asked for them, until the last of these.
	active   map[string]bool
	trackers map[string][][]string
	gone     string // a torrent it does not have
	keeps    string // torrents it refuses to remove
	fails    string // it refuses the requests that begin with a call of this
	failsAt  int    // it refuses this request

	requests []string // each a list of METHOD:INITIAL, for the hash's initial
	at       []time.Time
	onAsk    func(request int)
}

func (f *farewell) client(t *testing.T, wait, pause time.Duration) *Rtorrent {
	oldWait, oldPause := toldWait, toldPause
	toldWait, toldPause = wait, pause
	t.Cleanup(func() { toldWait, toldPause = oldWait, oldPause })
	return testClient(t, func(_ string, call xmlrpcMethodCall) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		var asked, answers []string
		for _, nested := range nestedCalls(call) {
			hash := nested.params[0]
			asked = append(asked, nested.method+":"+hash[:1])
			if hash == f.gone {
				answers = append(answers, fault(-501, "Could not find info-hash."))
				continue
			}
			switch nested.method {
			case "d.is_active":
				answers = append(answers, result(intValue(map[bool]uint64{true: 1}[f.active[hash]])))
			case "t.multicall":
				if want := "t.is_enabled= t.type= t.success_counter= t.latest_event= t.is_busy="; nested.params[1] != "" || strings.Join(nested.params[2:], " ") != want {
					t.Errorf("trackers are asked for %q", nested.params[1:])
				}
				trackers := f.trackers[hash]
				if len(trackers) == 0 {
					answers = append(answers, result(arrayValue()))
					continue
				}
				if len(trackers) > 1 {
					f.trackers[hash] = trackers[1:]
				}
				answers = append(answers, result(trackerTable(trackers[0]...)))
			case "d.erase":
				if strings.Contains(f.keeps, hash) {
					answers = append(answers, fault(-503, "kept"))
					continue
				}
				answers = append(answers, result(intValue(0)))
			default:
				answers = append(answers, result(intValue(0)))
			}
		}
		f.requests, f.at = append(f.requests, strings.Join(asked, " ")), append(f.at, time.Now())
		if f.onAsk != nil {
			f.onAsk(len(f.requests))
		}
		if f.fails != "" && strings.HasPrefix(asked[0], f.fails) || len(f.requests) == f.failsAt {
			return topLevelFault(-503, "refused")
		}
		return arrayResponse(answers...)
	})
}

func (f *farewell) seen() ([]string, []time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests), slices.Clone(f.at)
}

// named returns torrents whose hashes are each 40 times a letter of letters.
func named(letters string) []*Torrent {
	var torrents []*Torrent
	for _, letter := range letters {
		torrents = append(torrents, &Torrent{Hash: strings.Repeat(string(letter), 40)})
	}
	return torrents
}

func TestDeleteMetadataTellsTrackersFirst(t *testing.T) {
	const pause = 40 * time.Millisecond
	ts := named("ABCDEF")
	f := &farewell{
		active: map[string]bool{ts[0].Hash: true, ts[1].Hash: true, ts[3].Hash: true},
		trackers: map[string][][]string{
			// It takes a moment before rTorrent begins to tell a tracker.
			ts[0].Hash: {{knowsItRuns}, {knowsItRuns}, {beingTold}, {knowsItStops}},
			// None of these is told: one is disabled, one never answered, and
			// one is DHT.
			ts[1].Hash: {{"0 1 7 2 0", "1 2 0 2 1", "1 3 7 2 1"}},
			// This one does not run, so rTorrent has nothing to tell.
			ts[2].Hash: {{knowsItRuns}},
			ts[3].Hash: {{"0 1 0 0 0", knowsItRuns, "1 2 1 0 0"}, {knowsItStops, "1 2 1 3 1"}, {knowsItStops, "1 2 2 3 0"}},
			// Somebody else just stopped this one, and that one long ago.
			ts[4].Hash: {{beingTold}, {knowsItStops}},
			ts[5].Hash: {{knowsItStops, "1 1 7 2 1"}},
		},
	}
	client := f.client(t, 10*time.Second, pause)
	if err := client.DeleteMetadata(ts...); err != nil {
		t.Fatal(err)
	}
	requests, at := f.seen()
	want := []string{
		"d.is_active:A t.multicall:A d.stop:A d.is_active:B t.multicall:B d.stop:B d.is_active:C t.multicall:C d.stop:C " +
			"d.is_active:D t.multicall:D d.stop:D d.is_active:E t.multicall:E d.stop:E d.is_active:F t.multicall:F d.stop:F",
		"t.multicall:A t.multicall:D t.multicall:E",
		"t.multicall:A t.multicall:D",
		"t.multicall:A",
		"d.erase:A d.erase:B d.erase:C d.erase:D d.erase:E d.erase:F",
	}
	if !slices.Equal(requests, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(requests, "\n"), strings.Join(want, "\n"))
	}
	for i, least := range []time.Duration{pause, 2 * pause, 4 * pause} {
		if waited := at[i+1].Sub(at[i]); waited < least {
			t.Errorf("look %d came %v after the request before it, want at least %v", i+1, waited, least)
		}
	}
}

func TestDeleteMetadataWaitsForNothing(t *testing.T) {
	ts := named("AB")
	f := &farewell{active: map[string]bool{ts[0].Hash: true}, trackers: map[string][][]string{ts[1].Hash: {{knowsItRuns}}}}
	client := f.client(t, time.Minute, time.Minute)
	if err := client.DeleteMetadata(ts...); err != nil {
		t.Fatal(err)
	}
	if requests, _ := f.seen(); len(requests) != 2 || requests[1] != "d.erase:A d.erase:B" {
		t.Errorf("requests: %q", requests)
	}
	if err := client.DeleteMetadata(); err != nil {
		t.Errorf("removing nothing: %v", err)
	}
	for _, invalid := range [][]*Torrent{{nil}, {ts[0], {}}} {
		if err := client.DeleteMetadata(invalid...); err == nil {
			t.Errorf("%v was removed", invalid)
		}
	}
	if requests, _ := f.seen(); len(requests) != 2 {
		t.Errorf("requests for no torrents: %q", requests[2:])
	}
}

// A tracker that does not answer does not keep a torrent.
func TestDeleteMetadataWaitsOnlySoLong(t *testing.T) {
	ts := named("A")
	f := &farewell{active: map[string]bool{ts[0].Hash: true}, trackers: map[string][][]string{ts[0].Hash: {{knowsItRuns}, {beingTold}}}}
	client := f.client(t, 200*time.Millisecond, 20*time.Millisecond)
	start := time.Now()
	if err := client.DeleteMetadata(ts...); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	requests, _ := f.seen()
	// It looks after 20, 60, and 140 ms.
	if count := len(requests); count < 3 || count > 5 || requests[count-1] != "d.erase:A" {
		t.Errorf("requests: %q", requests)
	}
	if took < 200*time.Millisecond || took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
}

func TestDeleteMetadataWhenTrackersCannotBeAskedFor(t *testing.T) {
	ts := named("A")
	f := &farewell{active: map[string]bool{ts[0].Hash: true}, trackers: map[string][][]string{ts[0].Hash: {{knowsItRuns}}}, fails: "t.multicall"}
	if err := f.client(t, time.Minute, time.Millisecond).DeleteMetadata(ts...); err != nil {
		t.Fatal(err)
	}
	if requests, _ := f.seen(); len(requests) != 3 || requests[2] != "d.erase:A" {
		t.Errorf("requests: %q", requests)
	}
}

func TestDeleteMetadataThatFails(t *testing.T) {
	ts := named("AB")
	hashes := []string{ts[0].Hash, ts[1].Hash}
	check := func(what string, err, is error, says string, failed, unconfirmed []string) {
		t.Helper()
		var batch *BatchError
		if !errors.As(err, &batch) || is != nil && !errors.Is(err, is) || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: %v", what, err)
		}
		if len(batch.Failed) != len(failed) || !slices.Equal(batch.Unconfirmed, unconfirmed) {
			t.Errorf("%s: failed %v, unconfirmed %v", what, batch.Failed, batch.Unconfirmed)
		}
		for _, hash := range failed {
			if batch.Failed[hash] == nil {
				t.Errorf("%s: %s did not fail", what, hash)
			}
		}
	}

	// When rTorrent does not answer that they stopped, none is removed.
	f := &farewell{fails: "d.is_active"}
	check("stopping", f.client(t, time.Minute, time.Millisecond).DeleteMetadata(ts...), nil, "rtapi: d.stop: ", nil, hashes)
	if requests, _ := f.seen(); len(requests) != 1 {
		t.Errorf("requests after a failed stop: %q", requests[1:])
	}

	// One that is gone does not keep the other.
	f = &farewell{gone: ts[0].Hash, active: map[string]bool{ts[1].Hash: true}, trackers: map[string][][]string{ts[1].Hash: {{knowsItRuns}, {knowsItStops}}}}
	check("one is gone", f.client(t, time.Minute, time.Millisecond).DeleteMetadata(ts...), ErrNotFound, "rtapi: d.erase: ", hashes[:1], nil)
	if requests, _ := f.seen(); len(requests) != 3 || requests[1] != "t.multicall:B" || requests[2] != "d.erase:A d.erase:B" {
		t.Errorf("requests when one is gone: %q", requests)
	}

	// Those it refuses to remove run on, unless they did not run before.
	three := named("ABC")
	f = &farewell{keeps: three[0].Hash + " " + three[1].Hash, active: map[string]bool{three[1].Hash: true, three[2].Hash: true}}
	check("some are kept", f.client(t, time.Minute, time.Millisecond).DeleteMetadata(three...), nil, "kept", hashes, nil)
	if requests, _ := f.seen(); len(requests) != 3 || requests[2] != "d.start:B" {
		t.Errorf("requests when some are kept: %q", requests)
	}

	// So they do when it does not answer whether it removed them.
	f = &farewell{fails: "d.erase", active: map[string]bool{ts[1].Hash: true}}
	check("the removal fails", f.client(t, time.Minute, time.Millisecond).DeleteMetadata(ts...), nil, "rtapi: d.erase: ", nil, hashes)
	if requests, _ := f.seen(); len(requests) != 3 || requests[2] != "d.start:B" {
		t.Errorf("requests when the removal fails: %q", requests)
	}

	// And when the caller gives up while trackers are told.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f = &farewell{active: map[string]bool{ts[0].Hash: true}, trackers: map[string][][]string{ts[0].Hash: {{knowsItRuns}}}}
	f.onAsk = func(int) { time.AfterFunc(50*time.Millisecond, cancel) }
	start := time.Now()
	check("giving up", f.client(t, time.Minute, time.Minute).DeleteMetadataContext(ctx, ts...), context.Canceled, "rtapi: d.stop: ", nil, hashes)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("giving up took %v", took)
	}
	if requests, _ := f.seen(); len(requests) != 2 || requests[1] != "d.start:A" {
		t.Errorf("requests after giving up: %q", requests[1:])
	}
}

func TestResumeHonorsTheCallersCleanupContext(t *testing.T) {
	ts := named("A")
	f := &farewell{keeps: ts[0].Hash, active: map[string]bool{ts[0].Hash: true}}
	cleanup, end := context.WithCancel(t.Context())
	end()
	ctx := WithResumeContext(t.Context(), cleanup)
	if err := f.client(t, time.Minute, time.Millisecond).DeleteMetadataContext(ctx, ts...); err == nil {
		t.Fatal("the removal succeeded")
	}
	if requests, _ := f.seen(); len(requests) != 2 || requests[1] != "d.erase:A" {
		t.Errorf("requests with no time left for cleanup: %q", requests)
	}
}

// When the request that stops the last of many torrents fails, those that were
// stopped before start again.
func TestDeleteMetadataStoppedHalfWay(t *testing.T) {
	f := &farewell{active: make(map[string]bool), failsAt: 2}
	ts := manyTorrents(1000)
	for _, torrent := range ts {
		f.active[torrent.Hash] = true
	}
	err := f.client(t, time.Minute, time.Millisecond).DeleteMetadata(ts...)
	var batch *BatchError
	if !errors.As(err, &batch) || len(batch.Unconfirmed) != len(ts) || len(batch.Failed) != 0 {
		t.Fatalf("a stop that fails half way: %v", err)
	}
	requests, _ := f.seen()
	stopped := strings.Count(requests[0], "d.stop:")
	if len(requests) != 3 || stopped == 0 || stopped >= len(ts) || strings.Count(requests[2], "d.start:") != stopped || strings.Contains(requests[2], "d.erase:") {
		t.Errorf("%d requests: %d torrents were stopped, and %d started again", len(requests), stopped, strings.Count(requests[len(requests)-1], "d.start:"))
	}
}
