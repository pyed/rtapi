package rtapi

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// everyCondition is each condition there is, by name.
var everyCondition = map[string]Condition{
	"HasMessage":           HasMessage,
	"MayHaveError":         MayHaveError,
	"IsDownloading":        IsDownloading,
	"IsTransferring":       IsTransferring,
	"IsChecking":           IsChecking,
	"IsActive":             IsActive,
	"IsInactive":           IsInactive,
	"not running":          notRunning,
	"half started":         halfStarted,
	"FinishedSince(1000)":  FinishedSince(1000),
	"conditions in quotes": allOf(IsTransferring, anyOf(IsChecking, allOf(HasMessage, FinishedSince(1000)))),
}

// A torrentCommands evaluates commands for a torrent as rTorrent does, by the
// rules in its parse.cc and command_ui.cc, given what the torrent's getters
// return: int64 or string.
type torrentCommands map[string]any

func (values torrentCommands) run(t *testing.T, command string) any {
	t.Helper()
	name, text, ok := strings.Cut(command, "=")
	if !ok {
		t.Fatalf("%q is not a command", command)
	}
	if value, ok := values[name]; ok {
		if text != "" {
			t.Fatalf("%s was given %q", name, text)
		}
		return value
	}
	arguments := values.arguments(t, text)
	number := func(holds bool) int64 {
		if holds {
			return 1
		}
		return 0
	}
	truth := func(argument any) bool {
		if number, ok := argument.(int64); ok {
			return number != 0
		}
		return rtorrentTruth(values.run(t, argument.(string)))
	}
	switch name {
	case "and":
		return number(!slices.ContainsFunc(arguments, func(argument any) bool { return !truth(argument) }))
	case "or":
		return number(slices.ContainsFunc(arguments, truth))
	case "not":
		return number(!rtorrentTruth(arguments[0])) // evaluated only if it starts with $
	case "value":
		value, err := strconv.ParseInt(arguments[0].(string), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return value
	case "greater":
		return number(values.run(t, arguments[0].(string)).(int64) > values.run(t, arguments[1].(string)).(int64))
	}
	t.Fatalf("no such command: %q", command)
	return nil
}

// arguments parses what follows a command's = as parse_whole_list does, and
// evaluates the arguments that start with $.
func (values torrentCommands) arguments(t *testing.T, text string) []any {
	t.Helper()
	end := ""
	if strings.HasPrefix(text, "{") {
		text, end = text[1:], "}"
	}
	var arguments []any
	for {
		var argument strings.Builder
		if strings.HasPrefix(text, `"`) {
			for text = text[1:]; !strings.HasPrefix(text, `"`); text = text[1:] {
				text = strings.TrimPrefix(text, `\`)
				argument.WriteByte(text[0])
			}
			text = text[1:]
		} else {
			for text != "" && !strings.ContainsAny(text[:1], ",;"+end) {
				argument.WriteByte(text[0])
				text = text[1:]
			}
		}
		if command, ok := strings.CutPrefix(argument.String(), "$"); ok {
			arguments = append(arguments, values.run(t, command))
		} else {
			arguments = append(arguments, argument.String())
		}
		if !strings.HasPrefix(text, ",") {
			break
		}
		text = text[1:]
	}
	if text != end {
		t.Fatalf("%q follows the arguments", text)
	}
	return arguments
}

// rtorrentTruth is what a view's filter makes of a command's result.
func rtorrentTruth(result any) bool {
	if text, ok := result.(string); ok {
		return text != ""
	}
	return result.(int64) != 0
}

// everyTorrentCommands calls fn with every combination of what matters to conditions.
func everyTorrentCommands(fn func(torrentCommands)) {
	texts := map[string][]any{"d.message": {"", "Tracker: [Timeout]"}}
	for _, getter := range []string{"d.wanted_chunks", "d.is_active", "d.up.rate", "d.down.rate", "d.hashing"} {
		texts[getter] = []any{int64(0), int64(1), int64(700)}
	}
	for _, getter := range []string{"d.hashing_failed", "d.state", "d.timestamp.started"} {
		texts[getter] = []any{int64(0), int64(1)}
	}
	texts["d.timestamp.finished"] = []any{int64(0), int64(999), int64(1000), int64(1001), int64(1 << 40)}
	getters := slices.Sorted(maps.Keys(texts))
	values := make(torrentCommands)
	var fill func(int)
	fill = func(at int) {
		if at == len(getters) {
			fn(values)
			return
		}
		for _, value := range texts[getters[at]] {
			values[getters[at]] = value
			fill(at + 1)
		}
	}
	fill(0)
}

// What rTorrent makes of a condition's command is what the client makes of
// the condition when rTorrent cannot.
func TestConditionsHoldAlikeHereAndInRTorrent(t *testing.T) {
	for name, condition := range everyCondition {
		outcomes := make(map[bool]int)
		everyTorrentCommands(func(values torrentCommands) {
			want := rtorrentTruth(values.run(t, condition.command))
			outcomes[want]++
			got := condition.holds(func(getter string) *xmlrpcValue {
				if !slices.Contains(condition.getters, getter) {
					t.Fatalf("%s reads %s, which it does not say", name, getter)
				}
				return conditionValue(values[getter])
			})
			if got != want {
				t.Fatalf("%s: %s is %v in rTorrent, and %v here, for %v", name, condition.command, want, got, values)
			}
		})
		if outcomes[true] == 0 || outcomes[false] == 0 {
			t.Errorf("%s came out as %v", name, outcomes)
		}
	}
	if !FinishedSince(0).always() {
		t.Error("FinishedSince(0) is not every torrent")
	}
}

func conditionValue(value any) *xmlrpcValue {
	if text, ok := value.(string); ok {
		value := newStringValue(text)
		return &value
	}
	result := newIntValue(value.(int64))
	return &result
}

// What each condition means, by the torrents it is to choose.
func TestConditionsChooseWhatTheySay(t *testing.T) {
	idle := torrentCommands{"d.message": "", "d.wanted_chunks": int64(0), "d.is_active": int64(1),
		"d.up.rate": int64(0), "d.down.rate": int64(0), "d.hashing": int64(0), "d.hashing_failed": int64(0),
		"d.state": int64(1), "d.timestamp.started": int64(400), "d.timestamp.finished": int64(500)}
	for _, test := range []struct {
		name string
		with torrentCommands
		want []string
	}{
		{"idle", nil, []string{"IsActive"}},
		{"uploading", torrentCommands{"d.up.rate": int64(9)}, []string{"IsActive", "IsTransferring"}},
		{"downloading", torrentCommands{"d.wanted_chunks": int64(3), "d.down.rate": int64(9)}, []string{"IsActive", "IsDownloading", "IsTransferring"}},
		{"stopped halfway", torrentCommands{"d.wanted_chunks": int64(3), "d.is_active": int64(0), "d.state": int64(0)}, []string{"IsInactive", "not running"}},
		{"paused", torrentCommands{"d.is_active": int64(0)}, []string{"IsInactive", "half started", "not running"}},
		{"never started", torrentCommands{"d.is_active": int64(0), "d.state": int64(0), "d.timestamp.started": int64(0)}, []string{"IsInactive", "half started", "not running"}},
		{"checking", torrentCommands{"d.hashing": int64(1), "d.is_active": int64(0)}, []string{"IsChecking", "IsInactive"}},
		{"unreadable", torrentCommands{"d.hashing": int64(1), "d.hashing_failed": int64(1), "d.is_active": int64(0)}, []string{"IsChecking", "IsInactive", "MayHaveError", "half started", "not running"}},
		{"refused", torrentCommands{"d.message": "Tracker: [x]"}, []string{"HasMessage", "IsActive", "MayHaveError"}},
		{"finished then", torrentCommands{"d.timestamp.finished": int64(1000)}, []string{"FinishedSince(1000)", "IsActive"}},
	} {
		values := maps.Clone(idle)
		maps.Copy(values, test.with)
		var got []string
		for name, condition := range everyCondition {
			if !strings.HasPrefix(name, "conditions") && condition.holds(func(getter string) *xmlrpcValue { return conditionValue(values[getter]) }) {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: %v, want %v", test.name, got, test.want)
		}
	}
}

// conditionLibrary is three torrents, of which the second has a message and
// the third downloads.
var conditionLibrary = []map[string]string{
	torrentValues("quiet", testHash),
	with(torrentValues("refused", strings.Repeat("B", 40)), "d.message", stringValue("Tracker: [x]")),
	with(with(torrentValues("loading", strings.Repeat("C", 40)), "d.wanted_chunks", intValue(5)), "d.is_active", intValue(1)),
}

func with(values map[string]string, getter, value string) map[string]string {
	values[getter] = value
	return values
}

func namesIn(torrents Torrents) string {
	var names []string
	for _, torrent := range torrents {
		names = append(names, torrent.Name)
	}
	return strings.Join(names, " ")
}

func TestListWithAConditionHasRTorrentChoose(t *testing.T) {
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		var params []string
		for _, param := range call.Params {
			params = append(params, *param.Value.String)
		}
		if got := call.MethodName + strings.Join(params, "|"); got != "d.multicall.filtered|main|d.message=|d.hash=|d.name=" {
			t.Errorf("asked for %s", got)
		}
		return arrayResponse(rowOf(conditionLibrary[1], []string{"d.hash", "d.name"}))
	})
	torrents, err := client.List(ListOptions{Where: HasMessage, Fields: FieldName})
	if err != nil || namesIn(torrents) != "refused" {
		t.Fatalf("List = %s, %v", namesIn(torrents), err)
	}
}

// An rTorrent without d.multicall.filtered, as 0.9.6 is, lists every torrent
// with what the condition needs, and the client chooses.
func TestListChoosesItselfWhenRTorrentCannot(t *testing.T) {
	var mu sync.Mutex
	var methods, asked []string
	fault := noSuchMethod
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		mu.Lock()
		defer mu.Unlock()
		methods = append(methods, call.MethodName)
		if call.MethodName == "d.multicall.filtered" {
			return topLevelFault(fault, "refused")
		}
		asked = requestedGetters(call)
		var rows []string
		for _, values := range conditionLibrary {
			rows = append(rows, rowOf(values, asked))
		}
		return arrayResponse(rows...)
	})
	list := func(options ListOptions, wantNames, wantMethods, wantAsked string) {
		t.Helper()
		methods = nil
		torrents, err := client.List(options)
		if err != nil || namesIn(torrents) != wantNames {
			t.Errorf("List = %q, %v; want %q", namesIn(torrents), err, wantNames)
		}
		if got := strings.Join(methods, " "); got != wantMethods {
			t.Errorf("methods = %s, want %s", got, wantMethods)
		}
		if got := strings.Join(asked, " "); got != wantAsked {
			t.Errorf("asked for %s, want %s", got, wantAsked)
		}
	}

	// A fault of another kind says nothing about the next request.
	fault = -503
	list(ListOptions{Where: HasMessage, Fields: FieldName}, "refused", "d.multicall.filtered d.multicall2", "d.hash d.name d.message")
	fault = noSuchMethod
	list(ListOptions{Where: HasMessage, Fields: FieldName}, "refused", "d.multicall.filtered d.multicall2", "d.hash d.name d.message")
	list(ListOptions{Where: IsDownloading, Fields: FieldName}, "loading", "d.multicall2", "d.hash d.name d.wanted_chunks d.is_active")
	// What is asked for anyway is not asked for twice.
	everything := strings.Join(getters(torrentFields), " ")
	list(ListOptions{Where: IsDownloading}, "loading", "d.multicall2", everything)
	list(ListOptions{Where: IsChecking}, "", "d.multicall2", everything)
	list(ListOptions{}, "quiet refused loading", "d.multicall2", everything)
}

// Without an answer there is no reason to ask for more.
func TestListWithAConditionReturnsOtherErrors(t *testing.T) {
	requests := 0
	client := testClient(t, func(string, xmlrpcMethodCall) string {
		requests++
		return "Status: 502 Bad Gateway\r\n\r\nno rTorrent here"
	})
	if torrents, err := client.List(ListOptions{Where: HasMessage}); err == nil || errors.As(err, new(*XMLRPCFault)) || torrents != nil {
		t.Fatalf("List = %v, %v", torrents, err)
	}
	if requests != 1 {
		t.Fatalf("it took %d requests", requests)
	}
}
