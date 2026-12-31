package rtapi

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// loadLibrary loads count small torrents, stopped, that look like a library's:
// long names, labels, a folder each few share, and trackers with passkeys.
func loadLibrary(t *testing.T, rt *Rtorrent, count int) Torrents {
	t.Helper()
	dir := t.TempDir()
	torrents := make(Torrents, count)
	calls := make([]methodCall, count)
	for i := range count {
		name := fmt.Sprintf("Some.Longer.Show.Name.S%02dE%02d.1080p.WEB-DL.DDP5.1.H.264-GROUP%05d", i%20, i%24, i)
		info := map[string]any{"name": name, "length": 16384 + i, "piece length": 16384, "pieces": strings.Repeat("\x03", 40), "private": 1}
		sum := sha1.Sum(bencode(info))
		data := bencode(map[string]any{"info": info, "announce": fmt.Sprintf("https://tracker%d.invalid/announce/%032x", i%7, i)})
		directory, err := commandArgument(fmt.Sprintf("%s/shows %d", dir, i%50))
		if err != nil {
			t.Fatal(err)
		}
		torrents[i] = &Torrent{Name: name, Hash: strings.ToUpper(hex.EncodeToString(sum[:]))}
		calls[i] = methodCall{"load.raw", []xmlrpcValue{newStringValue(""), newBase64Param(data).Value,
			newStringValue("d.directory.set=" + directory), newStringValue(`d.custom1.set="tv%20shows"`)}}
	}
	start := time.Now()
	if err := rt.do(context.Background(), calls); err != nil {
		t.Fatal(err)
	}
	for loaded := 0; loaded < count; {
		hashes, err := rt.Hashes()
		if err != nil {
			t.Fatal(err)
		}
		if loaded = len(hashes); loaded < count && time.Since(start) > 2*time.Minute {
			t.Fatalf("loaded %d of %d torrents", loaded, count)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("loaded %d torrents in %s", count, time.Since(start).Round(time.Millisecond))
	return torrents
}

// TestIntegrationLargeLibrary loads as many torrents as RTAPI_TEST_LIBRARY
// says into a real rTorrent, and logs how long each kind of request takes. Most
// of that is rTorrent's, which moves no data meanwhile.
func TestIntegrationLargeLibrary(t *testing.T) {
	address := os.Getenv("RTAPI_TEST_RTORRENT")
	count, _ := strconv.Atoi(os.Getenv("RTAPI_TEST_LIBRARY"))
	if address == "" || count == 0 {
		t.Skip("set RTAPI_TEST_RTORRENT to an rTorrent SCGI address and RTAPI_TEST_LIBRARY to a number of torrents to run")
	}
	rt, err := NewRtorrent(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("rTorrent %s", rt.Version)
	library := loadLibrary(t, rt, count)
	t.Cleanup(func() {
		start := time.Now()
		if err := rt.DeleteMetadata(library...); err != nil {
			t.Error(err)
		}
		t.Logf("removed them in %s", time.Since(start).Round(time.Millisecond))
	})
	some := make(Torrents, 0, count/50+1)
	for i := 0; i < count; i += 50 {
		some = append(some, library[i])
	}
	if err := rt.change(context.Background(), some, newCall("d.message.set", "Tracker: [Timeout was reached]")); err != nil {
		t.Fatal(err)
	}
	if err := rt.change(context.Background(), library, newCall("d.open")); err != nil {
		t.Logf("opening them: %v", err)
	}

	report := func(name string, ask func() (int, error)) {
		t.Helper()
		var times []time.Duration
		size := 0
		for range 7 {
			start := time.Now()
			n, err := ask()
			if err != nil {
				t.Logf("%-58s %v", name, err)
				return
			}
			size, times = n, append(times, time.Since(start))
		}
		slices.Sort(times)
		t.Logf("%-58s %8.2f ms  (fastest %8.2f) for %d", name, float64(times[3].Microseconds())/1000, float64(times[0].Microseconds())/1000, size)
	}
	list := func(options ListOptions) func() (int, error) {
		return func() (int, error) { torrents, err := rt.List(options); return len(torrents), err }
	}

	report("Stats", func() (int, error) { _, err := rt.Stats(); return 1, err })
	report("Count", rt.Count)
	report("Hashes", func() (int, error) { hashes, err := rt.Hashes(); return len(hashes), err })
	report("Transfers", func() (int, error) { transfers, err := rt.Transfers(); return len(transfers), err })
	report("Connections", func() (int, error) { _, err := rt.Connections(); return count, err })
	report("List", list(ListOptions{}))
	for _, field := range []struct {
		name   string
		fields Fields
	}{
		{"FieldName", FieldName}, {"FieldState", FieldState}, {"FieldSize", FieldSize}, {"FieldSpeed", FieldSpeed}, {"FieldTotals", FieldTotals},
		{"FieldAdded", FieldAdded}, {"FieldFinished", FieldFinished}, {"FieldPath", FieldPath}, {"FieldLabel", FieldLabel}, {"FieldPrivate", FieldPrivate},
	} {
		report("List of "+field.name, list(ListOptions{Fields: field.fields}))
	}
	for _, name := range slices.Sorted(maps.Keys(everyCondition)) {
		report("List of FieldName where "+name, list(ListOptions{Fields: FieldName, Where: everyCondition[name]}))
	}
	last := FinishedSince(uint64(time.Now().Add(time.Hour).Unix()))
	report("List of FieldName where FinishedSince(an hour from now)", list(ListOptions{Fields: FieldName, Where: last}))

	report("Trackers", func() (int, error) { return len(library), rt.Trackers(library) })
	report("Trackers of 100", func() (int, error) { return 100, rt.Trackers(library[:100]) })
	for _, torrent := range library {
		torrent.TrackerCount = manyTrackers
	}
	report("Trackers, with a call for each", func() (int, error) { return len(library), rt.Trackers(library) })
	report("GetTorrents of 10", func() (int, error) {
		torrents, err := rt.GetTorrents(hashesOf(library[:10])...)
		return len(torrents), err
	})
}
