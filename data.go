package rtapi

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// rTorrent has no commands for the files on its disks, so it runs a shell for
// them, on its machine and as its user. The scripts never change: paths are
// their arguments.
const (
	// makeDirectory makes the folder $2 inside $1, which it does not make.
	makeDirectory = `cd "$1" && mkdir -p -- "$2"`
	// immovable says why the data at $1 cannot be renamed to $4, in the folder
	// $3, which is $2 or inside it. It says nothing when it can be, and has made
	// that folder then. Only within one file system does mv rename, and does a
	// file get a second name, which one of the data has in the folder for a
	// moment. Elsewhere mv would copy the data while rTorrent waits for it.
	immovable = `export LC_ALL=C
no() {
	printf '%s\n' "$1"
	exit
}
[ ! -L "$1" ] || no "$1 is a symbolic link"
[ ! -e "$4" ] && [ ! -L "$4" ] || no "there is something at $4 already"
file=$(find "$1" -type f 2>/dev/null | head -n 1)
[ -n "$file" ] || no "` + noData + `$1"
[ -w "${1%/*}/" ] || no "rTorrent may not write to ${1%/*}/"
[ ! -d "$1" ] || [ -w "$1" ] || no "rTorrent may not write to $1"
[ -d "$2" ] || no "there is no folder $2"
[ -d "$3" ] && made= || made=$3
why=$(mkdir -p "$3" 2>&1) || no "rTorrent cannot make the folder $3: ${why##*: }"
[ -w "$3" ] || no "rTorrent may not write to $3"
why=$(ln "$file" "$3/.rtapi-$$" 2>&1) || {
	[ -z "$made" ] || rmdir "$made"
	no "$1 and $3 are not on one file system, or it has no hard links: ${why##*: }"
}
rm "$3/.rtapi-$$"`
	noData = "there is no data at "
	// moved succeeds once the data that was at $1 is at $2. rename puts it
	// there, unless something else is, and succeeds as well when it is run for
	// the next torrent with that data.
	moved  = `[ ! -e "$1" ] && [ -e "$2" ]`
	rename = moved + ` || { [ ! -e "$2" ] && mv "$1" "$2"; }`
	// readFile writes the file $1 in base64, since XML-RPC takes only text, or
	// why it cannot, after a mark that is not in base64.
	readFile = `if [ -r "$1" ]; then base64 < "$1" || echo "!has no base64 to read files with"; else echo "!cannot read $1"; fi`
)

// MakeDirectory makes folder, a path inside base, and the folders between, on
// rTorrent's machine and as its user. base has to exist: when that is on a disk
// that is not mounted, nothing is made in its place.
//
// A torrent needs this when more than the last folder of its directory is
// missing. rTorrent makes that one only, and otherwise does not start the
// torrent, without a word.
//
// It has rTorrent run a shell, with the paths as its arguments, and wait for
// it. In a container that sets no limit on open files, rTorrent 0.9 takes
// minutes to run anything, and answers nothing else meanwhile, so this is for
// when a torrent does not start rather than for every load.
func (r *Rtorrent) MakeDirectory(base, folder string) error {
	return r.MakeDirectoryContext(context.Background(), base, folder)
}

// MakeDirectoryContext is MakeDirectory with a context.
func (r *Rtorrent) MakeDirectoryContext(ctx context.Context, base, folder string) error {
	inside, err := within(base, folder)
	if err == nil {
		// execute.raw leaves a ~ alone, which execute.throw takes for home.
		_, err = r.shell(ctx, "execute.raw", makeDirectory, base, inside)
	}
	if err != nil {
		return fmt.Errorf("rtapi: make directory: %w", err)
	}
	return nil
}

// within returns folder without detours, when it is a path inside base or base
// itself.
func within(base, folder string) (string, error) {
	inside := path.Clean(folder)
	switch {
	case !path.IsAbs(base):
		return "", fmt.Errorf("%q is not an absolute path", base)
	case folder == "" || path.IsAbs(inside) || inside == ".." || strings.HasPrefix(inside, "../"):
		return "", fmt.Errorf("%q is not a path inside a folder", folder)
	}
	return inside, nil
}

// shell has rTorrent run a script with an execute command.
func (r *Rtorrent) shell(ctx context.Context, execute, script string, arguments ...string) (xmlrpcValue, error) {
	params := []xmlrpcValue{newStringValue(""), newStringValue("sh"), newStringValue("-c"), newStringValue(script), newStringValue("sh")}
	for _, argument := range arguments {
		if err := checkText(argument); err != nil {
			return xmlrpcValue{}, err
		}
		params = append(params, newStringValue(argument))
	}
	return r.call(ctx, execute, params...)
}

// MoveData moves the data of ts, one torrent or several with the same data,
// into folder, a path inside base, on rTorrent's machine and as its user, and
// has rTorrent use it there. A folder that is missing is made, but base has to
// exist, as for MakeDirectory. Torrents that run are stopped for this, once their
// trackers know what they uploaded, as DeleteMetadata does, and started again.
//
// The data is renamed, never copied, so both folders have to be on one file
// system, and one with hard links, by which a shell can tell. Nothing is
// overwritten. rTorrent does all of it while it answers one request, and when
// any of it fails, the data and the torrents stay where they were. When rTorrent
// does not answer that request, it has moved all of it or nothing.
//
// The folder of a multi-file torrent moves with everything in it. It is for the
// caller to know whether other torrents have data there. Torrents that have no
// data yet, as when they were never started, only get the folder.
func (r *Rtorrent) MoveData(base, folder string, ts ...*Torrent) error {
	return r.MoveDataContext(context.Background(), base, folder, ts...)
}

// MoveDataContext is MoveData with a context.
func (r *Rtorrent) MoveDataContext(ctx context.Context, base, folder string, ts ...*Torrent) error {
	if len(ts) == 0 {
		return nil
	}
	if err := r.moveData(ctx, base, folder, ts); err != nil {
		return fmt.Errorf("rtapi: move data: %w", err)
	}
	return nil
}

func (r *Rtorrent) moveData(ctx context.Context, base, folder string, ts []*Torrent) error {
	inside, err := within(base, folder)
	if err != nil {
		return err
	}
	torrents, from, err := r.sameData(ctx, ts)
	if err != nil {
		return err
	}
	folder = path.Join(base, inside)
	to := path.Join(folder, path.Base(from))
	switch {
	case to == from:
		return nil
	case strings.HasPrefix(to, from+"/"):
		return fmt.Errorf("%s is inside %s", folder, from)
	}
	possible := func() error {
		why, err := r.shell(ctx, "execute.capture_nothrow", immovable, from, base, folder, to)
		if err != nil {
			return err
		}
		text, err := why.stringValue()
		if err == nil && text != "" {
			err = errors.New(strings.TrimSpace(text))
		}
		return err
	}
	err = possible()
	nothing := err != nil && strings.HasPrefix(err.Error(), noData) && !slices.ContainsFunc(torrents, func(torrent *Torrent) bool { return torrent.Completed > 0 })
	if nothing {
		err = r.MakeDirectoryContext(ctx, base, inside)
	}
	if err != nil {
		return err
	}
	calls, err := moveCalls(torrents, from, to, nothing)
	if err != nil {
		return err
	}
	// rTorrent counts anew what a torrent uploads when it starts, and so tells
	// its trackers less than it did unless they were told before that.
	hashes := make([]string, len(torrents))
	for i, torrent := range torrents {
		hashes[i] = torrent.Hash
	}
	ran, err := r.stopAndTell(ctx, hashes)
	if err != nil {
		return err
	}
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		r.resume(ctx, ran)
		return err
	}
	var refused Torrents
	for i, answer := range answers[2*len(torrents) : 3*len(torrents)] {
		if answer.err != nil {
			refused, err = append(refused, torrents[i]), answer.err
		}
	}
	switch len(refused) {
	case 0:
		return nil
	case len(torrents):
		// The shell says more than rTorrent does, which says that it failed.
		if err := possible(); err != nil && !nothing {
			return err
		}
		return fmt.Errorf("from %s to %s: %w", from, to, err)
	}
	return fmt.Errorf("the data is at %s now, but rTorrent did not take %s there: %w", to, refused[0].Name, err)
}

// moveCalls are the calls that move the data of torrents, or only have rTorrent
// expect it elsewhere when there is nothing: two for each that close it, then one
// for each that moves it, whose answers say whether that worked, and then those
// that take back what did not, and start the torrents that ran.
func moveCalls(torrents Torrents, from, to string, nothing bool) ([]methodCall, error) {
	var calls, moves, undos, ends []methodCall
	for _, torrent := range torrents {
		calls = append(calls, newCall("d.stop", torrent.Hash), newCall("d.close", torrent.Hash))
		directory := to
		if !torrent.MultiFile {
			directory = path.Dir(to)
		}
		var commands [4]string
		for i, words := range [][]string{
			{"d.directory_base.set", directory},
			{"execute.raw", "sh", "-c", rename, "sh", from, to},
			{"execute.raw_nothrow", "sh", "-c", moved, "sh", from, to},
			{"d.directory_base.set", torrent.Directory},
		} {
			var err error
			if commands[i], err = command(words[0], words[1:]...); err != nil {
				return nil, err
			}
		}
		// branch runs its first command, and then its second if that returned
		// something, or else its third. Setting the directory returns nothing,
		// so the data is renamed next. When rTorrent does not accept the
		// directory, branch fails there, and nothing is renamed.
		if nothing {
			moves = append(moves, newCall("d.directory_base.set", torrent.Hash, directory))
		} else {
			moves = append(moves, newCall("branch", torrent.Hash, commands[0], "", commands[1]))
			// A script that fails returns something.
			undos = append(undos, newCall("branch", torrent.Hash, commands[2], commands[3]))
		}
		if torrent.Active {
			ends = append(ends, newCall("d.start", torrent.Hash))
		} else {
			// Until it is opened, d.base_path is still where the data was.
			ends = append(ends, newCall("d.open", torrent.Hash), newCall("d.close", torrent.Hash))
		}
		// rTorrent saves its torrents every so often. After a crash before
		// that, it would look for the data where it was. d.save_full_session
		// would also undo what ReplaceTrackers does.
		ends = append(ends, newCall("d.save_resume", torrent.Hash))
	}
	return append(append(append(calls, moves...), undos...), ends...), nil
}

// sameData returns ts as they are now, and where the data they share is.
func (r *Rtorrent) sameData(ctx context.Context, ts []*Torrent) (Torrents, string, error) {
	hashes, err := torrentHashes(ts)
	if err != nil {
		return nil, "", err
	}
	torrents, err := r.GetTorrentsContext(ctx, hashes...)
	if err != nil {
		return nil, "", err
	}
	if len(torrents) < len(hashes) {
		return nil, "", markedError{errors.New("rTorrent does not have the torrent"), ErrNotFound}
	}
	var data string
	for i, torrent := range torrents {
		place, err := r.dataPath(ctx, torrent)
		switch {
		case err != nil:
			return nil, "", err
		case strings.EqualFold(torrent.Name, torrent.Hash+".meta"):
			return nil, "", fmt.Errorf("%s is a magnet link that has no metadata yet", torrent.Hash)
		case i > 0 && place != data:
			return nil, "", fmt.Errorf("%s and %s do not have the same data", torrents[0].Name, torrent.Name)
		case torrent.State == Hashing:
			return nil, "", fmt.Errorf("rTorrent is checking the data of %s", torrent.Name)
		}
		data = place
	}
	return torrents, data, nil
}

// dataPath returns the file of a single-file torrent, or the folder of a
// multi-file one. Torrent.Path is where that was when rTorrent last opened the
// torrent, if it has.
func (r *Rtorrent) dataPath(ctx context.Context, torrent *Torrent) (string, error) {
	data := path.Clean(torrent.Directory)
	if !torrent.MultiFile {
		name := path.Base(torrent.Path)
		if torrent.Path == "" {
			files, err := r.FilesContext(ctx, torrent.Hash)
			if err != nil {
				return "", err
			}
			if len(files) != 1 {
				return "", fmt.Errorf("rTorrent lists %d files for %s", len(files), torrent.Name)
			}
			name = files[0].Path
		}
		data = path.Join(data, name)
	}
	if !path.IsAbs(data) || data == "/" {
		return "", fmt.Errorf("rTorrent has %s at %q", torrent.Name, data)
	}
	return data, nil
}

// command is an rTorrent command with arguments that reach it as they are.
func command(name string, arguments ...string) (string, error) {
	quoted := make([]string, len(arguments))
	for i, argument := range arguments {
		var err error
		if quoted[i], err = commandArgument(argument); err != nil {
			return "", err
		}
	}
	return name + "=" + strings.Join(quoted, ","), nil
}

// Metainfo returns the .torrent file of a torrent, as rTorrent keeps it in its
// session directory. That holds what rTorrent has no command for, such as the
// hashes of the torrent's pieces.
//
// It has rTorrent run a shell and wait for it, as MakeDirectory does.
func (r *Rtorrent) Metainfo(hash string) ([]byte, error) {
	return r.MetainfoContext(context.Background(), hash)
}

// MetainfoContext is Metainfo with a context.
func (r *Rtorrent) MetainfoContext(ctx context.Context, hash string) ([]byte, error) {
	data, err := r.metainfo(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("rtapi: read .torrent file: %w", err)
	}
	return data, nil
}

func (r *Rtorrent) metainfo(ctx context.Context, hash string) ([]byte, error) {
	if raw, err := hex.DecodeString(hash); err != nil || len(raw) != sha1.Size {
		return nil, fmt.Errorf("%q is not an info-hash", hash)
	}
	session, err := r.sessionPath(ctx)
	switch {
	case err != nil:
		return nil, err
	case session == "":
		return nil, errors.New("rTorrent has no session directory")
	}
	value, err := r.shell(ctx, "execute.capture_nothrow", readFile, path.Join(session, strings.ToUpper(hash)+".torrent"))
	if err != nil {
		return nil, err
	}
	text, err := value.stringValue()
	if err != nil {
		return nil, err
	}
	text, why, failed := strings.Cut(text, "!")
	if failed {
		return nil, errors.New("rTorrent " + strings.TrimSpace(why))
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err == nil && len(data) == 0 {
		err = errors.New("it is empty")
	}
	return data, err
}

// sessionPath is where rTorrent keeps its torrents when it is not running, or ""
// when it does not.
func (r *Rtorrent) sessionPath(ctx context.Context) (string, error) {
	value, err := r.call(ctx, "session.path", newStringValue(""))
	if err != nil {
		return "", err
	}
	return value.stringValue()
}
