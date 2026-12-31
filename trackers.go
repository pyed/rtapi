package rtapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A Tracker is one of a torrent's trackers, and how it answers. Times are in
// seconds since 1970, or 0.
type Tracker struct {
	// Address is the tracker's address as the torrent has it, which often has
	// the user's passkey in it. That of DHT, which rTorrent has as a tracker of
	// public torrents, is dht://.
	Address string
	// Enabled is whether rTorrent announces the torrent to it.
	Enabled bool
	// Group is its place among groups of trackers: rTorrent goes on to those of
	// the next when none in this one answers.
	Group int
	// Busy is whether rTorrent is waiting for its answer.
	Busy bool
	// Answers is how many announcements it accepted since the torrent started,
	// and Failures how many failed since the last of them.
	Answers, Failures int
	// Answered and Failed are when it last did either, and Next is when rTorrent
	// announces the torrent to it again.
	Answered, Failed, Next uint64
	// Peers is how many peers it named when it last answered.
	Peers int
	// Scraped is when it last said how many Seeders and Leechers it knows of.
	Scraped           uint64
	Seeders, Leechers int
}

// URL is the tracker's Address, or nil if that cannot be made out.
func (t Tracker) URL() *url.URL { return trackerURL(t.Address) }

// trackerFields are what a Tracker has besides its Address, in the order they
// are asked for.
var trackerFields = []struct {
	getter string
	set    func(*Tracker, uint64)
}{
	{"t.is_enabled", func(t *Tracker, value uint64) { t.Enabled = value != 0 }},
	{"t.group", func(t *Tracker, value uint64) { t.Group = count(value) }},
	{"t.is_busy", func(t *Tracker, value uint64) { t.Busy = value != 0 }},
	{"t.success_counter", func(t *Tracker, value uint64) { t.Answers = count(value) }},
	{"t.failed_counter", func(t *Tracker, value uint64) { t.Failures = count(value) }},
	{"t.success_time_last", func(t *Tracker, value uint64) { t.Answered = value }},
	{"t.failed_time_last", func(t *Tracker, value uint64) { t.Failed = value }},
	{"t.activity_time_next", func(t *Tracker, value uint64) { t.Next = value }},
	{"t.latest_sum_peers", func(t *Tracker, value uint64) { t.Peers = count(value) }},
	{"t.scrape_time_last", func(t *Tracker, value uint64) { t.Scraped = value }},
	{"t.scrape_complete", func(t *Tracker, value uint64) { t.Seeders = count(value) }},
	{"t.scrape_incomplete", func(t *Tracker, value uint64) { t.Leechers = count(value) }},
}

// How many of trackerFields are asked for: to tell which tracker a torrent goes
// by, and to change its trackers.
const (
	switchFields = 1
	changeFields = 3
)

func count(value uint64) int { return int(min(value, math.MaxInt32)) }

// trackerGetters are the getters of a tracker's Address and of the first fields
// of trackerFields.
func trackerGetters(fields int) []string {
	getters := []string{"t.url="}
	for _, field := range trackerFields[:fields] {
		getters = append(getters, field.getter+"=")
	}
	return getters
}

// trackersCall asks for a torrent's trackers.
func trackersCall(hash string, fields int) methodCall {
	return newCall("t.multicall", append([]string{hash, ""}, trackerGetters(fields)...)...)
}

// parseTrackers reads a table of a torrent's trackers, whose rows have the values
// of trackerGetters.
func parseTrackers(table xmlrpcValue) ([]Tracker, error) {
	rows, err := table.arrayValues()
	if err != nil {
		return nil, err
	}
	trackers := make([]Tracker, len(rows))
	for i, row := range rows {
		values, err := row.arrayValues()
		if err != nil {
			return nil, err
		}
		if len(values) == 0 || len(values) > len(trackerFields)+1 {
			return nil, fmt.Errorf("a tracker has %d values", len(values))
		}
		if trackers[i].Address, err = values[0].stringValue(); err != nil {
			return nil, err
		}
		for j, value := range values[1:] {
			number, err := value.uint64Value()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", trackerFields[j].getter, err)
			}
			trackerFields[j].set(&trackers[i], number)
		}
	}
	return trackers, nil
}

// readTrackers reads the answer to trackersCall. A torrent that is gone has none.
func readTrackers(answer answer) ([]Tracker, error) {
	if answer.err != nil {
		if errors.Is(answer.err, ErrNotFound) {
			return nil, nil
		}
		return nil, answer.err
	}
	table, err := answer.value.firstArrayValue()
	if err != nil {
		return nil, err
	}
	return parseTrackers(table)
}

// goesBy sets the tracker that a torrent goes by, which it returns, if there is
// one: the first that is enabled, or else the first. It also sets how many are
// enabled.
func (t *Torrent) goesBy(trackers []Tracker) (first *Tracker) {
	t.Tracker, t.TrackerCount = nil, 0
	for i, tracker := range trackers {
		if tracker.Enabled {
			t.TrackerCount++
		}
		if first == nil || tracker.Enabled && t.TrackerCount == 1 {
			first = &trackers[i]
		}
	}
	if first != nil {
		t.Tracker = first.URL()
	}
	return first
}

// GetTrackers returns the trackers of the torrent with a hash, in the order that
// rTorrent has them. The error matches ErrNotFound when it does not have the
// torrent.
func (r *Rtorrent) GetTrackers(hash string) ([]Tracker, error) {
	return r.GetTrackersContext(context.Background(), hash)
}

// GetTrackersContext is GetTrackers with a context.
func (r *Rtorrent) GetTrackersContext(ctx context.Context, hash string) ([]Tracker, error) {
	answers, err := r.multicall(ctx, []methodCall{trackersCall(hash, len(trackerFields))})
	if err == nil {
		err = answers[0].err
	}
	if err != nil {
		return nil, fmt.Errorf("rtapi: get trackers: %w", err)
	}
	trackers, err := readTrackers(answers[0])
	if err != nil {
		return nil, fmt.Errorf("rtapi: parse trackers: %w", err)
	}
	return trackers, nil
}

// Trackers sets the Tracker of each of ts, for torrents listed without them, and
// lets TrackerCount count only trackers that are enabled.
func (r *Rtorrent) Trackers(ts Torrents) error {
	return r.TrackersContext(context.Background(), ts)
}

// TrackersContext is Trackers with a context.
func (r *Rtorrent) TrackersContext(ctx context.Context, ts Torrents) error {
	if _, err := torrentHashes(ts); err != nil {
		return err
	}
	return r.getTrackers(ctx, ts)
}

const (
	// listedTrackers is how many torrents' trackers are asked for in one go,
	// with those of every other torrent. rTorrent takes 4 to 8 times as long
	// over a call for each torrent, but a call for each of a few is quicker.
	listedTrackers = 500
	// manyTrackers is how many trackers a torrent has on average for that not
	// to pay, and how many it has for only the first to be asked for.
	manyTrackers = 10
)

// getTrackers sets the Tracker of each of ts. Of a torrent that has one tracker,
// or many, it is the first, whether that is enabled or not.
func (r *Rtorrent) getTrackers(ctx context.Context, ts Torrents) error {
	total, fields := 0, 0
	for _, torrent := range ts {
		total += torrent.TrackerCount // 0 when it was not asked for
		if torrent.TrackerCount != 1 {
			fields = switchFields
		}
	}
	if len(ts) >= listedTrackers && total < manyTrackers*len(ts) {
		all, err := r.allTrackers(ctx, fields)
		if err == nil {
			for _, torrent := range ts {
				if trackers := all[torrent.Hash]; fields > 0 {
					torrent.goesBy(trackers)
				} else if torrent.Tracker = nil; len(trackers) > 0 {
					torrent.Tracker = trackers[0].URL()
				}
			}
			return nil
		}
		if !errors.As(err, new(*XMLRPCFault)) && !errors.Is(err, errTooLong) {
			return err
		}
	}
	first := func(torrent *Torrent) bool { return torrent.TrackerCount == 1 || torrent.TrackerCount >= manyTrackers }
	calls := make([]methodCall, len(ts))
	for i, torrent := range ts {
		if calls[i] = trackersCall(torrent.Hash, switchFields); first(torrent) {
			calls[i] = newCall("t.url", torrent.Hash+":t0")
		}
	}
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return fmt.Errorf("rtapi: get trackers: %w", err)
	}
	for i, answer := range answers {
		if first(ts[i]) {
			ts[i].Tracker, err = parseTracker(answer)
		} else {
			var trackers []Tracker
			if trackers, err = readTrackers(answer); err == nil {
				ts[i].goesBy(trackers)
			}
		}
		if err != nil {
			return fmt.Errorf("rtapi: get tracker %d: %w", i, err)
		}
	}
	return nil
}

// AllTrackers returns the trackers of every torrent, by its info-hash: only
// their Address, and whether they are Enabled.
func (r *Rtorrent) AllTrackers() (map[string][]Tracker, error) {
	return r.AllTrackersContext(context.Background())
}

// AllTrackersContext is AllTrackers with a context.
func (r *Rtorrent) AllTrackersContext(ctx context.Context) (map[string][]Tracker, error) {
	return r.allTrackers(ctx, switchFields)
}

func (r *Rtorrent) allTrackers(ctx context.Context, fields int) (map[string][]Tracker, error) {
	all := make(map[string][]Tracker)
	// Nested in the list, t.multicall lists each torrent's trackers.
	nested := strings.TrimSuffix("t.multicall=,"+strings.Join(trackerGetters(fields), ","), "=")
	_, err := listRows(ctx, r, Condition{}, []string{"d.hash", nested}, func(row []xmlrpcValue) (struct{}, error) {
		hash, err := row[0].stringValue()
		if err != nil {
			return struct{}{}, fmt.Errorf("rtapi: parse torrent hash: %w", err)
		}
		if all[hash], err = parseTrackers(row[1]); err != nil {
			return struct{}{}, fmt.Errorf("rtapi: parse trackers: %w", err)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// parseTracker reads the answer to t.url. Trackerless torrents, and torrents
// removed since they were listed, answer with a missing-target fault, which is
// reported as no tracker; every other fault is returned.
func parseTracker(answer answer) (*url.URL, error) {
	if answer.err != nil {
		var fault *XMLRPCFault
		if errors.As(answer.err, &fault) && isMissingTracker(fault) {
			return nil, nil
		}
		return nil, answer.err
	}
	address, err := answer.value.firstArrayValue()
	if err != nil {
		return nil, err
	}
	text, err := address.stringValue()
	if err != nil {
		return nil, err
	}
	return trackerURL(text), nil
}

// isMissingTracker reports rTorrent's faults for a tracker that is not there, in
// the words of 0.9 or of later versions, or whose torrent is not.
func isMissingTracker(fault *XMLRPCFault) bool {
	return isMissingTarget(fault) || fault.says("invalid index") || fault.says("index not found")
}

// trackerURL parses a tracker's address, which torrents can carry malformed.
// Of one that does not parse, it keeps what names the tracker, its scheme and
// host, and it returns nil for one without either. It returns no error, which
// would both hide the torrent and quote the passkey in the address.
func trackerURL(address string) *url.URL {
	if address == "" {
		return nil
	}
	if parsed, err := url.Parse(address); err == nil {
		return parsed
	}
	scheme, rest, ok := strings.Cut(address, "://")
	if !ok {
		return nil
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	host := strings.TrimSpace(rest[strings.LastIndex(rest, "@")+1:])
	if parsed, err := url.Parse(strings.ToLower(scheme) + "://" + host); err == nil && parsed.Host != "" {
		return parsed
	}
	// The port is what is wrong with it: keep the name before it.
	host, _, _ = strings.Cut(host, ":")
	if parsed, err := url.Parse(strings.ToLower(scheme) + "://" + host); err == nil && parsed.Host != "" {
		return parsed
	}
	return nil
}

// changedTogether is how many torrents' files a script changes. rTorrent does
// nothing else until it is done, and passes a program at most 127 arguments, of
// which it takes 4 for each, and 5 more.
var changedTogether = 25

const (
	// headSize is how much of a .torrent file is read to find what it has before
	// its info dictionary, mostly its trackers' addresses.
	headSize = 4096
	// readHeads writes the first $2 bytes of each of the files $3 and so on in
	// the folder $1, each in base64 on a line, which is empty if it cannot.
	readHeads = `cd "$1" || exit
size=$2
shift 2
for file in "$@"; do
	head -c "$size" "$file" | base64 | tr -d '\n'
	echo
done`
	// writeHeads replaces what .torrent files in the folder $1 have before their
	// info dictionary. For each it takes the file, how long that is, what to put
	// there in base64, and how long this is, and writes a line that is empty or
	// says why it did not. The file is whole at any time.
	writeHeads = `export LC_ALL=C
replace() {
	rest=$(($2 + 1))
	[ "$(tail -c "+$rest" "$1" | head -c 6)" = 4:info ] || {
		echo "it is not as it was"
		return 1
	}
	size=$(($(wc -c < "$1") - $2 + $4))
	{ printf %s "$3" | base64 -d && tail -c "+$rest" "$1"; } > "$1.rtapi" || return 1
	[ "$(wc -c < "$1.rtapi")" -eq "$size" ] || {
		echo "it came out wrong"
		return 1
	}
	mv "$1.rtapi" "$1"
}
cd "$1" || exit
shift
while [ $# -ge 4 ]; do
	if why=$(replace "$@" 2>&1); then
		why=
	else
		rm -f "$1.rtapi"
		why=${why##*: }
		why=${why:-it failed}
	fi
	printf '%s' "$why" | tr '\n' ' '
	echo
	shift 4
done`
)

// ReplaceTrackers gives trackers of torrents other addresses, as when a tracker
// moved to another domain, or gave its user another passkey. change is called
// with the Address of trackers, and returns the one to use instead, or the same.
// What is disabled stays so.
//
// rTorrent cannot change or remove a tracker. So the new address is added, and
// the old one is disabled, but listed until rTorrent restarts. Then it reads
// the .torrent files in its session directory, where the address is changed as
// well: up to 0.16, rTorrent forgets trackers that are not in there when it
// restarts for the second time. It has rTorrent run a shell for this, as
// MoveData does. Its command d.save_full_session puts the old address back
// there, even if queued before the change. Leave the full save to rTorrent
// when it loads the torrent, and use d.save_resume until it restarts.
//
// Running torrents are announced to the new tracker when they would have been
// to the old one. A *BatchError says which torrents have not changed.
func (r *Rtorrent) ReplaceTrackers(change func(address string) string, ts ...*Torrent) error {
	return r.ReplaceTrackersContext(context.Background(), change, ts...)
}

// ReplaceTrackersContext is ReplaceTrackers with a context.
func (r *Rtorrent) ReplaceTrackersContext(ctx context.Context, change func(address string) string, ts ...*Torrent) error {
	hashes, err := torrentHashes(ts)
	if err != nil || len(hashes) == 0 {
		return err
	}
	failed := make(map[string]error)
	session, err := r.sessionPath(ctx)
	for err == nil && len(hashes) > 0 {
		some := hashes[:min(changedTogether, len(hashes))]
		if err = r.replaceTrackers(ctx, session, change, some, failed); err == nil {
			hashes = hashes[len(some):]
		}
	}
	batch := &BatchError{Err: err, Failed: failed, Unconfirmed: slices.DeleteFunc(slices.Clone(hashes), func(hash string) bool { return failed[hash] != nil })}
	for _, torrent := range ts {
		if batch.Err == nil {
			batch.Err = failed[torrent.Hash]
		}
	}
	if batch.Err == nil {
		return nil
	}
	batch.Err = fmt.Errorf("rtapi: replace trackers: %w", batch.Err)
	return batch
}

// A replacement is what changes of a torrent's trackers.
type replacement struct {
	hash string
	// trackers are its trackers before, and next holds the address to use
	// instead of each that changes.
	trackers []Tracker
	next     map[string]string
}

// replaceTrackers is ReplaceTrackers for a few torrents. It notes in failed why
// one did not change, and returns an error when rTorrent does not answer.
func (r *Rtorrent) replaceTrackers(ctx context.Context, session string, change func(string) string, hashes []string, failed map[string]error) error {
	calls := make([]methodCall, len(hashes))
	for i, hash := range hashes {
		calls[i] = trackersCall(hash, changeFields)
	}
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return err
	}
	var changes []*replacement
	for i, hash := range hashes {
		var trackers []Tracker
		var next map[string]string
		err := answers[i].err
		if err == nil {
			trackers, err = readTrackers(answers[i])
		}
		if err == nil {
			next, err = successors(trackers, change)
		}
		if err != nil {
			failed[hash] = err
		} else if len(next) > 0 {
			changes = append(changes, &replacement{hash, trackers, next})
		}
	}
	if session != "" && len(changes) > 0 {
		if err := r.replaceInFiles(ctx, session, changes, failed); err != nil {
			return err
		}
		changes = slices.DeleteFunc(changes, func(change *replacement) bool { return failed[change.hash] != nil })
	}
	return r.switchTrackers(ctx, changes, failed)
}

// successors asks change for the addresses to use instead of trackers'. One that
// is disabled has none, unless that is in use already.
func successors(trackers []Tracker, change func(string) string) (map[string]string, error) {
	used := make(map[string]bool)
	for _, tracker := range trackers {
		used[tracker.Address] = used[tracker.Address] || tracker.Enabled
	}
	next := make(map[string]string)
	for _, tracker := range trackers {
		address := change(tracker.Address)
		if address == tracker.Address || !used[tracker.Address] && !used[address] {
			continue
		}
		if err := checkTracker(address); err != nil {
			return nil, err
		}
		next[tracker.Address] = address
	}
	return next, nil
}

// checkTracker refuses an address that rTorrent would not take, without quoting
// it, since it may have a passkey in it.
func checkTracker(address string) error {
	if err := checkText(address); err != nil {
		return err
	}
	scheme, _, _ := strings.Cut(address, "://")
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || !slices.Contains([]string{"http", "https", "udp"}, scheme) {
		return errors.New("a tracker's address has to begin with http://, https://, or udp://, and its host")
	}
	return nil
}

// replaceInFiles changes the addresses in the .torrent files of the session
// directory.
func (r *Rtorrent) replaceInFiles(ctx context.Context, session string, changes []*replacement, failed map[string]error) error {
	files := make([]string, len(changes))
	for i, change := range changes {
		files[i] = strings.ToUpper(change.hash) + ".torrent"
	}
	heads, err := r.sessionHeads(ctx, session, files)
	if err != nil {
		return err
	}
	var written []*replacement
	arguments := []string{session}
	for i, change := range changes {
		data, err := base64.StdEncoding.DecodeString(heads[i])
		if err == nil && len(data) == 0 {
			err = fmt.Errorf("rTorrent cannot read %s", path.Join(session, files[i]))
		}
		var length int
		var head []byte
		if err == nil {
			length, head, err = replaceAnnounce(data, change.next)
		}
		if errors.Is(err, errCutShort) && len(data) == headSize {
			if data, err = r.metainfo(ctx, change.hash); err == nil {
				length, head, err = replaceAnnounce(data, change.next)
			}
		}
		switch {
		case err != nil:
			failed[change.hash] = err
		case !bytes.Equal(head, data[:length]):
			written = append(written, change)
			arguments = append(arguments, files[i], strconv.Itoa(length), base64.StdEncoding.EncodeToString(head), strconv.Itoa(len(head)))
		}
	}
	if len(written) == 0 {
		return nil
	}
	reasons, err := r.lines(ctx, len(written), writeHeads, arguments...)
	if err != nil {
		return err
	}
	for i, change := range written {
		if why := strings.TrimSpace(reasons[i]); why != "" {
			failed[change.hash] = fmt.Errorf("rTorrent cannot change %s: %s", path.Join(session, strings.ToUpper(change.hash)+".torrent"), why)
		}
	}
	return nil
}

// sessionHeads reads the start of each .torrent file. Newer rTorrents queue
// the full save at load and rename the file into place in another thread.
// Give missing files about two seconds, without tying up rTorrent between
// reads or reading the other files again.
func (r *Rtorrent) sessionHeads(ctx context.Context, session string, files []string) ([]string, error) {
	read := func(names []string) ([]string, error) {
		return r.lines(ctx, len(names), readHeads, append([]string{session, strconv.Itoa(headSize)}, names...)...)
	}
	heads, err := read(files)
	if err != nil {
		return nil, err
	}
	for pause := 125 * time.Millisecond; pause <= time.Second; pause *= 2 {
		var missing []string
		for i, head := range heads {
			if head == "" {
				missing = append(missing, files[i])
			}
		}
		if len(missing) == 0 {
			break
		}
		if !sleep(ctx, pause) {
			return nil, ctx.Err()
		}
		retried, err := read(missing)
		if err != nil {
			return nil, err
		}
		for i, head := range heads {
			if head == "" {
				heads[i], retried = retried[0], retried[1:]
			}
		}
	}
	return heads, nil
}

// lines has rTorrent run a script that writes a number of lines.
func (r *Rtorrent) lines(ctx context.Context, count int, script string, arguments ...string) ([]string, error) {
	value, err := r.shell(ctx, "execute.capture_nothrow", script, arguments...)
	if err != nil {
		return nil, err
	}
	text, err := value.stringValue()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(text, "\n")
	if len(lines) != count+1 {
		return nil, errors.New("rTorrent cannot run a shell in its session directory")
	}
	return lines[:count], nil
}

// switchTrackers has rTorrent use the new addresses instead of the old ones. A
// tracker's place changes when another one answers or is added, so it looks
// again after each step, until all is as it should be.
func (r *Rtorrent) switchTrackers(ctx context.Context, changes []*replacement, failed map[string]error) error {
	const maxSteps = 20
	var done []methodCall
	patience := time.Now().Add(toldWait)
	pause := toldPause
	for range maxSteps {
		if len(changes) == 0 {
			break
		}
		calls := make([]methodCall, len(changes))
		for i, change := range changes {
			calls[i] = trackersCall(change.hash, changeFields)
		}
		answers, err := r.multicall(ctx, calls)
		if err != nil {
			return err
		}
		calls = nil
		var of, left []*replacement // whose each call is, and those not done yet
		for i, change := range changes {
			// Of a torrent that is gone, this has none, and the first step fails.
			trackers, err := readTrackers(answers[i])
			if err != nil {
				failed[change.hash] = err
				continue
			}
			steps, waiting := change.steps(trackers, time.Now().Before(patience))
			if len(steps) == 0 && !waiting {
				done = append(done, newCall("d.save_resume", change.hash))
				continue
			}
			for _, step := range steps {
				calls, of = append(calls, step), append(of, change)
			}
			left = append(left, change)
		}
		if changes = left; len(calls) == 0 {
			if len(left) > 0 {
				sleep(ctx, pause) // the next request fails when ctx has ended
			}
			pause *= 2
			continue
		}
		if answers, err = r.multicall(ctx, calls); err != nil {
			return err
		}
		for i, answer := range answers {
			if answer.err != nil && failed[of[i].hash] == nil {
				failed[of[i].hash] = answer.err
			}
		}
		changes = slices.DeleteFunc(changes, func(change *replacement) bool { return failed[change.hash] != nil })
	}
	for _, change := range changes {
		failed[change.hash] = errors.New("rTorrent does not keep to the new address")
	}
	// rTorrent notes which trackers are enabled every so often. After a crash
	// before that, one that was disabled once would be again.
	if len(done) > 0 {
		_, err := r.multicall(ctx, done)
		return err
	}
	return nil
}

// steps are the calls that bring a torrent closer to the trackers it is to have,
// and waiting says that one is busy. rTorrent 0.16.0 to 0.16.18 can crash when
// a request to a tracker ends in the instant that it begins, so with patience,
// that ends by itself.
func (c *replacement) steps(now []Tracker, patience bool) (calls []methodCall, waiting bool) {
	there, wanted := make(map[string]bool), make(map[string]bool)
	for _, tracker := range now {
		there[tracker.Address] = true
	}
	for _, tracker := range c.trackers {
		address, changes := c.next[tracker.Address]
		if !changes {
			wanted[tracker.Address] = wanted[tracker.Address] || tracker.Enabled
			continue
		}
		if _, known := wanted[tracker.Address]; !known {
			wanted[tracker.Address] = false
		}
		if wanted[address] = true; !there[address] {
			there[address] = true
			group := newIntValue(int64(min(tracker.Group, maxTrackerGroup)))
			calls = append(calls, methodCall{"d.tracker.insert", []xmlrpcValue{newStringValue(c.hash), group, newStringValue(address)}})
		}
	}
	if len(calls) > 0 {
		return calls, false
	}
	for i, tracker := range now {
		enabled, known := wanted[tracker.Address]
		switch {
		case !known || enabled == tracker.Enabled:
		case tracker.Busy && patience:
			waiting = true
		default:
			value := newIntValue(0)
			if enabled {
				value = newIntValue(1)
			}
			calls = append(calls, methodCall{"t.is_enabled.set", []xmlrpcValue{newStringValue(c.hash + ":t" + strconv.Itoa(i)), value}})
		}
	}
	return calls, waiting
}

// maxTrackerGroup is the last group that rTorrent adds a tracker to.
const maxTrackerGroup = 32

// errCutShort is that of a .torrent file that ends before it should.
var (
	errCutShort = errors.New("rTorrent's .torrent file ends too early")
	errBroken   = errors.New("rTorrent's .torrent file is broken")
)

// replaceAnnounce returns how much a .torrent file has before its info
// dictionary, and what to have there for next to be used instead of addresses.
func replaceAnnounce(torrent []byte, next map[string]string) (length int, head []byte, err error) {
	if len(torrent) == 0 || torrent[0] != 'd' {
		return 0, nil, errors.New("rTorrent's .torrent file is not one")
	}
	head = []byte{'d'}
	for rest := torrent[1:]; ; {
		at := len(torrent) - len(rest)
		key, after, err := parseBencode(rest, 0)
		if err != nil {
			return 0, nil, err
		}
		if _, isText := key.(string); !isText {
			return 0, nil, errBroken
		}
		if key == "info" {
			return at, head, nil
		}
		value, end, err := parseBencode(after, 0)
		if err != nil {
			return 0, nil, err
		}
		if key == "announce" || key == "announce-list" {
			there := make(map[string]bool)
			noteAddresses(value, next, there)
			value, _ = withAddresses(value, next, there)
			head = appendBencode(append(head, rest[:len(rest)-len(after)]...), value)
		} else {
			head = append(head, rest[:len(rest)-len(end)]...)
		}
		rest = end
	}
}

// noteAddresses notes the addresses in value that do not change.
func noteAddresses(value any, next map[string]string, there map[string]bool) {
	switch value := value.(type) {
	case string:
		if address := strings.TrimSpace(value); next[address] == "" {
			there[address] = true
		}
	case []any:
		for _, inner := range value {
			noteAddresses(inner, next, there)
		}
	}
}

// withAddresses returns value with the addresses of next. keep is false for one
// that is there already, and for a list without another.
func withAddresses(value any, next map[string]string, there map[string]bool) (replaced any, keep bool) {
	switch value := value.(type) {
	case string:
		address := next[strings.TrimSpace(value)]
		if address == "" {
			return value, true
		}
		keep = !there[address]
		there[address] = true
		return address, keep
	case []any:
		list := []any{}
		for _, inner := range value {
			if inner, keep := withAddresses(inner, next, there); keep {
				list = append(list, inner)
			}
		}
		return list, len(list) > 0 || len(value) == 0
	}
	return value, true
}

// bencoded is a value of a .torrent file as it is there, one that is neither a
// string nor a list.
type bencoded []byte

// parseBencode reads the value that data begins with: a string, a list, which is
// a []any, or bencoded.
func parseBencode(data []byte, depth int) (value any, rest []byte, err error) {
	switch {
	case len(data) == 0:
		return nil, nil, errCutShort
	case depth > 32:
		return nil, nil, errBroken
	case data[0] == 'i':
		end := bytes.IndexByte(data, 'e')
		if end < 0 {
			return nil, nil, errCutShort
		}
		return bencoded(data[:end+1]), data[end+1:], nil
	case data[0] == 'l' || data[0] == 'd':
		list := []any{}
		for rest = data[1:]; len(rest) > 0 && rest[0] != 'e'; {
			if value, rest, err = parseBencode(rest, depth+1); err != nil {
				return nil, nil, err
			}
			list = append(list, value)
		}
		switch {
		case len(rest) == 0:
			return nil, nil, errCutShort
		case data[0] == 'd':
			return bencoded(data[:len(data)-len(rest)+1]), rest[1:], nil
		}
		return list, rest[1:], nil
	}
	digits, rest, _ := bytes.Cut(data, []byte{':'})
	length, err := strconv.ParseUint(string(digits), 10, 31)
	switch {
	case err != nil:
		return nil, nil, errBroken
	case length > uint64(len(rest)):
		return nil, nil, errCutShort
	}
	return string(rest[:length]), rest[length:], nil
}

// appendBencode appends a value that parseBencode returned.
func appendBencode(data []byte, value any) []byte {
	switch value := value.(type) {
	case string:
		return append(append(strconv.AppendInt(data, int64(len(value)), 10), ':'), value...)
	case []any:
		data = append(data, 'l')
		for _, inner := range value {
			data = appendBencode(data, inner)
		}
		return append(data, 'e')
	}
	return append(data, value.(bencoded)...)
}
