package rtapi

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func fileRow(path string, size, chunks, completed uint64, priority int) string {
	return "<array><data><value>" + stringValue(path) + "</value><value>" + intValue(size) +
		"</value><value>" + intValue(chunks) + "</value><value>" + intValue(completed) +
		"</value><value>" + intValue(uint64(priority)) + "</value></data></array>"
}

// filesAnswer answers a request for the files of a torrent.
func filesAnswer(size, completed uint64, rows ...string) string {
	return arrayResponse(result(arrayValue(rows...)), result(intValue(size)), result(intValue(completed)))
}

func TestFilesListsEveryFile(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		want := []nestedCall{
			{"f.multicall", []string{testHash, "", "f.path=", "f.size_bytes=", "f.size_chunks=", "f.completed_chunks=", "f.priority="}},
			{"d.size_bytes", []string{testHash}},
			{"d.completed_bytes", []string{testHash}},
		}
		if calls := nestedCalls(call); !reflect.DeepEqual(calls, want) {
			t.Errorf("asked for %v", calls)
		}
		return filesAnswer(1010, 1000, fileRow("Show/e01.mkv", 1000, 4, 4, 1), fileRow("Show/sample.mkv", 10, 1, 0, 0))
	})
	files, err := client.Files(testHash)
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{Index: 0, Path: "Show/e01.mkv", Size: 1000, Chunks: 4, CompletedChunks: 4, Priority: FileNormal},
		{Index: 1, Path: "Show/sample.mkv", Size: 10, Chunks: 1, CompletedChunks: 0, Priority: FileSkip},
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %+v", files)
	}
	if !files[0].Complete() || files[1].Complete() {
		t.Fatal("Complete is wrong")
	}
}

// rTorrent counts the chunks of a torrent's files only once it opens the
// torrent, as it does not with one that is stopped when it starts.
func TestFilesOfATorrentThatIsNotOpen(t *testing.T) {
	for _, test := range []struct {
		size, completed uint64
		complete        bool
	}{{1010, 1010, true}, {1010, 1009, false}, {0, 0, false}} {
		client := testClient(t, func(string, xmlrpcMethodCall) string {
			return filesAnswer(test.size, test.completed, fileRow("e01.mkv", 1000, 4, 0, 1), fileRow("sample.mkv", 10, 1, 0, 0))
		})
		files, err := client.Files(testHash)
		if err != nil || len(files) != 2 || files[0].Complete() != test.complete || files[1].Complete() != test.complete {
			t.Errorf("with %d of %d bytes: %+v, %v", test.completed, test.size, files, err)
		}
	}
}

func TestFilesThatMakeNoSense(t *testing.T) {
	for _, answer := range []string{
		arrayResponse(result(intValue(1)), result(intValue(1)), result(intValue(1))),
		filesAnswer(1, 1, intValue(1)),
		filesAnswer(1, 1, arrayValue(stringValue("a.txt"))),
		arrayResponse(result(arrayValue()), result(stringValue("many")), result(intValue(1))),
		arrayResponse(result(arrayValue())),
	} {
		client := testClient(t, func(string, xmlrpcMethodCall) string { return answer })
		if files, err := client.Files(testHash); err == nil {
			t.Errorf("%s was read as %+v", answer, files)
		}
	}
}

func TestSetFilePrioritiesTargetsFilesAndApplies(t *testing.T) {
	var calls []nestedCall
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		calls = nestedCalls(call)
		results := make([]string, len(calls))
		for i := range results {
			results[i] = result(intValue(0))
		}
		return arrayResponse(results...)
	})
	if err := client.SetFilePriorities(testHash, map[int]FilePriority{3: FileHigh, 0: FileSkip}); err != nil {
		t.Fatal(err)
	}
	want := []nestedCall{
		{"f.priority.set", []string{testHash + ":f0", "0"}},
		{"f.priority.set", []string{testHash + ":f3", "2"}},
		{"d.update_priorities", []string{testHash}},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %+v", calls)
	}

	for _, bad := range []map[int]FilePriority{{-1: FileNormal}, {0: FilePriority(3)}} {
		if err := client.SetFilePriorities(testHash, bad); err == nil {
			t.Errorf("SetFilePriorities(%v) succeeded", bad)
		}
	}
	if err := client.SetFilePriorities("", map[int]FilePriority{0: FileSkip}); err == nil {
		t.Error("empty hash accepted")
	}

	// One file that rTorrent does not have fails the call.
	refusing := testClient(t, func(string, xmlrpcMethodCall) string {
		return arrayResponse(result(intValue(0)), fault(-501, "Could not find file."), result(intValue(0)))
	})
	if err := refusing.SetFilePriorities(testHash, map[int]FilePriority{0: FileSkip, 9: FileSkip}); err == nil || !strings.Contains(err.Error(), "Could not find file.") {
		t.Errorf("a refused priority = %v", err)
	}
}

func TestGlobalLimits(t *testing.T) {
	var calls []nestedCall
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		calls = nestedCalls(call)
		if strings.HasSuffix(calls[0].method, ".set") {
			return arrayResponse(result(intValue(0)), result(intValue(0)))
		}
		return arrayResponse(result(intValue(5<<20)), result(intValue(0)))
	})
	down, up, err := client.GlobalLimits()
	if err != nil || down != 5<<20 || up != 0 {
		t.Fatalf("GlobalLimits = %d, %d, %v", down, up, err)
	}
	if err := client.SetGlobalLimits(2<<20, 512<<10); err != nil {
		t.Fatal(err)
	}
	want := []nestedCall{
		{"throttle.global_down.max_rate.set", []string{"", "2097152"}},
		{"throttle.global_up.max_rate.set", []string{"", "524288"}},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("set calls = %+v", calls)
	}

	refusing := testClient(t, func(string, xmlrpcMethodCall) string {
		return arrayResponse(result(intValue(0)), fault(-503, "Rate out of range."))
	})
	if err := refusing.SetGlobalLimits(1, 1); err == nil || !strings.Contains(err.Error(), "Rate out of range.") {
		t.Errorf("a refused limit = %v", err)
	}
	if _, _, err := refusing.GlobalLimits(); err == nil || !strings.Contains(err.Error(), "Rate out of range.") {
		t.Errorf("limits rTorrent would not tell = %v", err)
	}
}

func TestFreeDiskSpace(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName != "d.free_diskspace" || len(call.Params) != 1 {
			t.Errorf("request = %s with %d params", call.MethodName, len(call.Params))
		}
		if *call.Params[0].Value.String == strings.Repeat("F", 40) {
			return topLevelFault(-501, "Could not find info-hash.")
		}
		return response(intValue(42 << 30))
	})
	free, err := client.FreeDiskSpace(testHash)
	if err != nil || free != 42<<30 {
		t.Fatalf("FreeDiskSpace = %d, %v", free, err)
	}
	var rpcFault *XMLRPCFault
	if _, err := client.FreeDiskSpace(strings.Repeat("F", 40)); !errors.As(err, &rpcFault) {
		t.Fatalf("expected a fault, got %v", err)
	}
}
