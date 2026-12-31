package rtapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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
// says into a real rTorrent, and logs how long it takes over each kind of
// request. It does nothing else meanwhile, so that is how long its transfers
// stand still.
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
	if err := rt.change(context.Background(), "d.message.set", some, newStringValue("Tracker: [Timeout was reached]")); err != nil {
		t.Fatal(err)
	}
	if err := rt.change(context.Background(), "d.open", library); err != nil {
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
		t.Logf("%-58s %8.2f ms  (fastest %8.2f) %9d bytes", name, float64(times[3].Microseconds())/1000, float64(times[0].Microseconds())/1000, size)
	}
	raw := func(method string, params ...string) func() (int, error) {
		call := xmlrpcMethodCall{MethodName: method}
		for _, param := range params {
			call.Params = append(call.Params, newStringParam(param))
		}
		request, err := marshalMethodCall(call)
		if err != nil {
			t.Fatal(err)
		}
		return func() (int, error) {
			payload, err := rt.exchange(context.Background(), request)
			if err == nil && bytes.Contains(payload[:min(len(payload), 400)], []byte("<fault>")) {
				err = fmt.Errorf("fault: %.300s", payload)
			}
			return len(payload), err
		}
	}
	asked := func(fields ...string) []string {
		commands := []string{"", "main"}
		for _, field := range fields {
			commands = append(commands, field+"=")
		}
		return commands
	}
	// packed is a command that gives several values as one string.
	packed := func(fields ...string) string {
		parts := make([]string, len(fields))
		for i, field := range fields {
			parts[i] = "$" + field + "="
		}
		return "cat=" + strings.Join(parts, `," ",`)
	}

	report("system.pid", raw("system.pid"))
	report("view.size of main", raw("view.size", "", "main"))
	report("d.hash alone", raw("d.multicall2", asked("d.hash")...))
	for _, field := range torrentFields {
		if field.getter != "d.hash" {
			report("d.hash and "+field.getter, raw("d.multicall2", asked("d.hash", field.getter)...))
		}
	}
	report("everything List asks", raw("d.multicall2", asked(getters(torrentFields)...)...))
	report("everything a brief List asks", raw("d.multicall2", asked(getters(briefFields)...)...))

	texts := map[string]bool{"d.name": true, "d.message": true, "d.base_path": true, "d.custom1": true, "d.directory": true}
	split := func(fields []torrentField) (numbers, strings []string) {
		for _, field := range fields {
			if texts[field.getter] {
				strings = append(strings, field.getter)
			} else {
				numbers = append(numbers, field.getter)
			}
		}
		return numbers, strings
	}
	numbers, words := split(torrentFields)
	report("List, its numbers packed in one string", raw("d.multicall2", append([]string{"", "main", packed(numbers...)}, asked(words...)[2:]...)...))
	numbers, words = split(briefFields)
	report("brief, its numbers packed in one string", raw("d.multicall2", append([]string{"", "main", packed(numbers...)}, asked(words...)[2:]...)...))
	report("brief numbers alone, packed", raw("d.multicall2", "", "main", packed(numbers...)))
	report("brief numbers alone, not packed", raw("d.multicall2", asked(numbers...)...))

	brief := asked(getters(briefFields)...)[2:]
	for _, condition := range []string{
		"d.message=",
		"d.down.rate=",
		"or={d.message=,d.hashing=,d.down.rate=,d.up.rate=}",
		`or={d.message=,d.hashing=,"greater=d.timestamp.finished=,value=1900000000","and={d.state=,not=$d.complete=}"}`,
	} {
		report("brief, filtered by "+condition, raw("d.multicall.filtered", append([]string{"", "main", condition}, brief...)...))
	}
	report("brief, of the view leeching", raw("d.multicall2", append([]string{"", "leeching"}, brief...)...))
	report("d.custom1 packed with nothing", raw("d.multicall2", "", "main", "cat=$d.custom1="))

	report("trackers, a call per torrent", func() (int, error) { return len(library), rt.Trackers(library) })
	report("trackers, nested", raw("d.multicall2", "", "main", "d.hash=", "t.multicall=,t.url="))
	report("trackers, nested and packed", raw("d.multicall2", "", "main", "d.hash=", `cat="$t.multicall=d.hash=,t.url=,cat={#}"`))
	report("peers, nested", raw("d.multicall2", "", "main", "p.multicall=,p.is_incoming="))

	report("List", func() (int, error) { list, err := rt.List(ListOptions{}); return len(list), err })
	report("brief List", func() (int, error) { list, err := rt.List(ListOptions{Brief: true}); return len(list), err })
	report("Hashes", func() (int, error) { list, err := rt.Hashes(); return len(list), err })
	report("Transfers", func() (int, error) { list, err := rt.Transfers(); return len(list), err })

	// What rTorrent from 0.15 on also speaks.
	ask := func(headers string, body []byte) (int, error) {
		headers = fmt.Sprintf("CONTENT_LENGTH\x00%d\x00SCGI\x001\x00%s", len(body), headers)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := rt.send(ctx, append([]byte(fmt.Sprintf("%d:%s,", len(headers), headers)), body...))
		if err != nil {
			return 0, err
		}
		defer conn.Close()
		answer, err := io.ReadAll(conn)
		if err == nil && (len(answer) == 0 || bytes.Contains(answer[:min(len(answer), 400)], []byte(`"error"`))) {
			err = fmt.Errorf("answered %.300q", answer)
		}
		return len(answer), err
	}
	jsonCall := func(params []string) func() (int, error) {
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "d.multicall2", "params": params})
		if err != nil {
			t.Fatal(err)
		}
		return func() (int, error) { return ask("CONTENT_TYPE\x00application/json\x00", body) }
	}
	report("JSON: everything List asks", jsonCall(asked(getters(torrentFields)...)))
	report("JSON: everything a brief List asks", jsonCall(asked(getters(briefFields)...)))
	report("JSON: brief, its numbers packed", jsonCall(append([]string{"", "main", packed(numbers...)}, asked(words...)[2:]...)))
	request, err := buildDownloadMulticall("d.multicall2", getters(torrentFields))
	if err != nil {
		t.Fatal(err)
	}
	report("gzip: everything List asks", func() (int, error) { return ask("ACCEPT_ENCODING\x00gzip\x00", []byte(request)) })
}
