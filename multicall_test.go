package rtapi

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// manyTorrents is a library whose multicalls exceed rTorrent's default limit.
func manyTorrents(n int) Torrents {
	torrents := make(Torrents, n)
	for i := range torrents {
		torrents[i] = &Torrent{Hash: benchHash(i)}
	}
	return torrents
}

// multicallLog is a fake that records each system.multicall it is sent, and
// answers its calls with answer.
type multicallLog struct {
	mu       sync.Mutex
	requests [][]nestedCall
	sizes    []int
}

// seen returns the requests so far. A dropped connection ends a request
// before the fake is done with it, so the log is read under its lock.
func (l *multicallLog) seen() [][]nestedCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.requests)
}

func (l *multicallLog) client(t *testing.T, answer func(request int, call nestedCall) string) *Rtorrent {
	return testClient(t, func(payload string, call xmlrpcMethodCall) string {
		l.mu.Lock()
		defer l.mu.Unlock()
		calls := nestedCalls(call)
		request := len(l.requests)
		l.requests = append(l.requests, calls)
		l.sizes = append(l.sizes, len(payload))
		results := make([]string, len(calls))
		for i, call := range calls {
			if results[i] = answer(request, call); results[i] == "" {
				return "" // drop the connection
			}
		}
		return arrayResponse(results...)
	})
}

func acknowledge(int, nestedCall) string { return result(intValue(0)) }

// A call on each of thousands of torrents goes out in requests small enough
// for an rTorrent with its default 512 KiB limit, every torrent once, in order.
func TestCallsOnManyTorrentsAreSplit(t *testing.T) {
	torrents := manyTorrents(3000)
	for _, torrent := range torrents {
		torrent.TrackerCount = manyTrackers // so many that each is asked for its first
	}
	for name, call := range map[string]func(*Rtorrent) error{
		"d.stop":             func(r *Rtorrent) error { return r.Stop(torrents...) },
		"d.tracker_announce": func(r *Rtorrent) error { return r.Announce(torrents...) },
		"d.custom1.set":      func(r *Rtorrent) error { return r.SetLabel("a label", torrents...) },
		"t.url":              func(r *Rtorrent) error { return r.Trackers(torrents) },
		"d.free_diskspace":   func(r *Rtorrent) error { _, err := r.FreeDiskSpaces(hashesOf(torrents)...); return err },
	} {
		var log multicallLog
		client := log.client(t, func(_ int, call nestedCall) string {
			if call.method == "t.url" {
				return result(stringValue("https://" + call.params[0][:40] + ".invalid/announce"))
			}
			return result(intValue(0))
		})
		if err := call(client); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var called []string
		total := 0
		for i, calls := range log.seen() {
			if log.sizes[i] > maxMulticall {
				t.Errorf("%s: request %d is %d bytes", name, i, log.sizes[i])
			}
			total += log.sizes[i]
			for _, call := range calls {
				if call.method != name {
					t.Fatalf("%s: called %s", name, call.method)
				}
				called = append(called, strings.TrimSuffix(call.params[0], ":t0"))
			}
		}
		if !slices.Equal(called, hashesOf(torrents)) {
			t.Errorf("%s: called on %d torrents, not on each once in order", name, len(called))
		}
		if want := total/maxMulticall + 1; len(log.seen()) != want {
			t.Errorf("%s: %d bytes took %d requests, want %d", name, total, len(log.seen()), want)
		}
	}
	for i, torrent := range torrents {
		if torrent.Tracker == nil || !strings.EqualFold(torrent.Tracker.Host, torrent.Hash+".invalid") {
			t.Fatalf("torrent %d got tracker %v", i, torrent.Tracker)
		}
	}
}

func hashesOf(torrents Torrents) []string {
	hashes := make([]string, len(torrents))
	for i, torrent := range torrents {
		hashes[i] = torrent.Hash
	}
	return hashes
}

func TestWriteMulticallMatchesEncodingXML(t *testing.T) {
	calls := []methodCall{
		newCall("t.url", testHash+":t0"),
		newCall("throttle.up.max", "", ""),
		newCall("system.pid"),
		{"f.priority.set", []xmlrpcValue{newStringValue(testHash + ":f0"), newIntValue(-2)}},
		newCall("d.custom1.set", testHash, `a&b<c>"d" 日本`),
	}
	want, err := xml.Marshal(multicallOf(calls...))
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if count := writeMulticall(&got, calls); count != len(calls) || got.String() != xml.Header+string(want) {
		t.Errorf("writeMulticall wrote %d calls:\n got %q\nwant %q", count, got.String(), xml.Header+string(want))
	}

	// A call too large for a request of its own size still goes out, alone.
	big := newCall("x", strings.Repeat("y", maxMulticall))
	got.Reset()
	if count := writeMulticall(&got, []methodCall{big, calls[0]}); count != 1 || !strings.Contains(got.String(), "yyy") || strings.Contains(got.String(), "t.url") {
		t.Errorf("a large call went out with %d calls in %d bytes", count, got.Len())
	}
	got.Reset()
	if count := writeMulticall(&got, []methodCall{calls[0], big}); count != 1 || strings.Contains(got.String(), "yyy") {
		t.Errorf("a call before a large one went out with %d calls in %d bytes", count, got.Len())
	}
	// The limit is on the whole request, to the byte.
	got.Reset()
	writeMulticall(&got, []methodCall{calls[0], newCall("x", "")})
	room := maxMulticall - got.Len()
	for size, want := range map[int]int{room: 2, room + 1: 1} {
		got.Reset()
		count := writeMulticall(&got, []methodCall{calls[0], newCall("x", strings.Repeat("y", size))})
		if count != want || got.Len() > maxMulticall {
			t.Errorf("with room for %d bytes, one of %d made a request of %d calls and %d bytes", room, size, count, got.Len())
		}
	}
	if _, err := decodeMethodResponse(strings.NewReader("<methodResponse/>"), 0); err == nil {
		t.Error("an empty response decoded")
	}
}

// Every torrent is tried even when some fail, and the error names each that
// did.
func TestBatchErrorNamesEachTorrentThatFailed(t *testing.T) {
	torrents := manyTorrents(1500) // two requests
	refused, gone := benchHash(3), benchHash(1400)
	var log multicallLog
	client := log.client(t, func(_ int, call nestedCall) string {
		switch call.params[0] {
		case refused:
			return fault(-503, "refused")
		case gone:
			return fault(-501, "Could not find info-hash.")
		}
		return result(intValue(0))
	})
	err := client.Check(torrents...)
	var batch *BatchError
	if !errors.As(err, &batch) {
		t.Fatalf("Check = %v, want a *BatchError", err)
	}
	if len(batch.Failed) != 2 || len(batch.Unconfirmed) != 0 || len(log.seen()) != 2 {
		t.Fatalf("Failed = %v, Unconfirmed = %d, after %d requests", batch.Failed, len(batch.Unconfirmed), len(log.seen()))
	}
	var fault *XMLRPCFault
	if !errors.As(batch.Failed[refused], &fault) || fault.Code != -503 || !errors.Is(batch.Failed[gone], ErrNotFound) {
		t.Fatalf("Failed = %v", batch.Failed)
	}
	if text := batch.Failed[gone].Error(); !strings.Contains(text, "item 1400:") {
		t.Errorf("the failure in the second request reads %q, without its number", text)
	}
	// The error itself is the first failure's.
	if !errors.As(err, &fault) || fault.Code != -503 || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want the first failure", err)
	}
	for _, text := range []string{"d.check_hash", "item 3", "refused", "(and 1 more torrents)"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("err = %q, without %q", err, text)
		}
	}
	if err := client.Check(torrents[0]); err != nil {
		t.Errorf("Check of a torrent that works = %v", err)
	}
	if err := client.Check(torrents[3]); err == nil || strings.Contains(err.Error(), "more torrents") {
		t.Errorf("Check of the refused torrent = %v", err)
	}
}

// rTorrent ignores d.start for a torrent it has down as started, so Start has
// it stopped first if it does not run, and only d.start says how that went.
func TestStartStopsWhatDoesNotRunFirst(t *testing.T) {
	torrents := manyTorrents(1000) // two calls each, in several requests
	var log multicallLog
	client := log.client(t, func(request int, call nestedCall) string {
		switch {
		case call.method == "branch" && call.params[0] == benchHash(1):
			return fault(-503, "no branch")
		case call.method == "d.start" && call.params[0] == benchHash(2):
			return fault(-503, "no start")
		}
		return result(intValue(0))
	})
	err := client.Start(torrents...)
	var batch *BatchError
	if !errors.As(err, &batch) || len(batch.Failed) != 1 || len(batch.Unconfirmed) != 0 || !strings.Contains(fmt.Sprint(batch.Failed[benchHash(2)]), "no start") {
		t.Fatalf("Start = %v, want only the third torrent's failure", err)
	}
	if !strings.HasPrefix(err.Error(), "rtapi: d.start: ") {
		t.Errorf("err = %q", err)
	}
	calls := slices.Concat(log.seen()...)
	if len(calls) != 2*len(torrents) || len(log.seen()) < 2 {
		t.Fatalf("%d calls in %d requests", len(calls), len(log.seen()))
	}
	for i, torrent := range torrents {
		first, second := calls[2*i], calls[2*i+1]
		if first.method != "branch" || !slices.Equal(first.params, []string{torrent.Hash, notRunning.command, "d.stop="}) ||
			second.method != "d.start" || !slices.Equal(second.params, []string{torrent.Hash}) {
			t.Fatalf("torrent %d was started with %v and %v", i, first, second)
		}
	}
	const command = `and={not=$d.is_active=,"or={not=$d.hashing=,d.hashing_failed=}"}`
	if notRunning.command != command {
		t.Errorf("the condition is %s, want %s", notRunning.command, command)
	}

	// A torrent between two requests, of which the second fails, may have been
	// stopped and not started. How long the first hash is moves where the first
	// request ends.
	split := false
	for length := 40; length < 1000 && !split; length += 40 {
		torrents[0].Hash = strings.Repeat("F", length)
		var cut multicallLog
		client = cut.client(t, func(request int, call nestedCall) string {
			if request == 1 {
				return ""
			}
			return result(intValue(0))
		})
		err = client.Start(torrents...)
		first := len(cut.seen()[0])
		split = first%2 != 0
		if !errors.As(err, &batch) || !slices.Equal(batch.Unconfirmed, hashesOf(torrents[first/2:])) {
			t.Errorf("Start = %v, with %d unconfirmed after %d calls", err, len(batch.Unconfirmed), first)
		}
	}
	if !split {
		t.Error("no request ended between a torrent's calls")
	}
}

// When a request fails, the torrents rTorrent did not answer about are known.
func TestBatchErrorNamesWhatIsUnconfirmed(t *testing.T) {
	torrents := manyTorrents(2500) // three requests
	var log multicallLog
	client := log.client(t, func(request int, call nestedCall) string {
		switch {
		case request == 1:
			return ""
		case call.params[0] == benchHash(5):
			return fault(-503, "refused")
		}
		return result(intValue(0))
	})
	err := client.Stop(torrents...)
	var batch *BatchError
	if !errors.As(err, &batch) {
		t.Fatalf("Stop = %v, want a *BatchError", err)
	}
	first := len(log.seen()[0])
	if len(log.seen()) != 2 || !slices.Equal(batch.Unconfirmed, hashesOf(torrents[first:])) {
		t.Errorf("after %d requests, %d unconfirmed; want 2, and the %d after the first request", len(log.seen()), len(batch.Unconfirmed), len(torrents)-first)
	}
	if len(batch.Failed) != 1 || batch.Failed[benchHash(5)] == nil {
		t.Errorf("Failed = %v", batch.Failed)
	}
	var fault *XMLRPCFault
	if errors.As(err, &fault) {
		t.Errorf("err = %v, want the failed request's, not the refused torrent's", err)
	}
	// Trackers and FreeDiskSpaces fail as a whole.
	for _, torrent := range torrents {
		torrent.TrackerCount = manyTrackers
	}
	if err := (&multicallLog{}).client(t, func(int, nestedCall) string { return "" }).Trackers(torrents); err == nil {
		t.Error("Trackers succeeded without an answer")
	}
}

// Torrents can carry malformed tracker addresses. They are listed anyway, with
// what can be told of the tracker, and no error quotes the passkey.
func TestMalformedTrackerAddresses(t *testing.T) {
	for _, test := range []struct{ address, want string }{
		{"https://tracker.example:443/announce?passkey=s3cret", "https://tracker.example:443/announce?passkey=s3cret"},
		{"dht://", "dht:"},
		{"", ""},
		{"http://tracker.example:announce/s3cret", "http://tracker.example"},
		{"http://tracker.example:80:80/s3cret", "http://tracker.example"},
		{"http://tracker.example/s3cret%zz\x01", "http://tracker.example"},
		{"UDP://user:s3cret@tracker.example:80/%\x7f", "udp://tracker.example:80"},
		{"http:// tracker.example/s3cret", "http://tracker.example"},
		{"ht tp://tracker.example/s3cret", ""},
		{"http://%zz/s3cret", ""},
		{"http:///s3cret\x01", ""},
		{":s3cret", ""},
	} {
		got := ""
		if tracker := trackerURL(test.address); tracker != nil {
			got = tracker.String()
		}
		if got != test.want {
			t.Errorf("trackerURL(%q) = %q, want %q", test.address, got, test.want)
		}
	}

	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName == "d.multicall2" {
			return arrayResponse(torrentRow("odd", testHash), torrentRow("fine", strings.Repeat("B", 40)))
		}
		return arrayResponse(result(stringValue("http://odd.example:x/s3cret")), result(stringValue("http://fine.example/")))
	})
	torrents, err := client.Torrents()
	if err != nil {
		t.Fatalf("a malformed tracker address hid every torrent: %v", err)
	}
	if torrents[0].Tracker == nil || torrents[0].Tracker.Hostname() != "odd.example" || torrents[1].Tracker.Hostname() != "fine.example" {
		t.Fatalf("trackers = %v, %v", torrents[0].Tracker, torrents[1].Tracker)
	}
}

// A request over the limit fails with ErrRequestTooLarge, however rTorrent, or
// the web server in front of it, refuses it, and other failures do not.
func TestRequestTooLarge(t *testing.T) {
	data := []byte("d4:infod4:name4:testee")
	for _, refusal := range []string{
		topLevelFault(-503, "Call XML not a proper XML-RPC call.  XML-RPC request too large.  Max allowed is 524288 bytes"),
		topLevelFault(-509, "Content size exceeds maximum XML-RPC limit"),
	} {
		client := testClient(t, func(string, xmlrpcMethodCall) string { return refusal })
		var fault *XMLRPCFault
		if err := client.DownloadRaw(data, nil); !errors.Is(err, ErrRequestTooLarge) || !errors.As(err, &fault) || errors.Is(err, ErrNotFound) {
			t.Errorf("DownloadRaw = %v, want ErrRequestTooLarge", err)
		}
	}
	other := testClient(t, func(string, xmlrpcMethodCall) string {
		return topLevelFault(-503, "Call XML not a proper XML-RPC call.  Response size exceeds maximum XML-RPC limit")
	})
	if err := other.DownloadRaw(data, nil); err == nil || errors.Is(err, ErrRequestTooLarge) {
		t.Errorf("an unrelated fault = %v", err)
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	}))
	t.Cleanup(proxy.Close)
	behind, err := NewClient(proxy.URL + "/RPC2")
	if err != nil {
		t.Fatal(err)
	}
	if err := behind.DownloadRaw(data, nil); !errors.Is(err, ErrRequestTooLarge) || !strings.Contains(err.Error(), "413") {
		t.Errorf("a web server's refusal = %v", err)
	}

	// Before 0.10, rTorrent closes the connection of a request over 2 MiB.
	large := bytes.Repeat([]byte("x"), 2<<20)
	drops := testClient(t, func(string, xmlrpcMethodCall) string { return "" })
	drops.Timeout = 10 * time.Second
	if err := drops.DownloadRaw(large, nil); !errors.Is(err, ErrRequestTooLarge) || !strings.Contains(err.Error(), "2 MiB") {
		t.Errorf("a dropped large request = %v", err)
	}
	if err := drops.DownloadRaw(data, nil); err == nil || errors.Is(err, ErrRequestTooLarge) {
		t.Errorf("a dropped small request = %v", err)
	}
	if err := drops.DownloadRawContext(canceledContext(), large, nil); errors.Is(err, ErrRequestTooLarge) || !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled large request = %v", err)
	}
	release := make(chan struct{})
	busy := testClient(t, func(string, xmlrpcMethodCall) string { <-release; return "" })
	busy.Timeout = 50 * time.Millisecond
	if err := busy.DownloadRaw(large, nil); errors.Is(err, ErrRequestTooLarge) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a large request that timed out = %v", err)
	}
	close(release)
	down := &Rtorrent{network: "tcp", address: "127.0.0.1:1", Timeout: 5 * time.Second}
	if err := down.DownloadRaw(large, nil); err == nil || errors.Is(err, ErrRequestTooLarge) {
		t.Errorf("a large request to an rTorrent that is down = %v", err)
	}
}

func TestSetRequestLimit(t *testing.T) {
	var got string
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		got = fmt.Sprintf("%s %q %d", call.MethodName, *call.Params[0].Value.String, *call.Params[1].Value.I8)
		return response(intValue(0))
	})
	if err := client.SetRequestLimit(16 << 20); err != nil || got != `network.xmlrpc.size_limit.set "" 16777216` {
		t.Fatalf("SetRequestLimit called %s: %v", got, err)
	}
	if err := client.SetRequestLimit(1 << 63); err == nil {
		t.Fatal("a limit too large for XML-RPC was accepted")
	}
}

// The passkeys in tracker addresses stay out of errors about them.
func TestTrackerErrorsAreNotAboutAddresses(t *testing.T) {
	if _, err := url.Parse("http://odd.example:x/s3cret"); err == nil || !strings.Contains(err.Error(), "s3cret") {
		t.Skip("url.Parse no longer quotes the address in its errors")
	}
	var log multicallLog
	client := log.client(t, func(_ int, call nestedCall) string {
		if call.method == "t.url" {
			return result(stringValue("http://odd.example:x/s3cret"))
		}
		return result(torrentValues("odd", testHash)[call.method])
	})
	torrent, err := client.GetTorrent(testHash)
	if err != nil || torrent.Tracker == nil || torrent.Tracker.String() != "http://odd.example" {
		t.Fatalf("GetTorrent = %+v, %v", torrent, err)
	}
}
