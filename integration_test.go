package rtapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// bencode encodes strings, ints, lists, and dictionaries, for test torrents.
func bencode(value any) []byte {
	var out bytes.Buffer
	var encode func(any)
	encode = func(value any) {
		switch v := value.(type) {
		case string:
			fmt.Fprintf(&out, "%d:%s", len(v), v)
		case int:
			fmt.Fprintf(&out, "i%de", v)
		case []any:
			out.WriteByte('l')
			for _, item := range v {
				encode(item)
			}
			out.WriteByte('e')
		case map[string]any:
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			out.WriteByte('d')
			for _, key := range keys {
				encode(key)
				encode(v[key])
			}
			out.WriteByte('e')
		default:
			panic(fmt.Sprintf("bencode: %T", value))
		}
	}
	encode(value)
	return out.Bytes()
}

// testTorrent returns a .torrent file for info, and its info-hash.
func testTorrent(info map[string]any, announce string) ([]byte, string) {
	info["piece length"] = 16384
	info["pieces"] = strings.Repeat("\x01", 20)
	sum := sha1.Sum(bencode(info))
	metainfo := map[string]any{"info": info}
	if announce != "" {
		metainfo["announce"] = announce
	}
	return bencode(metainfo), strings.ToUpper(hex.EncodeToString(sum[:]))
}

// dataTorrent is testTorrent for a file of data that rTorrent can check.
func dataTorrent(name string, data []byte) ([]byte, string) {
	info := map[string]any{"name": name, "length": len(data), "piece length": 16384, "pieces": pieceSums(data)}
	sum := sha1.Sum(bencode(info))
	return bencode(map[string]any{"info": info, "announce": "http://data.invalid/announce"}), strings.ToUpper(hex.EncodeToString(sum[:]))
}

// pieceSums are the checksums of data's pieces, as an info dictionary has them.
func pieceSums(data []byte) string {
	var sums strings.Builder
	for piece := range slices.Chunk(data, 16384) {
		sum := sha1.Sum(piece)
		sums.Write(sum[:])
	}
	return sums.String()
}

// TestIntegrationAgainstRTorrent runs the client against a real rTorrent,
// whose SCGI address RTAPI_TEST_RTORRENT gives; CI starts one. It loads two
// stopped torrents, uses every call, and removes them again.
func TestIntegrationAgainstRTorrent(t *testing.T) {
	address := os.Getenv("RTAPI_TEST_RTORRENT")
	if address == "" {
		t.Skip("set RTAPI_TEST_RTORRENT to an rTorrent SCGI address to run")
	}
	ctx := context.Background()
	rt, err := NewRtorrentContext(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("rTorrent %s", rt.Version)
	dir := t.TempDir()

	singleName := `Ünïcødé & <single> "file" 日本.bin`
	single, singleHash := testTorrent(map[string]any{"name": singleName, "length": 1000}, "http://tracker.invalid:6969/announce")
	multi, multiHash := testTorrent(map[string]any{"name": "multi folder", "private": 1, "files": []any{
		map[string]any{"length": 10, "path": []any{"a.txt"}},
		map[string]any{"length": 20, "path": []any{"sub", "b.txt"}},
	}}, "http://other.invalid/announce")
	if err := rt.DownloadRawContext(ctx, single, &DotTorrentWithOptions{Stopped: true, Dir: dir, Label: "rtapi test"}); err != nil {
		t.Fatal(err)
	}
	// rTorrent parses a load's directory and label as command arguments, so
	// quotes, backslashes, dollar signs, and characters strconv.Quote would
	// escape must arrive as they are.
	oddDir, oddLabel := path.Join(dir, `quote" back\slash $1 zero`+"​width é"), `rtapi "label" \ $2`
	if err := rt.DownloadRawContext(ctx, multi, &DotTorrentWithOptions{Stopped: true, Dir: oddDir, Label: oddLabel}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rt.DeleteMetadata(&Torrent{Hash: singleHash}, &Torrent{Hash: multiHash})
	})

	waitLoaded(t, rt, singleHash, multiHash)

	// rTorrent's own responses take the fast decoding path.
	req, err := buildTorrentsRequest()
	if err != nil {
		t.Fatal(err)
	}
	body, err := rt.send(ctx, encode(req))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := readResponse(body, DefaultMaxResponseSize, -1)
	body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodeFast(payload[bytes.Index(payload, []byte("<methodResponse")):]); !ok {
		t.Fatalf("rTorrent's torrent list falls back to encoding/xml:\n%.2000s", payload)
	}

	torrents, err := rt.ListContext(ctx, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	find := func(torrents Torrents, hash string) *Torrent {
		t.Helper()
		for _, torrent := range torrents {
			if torrent.Hash == hash {
				return torrent
			}
		}
		t.Fatalf("torrent %s is missing", hash)
		return nil
	}
	s, m := find(torrents, singleHash), find(torrents, multiHash)
	if s.Name != singleName || s.Size != 1000 || s.MultiFile || s.Label != "rtapi test" || s.State != Stopped || s.Tracker != nil || s.Private || s.TrackerCount != 1 {
		t.Errorf("single-file torrent = %+v", s)
	}
	if m.Name != "multi folder" || m.Size != 30 || !m.MultiFile || m.Directory != path.Join(oddDir, "multi folder") || !m.Private || m.Label != oddLabel || m.TrackerCount != 1 {
		t.Errorf("multi-file torrent = %+v", m)
	}
	if s.Directory != dir {
		t.Errorf("single-file directory = %q, want %q", s.Directory, dir)
	}
	// Torrents loaded stopped have not started yet.
	if s.Age == 0 || s.Started != 0 {
		t.Errorf("loaded stopped: Age = %d, Started = %d; want Age set and Started 0", s.Age, s.Started)
	}
	// Nothing is downloaded, and nothing is skipped, so all of it is left.
	if s.Left != 1000 || s.Partial || s.DownTotal != 0 || m.Left != 30 || m.Partial {
		t.Errorf("Left, Partial, DownTotal = %d, %v, %d and %d, %v", s.Left, s.Partial, s.DownTotal, m.Left, m.Partial)
	}
	some, err := rt.ListContext(ctx, ListOptions{Fields: FieldName | FieldSize})
	if err != nil {
		t.Fatal(err)
	}
	if got := find(some, singleHash); got.Name != singleName || got.Size != 1000 || got.Left != 1000 || got.Directory != "" {
		t.Errorf("a list of names and sizes gave %+v", got)
	}
	if count, err := rt.CountContext(ctx); err != nil || count != len(some) {
		t.Errorf("Count = %d, %v; the list has %d", count, err, len(some))
	}
	transfers, err := rt.TransfersContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(transfers, Transfer{Hash: singleHash}) || !slices.Contains(transfers, Transfer{Hash: multiHash}) {
		t.Errorf("Transfers = %+v, want both new torrents, with nothing transferred", transfers)
	}
	if err := rt.TrackersContext(ctx, Torrents{s, m}); err != nil {
		t.Fatal(err)
	}
	if s.Tracker == nil || s.Tracker.Host != "tracker.invalid:6969" {
		t.Errorf("tracker = %v", s.Tracker)
	}
	// Calls on thousands of torrents stay within rTorrent's request limit. The
	// trackers of thousands come with the list, unless there are many each.
	for _, each := range []int{1, manyTrackers} {
		library := make(Torrents, 3000)
		for i := range library {
			library[i] = &Torrent{Hash: singleHash, TrackerCount: each}
		}
		if err := rt.TrackersContext(ctx, library); err != nil || library[2999].Tracker == nil || library[2999].Tracker.Host != "tracker.invalid:6969" {
			t.Errorf("trackers of 3,000 torrents that have %d: %v, %v", each, library[2999].Tracker, err)
		}
	}
	checkTrackerless(t, rt)
	checkConditions(t, rt, address)
	checkStart(t, rt)
	checkMove(t, rt)
	checkFarewell(t, rt)
	loadLarge(t, rt)
	all, err := rt.TorrentsContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := find(all, singleHash); got.Tracker == nil || got.Name != singleName {
		t.Errorf("Torrents gave %+v", got)
	}
	got, err := rt.GetTorrentContext(ctx, singleHash)
	if err != nil || got.Name != singleName || got.Tracker == nil {
		t.Errorf("GetTorrent = %+v, %v", got, err)
	}
	if _, err := rt.GetTorrentContext(ctx, strings.Repeat("0", 40)); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetTorrent of a torrent that is not loaded = %v", err)
	}
	if got, err := rt.GetTorrentsContext(ctx, multiHash, strings.Repeat("0", 40), singleHash); err != nil || len(got) != 2 || got[0].Hash != multiHash || got[1].Name != singleName {
		t.Errorf("GetTorrents = %v, %v", got, err)
	}

	files, err := rt.FilesContext(ctx, multiHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "a.txt" || files[1].Path != "sub/b.txt" || files[1].Size != 20 || files[0].Priority != FileNormal {
		t.Fatalf("files = %+v", files)
	}
	if err := rt.SetFilePrioritiesContext(ctx, multiHash, map[int]FilePriority{0: FileSkip, 1: FileHigh}); err != nil {
		t.Fatal(err)
	}
	if files, err = rt.FilesContext(ctx, multiHash); err != nil || files[0].Priority != FileSkip || files[1].Priority != FileHigh {
		t.Fatalf("files after setting priorities = %+v, %v", files, err)
	}

	if err := rt.SetLabelContext(ctx, "rtapi%20relabeled", m); err != nil {
		t.Fatal(err)
	}
	if got, err := rt.GetTorrentContext(ctx, multiHash); err != nil {
		t.Error(err)
	} else if got.Label != "rtapi%20relabeled" {
		t.Errorf("label after SetLabel = %q", got.Label)
	}

	down, up, err := rt.GlobalLimitsContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SetGlobalLimitsContext(ctx, 3<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	if newDown, newUp, err := rt.GlobalLimitsContext(ctx); err != nil || newDown != 3<<20 || newUp != 1<<20 {
		t.Errorf("limits = %d, %d, %v", newDown, newUp, err)
	}
	if err := rt.SetGlobalLimitsContext(ctx, down, up); err != nil {
		t.Fatal(err)
	}
	if stats, err := rt.StatsContext(ctx); err != nil || stats.PID <= 0 || !strings.HasSuffix(stats.Session, "/session/") || time.Since(stats.Time).Abs() > time.Minute {
		t.Errorf("Stats = %+v, %v; want rTorrent's process ID, session directory, and time", stats, err)
	}
	if _, _, err := rt.SpeedsContext(ctx); err != nil {
		t.Error(err)
	}
	// rTorrent learns where a torrent's data is only when it opens the
	// torrent, so until then it reports no free space.
	if free, err := rt.FreeDiskSpaceContext(ctx, singleHash); err != nil || free != 0 {
		t.Errorf("free disk space of an unopened torrent = %d, %v; want 0", free, err)
	}
	if err := rt.StartContext(ctx, s); err != nil {
		t.Fatal(err)
	}
	if free, err := rt.FreeDiskSpaceContext(ctx, singleHash); err != nil || free == 0 {
		t.Errorf("free disk space of a started torrent = %d, %v", free, err)
	}
	if started := waitStarted(t, rt, singleHash); started < s.Age {
		t.Errorf("Started = %d, before Age %d", started, s.Age)
	}
	if free, err := rt.FreeDiskSpacesContext(ctx, singleHash, multiHash); err != nil || len(free) != 2 || free[0] == 0 || free[1] != 0 {
		t.Errorf("free disk space of a started and an unopened torrent = %v, %v", free, err)
	}
	// p.multicall nested in the list works on a real rTorrent; with no
	// peers to reach, there are no connections.
	if count, err := rt.ConnectionsContext(ctx); err != nil || count != (Connections{}) {
		t.Errorf("Connections = %+v, %v", count, err)
	}
	for _, mutate := range []func(context.Context, ...*Torrent) error{rt.AnnounceContext, rt.StopContext, rt.CheckContext} {
		if err := mutate(ctx, s); err != nil {
			t.Error(err)
		}
	}
	if err := rt.DeleteMetadataContext(ctx, s, m); err != nil {
		t.Fatal(err)
	}
	hashes, err := rt.HashesContext(ctx)
	if err != nil || slices.Contains(hashes, singleHash) || slices.Contains(hashes, multiHash) {
		t.Fatalf("after DeleteMetadata, hashes = %v, %v", hashes, err)
	}
}

// checkTrackerless loads a torrent without a tracker rTorrent knows how to
// reach, which it keeps without any, and checks that it is described all the
// same, alone and among others.
func checkTrackerless(t *testing.T, rt *Rtorrent) {
	t.Helper()
	ctx := context.Background()
	data, hash := testTorrent(map[string]any{"name": "trackerless", "length": 1000}, "wss://tracker.invalid/announce")
	if err := rt.DownloadRawContext(ctx, data, &DotTorrentWithOptions{Stopped: true, Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	waitLoaded(t, rt, hash)
	defer func() {
		if err := rt.DeleteMetadataContext(ctx, &Torrent{Hash: hash}); err != nil {
			t.Error(err)
		}
	}()
	if torrent, err := rt.GetTorrentContext(ctx, hash); err != nil || torrent.Tracker != nil || torrent.TrackerCount != 0 {
		t.Errorf("GetTorrent of a torrent without trackers = %+v, %v", torrent, err)
	}
	for _, count := range []int{1, listedTrackers} {
		torrents := make(Torrents, count)
		for i := range torrents {
			torrents[i] = &Torrent{Hash: hash}
		}
		if err := rt.TrackersContext(ctx, torrents); err != nil || torrents[count-1].Tracker != nil {
			t.Errorf("trackers of %d torrents without any: %v, %v", count, torrents[count-1].Tracker, err)
		}
	}
}

// checkConditions loads torrents that conditions tell apart, and checks that
// rTorrent evaluates each condition without an error, which a filter would take
// for false, and chooses the torrents the client would.
func checkConditions(t *testing.T, rt *Rtorrent, address string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	data := bytes.Repeat([]byte("rtapi"), 4000)
	load := func(name string, start bool) string {
		torrent, hash := dataTorrent(name, data)
		if err := rt.DownloadRawContext(ctx, torrent, &DotTorrentWithOptions{Stopped: !start, Dir: dir}); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if err := os.WriteFile(path.Join(dir, "complete"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	start := uint64(time.Now().Unix())
	complete, missing, stopped := load("complete", true), load("missing", true), load("stopped", false)
	defer func() {
		if err := rt.DeleteMetadataContext(ctx, &Torrent{Hash: complete}, &Torrent{Hash: missing}, &Torrent{Hash: stopped}); err != nil {
			t.Error(err)
		}
	}()
	waitLoaded(t, rt, complete, missing, stopped)
	for _, hash := range []string{complete, missing} {
		waitStarted(t, rt, hash)
	}
	if err := rt.change(ctx, Torrents{{Hash: stopped}}, newCall("d.message.set", "Tracker: [refused, \"twice\"]")); err != nil {
		t.Fatal(err)
	}

	old, err := NewClient(address)
	if err != nil {
		t.Fatal(err)
	}
	old.unfilteredMulticall = 1 // as if rTorrent could not choose
	choose := func(client *Rtorrent, where Condition) []string {
		torrents, err := client.ListContext(ctx, ListOptions{Where: where, Fields: FieldHash})
		if err != nil {
			t.Fatal(err)
		}
		return hashesOf(torrents)
	}
	conditions := maps.Clone(everyCondition)
	conditions["FinishedSince(start)"] = FinishedSince(start)
	conditions["FinishedSince(later)"] = FinishedSince(start + 1<<20)
	for name, condition := range conditions {
		// As a column of the list, a command that fails is a fault.
		if _, err := rt.call(ctx, "d.multicall2", newStringValue(""), newStringValue("main"), newStringValue(condition.command)); err != nil {
			t.Errorf("%s: %s: %v", name, condition.command, err)
		}
		// Torrents change meanwhile, as when a tracker fails, so look again.
		var chosen, here []string
		for range 20 {
			if chosen, here = choose(rt, condition), choose(old, condition); slices.Equal(chosen, here) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !slices.Equal(chosen, here) {
			t.Errorf("%s: rTorrent chose %v, and the client %v", name, chosen, here)
		}
		t.Logf("%s: %s chose %d", name, condition.command, len(chosen))
	}
	if rt.unfilteredMulticall != 0 {
		t.Log("this rTorrent cannot choose torrents itself")
	}

	for _, test := range []struct {
		name                       string
		where                      Condition
		complete, missing, stopped bool
	}{
		{"HasMessage", HasMessage, false, false, true},
		{"IsDownloading", IsDownloading, false, true, false},
		{"IsActive", IsActive, true, true, false},
		{"IsInactive", IsInactive, false, false, true},
		{"IsTransferring", IsTransferring, false, false, false},
		{"FinishedSince(start)", FinishedSince(start), true, false, false},
		{"FinishedSince(later)", FinishedSince(start + 1<<20), false, false, false},
	} {
		chosen := choose(rt, test.where)
		for _, torrent := range []struct {
			name, hash string
			want       bool
		}{{"complete", complete, test.complete}, {"missing", missing, test.missing}, {"stopped", stopped, test.stopped}} {
			if test.name == "HasMessage" && torrent.hash != stopped {
				continue // their trackers fail when they get to it
			}
			if got := slices.Contains(chosen, torrent.hash); got != torrent.want {
				t.Errorf("%s of the torrent %s is %v", test.name, torrent.name, got)
			}
		}
	}
}

// checkStart checks that Start starts what rTorrent has down as started and
// does not run: a torrent that is paused, one loaded into a folder whose parent
// is missing, once that is made, one closed because its disk is nearly full,
// and one whose data went missing.
func checkStart(t *testing.T, rt *Rtorrent) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	data := bytes.Repeat([]byte("start"), 4000)
	load := func(name, dir string) string {
		torrent, hash := dataTorrent(name, data)
		if err := rt.DownloadRawContext(ctx, torrent, &DotTorrentWithOptions{Dir: dir}); err != nil {
			t.Fatal(err)
		}
		waitLoaded(t, rt, hash)
		return hash
	}
	settled := func(hash string) *Torrent {
		t.Helper()
		return waitChecked(t, rt, hash)
	}
	do := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	started := func(what, hash string) {
		t.Helper()
		do("start "+what, rt.StartContext(ctx, &Torrent{Hash: hash}))
		if torrent := settled(hash); !torrent.Active || torrent.State == Stopped || torrent.State == Complete {
			t.Errorf("%s does not start: %+v", what, torrent)
		}
	}

	file := path.Join(dir, "kept")
	// The data has an old date, as data that comes back does. A check that
	// misses a file can make an empty one, and rTorrent takes a file with the
	// date it knows for unchanged.
	old := time.Now().Add(-time.Hour)
	write := func() {
		t.Helper()
		do("write", os.WriteFile(file, data, 0o600))
		do("date", os.Chtimes(file, old, old))
	}
	write()
	kept, lost := load("kept", dir), load("lost", path.Join(dir, "not", "there"))
	defer func() {
		if err := rt.DeleteMetadataContext(ctx, &Torrent{Hash: kept}, &Torrent{Hash: lost}); err != nil {
			t.Error(err)
		}
	}()

	if torrent := settled(kept); !torrent.Active || torrent.Percent != "100%" {
		t.Errorf("a torrent whose data is there: %+v", torrent)
	}
	do("pause", rt.change(ctx, Torrents{{Hash: kept}}, newCall("d.pause")))
	if torrent := settled(kept); torrent.Active || torrent.State != Complete {
		t.Errorf("a paused torrent: %+v", torrent)
	}
	do("d.start", rt.change(ctx, Torrents{{Hash: kept}}, newCall("d.start")))
	t.Logf("a paused torrent runs after d.start: %v", settled(kept).Active)
	started("a paused torrent", kept)

	if torrent := settled(lost); torrent.Active || torrent.Started != 0 {
		t.Errorf("a torrent whose folder rTorrent cannot make: %+v", torrent)
	} else {
		t.Logf("a torrent whose folder rTorrent cannot make is %s, with the message %q", torrent.State, torrent.Message)
	}
	if err := rt.MakeDirectoryContext(ctx, path.Join(dir, "missing"), "folder"); err == nil {
		t.Error("made a folder in one that is not there")
	}
	odd := "-p $(touch run) `touch run` \"quoted\" 'single' * ünï"
	do("make an odd folder", rt.MakeDirectoryContext(ctx, dir, odd))
	do("make its folder", rt.MakeDirectoryContext(ctx, dir, "not/there"))
	do("make it again", rt.MakeDirectoryContext(ctx, dir, "not/there"))
	var made []string
	entries, err := os.ReadDir(dir)
	do("read", err)
	for _, entry := range entries {
		made = append(made, entry.Name())
	}
	if !slices.Equal(made, []string{odd, "kept", "not"}) {
		t.Errorf("the folder holds %q", made)
	}
	do("d.start", rt.change(ctx, Torrents{{Hash: lost}}, newCall("d.stop"), newCall("d.start")))
	t.Logf("a torrent whose folder was made runs after d.stop and d.start: %v", settled(lost).Active)
	started("a torrent whose folder was made", lost)

	// As the schedule in rTorrent's example configuration does.
	_, err = rt.call(ctx, "close_low_diskspace", newStringValue(""), newIntValue(1<<60))
	do("close_low_diskspace", err)
	if torrent := settled(lost); torrent.Active || torrent.State != Error {
		t.Errorf("a torrent whose disk is nearly full: %+v", torrent)
	} else {
		t.Logf("a torrent whose disk is nearly full has the message %q", torrent.Message)
	}
	started("a torrent whose disk was nearly full", lost)

	do("remove", os.Remove(file))
	do("check", rt.CheckContext(ctx, &Torrent{Hash: kept}))
	if torrent := settled(kept); torrent.Active || torrent.State != Error || torrent.Percent == "100%" {
		t.Errorf("a torrent whose data is gone: %+v", torrent)
	} else {
		t.Logf("a torrent whose data is gone has the message %q", torrent.Message)
	}
	write()
	started("a torrent whose data is back", kept)
	if torrent := settled(kept); torrent.Percent != "100%" {
		t.Errorf("a torrent whose data is back downloads it again: %+v", torrent)
	}

	// Once a check finds the data, it is no longer missing.
	do("remove", os.Remove(file))
	do("check", rt.CheckContext(ctx, &Torrent{Hash: kept}))
	if torrent := settled(kept); torrent.Active || torrent.State != Error {
		t.Errorf("a torrent whose data is gone again: %+v", torrent)
	}
	write()
	do("check", rt.CheckContext(ctx, &Torrent{Hash: kept}))
	if torrent := settled(kept); torrent.Active || torrent.State != Complete || torrent.Percent != "100%" {
		t.Errorf("a torrent whose data was found: %+v", torrent)
	}
	started("a torrent whose data was found", kept)
}

// loadLarge loads a .torrent file too large for xmlrpc-c's default request
// limit, raising the limit once rTorrent refuses it, and removes it again.
func loadLarge(t *testing.T, rt *Rtorrent) {
	t.Helper()
	const pieces = 30_000
	info := map[string]any{"name": "large", "length": pieces * 16384, "piece length": 16384, "pieces": strings.Repeat("\x02", 20*pieces)}
	sum := sha1.Sum(bencode(info))
	// rTorrent refuses a torrent without trackers when DHT is off, as in CI.
	data := bencode(map[string]any{"info": info, "announce": "http://large.invalid/announce"})
	hash := strings.ToUpper(hex.EncodeToString(sum[:]))
	err := rt.DownloadRaw(data, &DotTorrentWithOptions{Stopped: true})
	t.Logf("loading a %d-byte .torrent file: %v", len(data), err)
	if errors.Is(err, ErrRequestTooLarge) {
		if err = rt.SetRequestLimit(16 << 20); err == nil {
			err = rt.DownloadRaw(data, &DotTorrentWithOptions{Stopped: true})
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	waitLoaded(t, rt, hash)
	if err := rt.DeleteMetadata(&Torrent{Hash: hash}); err != nil {
		t.Fatal(err)
	}
}

// checkMove checks that MoveData moves the data of torrents that run and of
// those that do not, and that rTorrent goes on with it there.
func checkMove(t *testing.T, rt *Rtorrent) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	do := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	data := bytes.Repeat([]byte("moved"), 10000)
	write := func(file string, data []byte) {
		t.Helper()
		do("make a folder", os.MkdirAll(path.Dir(file), 0o755))
		do("write", os.WriteFile(file, data, 0o600))
	}
	load := func(torrent []byte, hash, dir string, stopped bool) {
		t.Helper()
		do("load", rt.DownloadRawContext(ctx, torrent, &DotTorrentWithOptions{Dir: dir, Stopped: stopped}))
		waitLoaded(t, rt, hash)
		t.Cleanup(func() { rt.DeleteMetadata(&Torrent{Hash: hash}) })
	}
	in := path.Join(dir, "in")

	// A file whose name a shell or rTorrent could trip over, of two torrents.
	name := "~$(touch run) `touch run` \"it's\" $1 \\ *; ünï.bin"
	write(path.Join(in, name), data)
	single, singleHash := dataTorrent(name, data)
	load(single, singleHash, in, false)
	info := map[string]any{"name": name, "length": len(data), "source": "another", "piece length": 16384, "pieces": pieceSums(data)}
	sum := sha1.Sum(bencode(info))
	twin, twinHash := bencode(map[string]any{"info": info, "announce": "http://twin.invalid/announce"}), strings.ToUpper(hex.EncodeToString(sum[:]))
	load(twin, twinHash, in, true)
	if torrent := waitChecked(t, rt, singleHash); !torrent.Active || torrent.Percent != "100%" {
		t.Fatalf("a torrent whose data is there: %+v", torrent)
	}
	checkMetainfo(t, rt, singleHash)
	checkMetainfo(t, rt, twinHash)
	// rTorrent does not look at data again that has the date it knows, or it
	// would miss this.
	file := path.Join(in, name)
	was, err := os.Stat(file)
	do("look", err)
	write(file, bytes.ToUpper(data))
	do("date", os.Chtimes(file, was.ModTime(), was.ModTime()))

	odd := "films/$new \"folder\" \\ it's"
	start := time.Now()
	do("move a file", rt.MoveDataContext(ctx, dir, odd, &Torrent{Hash: singleHash}, &Torrent{Hash: twinHash}))
	t.Logf("moving a file took %s", time.Since(start).Round(time.Millisecond))
	place := path.Join(dir, odd, name)
	if _, err := os.Stat(place); err != nil {
		t.Error(err)
	}
	for hash, active := range map[string]bool{singleHash: true, twinHash: false} {
		torrent := waitChecked(t, rt, hash)
		if torrent.Directory != path.Dir(place) || torrent.Path != place || torrent.Active != active || active && torrent.Percent != "100%" {
			t.Errorf("after the move: %+v", torrent)
		}
	}
	do("look", rt.CheckContext(ctx, &Torrent{Hash: singleHash}))
	if torrent := waitChecked(t, rt, singleHash); torrent.Percent == "100%" {
		t.Errorf("a check does not find that the data changed: %+v", torrent)
	}

	// A folder, of a torrent that does not run.
	info = map[string]any{"name": "Show", "piece length": 16384, "pieces": pieceSums(data), "files": []any{
		map[string]any{"length": 20000, "path": []any{"e01.mkv"}},
		map[string]any{"length": len(data) - 20000, "path": []any{"extra", "e02.mkv"}},
	}}
	sum = sha1.Sum(bencode(info))
	show, showHash := bencode(map[string]any{"info": info, "announce": "http://show.invalid/announce"}), strings.ToUpper(hex.EncodeToString(sum[:]))
	write(path.Join(in, "Show", "e01.mkv"), data[:20000])
	write(path.Join(in, "Show", "extra", "e02.mkv"), data[20000:])
	write(path.Join(in, "Show", "e01.srt"), []byte("mine"))
	load(show, showHash, in, true)
	do("move a folder", rt.MoveDataContext(ctx, dir, "tv", &Torrent{Hash: showHash}))
	torrent := waitChecked(t, rt, showHash)
	if want := path.Join(dir, "tv", "Show"); torrent.Directory != want || torrent.Path != want || torrent.Active {
		t.Errorf("a folder that moved: %+v", torrent)
	}
	do("start", rt.StartContext(ctx, &Torrent{Hash: showHash}))
	if torrent := waitChecked(t, rt, showHash); !torrent.Active || torrent.Percent != "100%" {
		t.Errorf("a folder that moved does not start: %+v", torrent)
	}
	if _, err := os.Stat(path.Join(dir, "tv", "Show", "e01.srt")); err != nil {
		t.Error(err)
	}

	// Torrents that were never started, so that they have no files: rTorrent
	// makes them in the new folder, of which it could not make all.
	for name, files := range map[string]any{"later.bin": nil, "Later": []any{map[string]any{"length": len(data), "path": []any{"deep", "later.bin"}}}} {
		info := map[string]any{"name": name, "piece length": 16384, "pieces": pieceSums(data)}
		if info["length"] = len(data); files != nil {
			delete(info, "length")
			info["files"] = files
		}
		sum := sha1.Sum(bencode(info))
		hash := strings.ToUpper(hex.EncodeToString(sum[:]))
		load(bencode(map[string]any{"info": info, "announce": "http://later.invalid/announce"}), hash, in, true)
		do("move a torrent without data", rt.MoveDataContext(ctx, dir, "films/later/on", &Torrent{Hash: hash}))
		want := path.Join(dir, "films/later/on")
		if files != nil {
			want = path.Join(want, name)
		}
		if torrent := waitChecked(t, rt, hash); torrent.Directory != want || torrent.Active {
			t.Errorf("a torrent without data that moved: %+v", torrent)
		}
		do("start", rt.StartContext(ctx, &Torrent{Hash: hash}))
		if torrent := waitChecked(t, rt, hash); !torrent.Active || torrent.Path != path.Join(dir, "films/later/on", name) {
			t.Errorf("a torrent without data that moved does not start: %+v", torrent)
		}
		file := path.Join(want, name)
		if files != nil {
			file = path.Join(want, "deep", "later.bin")
		}
		if _, err := os.Stat(file); err != nil {
			t.Error(err)
		}
	}

	// What does not work changes nothing.
	write(path.Join(dir, "taken", "Show"), nil)
	for base, says := range map[string]string{path.Join(dir, "taken"): "something", path.Join(dir, "gone"): "no folder", "/dev/shm": "not on one file system"} {
		if base == "/dev/shm" {
			if _, err := os.Stat(base); err != nil {
				continue
			}
		}
		err := rt.MoveDataContext(ctx, base, ".", &Torrent{Hash: showHash})
		if t.Logf("to %s: %v", base, err); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("moving to %s: %v", base, err)
		}
		if torrent := waitChecked(t, rt, showHash); !torrent.Active || torrent.Directory != path.Join(dir, "tv", "Show") {
			t.Errorf("after a move that failed: %+v", torrent)
		}
	}
	var there []string
	entries, err := os.ReadDir(dir)
	do("read", err)
	for _, entry := range entries {
		there = append(there, entry.Name())
	}
	if !slices.Equal(there, []string{"films", "in", "taken", "tv"}) {
		t.Errorf("the folder holds %q", there)
	}
	if entries, err := os.ReadDir(in); err != nil || len(entries) != 0 {
		t.Errorf("the folder everything was in holds %v, %v", entries, err)
	}
}

// checkFarewell checks that trackers hear that torrents stopped when those are
// removed while they run, many at once, and that rTorrent survives it.
func checkFarewell(t *testing.T, rt *Rtorrent) {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	events := make(map[string][]string) // by info-hash
	paths := make(map[string]string)    // where it last heard of each
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		hash := strings.ToUpper(hex.EncodeToString([]byte(query.Get("info_hash"))))
		mu.Lock()
		events[hash] = append(events[hash], query.Get("event"))
		paths[hash] = request.URL.Path
		mu.Unlock()
		w.Write(bencode(map[string]any{"interval": 1800, "peers": ""}))
	}))
	defer tracker.Close()
	heard := func(event string, torrents []*Torrent) (count int) {
		mu.Lock()
		defer mu.Unlock()
		for _, torrent := range torrents {
			if slices.Contains(events[torrent.Hash], event) {
				count++
			}
		}
		return count
	}
	wait := func(what string, done func() bool) {
		t.Helper()
		for range 100 {
			if done() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("waited in vain for %s; the tracker heard %v", what, events)
	}

	dir := t.TempDir()
	torrents := make([]*Torrent, 30)
	asks := make([]methodCall, len(torrents))
	for i := range torrents {
		data, hash := testTorrent(map[string]any{"name": fmt.Sprintf("farewell %d", i), "length": 1000}, tracker.URL+"/announce")
		if err := rt.DownloadRawContext(ctx, data, &DotTorrentWithOptions{Dir: dir}); err != nil {
			t.Fatal(err)
		}
		torrents[i], asks[i] = &Torrent{Hash: hash}, trackersOf(hash)
	}
	// rTorrent tells a tracker that a torrent stops once it has heard from it.
	answered := func() bool {
		answers, err := rt.multicall(ctx, asks)
		if err != nil {
			t.Fatal(err)
		}
		for _, answer := range answers {
			if rows := answer.rows(); len(rows) != 1 || len(rows[0]) != 5 {
				return false
			} else if times, err := rows[0][2].uint64Value(); err != nil || times == 0 {
				return false
			}
		}
		return true
	}
	wait("the tracker's answers", answered)
	if count := heard("started", torrents); count != len(torrents) {
		t.Errorf("the tracker heard that %d of %d torrents started", count, len(torrents))
	}
	// Moving one's data tells its tracker that it stops, and then that it starts.
	if err := rt.MoveDataContext(ctx, dir, "moved", torrents[0]); err != nil {
		t.Fatal(err)
	}
	moved := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.DeleteFunc(slices.Clone(events[torrents[0].Hash]), func(event string) bool { return event == "" })
	}
	wait("the tracker to hear of the torrent that moved", func() bool { return slices.Equal(moved(), []string{"started", "stopped", "started"}) })
	wait("the tracker's answer to that", answered)

	// The tracker gives its user another passkey.
	start := time.Now()
	replace := func(address string) string { return strings.Replace(address, "/announce", "/s3cret/announce", 1) }
	if err := rt.ReplaceTrackersContext(ctx, replace, torrents...); err != nil {
		t.Fatal(err)
	}
	t.Logf("changing the tracker of %d running torrents took %v", len(torrents), time.Since(start).Round(time.Millisecond))
	if all, err := rt.AllTrackersContext(ctx); err != nil || len(all[torrents[0].Hash]) != 2 {
		t.Errorf("AllTrackers = %v, %v", all[torrents[0].Hash], err)
	}
	for _, torrent := range torrents {
		trackers, err := rt.GetTrackersContext(ctx, torrent.Hash)
		if err != nil || len(trackers) != 2 || slices.ContainsFunc(trackers, func(tracker Tracker) bool { return tracker.Enabled != strings.Contains(tracker.Address, "s3cret") }) {
			t.Errorf("the trackers are %+v, %v", trackers, err)
		}
		file, err := rt.MetainfoContext(ctx, torrent.Hash)
		if want := append([]byte("d8:announce"), bencode(tracker.URL+"/s3cret/announce")...); err != nil || !bytes.HasPrefix(file, want) {
			t.Errorf("the .torrent file is %q, %v", file, err)
		}
	}
	checkMetainfo(t, rt, torrents[0].Hash)
	if err := rt.AnnounceContext(ctx, torrents...); err != nil {
		t.Fatal(err)
	}
	wait("the tracker to hear of all at its new address", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return !slices.ContainsFunc(torrents, func(torrent *Torrent) bool { return paths[torrent.Hash] != "/s3cret/announce" })
	})
	wait("the new tracker's answers", func() bool {
		return !slices.ContainsFunc(torrents, func(torrent *Torrent) bool {
			now, err := rt.GetTorrentContext(ctx, torrent.Hash)
			return err != nil || now.MainTracker == nil || now.MainTracker.Answers == 0 || now.TrackerCount != 1 || !strings.Contains(now.Tracker.Path, "s3cret")
		})
	})
	if now, err := rt.GetTorrentContext(ctx, torrents[0].Hash); err != nil {
		t.Error(err)
	} else if main, seconds := now.MainTracker, uint64(time.Now().Unix()); main.Busy || main.Failures != 0 || main.Answered+60 < seconds || main.Answered > seconds+60 || main.Next < main.Answered+600 {
		t.Errorf("at %d, its tracker is %+v", seconds, main)
	}

	start = time.Now()
	if err := rt.DeleteMetadataContext(ctx, torrents...); err != nil {
		t.Fatal(err)
	}
	t.Logf("removing %d running torrents took %v; the tracker had heard of %d by then", len(torrents), time.Since(start).Round(time.Millisecond), heard("stopped", torrents))
	wait("the tracker to hear that all stopped", func() bool { return heard("stopped", torrents) == len(torrents) })
	if hashes, err := rt.HashesContext(ctx); err != nil || slices.ContainsFunc(torrents, func(torrent *Torrent) bool { return slices.Contains(hashes, torrent.Hash) }) {
		t.Errorf("after they were removed: %v, %v", hashes, err)
	}
}

// checkMetainfo checks that Metainfo returns the info dictionary that a torrent
// was loaded with, which its hash is of.
func checkMetainfo(t *testing.T, rt *Rtorrent, hash string) {
	t.Helper()
	start := time.Now()
	data, err := rt.Metainfo(hash)
	took := time.Since(start)
	if err != nil {
		t.Errorf("the .torrent file of %s: %v", hash, err)
		return
	}
	_, info, found := bytes.Cut(data, []byte("4:infod"))
	for end := len(info); found && end >= 0; end-- { // where it ends, a test need not know
		if sum := sha1.Sum(append([]byte("d"), info[:end]...)); strings.EqualFold(hex.EncodeToString(sum[:]), hash) {
			t.Logf("the .torrent file of %s has %d bytes, read in %s", hash, len(data), took.Round(time.Millisecond))
			return
		}
	}
	t.Errorf("the .torrent file of %s is that of another: %q", hash, data)
}

// waitChecked returns the torrent with hash once rTorrent has checked its data.
func waitChecked(t *testing.T, rt *Rtorrent, hash string) *Torrent {
	t.Helper()
	for range 100 {
		torrent, err := rt.GetTorrent(hash)
		if err != nil {
			t.Fatal(err)
		}
		if torrent.State != Hashing {
			return torrent
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("rTorrent does not get done checking %s", hash)
	return nil
}

// waitLoaded waits for rTorrent to list every one of hashes; it loads
// torrents in the background.
func waitLoaded(t *testing.T, rt *Rtorrent, hashes ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		loaded, err := rt.Hashes()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(hashes, func(hash string) bool { return !slices.Contains(loaded, hash) }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the torrents did not load; loaded: %v", loaded)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitStarted waits for rTorrent to record that the torrent with hash has
// started, which it does once the torrent's first hash check is done, and
// returns when it started.
func waitStarted(t *testing.T, rt *Rtorrent, hash string) uint64 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		torrent, err := rt.GetTorrent(hash)
		if err != nil {
			t.Fatal(err)
		}
		if torrent.Started != 0 {
			return torrent.Started
		}
		if time.Now().After(deadline) {
			t.Fatalf("rTorrent did not record that %s started", hash)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestIntegrationAcrossRestart checks what an rTorrent restart keeps, in two
// runs that CI makes around one. With RTAPI_TEST_RESTART=before, it loads
// and starts a torrent and leaves it loaded; with after, it checks that
// rTorrent kept when the torrent started but loaded it anew, and removes it.
func TestIntegrationAcrossRestart(t *testing.T) {
	address, phase := os.Getenv("RTAPI_TEST_RTORRENT"), os.Getenv("RTAPI_TEST_RESTART")
	if address == "" || phase == "" {
		t.Skip("set RTAPI_TEST_RTORRENT, and RTAPI_TEST_RESTART to before and then after an rTorrent restart, to run")
	}
	ctx := context.Background()
	rt, err := NewRtorrentContext(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	data, hash := testTorrent(map[string]any{"name": "rtapi restart probe", "length": 1000}, "http://tracker.invalid:6969/announce")
	replace := func(address string) string { return strings.Replace(address, "tracker.invalid", "moved.invalid", 1) }
	switch phase {
	case "before":
		if err := rt.DownloadRawContext(ctx, data, &DotTorrentWithOptions{Stopped: true}); err != nil {
			t.Fatal(err)
		}
		waitLoaded(t, rt, hash)
		if err := rt.StartContext(ctx, &Torrent{Hash: hash}); err != nil {
			t.Fatal(err)
		}
		waitStarted(t, rt, hash)
		// Loading already queues a full save. A second one could put the
		// original tracker back after the change on an asynchronous writer.
		if err := rt.ReplaceTrackersContext(ctx, replace, &Torrent{Hash: hash}); err != nil {
			t.Fatal(err)
		}
	case "after":
		torrent, err := rt.GetTorrentContext(ctx, hash)
		if err != nil {
			t.Fatalf("the torrent did not survive the restart: %v", err)
		}
		t.Cleanup(func() { rt.DeleteMetadata(torrent) })
		if torrent.Started == 0 || torrent.Age <= torrent.Started {
			t.Fatalf("after the restart, Started = %d and Age = %d; want Started kept and Age later", torrent.Started, torrent.Age)
		}
		if dates, err := rt.LoadDatesContext(ctx, hash); err != nil || dates[hash] != torrent.Age {
			t.Fatalf("after the restart, LoadDates = %v, %v, want %d", dates, err, torrent.Age)
		}
		// Now the new address is in the torrent, and the old one is gone.
		if trackers, err := rt.GetTrackersContext(ctx, hash); err != nil || len(trackers) != 1 || !trackers[0].Enabled || trackers[0].Address != "http://moved.invalid:6969/announce" {
			t.Fatalf("after the restart, its trackers are %+v, %v", trackers, err)
		}
	default:
		t.Fatalf("RTAPI_TEST_RESTART = %q; want before or after", phase)
	}
}
