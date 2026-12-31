package rtapi

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// benchTorrents is the library size the benchmarks model: a large seedbox.
const benchTorrents = 3000

// benchHash returns a distinct 40-character info-hash for torrent i.
func benchHash(i int) string {
	return fmt.Sprintf("%040X", i*7919+1)
}

// benchListResponse is a full list of n seeding torrents with realistic names
// and paths, laid out the way xmlrpc-c writes it.
func benchListResponse(n int) string { return benchRows(n, torrentFields) }

func benchRows(n int, fields []torrentField) string {
	var body strings.Builder
	body.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\r\n<methodResponse>\r\n<params>\r\n<param><value><array><data>\r\n")
	for i := range n {
		name := fmt.Sprintf("Some.Linux.Distribution.%d.Release.x86_64.DVD-ISO.Remastered.Edition", i)
		dir := "/srv/torrents/data/completed/" + name
		values := map[string]string{
			"d.name": stringValue(name), "d.hash": stringValue(benchHash(i)),
			"d.down.rate": intValue(0), "d.up.rate": intValue(uint64(i * 13)),
			"d.size_bytes": intValue(4_700_000_000), "d.completed_bytes": intValue(4_700_000_000),
			"d.ratio": intValue(1534), "d.up.total": intValue(7_209_800_000), "d.down.total": intValue(4_700_000_000),
			"d.load_date": intValue(1700000000 + uint64(i)), "d.message": stringValue(""), "d.base_path": stringValue(dir),
			"d.is_active": intValue(1), "d.connection_current": stringValue("seed"), "d.complete": intValue(1),
			"d.hashing": intValue(0), "d.custom1": stringValue("linux"),
			"d.directory": stringValue(dir), "d.is_multi_file": intValue(1),
			"d.timestamp.finished": intValue(1700003600 + uint64(i)), "d.timestamp.started": intValue(1600000000 + uint64(i)),
			"d.is_private": intValue(1), "d.tracker_size": intValue(1),
			"d.wanted_chunks": intValue(0), "d.chunk_size": intValue(4 << 20),
		}
		body.WriteString("<value><array><data>\r\n")
		for _, field := range fields {
			body.WriteString("<value>")
			body.WriteString(values[field.getter])
			body.WriteString("</value>\r\n")
		}
		body.WriteString("</data></array></value>\r\n")
	}
	body.WriteString("</data></array></value></param>\r\n</params>\r\n</methodResponse>\r\n")
	return withSCGIHeader(body.String())
}

// withSCGIHeader puts the header rTorrent sends before SCGI responses.
func withSCGIHeader(xml string) string {
	return fmt.Sprintf("Status: 200 OK\r\nContent-Type: text/xml\r\nContent-Length: %d\r\n\r\n%s", len(xml), xml)
}

func benchTrackerResponse(n int) string {
	results := make([]string, n)
	for i := range results {
		results[i] = result(stringValue(fmt.Sprintf("https://tracker%d.example.org:443/announce", i%40)))
	}
	return withSCGIHeader(strings.TrimPrefix(arrayResponse(results...), "Status: 200 OK\r\nContent-Type: text/xml\r\n\r\n"))
}

func BenchmarkDecodeTorrentList(b *testing.B) {
	list := benchListResponse(benchTorrents)
	b.SetBytes(int64(len(list)))
	b.ReportAllocs()
	for b.Loop() {
		payload, err := readMethodResponse(strings.NewReader(list), 0, -1)
		if err != nil {
			b.Fatal(err)
		}
		torrents, ok, err := decodeFastRows(payload, func(row []xmlrpcValue) (*Torrent, error) { return parseTorrent(torrentFields, row) })
		if !ok || err != nil || len(torrents) != benchTorrents {
			b.Fatal(ok, err, len(torrents))
		}
	}
}

// benchClient serves canned responses without decoding requests, so that
// benchmarks measure the client alone.
func benchClient(b *testing.B, respond func(payload string) []byte) *Rtorrent {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				payload, err := readSCGIRequest(conn)
				if err == nil {
					conn.Write(respond(payload))
				}
			}()
		}
	}()
	return &Rtorrent{network: "tcp", address: listener.Addr().String(), Timeout: 10 * time.Second}
}

func BenchmarkTorrents(b *testing.B) {
	list := []byte(benchListResponse(benchTorrents))
	trackers := make(map[int][]byte) // by how many a request asks for
	calls := callEach("t.url", make([]string, benchTorrents))
	for i := range calls {
		calls[i] = newCall("t.url", benchHash(i)+":t0")
	}
	for len(calls) > 0 {
		var request bytes.Buffer
		count := writeMulticall(&request, calls)
		trackers[count] = []byte(benchTrackerResponse(count))
		calls = calls[count:]
	}
	client := benchClient(b, func(payload string) []byte {
		if strings.Contains(payload, "d.multicall2") {
			return list
		}
		return trackers[strings.Count(payload, "t.url")]
	})
	b.Logf("list response: %d KiB, tracker response: %d KiB", len(list)>>10, len(benchTrackerResponse(benchTorrents))>>10)
	b.ReportAllocs()
	for b.Loop() {
		torrents, err := client.TorrentsContext(context.Background())
		if err != nil || len(torrents) != benchTorrents {
			b.Fatal(len(torrents), err)
		}
	}
}

func BenchmarkTrackerRequest(b *testing.B) {
	keys := make([]string, benchTorrents)
	for i := range keys {
		keys[i] = benchHash(i) + ":t0"
	}
	b.ReportAllocs()
	for b.Loop() {
		calls := callEach("t.url", keys)
		var request bytes.Buffer
		for len(calls) > 0 {
			request.Reset()
			calls = calls[writeMulticall(&request, calls):]
		}
	}
}

func BenchmarkList(b *testing.B) {
	list := benchListResponse(benchTorrents)
	response := []byte(list)
	client := benchClient(b, func(string) []byte { return response })
	b.ReportAllocs()
	for b.Loop() {
		torrents, err := client.ListContext(context.Background(), ListOptions{})
		if err != nil || len(torrents) != benchTorrents {
			b.Fatal(len(torrents), err)
		}
	}
}

func BenchmarkBriefList(b *testing.B) {
	list := benchRows(benchTorrents, briefFields)
	response := []byte(list)
	client := benchClient(b, func(string) []byte { return response })
	b.Logf("full list: %d KiB, brief list: %d KiB", len(benchListResponse(benchTorrents))>>10, len(list)>>10)
	b.ReportAllocs()
	for b.Loop() {
		torrents, err := client.ListContext(context.Background(), ListOptions{Brief: true})
		if err != nil || len(torrents) != benchTorrents {
			b.Fatal(len(torrents), err)
		}
	}
}

func BenchmarkHashes(b *testing.B) {
	results := make([]string, benchTorrents)
	for i := range results {
		results[i] = result(stringValue(benchHash(i)))
	}
	hashes := withSCGIHeader(strings.TrimPrefix(arrayResponse(results...), "Status: 200 OK\r\nContent-Type: text/xml\r\n\r\n"))
	response := []byte(hashes)
	client := benchClient(b, func(string) []byte { return response })
	b.Logf("hashes response: %d KiB", len(hashes)>>10)
	b.ReportAllocs()
	for b.Loop() {
		got, err := client.HashesContext(context.Background())
		if err != nil || len(got) != benchTorrents {
			b.Fatal(len(got), err)
		}
	}
}
