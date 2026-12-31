package rtapi

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestListFetchesTrackersOnlyWhenAsked(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		mu.Lock()
		methods = append(methods, call.MethodName)
		mu.Unlock()
		switch call.MethodName {
		case "d.multicall2":
			return arrayResponse(torrentRow("tracked", testHash), torrentRow("other", strings.Repeat("B", 40)))
		case "system.multicall":
			// The first tracker of each, which rTorrent calls t0.
			want := []nestedCall{{"t.url", []string{testHash + ":t0"}}, {"t.url", []string{strings.Repeat("B", 40) + ":t0"}}}
			if calls := nestedCalls(call); !reflect.DeepEqual(calls, want) {
				t.Errorf("asked for trackers with %+v", calls)
			}
			return arrayResponse(result(stringValue("udp://tracker.invalid:80")), result(stringValue("")))
		}
		t.Errorf("unexpected method %q", call.MethodName)
		return topLevelFault(-1, "unexpected")
	})
	called := func() []string {
		mu.Lock()
		defer mu.Unlock()
		defer func() { methods = nil }()
		return methods
	}

	torrents, err := client.List(ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(torrents) != 2 || torrents[0].Name != "tracked" || torrents[0].Tracker != nil {
		t.Fatalf("List = %+v", torrents)
	}
	if got := called(); len(got) != 1 {
		t.Fatalf("List without trackers made calls %v", got)
	}

	if err := client.Trackers(torrents); err != nil {
		t.Fatal(err)
	}
	if torrents[0].Tracker == nil || torrents[0].Tracker.Host != "tracker.invalid:80" || torrents[1].Tracker != nil {
		t.Fatalf("Trackers set %v and %v", torrents[0].Tracker, torrents[1].Tracker)
	}
	if got := called(); len(got) != 1 || got[0] != "system.multicall" {
		t.Fatalf("Trackers made calls %v", got)
	}

	if torrents, err = client.List(ListOptions{Trackers: true}); err != nil || torrents[0].Tracker == nil {
		t.Fatalf("List with trackers = %+v, %v", torrents, err)
	}
	if got := called(); len(got) != 2 {
		t.Fatalf("List with trackers made calls %v", got)
	}

	if err := client.Trackers(Torrents{torrents[0], nil}); err == nil {
		t.Fatal("Trackers accepted a nil torrent")
	}
	if err := client.Trackers(Torrents{{Name: "no hash"}}); err == nil {
		t.Fatal("Trackers accepted a torrent without a hash")
	}
	if got := called(); len(got) != 0 {
		t.Fatalf("invalid Trackers calls reached rTorrent: %v", got)
	}
}

func TestLoadDates(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		want := []nestedCall{{"d.load_date", []string{"a"}}, {"d.load_date", []string{"gone"}}, {"d.load_date", []string{"b"}}}
		if got := nestedCalls(call); !reflect.DeepEqual(got, want) {
			t.Errorf("asked for load dates with %+v", got)
		}
		return arrayResponse(result(intValue(12)), fault(-501, "Could not find info-hash."), result(intValue(34)))
	})
	if got, err := client.LoadDates("a", "gone", "b"); err != nil || !maps.Equal(got, map[string]uint64{"a": 12, "b": 34}) {
		t.Errorf("load dates = %v, %v", got, err)
	}
	if got, err := client.LoadDates(); err != nil || len(got) != 0 {
		t.Errorf("no torrents = %v, %v", got, err)
	}
	if _, err := client.LoadDates(" "); err == nil {
		t.Error("accepted a blank hash")
	}
	for _, bad := range []string{arrayResponse(fault(-503, "refused")), arrayResponse(result(stringValue("bad"))), topLevelFault(-503, "failed")} {
		client := testClient(t, func(string, xmlrpcMethodCall) string { return bad })
		if _, err := client.LoadDates("a"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestHashesAsksOnlyForHashes(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		var params []string
		for _, param := range call.Params {
			params = append(params, *param.Value.String)
		}
		if call.MethodName != "d.multicall2" || strings.Join(params, " ") != " main d.hash=" {
			t.Errorf("unexpected call %s %q", call.MethodName, params)
			return topLevelFault(-1, "unexpected")
		}
		return arrayResponse(result(stringValue(testHash)), result(stringValue(strings.Repeat("B", 40))))
	})
	hashes, err := client.Hashes()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(hashes, ",") != testHash+","+strings.Repeat("B", 40) {
		t.Fatalf("Hashes = %v", hashes)
	}

	malformed := testClient(t, func(string, xmlrpcMethodCall) string {
		return arrayResponse("<array><data></data></array>")
	})
	if _, err := malformed.Hashes(); err == nil {
		t.Fatal("Hashes accepted a row without a hash")
	}
}

func TestListSwitchesToDMulticallWhenRTorrentDropsTheAlias(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		mu.Lock()
		methods = append(methods, call.MethodName)
		mu.Unlock()
		if call.MethodName == "d.multicall2" {
			return topLevelFault(noSuchMethod, "method 'd.multicall2' not defined")
		}
		if call.MethodName != "d.multicall" || len(call.Params) < 2 || *call.Params[1].Value.String != "main" {
			t.Errorf("unexpected call %+v", call)
		}
		return arrayResponse(result(stringValue(testHash)))
	})
	for range 2 {
		if hashes, err := client.Hashes(); err != nil || len(hashes) != 1 {
			t.Fatalf("Hashes = %v, %v", hashes, err)
		}
	}
	if got := strings.Join(methods, " "); got != "d.multicall2 d.multicall d.multicall" {
		t.Fatalf("methods = %s; want one d.multicall2 and then only d.multicall", got)
	}

	// Other faults are errors, and do not switch.
	other := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName != "d.multicall2" {
			t.Errorf("switched to %s after an unrelated fault", call.MethodName)
		}
		return topLevelFault(-503, "permission denied")
	})
	var fault *XMLRPCFault
	if _, err := other.List(ListOptions{}); !errors.As(err, &fault) || fault.Code != -503 {
		t.Fatalf("List = %v, want the -503 fault", err)
	}
	if _, err := other.List(ListOptions{}); err == nil {
		t.Fatal("second List succeeded")
	}
}

// chunkReader returns its data a few bytes at a time.
type chunkReader struct {
	data []byte
	size int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), r.size)], r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadResponseSizesBufferFromStatedLength(t *testing.T) {
	body := wrapParams("<string>" + strings.Repeat("x", 100_000) + "</string>")
	header := "Status: 200 OK\r\nContent-Type: text/xml\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n"
	scgi := header + body

	for _, test := range []struct {
		name   string
		reader io.Reader
		length int64
		want   string
		// exact means the buffer was allocated once at the stated size.
		exact bool
	}{
		{"SCGI header", strings.NewReader(scgi), -1, scgi, true},
		{"HTTP length", strings.NewReader(body), int64(len(body)), body, true},
		{"no header", strings.NewReader(body), -1, body, false},
		{"header split across reads", &chunkReader{[]byte(scgi), 10}, -1, scgi, false},
		{"understated length", strings.NewReader(body), 10, body, false},
		{"overstated length", strings.NewReader("short"), 1 << 20, "short", false},
		{"lying SCGI header", strings.NewReader("Content-Length: 99999999999\r\n\r\nshort"), -1, "Content-Length: 99999999999\r\n\r\nshort", false},
	} {
		got, err := readResponse(test.reader, 1<<20, test.length)
		if err != nil || !bytes.Equal(got, []byte(test.want)) {
			t.Errorf("%s: readResponse = %d bytes, %v; want %d bytes", test.name, len(got), err, len(test.want))
			continue
		}
		// The allocator rounds large buffers up to whole 8 KiB pages.
		if test.exact && (cap(got) <= len(test.want) || cap(got) > len(test.want)+8192) {
			t.Errorf("%s: buffer capacity %d for %d bytes; want one allocation of the stated size", test.name, cap(got), len(got))
		}
	}

	// The limit still applies when the stated length is larger.
	got, err := readResponse(strings.NewReader(scgi), 100, -1)
	if err != nil || len(got) != 101 || cap(got) > 4096 {
		t.Fatalf("limited readResponse = %d bytes (capacity %d), %v; want 101", len(got), cap(got), err)
	}
	if _, err := decodeMethodResponse(strings.NewReader(scgi), 100); err == nil || !strings.Contains(err.Error(), "exceeds 100 bytes") {
		t.Fatalf("decodeMethodResponse over the limit = %v", err)
	}
}

// Times come from the fields that keep them: when a torrent finished and
// first started, which survive an rTorrent restart, and when it was loaded,
// which does not. Whether it is private, and its tracker count, come from
// their own fields too.
func TestListReadsEachTimeFromItsField(t *testing.T) {
	times := map[string]string{
		"d.load_date":          intValue(12),
		"d.timestamp.finished": intValue(1700000005),
		"d.timestamp.started":  intValue(1690000005),
		"d.is_private":         intValue(1),
		"d.tracker_size":       intValue(3),
	}
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		values := torrentValues("timed", testHash)
		maps.Copy(values, times)
		return arrayResponse(rowOf(values, requestedGetters(call)))
	})
	torrents, err := client.List(ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := torrents[0]; got.Age != 12 || got.Finished != 1700000005 || got.Started != 1690000005 || !got.Private || got.TrackerCount != 3 {
		t.Fatalf("Age, Finished, Started, Private, TrackerCount = %d, %d, %d, %v, %d", got.Age, got.Finished, got.Started, got.Private, got.TrackerCount)
	}
}

// A public torrent reads as one, whatever the fields around d.is_private say.
func TestListReadsPublicTorrents(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		return arrayResponse(torrentRow("public", testHash))
	})
	torrents, err := client.List(ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if torrents[0].Private || torrents[0].Started == 0 || !torrents[0].MultiFile {
		t.Fatalf("Private, Started, MultiFile = %v, %d, %v; want false, set, and true", torrents[0].Private, torrents[0].Started, torrents[0].MultiFile)
	}
}

// Transfers asks for each torrent's own totals, which a fake that answers
// fields by name checks.
func TestTransfersReadEachTotalFromItsField(t *testing.T) {
	hashes := []string{testHash, strings.Repeat("B", 40)}
	fields := map[string]func(i int) string{
		"d.hash=":              func(i int) string { return stringValue(hashes[i]) },
		"d.up.total=":          func(i int) string { return intValue(uint64(100 + i)) },
		"d.down.total=":        func(i int) string { return intValue(uint64(1000 + i)) },
		"d.timestamp.started=": func(i int) string { return intValue(uint64(1690000000 + i)) },
	}
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		var rows []string
		for i := range hashes {
			var row strings.Builder
			row.WriteString("<array><data>")
			for _, param := range call.Params[2:] {
				field, ok := fields[*param.Value.String]
				if !ok {
					t.Errorf("asked for %s", *param.Value.String)
					return topLevelFault(-506, "no such method")
				}
				row.WriteString("<value>" + field(i) + "</value>")
			}
			row.WriteString("</data></array>")
			rows = append(rows, row.String())
		}
		return arrayResponse(rows...)
	})
	transfers, err := client.Transfers()
	if err != nil {
		t.Fatal(err)
	}
	want := []Transfer{{testHash, 100, 1000, 1690000000}, {strings.Repeat("B", 40), 101, 1001, 1690000001}}
	if !slices.Equal(transfers, want) {
		t.Fatalf("Transfers = %+v, want %+v", transfers, want)
	}

	short := testClient(t, func(string, xmlrpcMethodCall) string {
		return arrayResponse("<array><data><value>" + stringValue(testHash) + "</value></data></array>")
	})
	if _, err := short.Transfers(); err == nil || !strings.Contains(err.Error(), "expected 4 torrent fields, got 1") {
		t.Fatalf("a short row gave %v", err)
	}
}

// List asks only for the parts it is told to, and reads them as it does when
// it asks for everything.
func TestListAsksOnlyForItsFields(t *testing.T) {
	values := torrentValues("one", testHash)
	for getter, value := range map[string]string{
		"d.down.rate": intValue(1), "d.up.rate": intValue(2), "d.up.total": intValue(3), "d.down.total": intValue(4), "d.ratio": intValue(1500),
		"d.message": stringValue("Tracker: [x]"), "d.custom1": stringValue("label"), "d.is_active": intValue(1), "d.complete": intValue(0),
		"d.size_bytes": intValue(40000), "d.completed_bytes": intValue(10000), "d.wanted_chunks": intValue(1), "d.is_private": intValue(1),
	} {
		values[getter] = value
	}
	var asked []string
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		asked = requestedGetters(call)
		return arrayResponse(rowOf(values, asked))
	})
	list := func(fields Fields) Torrent {
		t.Helper()
		torrents, err := client.List(ListOptions{Fields: fields})
		if err != nil || len(torrents) != 1 {
			t.Fatalf("List = %v, %v", torrents, err)
		}
		return *torrents[0]
	}
	full := list(0)
	if want := (Torrent{Name: "one", Hash: testHash, DownRate: 1, UpRate: 2, Size: 40000, Completed: 10000, Percent: "25.0%", ETA: 16384, Ratio: 1.5,
		Age: 1, UpTotal: 3, DownTotal: 4, State: Error, Active: true, Message: "Tracker: [x]", Path: "/remote/one", Label: "label", Directory: "/remote/one",
		MultiFile: true, Finished: 1700000000, Started: 1690000000, Private: true, TrackerCount: 1, Left: 16384}); full != want {
		t.Fatalf("List = %+v\nwant %+v", full, want)
	}

	check := func(fields Fields, getters string, want Torrent) {
		t.Helper()
		want.Hash = testHash
		if got := list(fields); got != want {
			t.Errorf("Fields %d gave %+v\nwant %+v", fields, got, want)
		}
		if got := strings.Join(asked, " "); got != "d.hash"+getters {
			t.Errorf("Fields %d asked for %s\nwant d.hash%s", fields, got, getters)
		}
	}
	check(FieldHash, "", Torrent{})
	check(FieldName, " d.name", Torrent{Name: full.Name})
	check(FieldState, " d.message d.is_active d.hashing d.hashing_failed d.complete d.wanted_chunks",
		Torrent{State: full.State, Active: true, Message: full.Message, Partial: full.Partial})
	check(FieldSize, " d.size_bytes d.completed_bytes d.complete d.wanted_chunks d.chunk_size",
		Torrent{Size: full.Size, Completed: full.Completed, Percent: full.Percent, Left: full.Left})
	check(FieldSpeed, " d.down.rate d.up.rate", Torrent{DownRate: full.DownRate, UpRate: full.UpRate})
	check(FieldSpeed|FieldSize, " d.down.rate d.up.rate d.size_bytes d.completed_bytes d.complete d.wanted_chunks d.chunk_size",
		Torrent{DownRate: full.DownRate, UpRate: full.UpRate, Size: full.Size, Completed: full.Completed, Percent: full.Percent, Left: full.Left, ETA: full.ETA})
	check(FieldTotals, " d.ratio d.up.total d.down.total", Torrent{UpTotal: full.UpTotal, DownTotal: full.DownTotal, Ratio: full.Ratio})
	check(FieldAdded, " d.load_date d.timestamp.started", Torrent{Age: full.Age, Started: full.Started})
	check(FieldFinished, " d.timestamp.finished", Torrent{Finished: full.Finished})
	check(FieldPath, " d.base_path d.directory d.is_multi_file", Torrent{Path: full.Path, Directory: full.Directory, MultiFile: full.MultiFile})
	check(FieldLabel, " d.custom1", Torrent{Label: full.Label})
	check(FieldPrivate, " d.is_private d.tracker_size", Torrent{Private: full.Private, TrackerCount: full.TrackerCount})
	every := FieldHash
	for field := FieldHash; field <= FieldPrivate; field <<= 1 {
		every |= field
	}
	if got := list(every); got != full || len(asked) != len(torrentFields) {
		t.Errorf("every field gave %+v, for %d getters", got, len(asked))
	}
}

// A trackersFake has n torrents, each with its trackers, and counts requests
// of each method.
type trackersFake struct {
	n        int
	trackers func(i int) []Tracker
	refuse   string
	mu       sync.Mutex
	requests map[string]int
	asked    string // what of each torrent it was asked for
}

func (f *trackersFake) answer(t *testing.T, call xmlrpcMethodCall) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requests == nil {
		f.requests = make(map[string]int)
	}
	f.requests[call.MethodName]++
	var rows []string
	if call.MethodName == "system.multicall" {
		index := make(map[string]int, f.n)
		for i := range f.n {
			index[benchHash(i)] = i
		}
		for _, nested := range nestedCalls(call) {
			hash, first := strings.CutSuffix(nested.params[0], ":t0")
			i, known := index[hash]
			f.asked = nested.method + " " + strings.Join(nested.params[1:], " ")
			trackers := f.trackers(i)
			switch {
			case !known || first != (nested.method == "t.url"):
				t.Errorf("unexpected call %+v", nested)
			case !first:
				rows = append(rows, result(tableOf(nested.params[2:], trackers...)))
			case len(trackers) > 0:
				rows = append(rows, result(stringValue(trackers[0].Address)))
			default:
				rows = append(rows, fault(-501, "Invalid index."))
			}
		}
		return arrayResponse(rows...)
	}
	asked := requestedGetters(call)
	if f.asked = strings.Join(asked, " "); f.refuse != "" {
		return f.refuse
	}
	nested, _ := strings.CutPrefix(asked[1], "t.multicall=,")
	for i := range f.n {
		rows = append(rows, arrayValue(stringValue(benchHash(i)), tableOf(strings.Split(nested, ","), f.trackers(i)...)))
	}
	return arrayResponse(rows...)
}

// The trackers of many torrents come with one list of all; those of a few, or
// when torrents have many each, with a call for each torrent. Whichever way,
// they are the same.
func TestTrackersOfManyTorrentsComeInOneList(t *testing.T) {
	const (
		loaded = 1200
		list   = "d.hash t.multicall=,t.url=,t.is_enabled"
		one    = "t.multicall  t.url= t.is_enabled="
	)
	trackers := func(i int) []Tracker {
		if i == 7 {
			return nil // a torrent without trackers
		}
		// Of every third torrent, the first is disabled.
		return []Tracker{{Address: "https://" + strconv.Itoa(i) + ".invalid/announce", Enabled: i%3 != 0},
			{Address: "udp://second.invalid", Enabled: true}, {Address: "udp://third.invalid", Enabled: true}}
	}
	for _, test := range []struct {
		name string
		ask  int // how many of the torrents
		each int // how many trackers they say they have
		// refuse answers a request for the trackers of every torrent instead.
		refuse string
		want   string
		asks   string // at last, of each torrent
	}{
		{"few", listedTrackers - 1, 2, "", "map[system.multicall:1]", one},
		{"many", listedTrackers, 2, "", "map[d.multicall2:1]", list},
		{"all", loaded, 0, "", "map[d.multicall2:1]", list},
		// Whether they are enabled only matters when there are several.
		{"one each", listedTrackers, 1, "", "map[d.multicall2:1]", "d.hash t.multicall=,t.url"},
		{"one each of a few", 3, 1, "", "map[system.multicall:1]", "t.url "},
		{"many trackers", listedTrackers, manyTrackers, "", "map[system.multicall:1]", "t.url "},
		{"almost many trackers", listedTrackers, manyTrackers - 1, "", "map[d.multicall2:1]", list},
		{"refused", listedTrackers, 2, topLevelFault(-503, "no"), "map[d.multicall2:1 system.multicall:1]", one},
		{"too long", listedTrackers, 2, response(stringValue(strings.Repeat("x", 1<<20))), "map[d.multicall2:1 system.multicall:1]", one},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &trackersFake{n: loaded, trackers: trackers, refuse: test.refuse}
			client := testClient(t, func(_ string, call xmlrpcMethodCall) string { return fake.answer(t, call) })
			client.MaxResponseSize = 1 << 20
			torrents := make(Torrents, test.ask)
			for i := range torrents {
				torrents[i] = &Torrent{Hash: benchHash(test.ask - 1 - i), TrackerCount: test.each, Tracker: trackerURL("http://before.invalid")}
			}
			if err := client.Trackers(torrents); err != nil {
				t.Fatal(err)
			}
			for i, torrent := range torrents {
				n := test.ask - 1 - i
				want, count := strconv.Itoa(n)+".invalid", test.each
				if strings.Contains(test.asks, "t.is_enabled") {
					if count = 3; n%3 == 0 {
						want, count = "second.invalid", 2
					}
					if n == 7 {
						count = 0
					}
				}
				if n != 7 && (torrent.Tracker == nil || torrent.Tracker.Host != want) || torrent.TrackerCount != count {
					t.Fatalf("torrent %d has tracker %v, one of %d, want %s, one of %d", n, torrent.Tracker, torrent.TrackerCount, want, count)
				}
				if n == 7 && torrent.Tracker != nil {
					t.Errorf("a torrent without trackers got %v", torrent.Tracker)
				}
			}
			if got := fmt.Sprint(fake.requests); got != test.want {
				t.Errorf("requests = %s, want %s", got, test.want)
			}
			if fake.asked != test.asks {
				t.Errorf("it asked for %q, want %q", fake.asked, test.asks)
			}
		})
	}
}

// A connection that fails is not tried again with thousands of calls.
func TestTrackersReportAFailedList(t *testing.T) {
	requests := 0
	client := testClient(t, func(string, xmlrpcMethodCall) string {
		requests++
		return "not XML-RPC"
	})
	if err := client.Trackers(manyTorrents(listedTrackers)); err == nil || requests != 1 {
		t.Fatalf("Trackers = %v after %d requests", err, requests)
	}
}

// List has the trackers' number say how to ask for them, whatever it is asked
// for.
func TestListWithTrackersCountsThem(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName == "system.multicall" {
			return arrayResponse(result(stringValue("https://one.invalid/")))
		}
		if got := strings.Join(requestedGetters(call), " "); got != "d.hash d.name d.is_private d.tracker_size" {
			t.Errorf("asked for %s", got)
		}
		return arrayResponse(rowOf(torrentValues("one", testHash), requestedGetters(call)))
	})
	torrents, err := client.List(ListOptions{Fields: FieldName, Trackers: true})
	if err != nil || len(torrents) != 1 || torrents[0].Tracker == nil || torrents[0].TrackerCount != 1 {
		t.Fatalf("List = %+v, %v", torrents, err)
	}
}

func TestCountAsksForTheSizeOfAView(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName != "view.size" || len(call.Params) != 2 || *call.Params[1].Value.String != "main" {
			t.Errorf("unexpected call %+v", call)
		}
		return response(intValue(3000))
	})
	if count, err := client.Count(); err != nil || count != 3000 {
		t.Fatalf("Count = %d, %v", count, err)
	}
	for name, answer := range map[string]string{"text": response(stringValue("many")), "fault": topLevelFault(-503, "no")} {
		if count, err := testClient(t, func(string, xmlrpcMethodCall) string { return answer }).Count(); err == nil {
			t.Errorf("%s: Count = %d", name, count)
		}
	}
}

// GetTorrents returns the torrents there are, in the order asked for.
func TestGetTorrentsLeavesOutMissingOnes(t *testing.T) {
	for _, words := range missingFaults {
		t.Run(words.version, func(t *testing.T) { testGetTorrents(t, words) })
	}
}

func testGetTorrents(t *testing.T, words missingFault) {
	second := strings.Repeat("B", 40)
	loaded := map[string]map[string]string{testHash: torrentValues("first", testHash), second: torrentValues("second", second)}
	requests, broken, trackerless := 0, "", ""
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		requests++
		var results []string
		for _, nested := range nestedCalls(call) {
			hash, _, _ := strings.Cut(nested.params[0], ":")
			switch values := loaded[hash]; {
			case values == nil:
				results = append(results, fault(words.code, words.torrent))
			case nested.method == broken:
				results = append(results, fault(-503, "broken"))
			case nested.method == "t.multicall" && hash == trackerless:
				results = append(results, result(arrayValue()))
			case nested.method == "t.multicall":
				results = append(results, result(tableOf(nested.params[2:], Tracker{Address: "https://" + hash[:4] + ".invalid/"})))
			default:
				results = append(results, result(values[nested.method]))
			}
		}
		return arrayResponse(results...)
	})
	torrents, err := client.GetTorrents(second, strings.Repeat("C", 40), testHash)
	if err != nil || namesIn(torrents) != "second first" || requests != 1 {
		t.Fatalf("GetTorrents = %s, %v after %d requests", namesIn(torrents), err, requests)
	}
	if torrents[0].Tracker == nil || torrents[0].Tracker.Host != "bbbb.invalid" && torrents[0].Tracker.Host != "BBBB.invalid" {
		t.Errorf("tracker = %v", torrents[0].Tracker)
	}
	trackerless = second
	if torrents, err := client.GetTorrents(second, testHash); err != nil || namesIn(torrents) != "second first" || torrents[0].Tracker != nil || torrents[1].Tracker == nil {
		t.Errorf("a torrent without a tracker: %s, %v", namesIn(torrents), err)
	}
	requests = 1
	if torrents, err := client.GetTorrents(); err != nil || len(torrents) != 0 || requests != 1 {
		t.Errorf("no hashes gave %v, %v after %d requests", torrents, err, requests)
	}
	if _, err := client.GetTorrents(testHash, " "); err == nil || requests != 1 {
		t.Errorf("an empty hash gave %v after %d requests", err, requests)
	}
	broken = "d.directory"
	if _, err := client.GetTorrents(testHash, second); err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "d.directory") {
		t.Errorf("a failed call gave %v", err)
	}
}

// A response the fast decoder gives up on partway is decoded whole, without
// its first rows counting twice.
func TestListsFallBackPartwayWithoutRepeatingRows(t *testing.T) {
	odd := strings.Replace(result(stringValue(strings.Repeat("B", 40))), "<string>", `<string kind="odd">`, 1)
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		return arrayResponse(result(stringValue(testHash)), odd)
	})
	hashes, err := client.Hashes()
	if err != nil || !slices.Equal(hashes, []string{testHash, strings.Repeat("B", 40)}) {
		t.Fatalf("Hashes = %v, %v", hashes, err)
	}
	empty := testClient(t, func(string, xmlrpcMethodCall) string { return response("<array><data/></array>") })
	if hashes, err := empty.Hashes(); err != nil || len(hashes) != 0 {
		t.Fatalf("Hashes of an empty rTorrent = %v, %v", hashes, err)
	}
}

// Connections nests p.multicall in the list of the torrents with peers, which
// the fake checks by name, and counts each one's peers by p.is_incoming.
func TestConnectionsCountIncomingAndOutgoingPeers(t *testing.T) {
	// row is one torrent's row: its one field lists a [flag] per peer.
	row := func(flags ...uint64) string {
		var peers strings.Builder
		for _, flag := range flags {
			peers.WriteString("<value>" + result(intValue(flag)) + "</value>")
		}
		return "<array><data><value><array><data>" + peers.String() + "</data></array></value></data></array>"
	}
	rows := []string{row(1, 0, 1), row(), row(1)}
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		var parameters []string
		for _, param := range call.Params {
			parameters = append(parameters, *param.Value.String)
		}
		if got := call.MethodName + strings.Join(parameters, "|"); got != "d.multicall.filtered|main|d.peers_connected=|p.multicall=,p.is_incoming=" {
			t.Errorf("asked %s", got)
		}
		return arrayResponse(rows...)
	})
	if count, err := client.Connections(); err != nil || count != (Connections{Incoming: 3, Outgoing: 1}) {
		t.Fatalf("Connections = %+v, %v", count, err)
	}
	rows = []string{"<array><data><value>" + intValue(1) + "</value></data></array>"}
	if _, err := client.Connections(); err == nil {
		t.Fatal("a row without peers was accepted")
	}
}

func TestFreeDiskSpacesAskForEachTorrentInOneRequest(t *testing.T) {
	requests := 0
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		requests++
		var results []string
		for i, nested := range nestedCalls(call) {
			if nested.method != "d.free_diskspace" || len(nested.params) != 1 {
				t.Errorf("call %d = %+v", i, nested)
			}
			results = append(results, result(intValue(uint64(i+1)<<30)))
		}
		return arrayResponse(results...)
	})
	free, err := client.FreeDiskSpaces(testHash, strings.Repeat("B", 40))
	if err != nil || !slices.Equal(free, []uint64{1 << 30, 2 << 30}) || requests != 1 {
		t.Fatalf("FreeDiskSpaces = %v, %v after %d requests", free, err, requests)
	}
	if free, err := client.FreeDiskSpaces(); err != nil || free != nil || requests != 1 {
		t.Fatalf("no hashes gave %v, %v after %d requests", free, err, requests)
	}
	if _, err := client.FreeDiskSpaces(" "); err == nil {
		t.Fatal("an empty hash was accepted")
	}
}

// What rTorrent's flags and its message make a torrent's state.
func TestStates(t *testing.T) {
	const (
		timeout = "Tracker: [Timeout was reached]"
		full    = "Low diskspace."
		gone    = "Download registered as completed, but hash check returned unfinished chunks."
		bad     = `Hash check on download completion found bad chunks, consider using "safe_sync".`
		resume  = "Could not resume download: Could not create directory '/downloads/a/b': No such file or directory"
	)
	for _, test := range []struct {
		active, hashing, failed, complete uint64
		message, want                     string
	}{
		{1, 0, 0, 0, "", Leeching},
		{1, 0, 0, 1, "", Seeding},
		{1, 0, 0, 0, timeout, Error},
		{1, 0, 0, 1, timeout, Error},
		{1, 0, 0, 0, full, Error}, // until its tracker answers
		{1, 0, 1, 0, "", Leeching},
		{0, 0, 0, 0, "", Stopped},
		{0, 0, 0, 1, "", Complete},
		{0, 0, 0, 0, timeout, Stopped},
		{0, 0, 0, 1, timeout, Complete},
		{0, 1, 0, 0, "", Hashing},
		{0, 3, 0, 1, "", Hashing},
		{0, 2, 0, 1, timeout, Hashing},
		{0, 2, 0, 0, gone, Hashing}, // checked again
		{0, 0, 1, 0, full, Error},
		{0, 0, 1, 0, timeout, Error}, // what a tracker said to the stop is what is left
		{0, 0, 1, 0, "", Error},
		{0, 2, 1, 0, "", Error}, // its data could not be checked
		{0, 0, 0, 0, gone, Error},
		{0, 0, 0, 0, bad, Error},
		{0, 0, 0, 1, gone, Complete}, // which a later check found
		{0, 0, 0, 1, bad, Complete},
		{0, 0, 0, 0, resume, Error},
		{0, 0, 0, 1, resume, Error},
	} {
		values := torrentValues("x", testHash)
		values["d.is_active"], values["d.hashing"], values["d.hashing_failed"] = intValue(test.active), intValue(test.hashing), intValue(test.failed)
		values["d.complete"], values["d.message"] = intValue(test.complete), stringValue(test.message)
		client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
			return arrayResponse(rowOf(values, requestedGetters(call)))
		})
		torrents, err := client.List(ListOptions{Fields: FieldState})
		if err != nil {
			t.Fatal(err)
		}
		if got := torrents[0]; got.State != test.want || got.Active != (test.active == 1) {
			t.Errorf("%+v is %s, active %v", test, got.State, got.Active)
		}
		// Every torrent that is an error is among those that may be.
		mayHaveError := MayHaveError.holds(func(getter string) *xmlrpcValue {
			var value xmlrpcValue
			if err := xml.Unmarshal([]byte("<value>"+values[getter]+"</value>"), &value); err != nil {
				t.Fatal(err)
			}
			return &value
		})
		if test.want == Error && !mayHaveError {
			t.Errorf("%+v is not among those that may have an error", test)
		}
	}
}
