package rtapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A host is an rTorrent whose torrents have their data on a real disk, and
// which runs the scripts it is given in a real shell.
type host struct {
	t *testing.T
	// disk is the folder the test uses, and root is what the shell calls it.
	disk, root string
	// tools is a folder whose programs come before the shell's own.
	tools string
	// refuses is a directory this rTorrent takes no torrent to, or the name of a
	// torrent that it takes nowhere.
	refuses string

	// hangsUp has it close the connection once it was asked to move something.
	hangsUp bool
	session string // session.path
	// refusesTo has it refuse the next request with a call of this.
	refusesTo string
	// told, when set, is called once a torrent's tracker is asked about again
	// after the torrent stopped.
	told func()

	// onLook, when set, is called before a torrent's list of trackers is read,
	// and can change it.
	onLook func(*hosted)

	mu       sync.Mutex
	torrents map[string]*hosted
	// changes are the calls that change something, with the torrent's name.
	changes []string
	runs    int
}

type hosted struct {
	name, directory string
	multi           bool
	// path is d.base_path: where the data was when the torrent was last opened.
	path                          string
	active, open, checking, state bool
	saved                         string // the directory after a crash
	done                          uint64 // how many bytes it has
	// trackers are its tracker, like knowsItRuns, each time it is asked about.
	trackers []string
	list     []Tracker // its trackers, when asked for their addresses
}

func newHost(t *testing.T) (*host, *Rtorrent) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("there is no shell")
	}
	h := &host{t: t, disk: t.TempDir(), torrents: make(map[string]*hosted)}
	h.root = filepath.ToSlash(h.disk)
	if drive := filepath.VolumeName(h.disk); drive != "" {
		h.root = "/" + strings.ToLower(drive[:1]) + h.root[len(drive):]
	}
	client := testClient(t, h.answer)
	client.Timeout = 30 * time.Second
	return h, client
}

// add makes the data of a torrent, files with their paths inside the test's
// folder, and loads it.
func (h *host) add(hash, name, directory string, multi bool, files ...string) *Torrent {
	h.t.Helper()
	for _, file := range files {
		h.write(file, name)
	}
	torrent := &hosted{name: name, directory: path.Join(h.root, directory), multi: multi, done: 1}
	torrent.saved = torrent.directory
	h.torrents[hash] = torrent
	return &Torrent{Hash: hash}
}

func (h *host) write(file, text string) {
	h.t.Helper()
	file = filepath.Join(h.disk, file)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// files lists every file in the test's folder with its text, and empty
// folders with a slash.
func (h *host) files() string {
	h.t.Helper()
	var found []string
	err := filepath.WalkDir(h.disk, func(file string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(h.disk, file)
		name = filepath.ToSlash(name)
		if entry.IsDir() {
			if inside, _ := os.ReadDir(file); len(inside) == 0 {
				found = append(found, name+"/")
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			found = append(found, name+"@")
			return nil
		}
		text, err := os.ReadFile(file)
		found = append(found, name+"="+string(text))
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Join(found, " ")
}

func (h *host) answer(_ string, call xmlrpcMethodCall) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch call.MethodName {
	case "system.multicall":
		var results []string
		calls := nestedCalls(call)
		has := func(method string) bool {
			return slices.ContainsFunc(calls, func(nested nestedCall) bool { return nested.method == method })
		}
		if has(h.refusesTo) {
			h.refusesTo = ""
			return topLevelFault(-503, "refused")
		}
		for _, nested := range calls {
			results = append(results, h.nested(nested))
		}
		if h.hangsUp && has("branch") {
			return ""
		}
		return arrayResponse(results...)
	case "session.path":
		return response(stringValue(h.session))
	case "execute.capture_nothrow", "execute.raw":
		var words []string
		for _, param := range call.Params[1:] {
			words = append(words, *param.Value.String)
		}
		text, ok := h.run(words)
		if call.MethodName == "execute.capture_nothrow" {
			return response(stringValue(text))
		}
		if !ok {
			return topLevelFault(-503, "Bad return code.")
		}
		return response(intValue(0))
	}
	return topLevelFault(-506, "Method '"+call.MethodName+"' not defined")
}

// nested answers one call of a multicall about a torrent.
func (h *host) nested(call nestedCall) string {
	hash, _, _ := strings.Cut(call.params[0], ":")
	torrent := h.torrents[hash]
	if torrent == nil {
		return fault(-501, "Could not find info-hash.")
	}
	if call.method == "f.multicall" {
		return result(arrayValue(rowOf(map[string]string{"f.path": stringValue(torrent.name), "f.size_bytes": intValue(1),
			"f.size_chunks": intValue(1), "f.completed_chunks": intValue(1), "f.priority": intValue(1)}, fileFields)))
	}
	if call.method == "t.multicall" && call.params[2] == "t.url=" {
		if h.onLook != nil {
			h.onLook(torrent)
		}
		return result(tableOf(call.params[2:], torrent.list...))
	}
	if answer, ok := h.changeTracker(torrent, call); ok {
		return answer
	}
	if call.method == "t.multicall" {
		if len(torrent.trackers) == 0 {
			return result(trackerTable())
		}
		tracker := torrent.trackers[0]
		h.changes = append(h.changes, "the tracker's state is "+tracker)
		torrent.trackers = torrent.trackers[min(1, len(torrent.trackers)-1):]
		if h.told != nil && !torrent.active {
			h.told()
		}
		return result(trackerTable(tracker))
	}
	if call.method != "branch" {
		if answer, ok := h.read(torrent, hash, call.method); ok {
			return result(answer)
		}
		command, err := command(call.method, call.params[1:]...)
		if err == nil {
			_, err = h.command(torrent, command)
		}
		if err != nil {
			return fault(-503, err.Error())
		}
		return result(intValue(0))
	}
	// As rTorrent has it, 0 and no text are false, and a condition that is
	// false leads to the last command, if there are three.
	chosen := call.params[2]
	truth, err := h.command(torrent, call.params[1])
	if err == nil && !truth {
		if chosen = ""; len(call.params) > 3 {
			chosen = call.params[3]
		}
	}
	if err == nil && chosen != "" {
		_, err = h.command(torrent, chosen)
	}
	if err != nil {
		return fault(-503, err.Error())
	}
	return result(intValue(0))
}

func (h *host) read(torrent *hosted, hash, getter string) (string, bool) {
	values := torrentValues(torrent.name, hash)
	number := map[bool]string{false: intValue(0), true: intValue(1)}
	values["d.directory"] = stringValue(torrent.directory)
	values["d.base_path"] = stringValue(torrent.path)
	values["d.is_multi_file"] = number[torrent.multi]
	values["d.is_active"] = number[torrent.active]
	values["d.hashing"] = number[torrent.checking]
	values["d.completed_bytes"] = intValue(torrent.done)
	value, ok := values[getter]
	return value, ok
}

// command runs a command on a torrent, and reports whether it returned
// something that is true.
func (h *host) command(torrent *hosted, text string) (bool, error) {
	name, arguments := parseCommand(h.t, text)
	if !strings.HasPrefix(name, "execute.") {
		h.changes = append(h.changes, name+" "+torrent.name)
	}
	switch name {
	case "d.stop":
		torrent.active, torrent.state = false, false
	case "d.close":
		torrent.active, torrent.open = false, false
	case "d.open", "d.start":
		torrent.open, torrent.path = true, torrent.directory
		if !torrent.multi {
			torrent.path = path.Join(torrent.directory, torrent.name)
		}
		if name == "d.start" {
			torrent.active, torrent.state = true, true
		}
	case "d.save_resume":
		torrent.saved = torrent.directory
	case "d.directory_base.set":
		if torrent.open {
			h.t.Errorf("the directory of %s changed while it was open", torrent.name)
		}
		if h.refuses == arguments[0] || h.refuses == torrent.name {
			return false, fmt.Errorf("Download directory is protected: '%s'.", arguments[0])
		}
		torrent.directory = arguments[0]
	case "execute.raw":
		if torrent.open {
			h.t.Errorf("the data of %s moved while it was open", torrent.name)
		}
		if _, ok := h.run(arguments); !ok {
			return false, errors.New("Bad return code.")
		}
	case "execute.raw_nothrow":
		_, ok := h.run(arguments)
		return !ok, nil
	default:
		h.t.Errorf("unexpected command %s", text)
	}
	return false, nil
}

// run runs a program as rTorrent does: with nothing to read, and what it says
// on stderr lost.
func (h *host) run(words []string) (string, bool) {
	h.runs++
	program := exec.Command(words[0], words[1:]...)
	program.Env = os.Environ()
	if runtime.GOOS == "windows" {
		// A command line would not reach this shell as it is.
		set := "set --"
		program.Env = append(os.Environ(), "RUN_SCRIPT="+words[2])
		for i, argument := range words[4:] {
			set += fmt.Sprintf(` "$RUN_%d"`, i+1)
			program.Env = append(program.Env, fmt.Sprintf("RUN_%d=%s", i+1, argument))
		}
		env := program.Env
		program = exec.Command("sh", "-c", set+`; eval "$RUN_SCRIPT"`)
		program.Env = env
	}
	if h.tools != "" {
		program.Env = append(program.Env, "PATH="+h.tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	output, err := program.Output()
	return string(output), err == nil
}

// tool has the shell find a program that does something else, or nothing, for
// one of its own.
func (h *host) tool(name, script string) {
	h.t.Helper()
	h.tools = h.t.TempDir()
	if err := os.WriteFile(filepath.Join(h.tools, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

// parseCommand takes a command with quoted arguments apart as rTorrent does.
func parseCommand(t *testing.T, text string) (string, []string) {
	name, rest, ok := strings.Cut(text, "=")
	if !ok {
		t.Errorf("%q is no command", text)
	}
	var arguments []string
	for rest != "" {
		if rest = strings.TrimPrefix(rest, ","); !strings.HasPrefix(rest, `"`) {
			t.Fatalf("an argument of %q is not quoted", text)
		}
		var argument strings.Builder
		i := 1
		for ; i < len(rest) && rest[i] != '"'; i++ {
			if rest[i] == '\\' {
				i++
			}
			argument.WriteByte(rest[i])
		}
		if strings.HasPrefix(argument.String(), "$") {
			t.Fatalf("rTorrent would run %q", argument.String())
		}
		arguments, rest = append(arguments, argument.String()), rest[i+1:]
	}
	return name, arguments
}

func TestMakeDirectory(t *testing.T) {
	var asked []string
	answer := response(intValue(0))
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		asked = []string{call.MethodName}
		for _, param := range call.Params {
			asked = append(asked, *param.Value.String)
		}
		return answer
	})
	// The paths are arguments of a script that never changes, so nothing in
	// them is run.
	odd := "$(reboot) `reboot` \"; reboot; 日本"
	for folder, want := range map[string]string{
		"tv/new": "tv/new", "./tv//new/": "tv/new", "tv/../films": "films", ".": ".", "..films": "..films", "-p": "-p", "~root": "~root", odd: odd,
	} {
		if err := client.MakeDirectory("/downloads", folder); err != nil {
			t.Errorf("%q: %v", folder, err)
		}
		if want := []string{"execute.raw", "", "sh", "-c", makeDirectory, "sh", "/downloads", want}; !slices.Equal(asked, want) {
			t.Errorf("%q asked for %q, want %q", folder, asked, want)
		}
	}
	answer = topLevelFault(-503, "Bad return code.")
	if err := client.MakeDirectory("/downloads", "tv"); err == nil || !strings.Contains(err.Error(), "Bad return code.") {
		t.Errorf("a folder that could not be made: %v", err)
	}

	asked = nil
	for _, test := range []struct {
		base, folder string
		unsafe       bool
	}{
		{"", "tv", false}, {"downloads", "tv", false}, {"/downloads", "", false}, {"/downloads", "/etc", false},
		{"/downloads", "..", false}, {"/downloads", "../etc", false}, {"/downloads", "tv/../../etc", false},
		{"/downloads", "tv\nnew", true}, {"/downloads", "tv\xff", true}, {"/down\x00loads", "tv", true},
	} {
		if err := client.MakeDirectory(test.base, test.folder); err == nil || errors.Is(err, ErrCommandArgument) != test.unsafe {
			t.Errorf("MakeDirectory(%q, %q) = %v", test.base, test.folder, err)
		}
	}
	if asked != nil {
		t.Errorf("asked for %q", asked)
	}
}

// The folders are made in a real shell, too, whatever they are called.
func TestMakeDirectoryInAShell(t *testing.T) {
	h, client := newHost(t)
	for _, folder := range []string{"tv/new", "tv/new", "-p", "~root", "it's $(touch run)", "."} {
		if err := client.MakeDirectory(h.root, folder); err != nil {
			t.Errorf("%q: %v", folder, err)
		}
	}
	if err := client.MakeDirectory(h.root+"/unmounted", "tv"); err == nil {
		t.Error("made a folder in one that does not exist")
	}
	if got, want := h.files(), "-p/ it's $(touch run)/ tv/new/ ~root/"; got != want {
		t.Errorf("made %s, want %s", got, want)
	}
}

const otherHash = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"

func TestMoveData(t *testing.T) {
	h, client := newHost(t)
	odd := "$(touch run) `touch run` it's ~ünï"
	if runtime.GOOS != "windows" {
		odd += ` "quoted" back\slash *`
	}
	film := h.add(testHash, odd, "in", false, "in/"+odd, "in/other")
	h.torrents[testHash].active, h.torrents[testHash].open = true, true
	if err := client.MoveData(h.root, "films/new", film); err != nil {
		t.Fatal(err)
	}
	if got, want := h.files(), "films/new/"+odd+"="+odd+" in/other="+odd; got != want {
		t.Errorf("files are %s, want %s", got, want)
	}
	torrent := h.torrents[testHash]
	if want := h.root + "/films/new"; torrent.directory != want || torrent.saved != want || !torrent.active || torrent.path != want+"/"+odd {
		t.Errorf("the torrent is %+v", torrent)
	}
	want := []string{"d.stop", "d.stop", "d.close", "d.directory_base.set", "d.start", "d.save_resume"}
	for i := range want {
		want[i] += " " + odd
	}
	if !slices.Equal(h.changes, want) {
		t.Errorf("made the calls %q, want %q", h.changes, want)
	}

	// Data that is in the folder already is left alone.
	h.changes, h.runs = nil, 0
	if err := client.MoveData(h.root+"/films", "./new/", film); err != nil || h.changes != nil || h.runs != 0 {
		t.Errorf("moving it again: %v, after %q and %d runs", err, h.changes, h.runs)
	}
}

func TestMoveDataMovesAFolderWithAllInIt(t *testing.T) {
	h, client := newHost(t)
	show := h.add(testHash, "Show S01", "in/Show S01", true, "in/Show S01/e01", "in/Show S01/subs/e01.srt", "in/other", "tv/old")
	// Another torrent with the same data, under another name, and not running.
	again := h.add(otherHash, "Show.S01", "in/Show S01", true)
	h.torrents[testHash].active = true
	// The first try is into a folder whose name only starts like the data's.
	for _, folder := range []string{"in/Show S01 and more", "tv"} {
		if err := client.MoveDataContext(context.Background(), h.root, folder, show, again); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(filepath.Join(h.disk, "in", "Show S01 and more"))
	if got, want := h.files(), "in/other=Show S01 tv/Show S01/e01=Show S01 tv/Show S01/subs/e01.srt=Show S01 tv/old=Show S01"; got != want {
		t.Errorf("files are %s, want %s", got, want)
	}
	for hash, active := range map[string]bool{testHash: true, otherHash: false} {
		torrent := h.torrents[hash]
		if want := h.root + "/tv/Show S01"; torrent.directory != want || torrent.path != want || torrent.saved != want || torrent.active != active || torrent.open != active {
			t.Errorf("%s is %+v", torrent.name, torrent)
		}
	}
}

// What cannot be moved stays where it is, and rTorrent is asked to change
// nothing.
func TestMoveDataRefuses(t *testing.T) {
	setUp := func(t *testing.T) (*host, *Rtorrent, *Torrent) {
		h, client := newHost(t)
		film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv", "out/film.txt")
		h.torrents[testHash].active = true
		return h, client, film
	}
	refused := func(t *testing.T, h *host, err error, says string) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), "rtapi: move data: ") || !strings.Contains(err.Error(), says) || strings.Contains(err.Error(), "\n") {
			t.Errorf("the error is %v, want %q", err, says)
		}
		if h.changes != nil || !h.torrents[testHash].active {
			t.Errorf("made the calls %q", h.changes)
		}
		if got := h.files(); !strings.Contains(got, "in/film/a.mkv=film ") || strings.Contains(got, ".rtapi") {
			t.Errorf("files are %s", got)
		}
	}
	for _, test := range []struct {
		name, folder, says string
		change             func(h *host)
	}{
		{"no data", "out", "there is no data at ", func(h *host) { h.torrents[testHash].directory += "s" }},
		{"no files", "out", "there is no data at ", func(h *host) {
			h.torrents[testHash].directory = h.root + "/empty"
			os.Mkdir(filepath.Join(h.disk, "empty"), 0o755)
		}},
		{"something there", "out", "there is something at ", func(h *host) { h.write("out/film/b.mkv", "mine") }},
		{"no base", "../gone/out", "there is no folder ", nil},
		// GNU's mkdir says that the file exists, and others say it otherwise.
		{"a file for a folder", "out/film.txt", "/out/film.txt: ", nil},
		{"another file system", "new/out", "out are not on one file system, or it has no hard links: Invalid cross-device link", func(h *host) {
			h.tool("ln", `echo "ln: failed to create hard link '$2' => '$1': Invalid cross-device link" >&2; exit 1`)
		}},
		{"being checked", "out", "is checking the data of film", func(h *host) { h.torrents[testHash].checking, h.torrents[testHash].active = true, true }},
		{"no metadata", "out", testHash + " is a magnet link that has no metadata yet", func(h *host) { h.torrents[testHash].name = strings.ToLower(testHash) + ".meta" }},
		{"no absolute path", "out", `has film at "downloads/film"`, func(h *host) { h.torrents[testHash].directory = "./downloads/film" }},
		{"everything", "out", `has film at "/"`, func(h *host) { h.torrents[testHash].directory = "//" }},
		{"into itself", "in/film/new", "/in/film/new is inside ", nil},
		{"control characters", "out\nin", ErrCommandArgument.Error(), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, client, film := setUp(t)
			if test.change != nil {
				test.change(h)
			}
			base := h.root
			if folder, ok := strings.CutPrefix(test.folder, "../"); ok {
				gone, folder, _ := strings.Cut(folder, "/")
				base, test.folder = path.Join(base, gone), folder
			}
			refused(t, h, client.MoveData(base, test.folder, film), test.says)
			if _, err := os.Stat(filepath.Join(h.disk, "new", "out")); err == nil {
				t.Error("left the folder it made")
			}
		})
	}
	t.Run("another file system with a folder", func(t *testing.T) {
		h, client, film := setUp(t)
		os.Mkdir(filepath.Join(h.disk, "mine"), 0o755)
		h.tool("ln", "exit 1")
		refused(t, h, client.MoveData(h.root, "mine", film), "are not on one file system")
		if got := h.files(); !strings.Contains(got, " mine/ ") {
			t.Errorf("files are %s: it removed an empty folder that was there", got)
		}
	})
	t.Run("a dead link there", func(t *testing.T) {
		h, client, film := setUp(t)
		if err := os.Symlink(filepath.Join(h.disk, "gone"), filepath.Join(h.disk, "out", "film")); err != nil {
			t.Skip(err)
		}
		refused(t, h, client.MoveData(h.root, "out", film), "there is something at ")
	})
	t.Run("different data", func(t *testing.T) {
		h, client, film := setUp(t)
		refused(t, h, client.MoveData(h.root, "out", film, h.add(otherHash, "other", "in", false, "in/other")), "film and other do not have the same data")
	})
	t.Run("not loaded", func(t *testing.T) {
		h, client, film := setUp(t)
		err := client.MoveData(h.root, "out", film, &Torrent{Hash: otherHash})
		if refused(t, h, err, "rTorrent does not have the torrent"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%v does not match ErrNotFound", err)
		}
	})
	t.Run("no base", func(t *testing.T) {
		h, client, film := setUp(t)
		refused(t, h, client.MoveData("", "out", film), "is not an absolute path")
	})
	t.Run("outside the base", func(t *testing.T) {
		h, client, film := setUp(t)
		refused(t, h, client.MoveData(h.root, "../out", film), "is not a path inside a folder")
	})
	t.Run("a link", func(t *testing.T) {
		h, client, film := setUp(t)
		if err := os.Symlink(filepath.Join(h.disk, "in", "film"), filepath.Join(h.disk, "link")); err != nil {
			t.Skip(err)
		}
		h.torrents[testHash].directory = h.root + "/link"
		refused(t, h, client.MoveData(h.root, "out", film), "/link is a symbolic link")
	})
	for _, folder := range []string{"in", "in/film", "out"} {
		t.Run("may not write to "+folder, func(t *testing.T) {
			if runtime.GOOS == "windows" || os.Getuid() == 0 {
				t.Skip("this user may write anywhere")
			}
			h, client, film := setUp(t)
			if err := os.Chmod(filepath.Join(h.disk, folder), 0o555); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(filepath.Join(h.disk, folder), 0o755)
			refused(t, h, client.MoveData(h.root, "out", film), "rTorrent may not write to "+h.root+"/"+folder)
		})
	}
	if err := (&Rtorrent{}).MoveData("/downloads", "out"); err != nil {
		t.Errorf("moving no torrent: %v", err)
	}
}

// When the move itself fails, the torrents are as they were, and run again.
func TestMoveDataUndoesWhatFailed(t *testing.T) {
	for _, test := range []struct {
		name, says string
		change     func(h *host)
	}{
		{"rTorrent refuses the folder", "Download directory is protected: '", func(h *host) { h.refuses = h.root + "/out/film" }},
		{"mv fails", "Bad return code.", func(h *host) { h.tool("mv", "exit 1") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, client := newHost(t)
			film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv")
			again := h.add(otherHash, "again", "in/film", true)
			h.torrents[testHash].active = true
			test.change(h)
			err := client.MoveData(h.root, "out", film, again)
			if err == nil || !strings.Contains(err.Error(), "from "+h.root+"/in/film to "+h.root+"/out/film: ") || !strings.Contains(err.Error(), test.says) {
				t.Errorf("the error is %v", err)
			}
			if got := h.files(); got != "in/film/a.mkv=film out/" {
				t.Errorf("files are %s", got)
			}
			for hash, active := range map[string]bool{testHash: true, otherHash: false} {
				torrent := h.torrents[hash]
				if want := h.root + "/in/film"; torrent.directory != want || torrent.saved != want || torrent.active != active {
					t.Errorf("%s is %+v", torrent.name, torrent)
				}
			}
		})
	}
	// One torrent that rTorrent leaves where it was is an error, too.
	t.Run("rTorrent refuses the second", func(t *testing.T) {
		h, client := newHost(t)
		film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv")
		h.refuses = "again"
		err := client.MoveData(h.root, "out", film, h.add(otherHash, "again", "in/film", true))
		if want := "the data is at " + h.root + "/out/film now, but rTorrent did not take again there: "; err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "is protected: '"+h.root+"/out/film'") {
			t.Errorf("the error is %v", err)
		}
	})
	t.Run("the data is lost", func(t *testing.T) {
		h, client := newHost(t)
		film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv")
		h.tool("mv", `rm -r "$1"; exit 1`)
		if err := client.MoveData(h.root, "out", film); err == nil || !strings.Contains(err.Error(), "there is no data at ") {
			t.Errorf("the error is %v", err)
		}
		if got := h.torrents[testHash].directory; got != h.root+"/in/film" {
			t.Errorf("rTorrent looks for the data in %s", got)
		}
	})
	// Whatever is wrong by then is what the error says.
	t.Run("something came in between", func(t *testing.T) {
		h, client := newHost(t)
		film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv")
		h.tool("rm", `rm() { command -p rm "$@"; }; rm "$@"; mkdir "${1%/*}/film"`)
		if err := client.MoveData(h.root, "out", film); err == nil || !strings.HasSuffix(err.Error(), "there is something at "+h.root+"/out/film already") {
			t.Errorf("the error is %v", err)
		}
		if got := h.files(); got != "in/film/a.mkv=film out/film/" || h.torrents[testHash].directory != h.root+"/in/film" {
			t.Errorf("files are %s, and rTorrent has the torrent in %s", got, h.torrents[testHash].directory)
		}
	})
}

// A torrent that was never opened has no d.base_path, and one that was moved
// while closed has an old one.
func TestMoveDataFindsASingleFile(t *testing.T) {
	for _, stale := range []string{"", "/old/film.mkv"} {
		h, client := newHost(t)
		film := h.add(testHash, "film.mkv", "in", false, "in/film.mkv")
		h.torrents[testHash].path = stale
		if err := client.MoveData(h.root, "out", film); err != nil {
			t.Fatal(err)
		}
		torrent := h.torrents[testHash]
		if got := h.files(); got != "in/ out/film.mkv=film.mkv" || torrent.path != h.root+"/out/film.mkv" || torrent.open {
			t.Errorf("with the path %q, files are %s, and the torrent is %+v", stale, got, torrent)
		}
	}
}

// A torrent that was never started has no files yet. rTorrent only has to know
// where it is to put them, and makes no more than the last of its folders.
func TestMoveDataOfATorrentWithoutAny(t *testing.T) {
	for _, multi := range []bool{false, true} {
		h, client := newHost(t)
		directory, want := "in", "tv/new"
		if multi {
			directory, want = "in/show", "tv/new/show"
		}
		show := h.add(testHash, "show", directory, multi, "in/other", "taken/show")
		again := h.add(otherHash, "again", directory, multi)
		for _, hash := range []string{testHash, otherHash} {
			h.torrents[hash].done, h.torrents[hash].name = 0, "show"
		}
		h.torrents[testHash].active = true
		if err := client.MoveData(h.root, "tv/new", show, again); err != nil {
			t.Fatal(err)
		}
		if got := h.files(); got != "in/other=show taken/show=show tv/new/" {
			t.Errorf("files are %s", got)
		}
		for hash, active := range map[string]bool{testHash: true, otherHash: false} {
			torrent := h.torrents[hash]
			if want := path.Join(h.root, want); torrent.directory != want || torrent.saved != want || torrent.active != active || torrent.open != active {
				t.Errorf("%s is %+v", hash, torrent)
			}
		}
		// Some of it has to be somewhere once there is some, what is there of others
		// is not for it, and rTorrent says itself what it does not take.
		h.changes = nil
		h.torrents[otherHash].done = 1
		if err := client.MoveData(h.root, "in", show, again); err == nil || !strings.Contains(err.Error(), "there is no data at "+path.Join(h.root, want)) || h.changes != nil {
			t.Errorf("with data that is not there: %v, after %q", err, h.changes)
		}
		h.torrents[otherHash].done = 0
		if err := client.MoveData(h.root, "taken", show, again); err == nil || !strings.HasSuffix(err.Error(), "there is something at "+h.root+"/taken/show already") || h.changes != nil {
			t.Errorf("where something is: %v, after %q", err, h.changes)
		}
		if err := client.MoveData(h.root+"/gone", "in", show, again); err == nil || h.changes != nil {
			t.Errorf("into a folder that is not there: %v, after %q", err, h.changes)
		}
		h.refuses = "show"
		if err := client.MoveData(h.root, "in", show, again); err == nil || !strings.Contains(err.Error(), "is protected") || !h.torrents[testHash].active || h.torrents[otherHash].active {
			t.Errorf("when rTorrent refuses the folder: %v", err)
		}
	}
}

// Without an answer, nobody knows whether the data moved. All of it did, or
// nothing.
func TestMoveDataWithoutAnAnswer(t *testing.T) {
	h, client := newHost(t)
	film := h.add(testHash, "film", "in/film", true, "in/film/a.mkv")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.MoveDataContext(ctx, h.root, "out", film); !errors.Is(err, context.Canceled) || h.changes != nil {
		t.Errorf("canceled: %v, after %q", err, h.changes)
	}
	h.hangsUp = true
	err := client.MoveData(h.root, "out", film)
	if err == nil || strings.Contains(err.Error(), "from ") {
		t.Errorf("the error is %v", err)
	}
	h.mu.Lock() // no answer says that it is done
	defer h.mu.Unlock()
	if got := h.files(); got != "in/ out/film/a.mkv=film" || h.torrents[testHash].saved != h.root+"/out/film" {
		t.Errorf("files are %s, and rTorrent has the torrent in %s", got, h.torrents[testHash].saved)
	}
}

// rTorrent counts anew what a torrent uploads once it starts, so its trackers are
// told what it did before that.
func TestMoveDataTellsTrackersFirst(t *testing.T) {
	h, client := newHost(t)
	film := h.add(testHash, "a.mkv", "in", false, "in/a.mkv")
	h.torrents[testHash].active, h.torrents[testHash].open = true, true
	h.torrents[testHash].trackers = []string{knowsItRuns, knowsItRuns, beingTold, knowsItStops}
	oldPause := toldPause
	toldPause = 5 * time.Millisecond
	defer func() { toldPause = oldPause }()
	if err := client.MoveData(h.root, "out", film); err != nil {
		t.Fatal(err)
	}
	want := []string{"the tracker's state is " + knowsItRuns, "d.stop a.mkv", "the tracker's state is " + knowsItRuns, "the tracker's state is " + beingTold,
		"the tracker's state is " + knowsItStops, "d.stop a.mkv", "d.close a.mkv", "d.directory_base.set a.mkv", "d.start a.mkv", "d.save_resume a.mkv"}
	if !slices.Equal(h.changes, want) || h.files() != "in/ out/a.mkv=a.mkv" {
		t.Errorf("with %s, it made the calls\n%s\nwant\n%s", h.files(), strings.Join(h.changes, "\n"), strings.Join(want, "\n"))
	}
}

// A torrent that was stopped to be moved runs on when it was not.
func TestMoveDataThatIsCutShort(t *testing.T) {
	for name, test := range map[string]struct {
		cancels   bool // the caller gives up while the tracker is told
		refusesTo string
		want      []string // the calls that change something
	}{
		"given up":            {cancels: true, want: []string{"d.stop a.mkv", "d.start a.mkv"}},
		"the stop is refused": {refusesTo: "d.stop"},
		"the move is refused": {refusesTo: "branch", want: []string{"d.stop a.mkv", "d.start a.mkv"}},
	} {
		h, client := newHost(t)
		film := h.add(testHash, "a.mkv", "in", false, "in/a.mkv")
		h.torrents[testHash].active, h.torrents[testHash].open = true, true
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if test.cancels {
			h.torrents[testHash].trackers, h.told = []string{knowsItRuns}, cancel
		}
		h.refusesTo = test.refusesTo
		err := client.MoveDataContext(ctx, h.root, "out", film)
		if err == nil || errors.Is(err, context.Canceled) != test.cancels {
			t.Errorf("%s: %v", name, err)
		}
		h.mu.Lock()
		changes := slices.DeleteFunc(h.changes, func(change string) bool { return !strings.HasPrefix(change, "d.") })
		if torrent := h.torrents[testHash]; !torrent.active || h.files() != "in/a.mkv=a.mkv out/" || !slices.Equal(changes, test.want) {
			t.Errorf("%s: with %s, the torrent is %+v, after %q", name, h.files(), torrent, changes)
		}
		h.mu.Unlock()
	}
}

func TestMetainfo(t *testing.T) {
	h, client := newHost(t)
	// Every byte there is, and more than a line of base64.
	torrent := make([]byte, 5000)
	for i := range torrent {
		torrent[i] = byte(i)
	}
	h.session = h.root + "/it's a $session/"
	h.write("it's a $session/"+testHash+".torrent", string(torrent))
	for _, hash := range []string{testHash, strings.ToLower(testHash)} {
		if got, err := client.Metainfo(hash); err != nil || !bytes.Equal(got, torrent) {
			t.Errorf("Metainfo(%s) returned %d bytes, %v", hash, len(got), err)
		}
	}

	h.write("it's a $session/"+otherHash+".torrent", "")
	session := h.session
	for _, test := range []struct{ session, hash, says string }{
		{session, strings.Repeat("C", 40), "rTorrent cannot read " + session + strings.Repeat("C", 40) + ".torrent"},
		{session, otherHash, "it is empty"},
		{"", testHash, "rTorrent has no session directory"},
		{session, testHash[:39], "is not an info-hash"},
		{session, "../" + testHash[3:], "is not an info-hash"},
		{session, testHash + "00", "is not an info-hash"},
		{session, "", "is not an info-hash"},
	} {
		h.session = test.session
		if data, err := client.Metainfo(test.hash); err == nil || data != nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("Metainfo(%q) in %q = %q, %v, want %q", test.hash, test.session, data, err, test.says)
		}
	}
	h.session = session

	// A program that fails half way, or is not there.
	h.tool("base64", "echo QUJD; exit 1")
	if data, err := client.Metainfo(testHash); err == nil || data != nil || !strings.Contains(err.Error(), "rTorrent has no base64 to read files with") {
		t.Errorf("without base64: %q, %v", data, err)
	}
}

func TestMetainfoWithoutAnAnswer(t *testing.T) {
	for _, refused := range []string{"session.path", "execute.capture_nothrow"} {
		client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
			if call.MethodName == refused {
				return topLevelFault(-506, "Method '"+refused+"' not defined")
			}
			return response(stringValue("/session/"))
		})
		if data, err := client.Metainfo(testHash); err == nil || data != nil || !strings.Contains(err.Error(), "not defined") {
			t.Errorf("without %s: %q, %v", refused, data, err)
		}
	}
	// What the shell says is not what it was asked for.
	client := testClient(t, func(_ string, call xmlrpcMethodCall) string {
		if call.MethodName == "session.path" {
			return response(stringValue("/session/"))
		}
		return response(stringValue("not base64 at all"))
	})
	if data, err := client.Metainfo(testHash); err == nil {
		t.Errorf("nonsense was read as %q", data)
	}
}
