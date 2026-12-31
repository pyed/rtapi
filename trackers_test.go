package rtapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tableOf answers a t.multicall about trackers, each getter by its name.
func tableOf(getters []string, trackers ...Tracker) string {
	rows := make([]string, len(trackers))
	for i, tracker := range trackers {
		number := func(value int) string { return intValue(uint64(value)) }
		flag := map[bool]string{false: number(0), true: number(1)}
		values := map[string]string{
			"t.url":                stringValue(tracker.Address),
			"t.is_enabled":         flag[tracker.Enabled],
			"t.group":              number(tracker.Group),
			"t.is_busy":            flag[tracker.Busy],
			"t.success_counter":    number(tracker.Answers),
			"t.failed_counter":     number(tracker.Failures),
			"t.success_time_last":  intValue(tracker.Answered),
			"t.failed_time_last":   intValue(tracker.Failed),
			"t.activity_time_next": intValue(tracker.Next),
			"t.latest_sum_peers":   number(tracker.Peers),
			"t.scrape_time_last":   intValue(tracker.Scraped),
			"t.scrape_complete":    number(tracker.Seeders),
			"t.scrape_incomplete":  number(tracker.Leechers),
		}
		row := make([]string, len(getters))
		for j, getter := range getters {
			value, known := values[strings.TrimSuffix(getter, "=")]
			if !known {
				value = stringValue("no value for " + getter)
			}
			row[j] = value
		}
		rows[i] = arrayValue(row...)
	}
	return arrayValue(rows...)
}

// changeTracker does what rTorrent does with a call that changes trackers.
func (h *host) changeTracker(torrent *hosted, call nestedCall) (string, bool) {
	switch call.method {
	case "d.tracker.insert":
		group, _ := strconv.Atoi(call.params[1])
		h.changes = append(h.changes, "+"+call.params[2]+" in "+call.params[1])
		if group > 32 {
			return fault(-503, "Tracker group number invalid."), true
		}
		if h.refuses == torrent.name {
			return fault(-503, "refused"), true
		}
		at := len(torrent.list)
		for i := len(torrent.list) - 1; i >= 0 && torrent.list[i].Group > group; i-- {
			at = i
		}
		torrent.list = slices.Insert(torrent.list, at, Tracker{Address: call.params[2], Enabled: true, Group: group})
	case "t.is_enabled.set":
		_, place, _ := strings.Cut(call.params[0], ":t")
		i, err := strconv.Atoi(place)
		if err != nil || i >= len(torrent.list) {
			return fault(-501, "Invalid index."), true
		}
		torrent.list[i].Enabled = call.params[1] == "1"
		h.changes = append(h.changes, map[string]string{"0": "-", "1": "+"}[call.params[1]]+torrent.list[i].Address)
	default:
		return "", false
	}
	return result(intValue(0)), true
}

func TestGetTrackers(t *testing.T) {
	want := []Tracker{
		{Address: "https://one.invalid/pass/announce", Enabled: true, Group: 1, Busy: true, Answers: 2, Failures: 3,
			Answered: 1700000004, Failed: 1700000005, Next: 1700000006, Peers: 7, Scraped: 1700000008, Seeders: 9, Leechers: 10},
		{Address: "udp://two.invalid"},
	}
	for _, words := range missingFaults {
		client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
			nested := nestedCalls(call)
			if len(nested) != 1 || nested[0].method != "t.multicall" || nested[0].params[1] != "" {
				t.Errorf("called %+v", nested)
			}
			switch nested[0].params[0] {
			case testHash:
				return arrayResponse(result(tableOf(nested[0].params[2:], want...)))
			case otherHash:
				return arrayResponse(result(arrayValue(arrayValue(intValue(1)))))
			}
			return arrayResponse(fault(words.code, words.torrent))
		})
		if got, err := client.GetTrackers(testHash); err != nil || !slices.Equal(got, want) {
			t.Errorf("GetTrackers = %+v, %v", got, err)
		}
		if got, err := client.GetTrackers(strings.Repeat("C", 40)); !errors.Is(err, ErrNotFound) || got != nil {
			t.Errorf("GetTrackers of a torrent that is not there = %+v, %v", got, err)
		}
		if got, err := client.GetTrackers(otherHash); err == nil || got != nil {
			t.Errorf("GetTrackers of nonsense = %+v, %v", got, err)
		}
	}
	if got := want[0].URL(); got == nil || got.Host != "one.invalid" {
		t.Errorf("the URL of the first is %v", got)
	}
}

// One torrent that is gone since it was listed does not hide the others.
func TestTrackersOfATorrentThatIsGone(t *testing.T) {
	for _, words := range missingFaults {
		client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
			var answers []string
			for _, nested := range nestedCalls(call) {
				if nested.params[0] == testHash {
					answers = append(answers, result(tableOf(nested.params[2:], Tracker{Address: "http://one.invalid"}, Tracker{Address: "http://two.invalid", Enabled: true})))
				} else {
					answers = append(answers, fault(words.code, words.torrent))
				}
			}
			return arrayResponse(answers...)
		})
		gone, there := &Torrent{Hash: otherHash, TrackerCount: 2, Tracker: trackerURL("http://before")}, &Torrent{Hash: testHash, TrackerCount: 2}
		if err := client.Trackers(Torrents{gone, there}); err != nil || gone.Tracker != nil || there.Tracker == nil || there.Tracker.Host != "two.invalid" || there.TrackerCount != 1 {
			t.Errorf("Trackers = %v, with %v and %v, one of %d", err, gone.Tracker, there.Tracker, there.TrackerCount)
		}
	}
}

// A torrent goes by its first tracker that is enabled.
func TestTheTrackerATorrentGoesBy(t *testing.T) {
	on, off := func(name string) Tracker { return Tracker{Address: "http://" + name, Enabled: true} }, func(name string) Tracker { return Tracker{Address: "http://" + name} }
	for _, test := range []struct {
		trackers []Tracker
		want     string
		enabled  int
	}{
		{nil, "", 0},
		{[]Tracker{on("a")}, "a", 1},
		{[]Tracker{off("a")}, "a", 0},
		{[]Tracker{on("a"), on("b")}, "a", 2},
		{[]Tracker{off("a"), on("b")}, "b", 1},
		{[]Tracker{off("a"), off("b"), on("c"), off("d"), on("e")}, "c", 2},
		{[]Tracker{off("a"), off("b")}, "a", 0},
	} {
		torrent := &Torrent{Tracker: trackerURL("http://before"), TrackerCount: 9}
		first := torrent.goesBy(test.trackers)
		got := ""
		if torrent.Tracker != nil {
			got = torrent.Tracker.Host
		}
		if got != test.want || torrent.TrackerCount != test.enabled || (first == nil) != (test.want == "") || first != nil && first.Address != "http://"+test.want {
			t.Errorf("with %+v, it goes by %q (%+v), one of %d", test.trackers, got, first, torrent.TrackerCount)
		}
	}
}

func TestAllTrackers(t *testing.T) {
	want := map[string][]Tracker{
		testHash:                {{Address: "http://one.invalid/pass"}, {Address: "http://two.invalid", Enabled: true}},
		otherHash:               {},
		strings.Repeat("C", 40): {{Address: "dht://", Enabled: true}},
	}
	answer := func(call xmlrpcMethodCall) string {
		var rows []string
		for hash, trackers := range want {
			rows = append(rows, arrayValue(stringValue(hash), tableOf([]string{"t.url", "t.is_enabled"}, trackers...)))
		}
		return arrayResponse(rows...)
	}
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if asked := requestedGetters(call); call.MethodName != "d.multicall2" || strings.Join(asked, " ") != "d.hash t.multicall=,t.url=,t.is_enabled" {
			t.Errorf("%s asked for %q", call.MethodName, asked)
		}
		return answer(call)
	})
	got, err := client.AllTrackers()
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("AllTrackers = %v, %v", got, err)
	}
	for name, answer := range map[string]string{
		"a fault":           topLevelFault(-503, "no"),
		"a number for text": arrayResponse(arrayValue(stringValue(testHash), arrayValue(arrayValue(intValue(1), intValue(1))))),
		"text for a number": arrayResponse(arrayValue(stringValue(testHash), arrayValue(arrayValue(stringValue("http://a"), stringValue("yes"))))),
		"no values":         arrayResponse(arrayValue(stringValue(testHash), arrayValue(arrayValue()))),
		"too many values":   arrayResponse(arrayValue(stringValue(testHash), arrayValue(arrayValue(append([]string{stringValue("http://a")}, slices.Repeat([]string{intValue(1)}, 13)...)...)))),
		"no hash":           arrayResponse(arrayValue(intValue(1), arrayValue())),
	} {
		client := testClient(t, func(string, xmlrpcMethodCall) string { return answer })
		if got, err := client.AllTrackers(); err == nil || got != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

const (
	oldTracker = "http://old.invalid:80/s3cret/announce"
	newTracker = "https://new.invalid/s3cret/announce"
)

func moveTracker(address string) string {
	return strings.Replace(address, "http://old.invalid:80/", "https://new.invalid/", 1)
}

// A retrackBench has torrents whose tracker moves, and their session files.
type retrackBench struct {
	*host
	client *Rtorrent
	t      *testing.T
}

func newRetrackBench(t *testing.T) *retrackBench {
	h, client := newHost(t)
	oldWait, oldPause := toldWait, toldPause
	toldWait, toldPause = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { toldWait, toldPause = oldWait, oldPause })
	h.session = h.root + "/it's a $session/"
	if err := os.Mkdir(filepath.Join(h.disk, "it's a $session"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &retrackBench{h, client, t}
}

// hashFor is a hash of one letter.
func hashFor(letter string) string { return strings.Repeat(letter, 40) }

// load adds a torrent with trackers, and with more in its session file.
func (b *retrackBench) load(letter string, more map[string]any, trackers ...Tracker) *Torrent {
	b.t.Helper()
	torrent := &hosted{name: letter, list: trackers}
	b.torrents[hashFor(letter)] = torrent
	file := map[string]any{"info": infoOf(letter), "url-list": "http://web.invalid/" + letter, "comment": "about " + letter, "creation date": 1700000000}
	if len(trackers) > 0 {
		file["announce"] = trackers[0].Address
	}
	for key, value := range more {
		file[key] = value
	}
	b.write("it's a $session/"+hashFor(letter)+".torrent", string(bencode(file)))
	return &Torrent{Hash: hashFor(letter)}
}

// infoOf is an info dictionary with every byte there is.
func infoOf(name string) map[string]any {
	var pieces strings.Builder
	for i := range 5000 {
		pieces.WriteByte(byte(i))
	}
	return map[string]any{"name": name, "length": 1, "piece length": 16384, "pieces": pieces.String()}
}

// fileOf is what a torrent's session file has now, but for its info dictionary
// and what follows that, which must be as they were.
func (b *retrackBench) fileOf(letter string) string {
	b.t.Helper()
	data, err := os.ReadFile(filepath.Join(b.disk, "it's a $session", hashFor(letter)+".torrent"))
	if err != nil {
		b.t.Fatal(err)
	}
	rest := slices.Concat([]byte("4:info"), bencode(infoOf(letter)), []byte("8:url-list"), bencode("http://web.invalid/"+letter), []byte("e"))
	head, whole := bytes.CutSuffix(data, rest)
	if !whole {
		b.t.Fatalf("the file of %s is broken: %q", letter, data)
	}
	return string(head)
}

// listOf is a torrent's trackers now, those that are disabled in brackets.
func (b *retrackBench) listOf(letter string) string {
	var list []string
	for _, tracker := range b.torrents[hashFor(letter)].list {
		name := fmt.Sprintf("%d:%s", tracker.Group, tracker.Address)
		if !tracker.Enabled {
			name = "(" + name + ")"
		}
		list = append(list, name)
	}
	return strings.Join(list, " ")
}

func (b *retrackBench) left() string {
	b.t.Helper()
	found, err := filepath.Glob(filepath.Join(b.disk, "it's a $session", "*.rtapi*"))
	if err != nil {
		b.t.Fatal(err)
	}
	return strings.Join(found, " ")
}

func TestReplaceTrackers(t *testing.T) {
	b := newRetrackBench(t)
	on := func(address string, group int) Tracker { return Tracker{Address: address, Enabled: true, Group: group} }
	alone := b.load("A", nil, on(oldTracker, 0))
	// Its groups come in the order of the file, and the first address counts for
	// nothing when there is a list.
	several := b.load("B", map[string]any{"announce-list": []any{
		[]any{"udp://first.invalid", " " + oldTracker + "\n"}, []any{"http://old.invalid:80/s3cret/announce?more", "http://old.invalid:81/"}, []any{"http://last.invalid"}}},
		on("udp://first.invalid", 0), on(oldTracker, 0), Tracker{Address: "http://off.invalid"}, on("http://old.invalid:80/s3cret/announce?more", 1), on("http://old.invalid:81/", 1), on("http://last.invalid", 40), on("dht://", 41))
	other := b.load("C", nil, on("http://other.invalid/", 0))
	// Somebody turned this one off.
	off := b.load("D", nil, Tracker{Address: oldTracker}, on("http://other.invalid/", 0))
	before := b.fileOf("C") + b.fileOf("D")

	if err := b.client.ReplaceTrackers(moveTracker, alone, several, other, off); err != nil {
		t.Fatal(err)
	}
	for letter, want := range map[string]string{
		"A": "(0:" + oldTracker + ") 0:" + newTracker,
		"B": "0:udp://first.invalid (0:" + oldTracker + ") (0:http://off.invalid) 0:" + newTracker + " (1:http://old.invalid:80/s3cret/announce?more) 1:http://old.invalid:81/ 1:" + newTracker + "?more 40:http://last.invalid 41:dht://",
		"C": "0:http://other.invalid/",
		"D": "(0:" + oldTracker + ") 0:http://other.invalid/",
	} {
		if got := b.listOf(letter); got != want {
			t.Errorf("the trackers of %s are %s, want %s", letter, got, want)
		}
	}
	for letter, want := range map[string]map[string]any{
		"A": {"announce": newTracker},
		"B": {"announce": "udp://first.invalid", "announce-list": []any{[]any{"udp://first.invalid", newTracker}, []any{newTracker + "?more", "http://old.invalid:81/"}, []any{"http://last.invalid"}}},
	} {
		want["comment"], want["creation date"] = "about "+letter, 1700000000
		if head := string(bytes.TrimSuffix(bencode(want), []byte("e"))); b.fileOf(letter) != head {
			t.Errorf("the file of %s begins with %q, want %q", letter, b.fileOf(letter), head)
		}
	}
	if got := b.fileOf("C") + b.fileOf("D"); got != before {
		t.Errorf("other files changed to %q", got)
	}
	// Each step is one request for all of them, and the script runs twice: to
	// read, and to write. The new one is added before the old one is disabled.
	want := []string{
		"+" + newTracker + " in 0", "+" + newTracker + " in 0", "+" + newTracker + "?more in 1",
		"-" + oldTracker, "-" + oldTracker, "-http://old.invalid:80/s3cret/announce?more",
		"d.save_resume A", "d.save_resume B",
	}
	if !slices.Equal(b.changes, want) || b.runs != 2 || b.left() != "" {
		t.Errorf("after %d runs, it changed %q, and left %s", b.runs, b.changes, b.left())
	}

	// Once more there is nothing to do.
	b.changes, b.runs = nil, 0
	if err := b.client.ReplaceTrackers(moveTracker, other, off); err != nil || len(b.changes) > 0 || b.runs != 0 {
		t.Errorf("with nothing to change: %v, %d runs, %q", err, b.runs, b.changes)
	}
	if err := b.client.ReplaceTrackers(moveTracker); err != nil {
		t.Errorf("without torrents: %v", err)
	}

	// And back, where the old one is still listed.
	back := func(address string) string {
		return strings.Replace(address, "https://new.invalid/", "http://old.invalid:80/", 1)
	}
	if err := b.client.ReplaceTrackers(back, alone); err != nil {
		t.Fatal(err)
	}
	if got, want := b.listOf("A"), "0:"+oldTracker+" (0:"+newTracker+")"; got != want || !strings.Contains(b.fileOf("A"), oldTracker) {
		t.Errorf("after going back, its trackers are %s, want %s, and its file has %s", got, want, b.fileOf("A"))
	}
}

// Another program can have rTorrent write the old address into a file again.
func TestReplaceTrackersMendsFiles(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.load("A", nil, Tracker{Address: oldTracker}, Tracker{Address: newTracker, Enabled: true})
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err != nil {
		t.Fatal(err)
	}
	if got := b.fileOf("A"); !strings.Contains(got, newTracker) || strings.Contains(got, oldTracker) {
		t.Errorf("its file has %s", got)
	}
	if want := []string{"d.save_resume A"}; !slices.Equal(b.changes, want) {
		t.Errorf("it changed %q", b.changes)
	}
	// A file that is as it should be is read, and not written.
	b.runs = 0
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err != nil || b.runs != 1 {
		t.Errorf("with a file that is right: %v after %d runs", err, b.runs)
	}
}

// Two addresses can have the same successor, and one can be listed twice.
func TestReplaceTrackersThatBecomeOne(t *testing.T) {
	b := newRetrackBench(t)
	secure := strings.Replace(oldTracker, "http://old.invalid:80", "https://old.invalid", 1)
	torrent := b.load("A", map[string]any{"announce-list": []any{[]any{oldTracker, secure}, []any{oldTracker}}},
		Tracker{Address: oldTracker, Enabled: true}, Tracker{Address: secure, Enabled: true, Group: 1}, Tracker{Address: oldTracker, Group: 2})
	both := func(address string) string {
		if strings.Contains(address, "old.invalid") {
			return newTracker
		}
		return address
	}
	if err := b.client.ReplaceTrackers(both, torrent); err != nil {
		t.Fatal(err)
	}
	if got, want := b.listOf("A"), "(0:"+oldTracker+") 0:"+newTracker+" (1:"+secure+") (2:"+oldTracker+")"; got != want {
		t.Errorf("its trackers are %s, want %s", got, want)
	}
	if got := b.fileOf("A"); strings.Count(got, newTracker) != 2 || strings.Contains(got, "old.invalid") { // announce, and a list of one list
		t.Errorf("its file has %s", got)
	}
}

// A torrent can go while its trackers change.
func TestReplaceTrackersOfATorrentThatGoes(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.load("A", nil, Tracker{Address: oldTracker, Enabled: true})
	b.onLook = func(*hosted) { delete(b.torrents, torrent.Hash) }
	var batch *BatchError
	if err := b.client.ReplaceTrackers(moveTracker, torrent); !errors.As(err, &batch) || !errors.Is(batch.Failed[torrent.Hash], ErrNotFound) || len(batch.Unconfirmed) > 0 {
		t.Errorf("ReplaceTrackers = %v", err)
	}
}

// The trackers of a torrent change places while they are changed, and one can
// be busy.
func TestReplaceTrackersLooksAgain(t *testing.T) {
	b := newRetrackBench(t)
	brief := toldWait
	toldWait = 20 * time.Second // however long five looks take
	torrent := b.load("A", nil, Tracker{Address: "http://one.invalid/", Enabled: true}, Tracker{Address: oldTracker, Enabled: true, Busy: true})
	looks, wrong := 0, false
	b.onLook = func(torrent *hosted) {
		looks++
		for i := range torrent.list {
			torrent.list[i].Busy = torrent.list[i].Address == oldTracker && looks < 5
		}
		if looks == 3 { // somebody adds one
			torrent.list = append(torrent.list, Tracker{Address: "http://added.invalid/", Enabled: true, Group: 1})
		}
		if looks == 5 {
			// This answer is out of date when the next call comes: the places
			// have changed since.
			wrong = true
		}
	}
	b.client = testClient(t, func(payload string, call xmlrpcMethodCall) string {
		answer := b.answer(payload, call)
		b.mu.Lock()
		defer b.mu.Unlock()
		if list := b.torrents[torrent.Hash].list; wrong {
			wrong = false
			list[0], list[1] = list[1], list[0]
		}
		return answer
	})
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err != nil {
		t.Fatal(err)
	}
	if got, want := b.listOf("A"), "(0:"+oldTracker+") 0:http://one.invalid/ 0:"+newTracker+" 1:http://added.invalid/"; got != want {
		t.Errorf("its trackers are %s, want %s", got, want)
	}
	want := []string{"+" + newTracker + " in 0", "-http://one.invalid/", "-" + oldTracker, "+http://one.invalid/", "d.save_resume A"}
	got := slices.Clone(b.changes)
	slices.Sort(got[1:4])
	slices.Sort(want[1:4])
	if !slices.Equal(got, want) {
		t.Errorf("it changed %q, want %q", b.changes, want)
	}

	// One that stays busy is disabled all the same after a while.
	b.changes, b.onLook, toldWait = nil, nil, brief
	stuck := b.load("B", nil, Tracker{Address: oldTracker, Enabled: true, Busy: true})
	start := time.Now()
	if err := b.client.ReplaceTrackers(moveTracker, stuck); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < toldWait || took > toldWait+5*time.Second || b.listOf("B") != "(0:"+oldTracker+") 0:"+newTracker {
		t.Errorf("after %s, its trackers are %s", took, b.listOf("B"))
	}
}

func TestReplaceTrackersWaitsForSession(t *testing.T) {
	b := newRetrackBench(t)
	var torrents []*Torrent
	for _, letter := range []string{"A", "B", "C"} {
		torrent := b.load(letter, nil, Tracker{Address: oldTracker, Enabled: true})
		torrents = append(torrents, torrent)
		if letter != "B" {
			file := filepath.Join(b.disk, "it's a $session", torrent.Hash+".torrent")
			if err := os.Rename(file, file+".new"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A and C appear just after the first read. Reading B twice would
	// return a broken file. The write script also uses head, on stdin.
	b.tool("head", `case "$3" in
	*.torrent)
		if [ -f "$3.new" ]; then mv "$3.new" "$3"; exit 1; fi
		if [ -f "$3.read" ]; then echo broken; exit; fi
		touch "$3.read" ;;
esac
exec /usr/bin/head "$@"`)
	if err := b.client.ReplaceTrackers(moveTracker, torrents...); err != nil {
		t.Fatal(err)
	}
	if b.runs != 3 {
		t.Errorf("it took %d runs, want two reads and one write", b.runs)
	}
	for _, letter := range []string{"A", "B", "C"} {
		if !strings.Contains(b.fileOf(letter), newTracker) || b.listOf(letter) != "(0:"+oldTracker+") 0:"+newTracker {
			t.Errorf("%s did not change on disk and in rTorrent", letter)
		}
	}
}

func TestReplaceTrackersThatFails(t *testing.T) {
	b := newRetrackBench(t)
	// More than fit in one go, of which some cannot change.
	normally := changedTogether
	changedTogether = 7
	t.Cleanup(func() { changedTogether = normally })
	var torrents []*Torrent
	for i := range changedTogether + 3 {
		letter := string(rune('A' + i%6))
		hash := fmt.Sprintf("%s%02d%s", letter, i, hashFor(letter)[3:])
		b.torrents[hash] = &hosted{name: hash, list: []Tracker{{Address: oldTracker, Enabled: true}}}
		b.write("it's a $session/"+hash+".torrent", string(bencode(map[string]any{"announce": oldTracker, "info": infoOf(hash)})))
		torrents = append(torrents, &Torrent{Hash: hash})
	}
	const missing, broken, folder, changed, refused, gone = 0, 1, 2, 4, 5, 8
	file := func(i int) string { return filepath.Join(b.disk, "it's a $session", torrents[i].Hash+".torrent") }
	if err := errors.Join(os.Remove(file(missing)), os.WriteFile(file(broken), []byte("d8:announce99:short"), 0o644),
		os.Mkdir(file(folder)+".rtapi", 0o755), os.WriteFile(file(changed), []byte("no torrent"), 0o644)); err != nil {
		t.Fatal(err)
	}
	b.refuses = torrents[refused].Hash
	delete(b.torrents, torrents[gone].Hash)

	err := b.client.ReplaceTrackers(moveTracker, torrents...)
	var batch *BatchError
	if !errors.As(err, &batch) || len(batch.Unconfirmed) != 0 {
		t.Fatalf("ReplaceTrackers = %v", err)
	}
	for i, says := range map[int]string{missing: "rTorrent cannot read " + b.session, broken: ".torrent file ends too early",
		folder: "rTorrent cannot change " + b.session + torrents[folder].Hash + ".torrent: ", changed: ".torrent file is not one", refused: "refused", gone: "Could not find info-hash"} {
		if got := batch.Failed[torrents[i].Hash]; got == nil || !strings.Contains(got.Error(), says) || errors.Is(got, ErrNotFound) != (i == gone) {
			t.Errorf("torrent %d failed with %v, want %q", i, got, says)
		}
	}
	if len(batch.Failed) != 6 || !strings.HasPrefix(err.Error(), "rtapi: replace trackers: ") || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("%d failed: %v", len(batch.Failed), err)
	}
	for i, torrent := range torrents {
		data, _ := os.ReadFile(file(i))
		if want := batch.Failed[torrent.Hash] == nil || i == refused || i == gone; i != gone && strings.Contains(string(data), newTracker) != want {
			t.Errorf("the file of torrent %d is changed: %v", i, !want)
		}
		if hosted := b.torrents[torrent.Hash]; hosted != nil && hosted.list[0].Enabled != (batch.Failed[torrent.Hash] != nil) {
			t.Errorf("the old tracker of torrent %d is enabled: %v", i, hosted.list[0].Enabled)
		}
	}
	if b.runs != 8 {
		t.Errorf("it took %d runs, want two batches of two and four retries of the missing file", b.runs)
	}
	if got := b.left(); got != filepath.FromSlash(file(folder)+".rtapi") {
		t.Errorf("it left %s", got)
	}
}

// A script that does not come to its end changes no file for the worse.
func TestReplaceTrackersInTrouble(t *testing.T) {
	for _, test := range []struct{ name, tool, script, says string }{
		{"without base64", "base64", "exit 127", "rTorrent cannot read"},
		{"a full disk", "tail", `[ "$2" = "+1" ] && exit; /usr/bin/tail "$@" | /usr/bin/head -c 6; [ "$TAILED" ] || exit 0; echo "tail: write error: No space left on device" >&2; exit 1`, "it came out wrong"},
		{"a program that fails", "mv", `echo "mv: cannot move it: Read-only file system" >&2; exit 1`, ".torrent: Read-only file system"},
		{"a program that says nothing", "mv", "exit 1", ".torrent: it failed"},
		{"another file", "tail", "echo 4:name", ".torrent: it is not as it was"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newRetrackBench(t)
			torrent := b.load("A", nil, Tracker{Address: oldTracker, Enabled: true})
			before := b.fileOf("A")
			b.tool(test.tool, test.script)
			err := b.client.ReplaceTrackers(moveTracker, torrent)
			if err == nil || !strings.Contains(err.Error(), test.says) {
				t.Errorf("ReplaceTrackers = %v, want %q", err, test.says)
			}
			if got := b.fileOf("A"); got != before || b.left() != "" || len(b.changes) > 0 {
				t.Errorf("the file has %q now, %s is left, and it changed %q", got, b.left(), b.changes)
			}
		})
	}

	b := newRetrackBench(t)
	torrent := b.load("A", nil, Tracker{Address: oldTracker, Enabled: true})
	session := b.session
	b.session += "gone"
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err == nil || !strings.Contains(err.Error(), "cannot run a shell in its session directory") || len(b.changes) > 0 {
		t.Errorf("without its session directory: %v, %q", err, b.changes)
	}
	// Without a session, rTorrent forgets its torrents anyway.
	b.session, b.runs = "", 0
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err != nil || b.runs != 0 || b.listOf("A") != "(0:"+oldTracker+") 0:"+newTracker {
		t.Errorf("without a session: %v, %s after %d runs", err, b.listOf("A"), b.runs)
	}
	b.session = session

	for _, address := range []string{"", "new.invalid", "HTTP://new.invalid/", "dht://", "http://", "http:///s3cret", "http://new.invalid/s3cret\n", "wss://new.invalid/", "http://new.invalid:port/s3cret", "http://new.invalid/s3cret\xff"} {
		torrent := b.load("B", nil, Tracker{Address: oldTracker, Enabled: true})
		b.runs, b.changes = 0, nil
		err := b.client.ReplaceTrackers(func(string) string { return address }, torrent)
		if err == nil || strings.Contains(err.Error(), "s3cret") || b.runs != 0 || len(b.changes) > 0 {
			t.Errorf("with the address %q: %v, %d runs, %q", address, err, b.runs, b.changes)
		}
	}
}

// When rTorrent stops answering, the torrents that may have changed are told
// from those that have.
func TestReplaceTrackersWithoutAnAnswer(t *testing.T) {
	for _, refused := range []string{"d.tracker.insert", "t.is_enabled.set"} {
		b := newRetrackBench(t)
		torrents := []*Torrent{b.load("A", nil, Tracker{Address: oldTracker, Enabled: true}), b.load("B", nil, Tracker{Address: oldTracker, Enabled: true})}
		delete(b.torrents, torrents[0].Hash)
		b.refusesTo = refused
		var batch *BatchError
		if err := b.client.ReplaceTrackers(moveTracker, torrents...); !errors.As(err, &batch) || !slices.Equal(batch.Unconfirmed, []string{torrents[1].Hash}) || len(batch.Failed) != 1 {
			t.Errorf("refusing %s: %v, %+v", refused, err, batch)
		}
	}
	b := newRetrackBench(t)
	torrent := b.load("A", nil, Tracker{Address: oldTracker, Enabled: true, Busy: true})
	ctx, cancel := context.WithCancel(t.Context())
	b.onLook = func(*hosted) {
		if len(b.changes) > 0 {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
	}
	toldWait = time.Hour
	start := time.Now()
	if err := b.client.ReplaceTrackersContext(ctx, moveTracker, torrent); !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
		t.Errorf("given up after %s: %v", time.Since(start), err)
	}
	// Something that undoes each step does not keep it forever.
	b = newRetrackBench(t)
	torrent = b.load("A", nil, Tracker{Address: oldTracker, Enabled: true})
	b.onLook = func(torrent *hosted) { torrent.list[0].Enabled = true }
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err == nil || !strings.Contains(err.Error(), "does not keep to the new address") {
		t.Errorf("with a tracker that is enabled again: %v", err)
	}
}

// The start of a file is read, and all of it when it has more trackers.
func TestReplaceTrackersOfALongFile(t *testing.T) {
	b := newRetrackBench(t)
	var list []any
	var trackers []Tracker
	for i := range 200 {
		address := fmt.Sprintf("http://%d.invalid/announce", i)
		list, trackers = append(list, []any{address}), append(trackers, Tracker{Address: address, Enabled: true, Group: i})
	}
	list, trackers = append(list, []any{oldTracker}), append(trackers, Tracker{Address: oldTracker, Enabled: true, Group: 200})
	torrent := b.load("A", map[string]any{"announce-list": list}, trackers...)
	if err := b.client.ReplaceTrackers(moveTracker, torrent); err != nil {
		t.Fatal(err)
	}
	if got := b.fileOf("A"); len(got) < headSize || !strings.Contains(got, newTracker) || strings.Contains(got, oldTracker) || b.runs != 3 {
		t.Errorf("after %d runs, %d bytes come before the info dictionary", b.runs, len(got))
	}
	// The group is one that rTorrent takes.
	if want := "+" + newTracker + " in 32"; b.changes[0] != want {
		t.Errorf("it changed %q, want %q", b.changes[0], want)
	}
}

func TestReplaceAnnounce(t *testing.T) {
	next := map[string]string{"a": "A!", "b": "A!", "c": "C"}
	for _, test := range []struct{ file, want string }{
		{"d8:announce1:a4:infode", "d8:announce2:A!"},
		{"d8:announce1:x4:infode", "d8:announce1:x"},
		{"d4:infode", "d"},
		{"d0:1:a8:announce1:a7:comment1:a5:thingd1:a1:ae6:thingsli-1e1:ae4:infode", "d0:1:a8:announce2:A!7:comment1:a5:thingd1:a1:ae6:thingsli-1e1:ae"},
		// What comes twice, or is there already, comes once.
		{"d13:announce-listll1:ael1:bel1:cee4:infode", "d13:announce-listll2:A!el1:Cee"},
		{"d13:announce-listll1:a1:xel1:x2:A!ee4:infode", "d13:announce-listll1:xel1:x2:A!ee"},
		{"d13:announce-listll1:xel1:xee4:infode", "d13:announce-listll1:xel1:xee"},
		{"d13:announce-listll1:ael3: A!ee4:infode", "d13:announce-listll3: A!ee"},
		{"d13:announce-listlleli7eed1:a1:aee4:infode", "d13:announce-listlleli7eed1:a1:aee"},
		{"d13:announce-listl1:ae8:announce1:b4:infode", "d13:announce-listl2:A!e8:announce2:A!"},
		{"d13:announce-listle4:infode", "d13:announce-listle"},
	} {
		length, head, err := replaceAnnounce([]byte(test.file), next)
		if err != nil || string(head) != test.want || test.file[length:] != "4:infode" {
			t.Errorf("%s became %s (%d bytes), %v, want %s", test.file, head, length, err, test.want)
		}
	}
	whole := "d8:announce1:a13:announce-listll1:aeli-12eee3:key2:xy4:info"
	for i := 1; i < len(whole); i++ {
		if _, _, err := replaceAnnounce([]byte(whole[:i]), next); !errors.Is(err, errCutShort) {
			t.Errorf("%q gave %v", whole[:i], err)
		}
	}
	for _, broken := range []string{"", "l8:announcee", "d8:announce1:ae", "dxx1:a", "d-1:a", "d99999999999:a", "d1:a" + strings.Repeat("l", 40), "d1:ax4:info", "di5e1:a4:info"} {
		if _, head, err := replaceAnnounce([]byte(broken), next); err == nil || errors.Is(err, errCutShort) {
			t.Errorf("%q became %q, %v", broken, head, err)
		}
	}
}

// Whatever a file has, only addresses that change make its start differ, and
// what follows is found where it is.
func FuzzReplaceAnnounce(f *testing.F) {
	for _, seed := range []string{"d8:announce1:a4:infode", "d13:announce-listll1:ael1:bee7:comment1:a4:infode", "d1:ali-1ed1:a1:bee4:info", "d8:announce", "de", "d1:"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		length, head, err := replaceAnnounce(data, nil)
		if err != nil {
			return
		}
		if !bytes.HasPrefix(bytes.TrimLeft(data[length:], "0"), []byte("4:info")) {
			t.Fatalf("%q: the info dictionary is said to be at %d", data, length)
		}
		again, same, err := replaceAnnounce(append(slices.Clone(head), data[length:]...), nil)
		if err != nil || again != len(head) || !bytes.Equal(same, head) {
			t.Fatalf("%q became %q, and then %q, %v", data, head, same, err)
		}
		_, changed, err := replaceAnnounce(data, map[string]string{"a": "b"})
		if err != nil {
			t.Fatalf("%q: %v", data, err)
		}
		if at, _, err := replaceAnnounce(append(slices.Clone(changed), data[length:]...), nil); err != nil || at != len(changed) {
			t.Fatalf("%q became %q, which is broken: %v", data, changed, err)
		}
	})
}
