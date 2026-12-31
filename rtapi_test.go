package rtapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testHash = "1C60CBECF4C632EDC7AB546623454B33A295CCEA"

type requestHandler func(string, xmlrpcMethodCall) string

func testClient(t *testing.T, handler requestHandler) *Rtorrent {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var handlers sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				defer conn.Close()
				payload, err := readSCGIRequest(conn)
				if err != nil {
					t.Errorf("read SCGI request: %v", err)
					return
				}
				var call xmlrpcMethodCall
				if err := xml.Unmarshal([]byte(payload), &call); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				if response := handler(payload, call); response != "" {
					if _, err := io.WriteString(conn, response); err != nil {
						t.Errorf("write response: %v", err)
					}
				}
			}()
		}
	}()

	t.Cleanup(func() {
		listener.Close()
		<-done
		handlers.Wait()
	})
	return &Rtorrent{network: "tcp", address: listener.Addr().String(), Timeout: time.Second}
}

func readSCGIRequest(r io.Reader) (string, error) {
	reader := bufio.NewReader(r)
	lengthText, err := reader.ReadString(':')
	if err != nil {
		return "", err
	}
	headerLength, err := strconv.Atoi(strings.TrimSuffix(lengthText, ":"))
	if err != nil {
		return "", err
	}
	headers := make([]byte, headerLength)
	if _, err := io.ReadFull(reader, headers); err != nil {
		return "", err
	}
	comma, err := reader.ReadByte()
	if err != nil || comma != ',' {
		return "", fmt.Errorf("invalid SCGI netstring terminator")
	}

	parts := bytes.Split(headers, []byte{0})
	contentLength := -1
	for i := 0; i+1 < len(parts); i += 2 {
		if string(parts[i]) == "CONTENT_LENGTH" {
			contentLength, err = strconv.Atoi(string(parts[i+1]))
			if err != nil {
				return "", err
			}
			break
		}
	}
	if contentLength < 0 {
		return "", fmt.Errorf("missing CONTENT_LENGTH")
	}
	payload := make([]byte, contentLength)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return "", err
	}
	return string(payload), nil
}

func response(value string) string {
	return "Status: 200 OK\r\nContent-Type: text/xml\r\n\r\n" +
		`<?xml version="1.0"?><methodResponse><params><param><value>` + value +
		`</value></param></params></methodResponse>`
}

func arrayResponse(values ...string) string {
	return response(arrayValue(values...))
}

func arrayValue(values ...string) string {
	var body strings.Builder
	body.WriteString("<array><data>")
	for _, value := range values {
		body.WriteString("<value>")
		body.WriteString(value)
		body.WriteString("</value>")
	}
	body.WriteString("</data></array>")
	return body.String()
}

func result(value string) string {
	return "<array><data><value>" + value + "</value></data></array>"
}

func fault(code int, message string) string {
	return fmt.Sprintf(`<struct>
<member><name>faultCode</name><value><i4>%d</i4></value></member>
<member><name>faultString</name><value><string>%s</string></value></member>
</struct>`, code, message)
}

func topLevelFault(code int, message string) string {
	return fmt.Sprintf(`Status: 200 OK

<methodResponse><fault><value>%s</value></fault></methodResponse>`, fault(code, message))
}

func nestedMethod(call xmlrpcMethodCall) string {
	if len(call.Params) == 0 || call.Params[0].Value.Array == nil || len(call.Params[0].Value.Array.Values) == 0 {
		return ""
	}
	callStruct := call.Params[0].Value.Array.Values[0].Struct
	if callStruct == nil {
		return ""
	}
	for _, member := range callStruct.Members {
		if member.Name == "methodName" && member.Value.String != nil {
			return *member.Value.String
		}
	}
	return ""
}

func intValue(n uint64) string { return fmt.Sprintf("<i8>%d</i8>", n) }
func stringValue(s string) string {
	var escaped bytes.Buffer
	_ = xml.EscapeText(&escaped, []byte(s))
	return "<string>" + escaped.String() + "</string>"
}

func versionResponse() string {
	return arrayResponse(result(stringValue("0.9.8")), result(stringValue("0.13.8")))
}

func TestNewRtorrentAndVersion(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if got := nestedMethod(call); got != "system.client_version" {
			t.Errorf("unexpected method: %q", got)
		}
		return versionResponse()
	})

	actual, err := NewRtorrent(client.address)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Version != "0.9.8/0.13.8" || actual.Timeout != DefaultTimeout {
		t.Fatalf("unexpected client: %#v", actual)
	}
	if _, err := NewRtorrent("  "); err == nil {
		t.Fatal("expected empty address error")
	}
}

func TestBuildRequestsUseExactCountersAndEscapedOptions(t *testing.T) {
	req, err := buildTorrentsRequest()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"d.size_bytes=", "d.completed_bytes=", "d.up.total="} {
		if !strings.Contains(req, field) {
			t.Errorf("request missing %q", field)
		}
	}
	for _, obsolete := range []string{"d.size_chunks=", "d.completed_chunks="} {
		if strings.Contains(req, obsolete) {
			t.Errorf("request still contains %q", obsolete)
		}
	}

	req, err = buildLoadRequest("load.start_verbose", newStringParam("https://example.invalid/a.torrent"), `/tmp/a";bad`, `x";bad`)
	if err != nil {
		t.Fatal(err)
	}
	var call xmlrpcMethodCall
	if err := xml.Unmarshal([]byte(req), &call); err != nil {
		t.Fatal(err)
	}
	if got, want := *call.Params[2].Value.String, `d.directory.set="/tmp/a\";bad"`; got != want {
		t.Fatalf("directory command = %q, want %q", got, want)
	}
	if got, want := *call.Params[3].Value.String, `d.custom1.set="x\";bad"`; got != want {
		t.Fatalf("label command = %q, want %q", got, want)
	}
}

// rTorrent unescapes only by making the character after a backslash literal,
// and runs an argument that starts with $ as a command, even quoted.
func TestCommandArgumentQuotesForRTorrentAndRefusesCommands(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{`/srv/a "b" \c`, `"/srv/a \"b\" \\c"`},
		{"日本 é​", "\"日本 é​\""}, // strconv.Quote writes ​, which rTorrent reads as u200b
		{"a$b", `"a$b"`},
		{" $x", `" $x"`},
	} {
		if got, err := commandArgument(test.value); err != nil || got != test.want {
			t.Errorf("commandArgument(%q) = %q, %v; want %q", test.value, got, err, test.want)
		}
	}
	for _, value := range []string{"$execute=sh,-c,id", "$", "a\nb", "tab\there", "\xff", "del\x7f"} {
		if got, err := commandArgument(value); !errors.Is(err, ErrCommandArgument) {
			t.Errorf("commandArgument(%q) = %q, %v; want ErrCommandArgument", value, got, err)
		}
	}
}

func TestLoadsRefuseValuesRTorrentWouldRun(t *testing.T) {
	data := []byte("d4:infod4:name4:testee")
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		t.Errorf("sent %s", call.MethodName)
		return response(intValue(0))
	})
	for name, load := range map[string]func() error{
		"raw directory": func() error { return client.DownloadRaw(data, &DotTorrentWithOptions{Dir: "$execute=rm,-rf,/"}) },
		"raw label":     func() error { return client.DownloadRaw(data, &DotTorrentWithOptions{Label: "$cat=x"}) },
		"link label": func() error {
			return client.DownloadWithOptions(&DotTorrentWithOptions{Link: "https://example.invalid/a.torrent", Label: "$x"})
		},
	} {
		if err := load(); !errors.Is(err, ErrCommandArgument) {
			t.Errorf("%s: err = %v, want ErrCommandArgument", name, err)
		}
	}
}

func TestLoadsChooseMethodAndOnlyGivenCommands(t *testing.T) {
	data := []byte("d4:infod4:name4:testee")
	tests := []struct {
		name   string
		load   func(*Rtorrent) error
		method string
		params int
	}{
		{"Download", func(r *Rtorrent) error { return r.Download("magnet:?xt=urn:btih:" + testHash) }, "load.start_verbose", 2},
		{"options without directory or label", func(r *Rtorrent) error {
			return r.DownloadWithOptions(&DotTorrentWithOptions{Link: "https://example.invalid/a.torrent"})
		}, "load.start_verbose", 2},
		{"stopped with directory and label", func(r *Rtorrent) error {
			return r.DownloadWithOptions(&DotTorrentWithOptions{Link: "https://example.invalid/a.torrent", Dir: "/d", Label: "l", Stopped: true})
		}, "load.verbose", 4},
		{"raw without options", func(r *Rtorrent) error { return r.DownloadRaw(data, nil) }, "load.raw_start", 2},
		{"raw stopped with label", func(r *Rtorrent) error {
			return r.DownloadRaw(data, &DotTorrentWithOptions{Label: "l", Stopped: true})
		}, "load.raw", 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls []xmlrpcMethodCall
			client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
				calls = append(calls, call)
				return response(intValue(0))
			})
			if err := test.load(client); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || calls[0].MethodName != test.method || len(calls[0].Params) != test.params {
				t.Fatalf("calls = %+v, want one %s with %d params", calls, test.method, test.params)
			}
		})
	}
}

func TestParseTorrentUsesExactCountersAndCeilingETA(t *testing.T) {
	fragment := "<value>" + rowOf(map[string]string{
		"d.name": stringValue("one-byte"), "d.hash": stringValue(testHash),
		"d.down.rate": intValue(2), "d.up.rate": intValue(0),
		"d.size_bytes": intValue(1), "d.completed_bytes": intValue(0),
		"d.ratio": intValue(1295), "d.up.total": intValue(5_000_000_000), "d.down.total": intValue(6_000_000_000),
		"d.load_date": intValue(12), "d.message": "implicit message", "d.base_path": stringValue("/remote/path"),
		"d.is_active": intValue(0), "d.hashing_failed": intValue(0), "d.complete": intValue(0),
		"d.hashing": intValue(0), "d.custom1": stringValue("label"),
		"d.directory": stringValue("/remote/dir"), "d.is_multi_file": intValue(1),
		"d.timestamp.finished": intValue(1700000000), "d.timestamp.started": intValue(1690000000),
		"d.is_private": intValue(1), "d.tracker_size": intValue(2),
		"d.wanted_chunks": intValue(1), "d.chunk_size": intValue(16384),
	}, getters(torrentFields)) + "</value>"
	var value xmlrpcValue
	if err := xml.Unmarshal([]byte(fragment), &value); err != nil {
		t.Fatal(err)
	}
	torrent, err := parseTorrent(0, torrentFields, value.Array.Values)
	if err != nil {
		t.Fatal(err)
	}
	if torrent.Size != 1 || torrent.Completed != 0 || torrent.UpTotal != 5_000_000_000 || torrent.DownTotal != 6_000_000_000 || torrent.Left != 1 {
		t.Fatalf("inexact counters: %#v", torrent)
	}
	if torrent.Ratio != 1.3 || torrent.ETA != 1 || torrent.Message != "implicit message" {
		t.Fatalf("unexpected derived values: %#v", torrent)
	}
	if torrent.Directory != "/remote/dir" || !torrent.MultiFile || torrent.Finished != 1700000000 {
		t.Fatalf("unexpected data location: %#v", torrent)
	}
	if torrent.Age != 12 || torrent.Started != 1690000000 || !torrent.Private {
		t.Fatalf("Age = %d, Started = %d, Private = %v; want 12, 1690000000, and true", torrent.Age, torrent.Started, torrent.Private)
	}
}

func TestPercentDone(t *testing.T) {
	for _, test := range []struct {
		size, done uint64
		want       string
	}{
		{100, 100, "100%"}, {100, 50, "50.0%"}, {100, 99, "99.0%"}, {0, 0, "100%"},
		{100, 150, "100%"}, {1000, 1, "0.1%"}, {100000, 99999, "99.9%"}, {3, 1, "33.3%"},
	} {
		if got := percentDone(test.size, test.done); got != test.want {
			t.Errorf("percentDone(%d, %d) = %q, want %q", test.size, test.done, got, test.want)
		}
	}
}

func TestSecondsLeftRoundsUp(t *testing.T) {
	for _, test := range []struct{ left, rate, want uint64 }{
		{50, 23, 3}, {1, 2, 1}, {0, 10, 0}, {10, 0, 0}, {20, 10, 2}, {21, 10, 3}, {math.MaxUint64, 1, math.MaxUint64},
	} {
		if got := secondsLeft(test.left, test.rate); got != test.want {
			t.Errorf("secondsLeft(%d, %d) = %d, want %d", test.left, test.rate, got, test.want)
		}
	}
}

// What is left leaves out skipped files, so a torrent that has every file it
// was told to download is not still downloading, whatever its percentage.
func TestSkippedFilesAreNotLeft(t *testing.T) {
	for _, test := range []struct {
		name               string
		complete, wanted   uint64
		size, done         uint64
		left, eta, percent string
		partial            bool
	}{
		{"nothing skipped", 0, 6, 100, 50, "50", "5", "50.0%", false},
		{"some skipped", 0, 2, 100, 50, "20", "2", "50.0%", false},
		{"only skipped files missing", 0, 0, 100, 50, "0", "0", "50.0%", true},
		{"complete", 1, 0, 100, 100, "0", "0", "100%", false},
	} {
		values := torrentValues("x", testHash)
		values["d.complete"], values["d.wanted_chunks"], values["d.chunk_size"] = intValue(test.complete), intValue(test.wanted), intValue(10)
		values["d.size_bytes"], values["d.completed_bytes"], values["d.down.rate"] = intValue(test.size), intValue(test.done), intValue(10)
		client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
			return arrayResponse(rowOf(values, requestedGetters(call)))
		})
		torrents, err := client.List(ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got := torrents[0]
		if fmt.Sprint(got.Left) != test.left || fmt.Sprint(got.ETA) != test.eta || got.Percent != test.percent || got.Partial != test.partial {
			t.Errorf("%s: Left %d, ETA %d, Percent %s, Partial %v; want %s, %s, %s, %v", test.name,
				got.Left, got.ETA, got.Percent, got.Partial, test.left, test.eta, test.percent, test.partial)
		}
	}
}

func TestMutationsAcknowledgeResponsesAndFaults(t *testing.T) {
	torrent := &Torrent{Hash: testHash}
	for _, method := range []string{"d.stop", "d.check_hash"} {
		t.Run(method, func(t *testing.T) {
			client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
				if got := nestedMethod(call); got != method {
					t.Errorf("got method %q, want %q", got, method)
				}
				return arrayResponse(result(intValue(0)))
			})
			var err error
			switch method {
			case "d.stop":
				err = client.Stop(torrent)
			case "d.check_hash":
				err = client.Check(torrent)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}

	client := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		return arrayResponse(result(intValue(0)), fault(-501, "second torrent rejected"))
	})
	err := client.Stop(torrent, &Torrent{Hash: strings.Repeat("A", 40)})
	var rpcFault *XMLRPCFault
	if !errors.As(err, &rpcFault) || rpcFault.Code != -501 || !strings.Contains(err.Error(), "item 1") {
		t.Fatalf("expected indexed multicall fault, got %v", err)
	}

	truncated := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		return arrayResponse(result(intValue(0)))
	})
	err = truncated.Stop(torrent, &Torrent{Hash: strings.Repeat("A", 40)})
	if err == nil || !strings.Contains(err.Error(), "expected 2 XML-RPC multicall results, got 1") {
		t.Fatalf("expected truncated multicall error, got %v", err)
	}

	client = testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		return topLevelFault(-503, "load rejected")
	})
	err = client.Download("https://example.invalid/a.torrent")
	if !errors.As(err, &rpcFault) || rpcFault.Code != -503 {
		t.Fatalf("expected top-level fault, got %v", err)
	}

	unacknowledged := testClient(t, func(_ string, _ xmlrpcMethodCall) string { return "" })
	if err := unacknowledged.Stop(torrent); err == nil {
		t.Fatal("mutation succeeded without an XML-RPC acknowledgement")
	}
}

func TestMutationValidation(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		requests.Add(1)
		return arrayResponse()
	})

	if err := client.Start(); err != nil {
		t.Fatalf("empty mutation should be a no-op: %v", err)
	}
	if err := client.Stop(nil); err == nil {
		t.Fatal("expected nil torrent error")
	}
	if err := client.Check(&Torrent{}); err == nil {
		t.Fatal("expected empty hash error")
	}
	if err := client.DownloadWithOptions(nil); err == nil {
		t.Fatal("expected nil options error")
	}
	if requests.Load() != 0 {
		t.Fatalf("validation issued %d requests", requests.Load())
	}
}

func TestDownloadOptionsAreImmutable(t *testing.T) {
	options := &DotTorrentWithOptions{Link: "https://example.invalid/a.torrent", Name: "a", Label: "software"}
	original := *options
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName != "load.start_verbose" {
			t.Errorf("unexpected call: %s", call.MethodName)
		}
		return response(intValue(0))
	})
	if err := client.DownloadWithOptions(options); err != nil {
		t.Fatal(err)
	}
	if *options != original {
		t.Fatalf("options mutated: got %#v, want %#v", options, original)
	}
}

func TestDownloadRawUsesBase64AndNeverSendsLink(t *testing.T) {
	data := []byte("d4:infod4:name4:testee")
	secret := "https://api.telegram.org/botSECRET/getFile"
	options := &DotTorrentWithOptions{Link: secret, Name: "test", Dir: "/downloads", Label: "incoming"}
	original := *options
	client := testClient(t, func(payload string, call xmlrpcMethodCall) string {
		if call.MethodName != "load.raw_start" {
			t.Errorf("unexpected method %q", call.MethodName)
		}
		if strings.Contains(payload, secret) || len(call.Params) != 4 || call.Params[1].Value.Base64 == nil {
			t.Errorf("raw request leaked link or had wrong shape: %s", payload)
		} else if decoded, err := base64.StdEncoding.DecodeString(*call.Params[1].Value.Base64); err != nil || !bytes.Equal(decoded, data) {
			t.Errorf("base64 payload mismatch: %q, %v", decoded, err)
		}
		return response(intValue(0))
	})
	if err := client.DownloadRaw(data, options); err != nil {
		t.Fatal(err)
	}
	if *options != original {
		t.Fatalf("options mutated: got %#v, want %#v", options, original)
	}
	if err := client.DownloadRaw(nil, nil); err == nil {
		t.Fatal("expected empty raw data error")
	}
}

func TestSpeedsWithError(t *testing.T) {
	client := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		return arrayResponse(result(intValue(336650)), result(intValue(593)))
	})
	down, up, err := client.SpeedsWithError()
	if err != nil || down != 336650 || up != 593 {
		t.Fatalf("SpeedsWithError = %d,%d,%v", down, up, err)
	}

	failing := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		return topLevelFault(-500, "telemetry unavailable")
	})
	if _, _, err := failing.SpeedsWithError(); err == nil {
		t.Fatal("expected speed error")
	}
}

// A missingFault is what a version of rTorrent answers for a torrent, and for
// a tracker of a torrent, that it does not have.
type missingFault struct {
	version          string
	code             int
	torrent, tracker string
}

var missingFaults = []missingFault{
	{"0.9.8", -501, "Could not find info-hash.", "Invalid index."},
	{"0.16", -500, "invalid parameters: info-hash not found", "invalid parameters: index not found"},
}

// A torrent without a tracker, or removed since it was listed, is listed
// without one; any other fault is an error.
func TestTrackerlessTorrentRemainsListable(t *testing.T) {
	list := func(answer string) (Torrents, error) {
		return testClient(t, func(_ string, call xmlrpcMethodCall) string {
			switch call.MethodName {
			case "d.multicall2":
				return arrayResponse(torrentRow("tracked", testHash), torrentRow("trackerless", strings.Repeat("B", 40)))
			case "system.multicall":
				return arrayResponse(result(stringValue("udp://tracker.invalid:80")), answer)
			default:
				t.Errorf("unexpected method %q", call.MethodName)
				return topLevelFault(-1, "unexpected")
			}
		}).Torrents()
	}
	for _, words := range missingFaults {
		for _, message := range []string{words.torrent, words.tracker} {
			torrents, err := list(fault(words.code, message))
			if err != nil {
				t.Errorf("%s: %q: %v", words.version, message, err)
				continue
			}
			if len(torrents) != 2 || torrents[0].Name != "tracked" {
				t.Fatalf("torrent rows changed order or were lost: %#v", torrents)
			}
			if torrents[0].Tracker == nil || torrents[1].Tracker != nil {
				t.Errorf("%s: %q: trackers: %#v, %#v", words.version, message, torrents[0].Tracker, torrents[1].Tracker)
			}
		}
	}
	for _, message := range []string{"permission denied", "no tracker"} {
		if _, err := list(fault(-501, message)); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("a tracker's fault was hidden: %v", err)
		}
	}
}

// torrentValues are the field values of a complete, stopped torrent, by getter.
func torrentValues(name, hash string) map[string]string {
	return map[string]string{
		"d.name": stringValue(name), "d.hash": stringValue(hash),
		"d.down.rate": intValue(0), "d.up.rate": intValue(0),
		"d.size_bytes": intValue(1), "d.completed_bytes": intValue(1),
		"d.ratio": intValue(0), "d.up.total": intValue(0), "d.down.total": intValue(0),
		"d.load_date": intValue(1), "d.message": stringValue(""), "d.base_path": stringValue("/remote/" + name),
		"d.is_active": intValue(0), "d.hashing_failed": intValue(0), "d.complete": intValue(1),
		"d.hashing": intValue(0), "d.custom1": stringValue(""),
		"d.directory": stringValue("/remote/" + name), "d.is_multi_file": intValue(1),
		"d.timestamp.finished": intValue(1700000000), "d.timestamp.started": intValue(1690000000),
		"d.is_private": intValue(0), "d.tracker_size": intValue(1),
		"d.wanted_chunks": intValue(0), "d.chunk_size": intValue(16384),
		"d.peers_connected": intValue(0), "d.peers_complete": intValue(0),
	}
}

// requestedGetters are the fields a d.multicall2 call asks for.
func requestedGetters(call xmlrpcMethodCall) []string {
	var names []string
	for _, param := range call.Params[2:] {
		names = append(names, strings.TrimSuffix(*param.Value.String, "="))
	}
	return names
}

// rowOf is the row of a torrent list for the fields asked for. A field that
// values lacks is a mistake in the test, which the row does not hide.
func rowOf(values map[string]string, fields []string) string {
	var body strings.Builder
	body.WriteString("<array><data>")
	for _, field := range fields {
		value, ok := values[field]
		if !ok {
			value = stringValue("no value for " + field)
		}
		body.WriteString("<value>" + value + "</value>")
	}
	body.WriteString("</data></array>")
	return body.String()
}

type nestedCall struct {
	method string
	params []string
}

func nestedCalls(call xmlrpcMethodCall) []nestedCall {
	if call.MethodName != "system.multicall" || len(call.Params) == 0 || call.Params[0].Value.Array == nil {
		return nil
	}
	var calls []nestedCall
	for _, value := range call.Params[0].Value.Array.Values {
		var nested nestedCall
		for _, member := range value.Struct.Members {
			switch member.Name {
			case "methodName":
				nested.method = *member.Value.String
			case "params":
				for _, param := range member.Value.Array.Values {
					switch {
					case param.I8 != nil:
						nested.params = append(nested.params, strconv.FormatInt(*param.I8, 10))
					case param.Array != nil:
						var list []string
						for _, item := range param.Array.Values {
							list = append(list, *item.String)
						}
						nested.params = append(nested.params, fmt.Sprint(list))
					default:
						nested.params = append(nested.params, *param.String)
					}
				}
			}
		}
		calls = append(calls, nested)
	}
	return calls
}

func TestGetTorrentRequestsOnlyThatTorrent(t *testing.T) {
	var requests atomic.Int32
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		requests.Add(1)
		calls := nestedCalls(call)
		values := torrentValues("wanted", testHash)
		values["d.peers_connected"], values["d.peers_complete"] = intValue(7), intValue(3)
		results := make([]string, len(calls))
		for i, nested := range calls {
			value, isField := values[nested.method]
			switch {
			case nested.params[0] == testHash && isField:
				results[i] = result(value)
			case nested.params[0] == testHash && nested.method == "t.multicall":
				results[i] = result(tableOf(nested.params[2:], Tracker{Address: "http://off.invalid", Answers: 2},
					Tracker{Address: "udp://tracker.invalid:80", Enabled: true, Answers: 5}, Tracker{Address: "http://last.invalid", Enabled: true}))
			case strings.HasPrefix(nested.params[0], "F"):
				results[i] = fault(-501, "Could not find info-hash.")
			case strings.HasPrefix(nested.params[0], "E"):
				results[i] = fault(-503, "permission denied")
			default:
				t.Errorf("unexpected call %d: %+v", i, nested)
			}
		}
		return arrayResponse(results...)
	})

	torrent, err := client.GetTorrent(testHash)
	if err != nil {
		t.Fatal(err)
	}
	if torrent.Name != "wanted" || torrent.Hash != testHash || torrent.Tracker == nil || torrent.Tracker.Host != "tracker.invalid:80" ||
		torrent.TrackerCount != 2 || torrent.MainTracker == nil || torrent.MainTracker.Answers != 5 ||
		torrent.Peers != 7 || torrent.Seeds != 3 || torrent.Directory != "/remote/wanted" {
		t.Fatalf("torrent = %+v", torrent)
	}
	if requests.Load() != 1 {
		t.Fatalf("GetTorrent made %d requests", requests.Load())
	}

	if _, err := client.GetTorrent(strings.Repeat("F", 40)); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "no torrent with hash") {
		t.Fatalf("expected a missing-torrent error, got %v", err)
	}
	var rpcFault *XMLRPCFault
	if _, err := client.GetTorrent(strings.Repeat("E", 40)); !errors.As(err, &rpcFault) || rpcFault.Code != -503 || errors.Is(err, ErrNotFound) {
		t.Fatalf("expected the field fault, got %v", err)
	}
}

// ErrNotFound tells a torrent rTorrent does not have from other failures, in
// single calls and in multicalls, and keeps the fault for errors.As.
func TestErrNotFoundMarksOnlyMissingTorrents(t *testing.T) {
	for _, words := range missingFaults {
		t.Run(words.version, func(t *testing.T) { testErrNotFound(t, words) })
	}
}

func testErrNotFound(t *testing.T, words missingFault) {
	missing, refused := strings.Repeat("F", 40), strings.Repeat("E", 40)
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		target := ""
		if len(call.Params) > 0 && call.Params[0].Value.String != nil {
			target = *call.Params[0].Value.String
		}
		switch {
		case call.MethodName == "system.multicall":
			var answers []string
			for _, nested := range nestedCalls(call) {
				if nested.params[0] == missing {
					answers = append(answers, fault(words.code, words.torrent))
				} else {
					answers = append(answers, fault(-503, "permission denied"))
				}
			}
			return arrayResponse(answers...)
		case target == missing:
			return topLevelFault(words.code, words.torrent)
		default:
			return topLevelFault(-503, "permission denied")
		}
	})
	for _, test := range []struct {
		name string
		call func(hash string) error
	}{
		{"Files", func(hash string) error { _, err := client.Files(hash); return err }},
		{"FreeDiskSpace", func(hash string) error { _, err := client.FreeDiskSpace(hash); return err }},
		{"Stop", func(hash string) error { return client.Stop(&Torrent{Hash: hash}) }},
	} {
		err := test.call(missing)
		var rpcFault *XMLRPCFault
		if !errors.Is(err, ErrNotFound) || !errors.As(err, &rpcFault) || rpcFault.Code != int64(words.code) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s of a missing torrent: %v", test.name, err)
		}
		if err := test.call(refused); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s refused: %v, want an error other than ErrNotFound", test.name, err)
		}
	}
}

// torrentRow is a complete, stopped torrent's row of a full list.
func torrentRow(name, hash string) string {
	return rowOf(torrentValues(name, hash), getters(torrentFields))
}

func TestResponseBoundsTimeoutAndImplicitString(t *testing.T) {
	if _, err := decodeMethodResponse(strings.NewReader(strings.Repeat("x", 33)), 32); err == nil || !strings.Contains(err.Error(), "exceeds 32 bytes") {
		t.Fatalf("expected response size error, got %v", err)
	}

	resp, err := decodeMethodResponse(strings.NewReader(response("implicit string")), DefaultMaxResponseSize)
	if err != nil {
		t.Fatal(err)
	}
	value, err := resp.Params[0].Value.stringValue()
	if err != nil || value != "implicit string" {
		t.Fatalf("implicit string = %q, %v", value, err)
	}

	bounded := testClient(t, func(_ string, _ xmlrpcMethodCall) string { return response(intValue(0)) })
	bounded.MaxResponseSize = 32
	if err := bounded.Download("https://example.invalid/a.torrent"); err == nil || !strings.Contains(err.Error(), "exceeds 32 bytes") {
		t.Fatalf("client response limit was not enforced: %v", err)
	}
	bounded.MaxResponseSize = 1 << 20
	if err := bounded.Download("https://example.invalid/a.torrent"); err != nil {
		t.Fatalf("explicit larger response limit was ignored: %v", err)
	}

	client := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		time.Sleep(100 * time.Millisecond)
		return response(intValue(0))
	})
	client.Timeout = 20 * time.Millisecond
	started := time.Now()
	err = client.Download("https://example.invalid/a.torrent")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("expected bounded timeout, got %v after %s", err, time.Since(started))
	}
}

// httpRTorrent serves XML-RPC over HTTP at /RPC2 for the given credentials,
// answering the version handshake, the torrent list, and trackers.
func httpRTorrent(t *testing.T, user, password string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPassword, ok := r.BasicAuth()
		if !ok || gotUser != user || gotPassword != password {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/RPC2" || r.Header.Get("Content-Type") != "text/xml" {
			t.Errorf("unexpected request: %s %s %q", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		var call xmlrpcMethodCall
		if err := xml.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Errorf("decode request: %v", err)
		}
		var scgi string
		switch {
		case call.MethodName == "d.multicall2":
			scgi = arrayResponse(torrentRow("over-http", testHash))
		case nestedMethod(call) == "system.client_version":
			scgi = versionResponse()
		default:
			scgi = arrayResponse(result(stringValue("https://tracker.invalid/announce")))
		}
		// HTTP responses carry the XML without SCGI's status lines.
		io.WriteString(w, scgi[strings.Index(scgi, "<?xml"):])
	}))
	t.Cleanup(server.Close)
	return server
}

func TestHTTPTransportPostsXMLRPCWithBasicAuth(t *testing.T) {
	const password = "p@ss:word/1"
	server := httpRTorrent(t, "alice", password)
	address, _ := url.Parse(server.URL + "/RPC2")
	address.User = url.UserPassword("alice", password)

	client, err := NewRtorrent(address.String())
	if err != nil {
		t.Fatal(err)
	}
	if client.Version != "0.9.8/0.13.8" {
		t.Fatalf("version = %q", client.Version)
	}
	torrents, err := client.Torrents()
	if err != nil || len(torrents) != 1 || torrents[0].Name != "over-http" || torrents[0].Tracker == nil {
		t.Fatalf("torrents = %v, %v", torrents, err)
	}

	leaks := func(err error, password string) bool {
		return strings.Contains(err.Error(), password) || strings.Contains(err.Error(), url.QueryEscape(password))
	}
	address.User = url.UserPassword("alice", "wrong-"+password)
	_, err = NewRtorrent(address.String())
	var refused *HTTPError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusUnauthorized || refused.Status != "401 Unauthorized" ||
		refused.Address != server.URL+"/RPC2" || !strings.Contains(err.Error(), "401") || leaks(err, password) {
		t.Fatalf("expected a 401 without the password, got %v", err)
	}

	server.Close()
	address.User = url.UserPassword("alice", password)
	_, err = NewRtorrent(address.String())
	if err == nil || leaks(err, password) {
		t.Fatalf("expected a connection error without the password, got %v", err)
	}
}

// HTTPClient carries requests to https addresses, as for a certificate
// authority of one's own, which http.DefaultClient does not trust.
func TestHTTPClientSendsHTTPRequests(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scgi := versionResponse()
		io.WriteString(w, scgi[strings.Index(scgi, "<?xml"):])
	}))
	// The refused handshake is expected; keep it out of the test output.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL + "/RPC2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetVersion(); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("http.DefaultClient trusted the test certificate: %v", err)
	}
	client.HTTPClient = server.Client()
	if version, err := client.GetVersion(); err != nil || version != "0.9.8/0.13.8" {
		t.Fatalf("GetVersion = %q, %v", version, err)
	}
}

// A request that got no answer, or a part of one, is told apart from one that
// rTorrent refused: it may have been carried out.
func TestRequestsWithoutAnAnswer(t *testing.T) {
	whole := response(intValue(0))
	stop := func(client *Rtorrent) error { return client.Stop(&Torrent{Hash: testHash}) }
	answering := func(answer string) error {
		return stop(testClient(t, func(string, xmlrpcMethodCall) string { return answer }))
	}
	serving := func(handler http.HandlerFunc) error {
		server := httptest.NewServer(handler)
		defer server.Close()
		client, err := NewClient(server.URL + "/RPC2")
		if err != nil {
			t.Fatal(err)
		}
		return stop(client)
	}
	xmlOf := func(answer string) string { return answer[strings.Index(answer, "<?xml"):] }
	slow := testClient(t, func(string, xmlrpcMethodCall) string {
		time.Sleep(100 * time.Millisecond)
		return whole
	})
	slow.Timeout = 20 * time.Millisecond
	nobody := testClient(t, nil)
	nobody.network, nobody.address = "unix", filepath.Join(t.TempDir(), "rpc.socket")

	for _, test := range []struct {
		name string
		err  error
		want string // in the error
	}{
		{"none", answering(""), "read response: EOF"},
		{"the start", answering(whole[:len(whole)-3-len("</methodResponse>")]), "unexpected EOF"},
		{"an end cut short", answering(whole[:len(whole)-len("</methodResponse>")]), "unexpected EOF"},
		{"too late", stop(slow), context.DeadlineExceeded.Error()},
		{"nobody there", stop(nobody), "dial unix"},
		{"canceled", nobody.StopContext(canceledContext(), &Torrent{Hash: testHash}), context.Canceled.Error()},
		{"a web server without rTorrent", serving(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusBadGateway) }), "502 Bad Gateway"},
		{"a web server that ends", serving(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), "EOF"},
		{"a web server that ends half way", serving(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(xmlOf(whole))))
			io.WriteString(w, xmlOf(whole)[:50])
		}), "unexpected EOF"},
	} {
		if !errors.Is(test.err, ErrNoAnswer) || !strings.Contains(test.err.Error(), test.want) || strings.Contains(test.err.Error(), "no answer") {
			t.Errorf("%s: %v", test.name, test.err)
		}
	}
	for name, err := range map[string]error{
		"a fault":           answering(topLevelFault(-501, "Could not find info-hash.")),
		"another fault":     answering(topLevelFault(-503, "Not now.")),
		"one for a torrent": answering(arrayResponse(fault(-501, "Could not find info-hash."))),
		"no XML-RPC":        answering("Status: 200 OK\r\n\r\n<html>Hello</html>"),
		"nonsense":          answering("Status: 200 OK\r\n\r\n<methodResponse><params></methodResponse>"),
	} {
		if err == nil || errors.Is(err, ErrNoAnswer) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAddressSelectsTransport(t *testing.T) {
	for _, address := range []string{"localhost:5000", "127.0.0.1:5000", "rtorrent.invalid:5000"} {
		_, err := NewRtorrentContext(canceledContext(), address)
		if err == nil || !strings.Contains(err.Error(), "dial tcp") {
			t.Errorf("%s: expected an SCGI dial, got %v", address, err)
		}
	}
	if _, err := NewRtorrent("https:///RPC2"); err == nil || !strings.Contains(err.Error(), "no host") {
		t.Fatalf("expected a missing-host error, got %v", err)
	}
	// The forms other clients' settings use for SCGI addresses.
	for address, want := range map[string][2]string{
		"scgi://127.0.0.1:5000":  {"tcp", "127.0.0.1:5000"},
		"SCGI://localhost:5000/": {"tcp", "localhost:5000"},
		"scgi:///run/rt.sock":    {"unix", "/run/rt.sock"},
		"unix:///run/rt.sock":    {"unix", "/run/rt.sock"},
	} {
		if client, err := NewClient(address); err != nil || client.network != want[0] || client.address != want[1] {
			t.Errorf("NewClient(%q) = %+v, %v; want %v", address, client, err, want)
		}
	}
	if _, err := NewClient("scgi://"); err == nil {
		t.Error("NewClient accepted scgi:// without an address")
	}
	// A socket that does not exist yet, as before rTorrent starts, is still
	// a socket.
	for address, network := range map[string]string{
		"localhost:5000": "tcp", "[::1]:5000": "tcp", "rtorrent.invalid:scgi": "tcp",
		"/run/rtorrent/rpc.socket": "unix", "rpc.socket": "unix", "/srv/rt:5000/rpc": "unix", `C:\rtorrent\rpc.socket`: "unix",
	} {
		client, err := NewClient(address)
		if err != nil || client.network != network || client.address != address || client.Version != "" {
			t.Errorf("NewClient(%q) = %+v, %v; want network %s", address, client, err, network)
		}
	}
}

// NewRtorrent reaches a port, with or without scgi://.
func TestNewRtorrentOverTCP(t *testing.T) {
	port := testClient(t, func(string, xmlrpcMethodCall) string { return versionResponse() }).address
	for _, address := range []string{port, "scgi://" + port} {
		if client, err := NewRtorrent(address); err != nil || client.Version != "0.9.8/0.13.8" {
			t.Errorf("NewRtorrent(%q) = %+v, %v", address, client, err)
		}
	}
}

// NewClient asks rTorrent nothing, so it works while rTorrent is down, and
// the client reaches rTorrent once it is up.
func TestNewClientWorksBeforeRTorrentAnswers(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rpc.socket")
	client, err := NewClient(socket)
	if err != nil {
		t.Fatal(err)
	}
	client.Timeout = time.Second
	if _, err := client.GetVersion(); err == nil {
		t.Fatal("GetVersion succeeded with nothing listening")
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("Unix sockets: %v", err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := readSCGIRequest(conn); err == nil {
					io.WriteString(conn, versionResponse())
				}
			}()
		}
	}()
	version, err := client.GetVersion()
	for tries := 1; tries < 5 && runtime.GOOS == "windows" && errors.Is(err, context.DeadlineExceeded); tries++ {
		// Windows loses a connection to a Unix socket now and then.
		version, err = client.GetVersion()
	}
	if err != nil || version != "0.9.8/0.13.8" {
		t.Fatalf("GetVersion = %q, %v", version, err)
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestContextCancellationInterruptsRequests(t *testing.T) {
	release := make(chan struct{})
	var requests atomic.Int32
	client := testClient(t, func(_ string, _ xmlrpcMethodCall) string {
		requests.Add(1)
		<-release
		return ""
	})
	t.Cleanup(func() { close(release) })

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	started := time.Now()
	_, err := client.TorrentsContext(ctx)
	if !errors.Is(err, context.Canceled) || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("expected a prompt cancellation, got %v after %s", err, time.Since(started))
	}

	if err := client.StopContext(ctx, &Torrent{Hash: testHash}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context was ignored: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("a cancelled context still sent requests: %d", got)
	}
}

func TestLargeRawRequestIsWrittenCompletely(t *testing.T) {
	data := bytes.Repeat([]byte("torrent-data"), 100_000)
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if len(call.Params) < 2 || call.Params[1].Value.Base64 == nil {
			t.Error("missing raw payload")
			return topLevelFault(-1, "missing raw payload")
		}
		decoded, err := base64.StdEncoding.DecodeString(*call.Params[1].Value.Base64)
		if err != nil || !bytes.Equal(decoded, data) {
			t.Errorf("incomplete raw payload: %d bytes, %v", len(decoded), err)
			return topLevelFault(-1, "incomplete raw payload")
		}
		return response(intValue(0))
	})
	if err := client.DownloadRaw(data, nil); err != nil {
		t.Fatal(err)
	}
}

type shortWriter struct {
	bytes.Buffer
	limit int
}

func (w *shortWriter) Write(data []byte) (int, error) {
	if len(data) > w.limit {
		data = data[:w.limit]
	}
	return w.Buffer.Write(data)
}

func TestWriteAllRetriesShortWrites(t *testing.T) {
	writer := &shortWriter{limit: 3}
	data := []byte("complete request")
	written, err := writeAll(writer, data)
	if err != nil || written != len(data) || !bytes.Equal(writer.Bytes(), data) {
		t.Fatalf("writeAll wrote %d bytes (%q): %v", written, writer.Bytes(), err)
	}
}

func TestEncodeUsesByteLength(t *testing.T) {
	request := encode("é")
	payload, err := readSCGIRequest(bytes.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	if payload != "é" {
		t.Fatalf("payload = %q", payload)
	}
}

// Stats asks for each value by name, which a fake that answers by name checks.
func TestStatsReadsEachValueFromItsCall(t *testing.T) {
	answers := map[string]string{
		"throttle.up.max":            intValue(1 << 20),
		"throttle.down.max":          intValue(2 << 20),
		"throttle.global_up.total":   intValue(3 << 30),
		"throttle.global_down.total": intValue(4 << 30),
		"network.listen.port":        intValue(51413),
		"directory.default":          stringValue("/downloads"),
		"system.pid":                 intValue(4242),
		"session.path":               stringValue("/session/"),
		"system.time_seconds":        intValue(1798700000),
	}
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		var results []string
		for _, nested := range nestedCalls(call) {
			answer, ok := answers[nested.method]
			if !ok {
				t.Errorf("asked for %s", nested.method)
				answer = intValue(0)
			}
			results = append(results, result(answer))
		}
		return arrayResponse(results...)
	})
	stats, err := client.Stats()
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{ThrottleUp: 1 << 20, ThrottleDown: 2 << 20, TotalUp: 3 << 30, TotalDown: 4 << 30, Port: "51413", Directory: "/downloads", PID: 4242,
		Session: "/session/", Time: time.Unix(1798700000, 0)}
	if *stats != want {
		t.Fatalf("Stats = %+v, want %+v", *stats, want)
	}
}

func TestSetLabelSetsEachTorrentsCustom1(t *testing.T) {
	var requests int
	var calls []nestedCall
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		requests++
		calls = nestedCalls(call)
		results := make([]string, len(calls))
		for i := range results {
			results[i] = result(intValue(0))
		}
		if len(calls) > 2 {
			results[2] = fault(-501, "Could not find info-hash.")
		}
		return arrayResponse(results...)
	})
	other := strings.Repeat("B", 40)
	if err := client.SetLabel("TV%20Shows", &Torrent{Hash: testHash}, &Torrent{Hash: other}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint([]nestedCall{{"d.custom1.set", []string{testHash, "TV%20Shows"}}, {"d.custom1.set", []string{other, "TV%20Shows"}}})
	if got := fmt.Sprint(calls); got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	if err := client.SetLabel("x"); err != nil || requests != 1 {
		t.Fatalf("labeling no torrents made %d requests: %v", requests, err)
	}
	if err := client.SetLabel("", &Torrent{Hash: testHash}, &Torrent{Hash: other}, &Torrent{Hash: strings.Repeat("C", 40)}); err == nil {
		t.Fatal("a fault for one torrent was not reported")
	}
}
