package rtapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

// Fields are parts of a Torrent. rTorrent answers requests on the thread that
// moves its data, so a list with only the parts a program looks at keeps it
// from its transfers for less long: for thousands of torrents, the names alone
// take it an eighth of the time that everything does.
type Fields uint

const (
	FieldHash     Fields = 1 << iota // Hash, which is there whatever else is
	FieldName                        // Name
	FieldState                       // State, Active, Message, and Partial
	FieldSize                        // Size, Completed, Percent, and Left
	FieldSpeed                       // DownRate and UpRate, and with FieldSize, ETA
	FieldTotals                      // UpTotal, DownTotal, and Ratio
	FieldAdded                       // Age and Started, for Added
	FieldFinished                    // Finished
	FieldPath                        // Path, Directory, and MultiFile
	FieldLabel                       // Label
	FieldPrivate                     // Private and TrackerCount
)

// has reports whether f has a field. The zero Fields stands for all of them.
func (f Fields) has(field Fields) bool {
	return f == 0 || f&field != 0
}

// getters returns the torrentFields that f needs.
func (f Fields) getters() []torrentField {
	if f == 0 {
		return torrentFields
	}
	var needed []torrentField
	for _, field := range torrentFields {
		if field.in&(f|FieldHash) != 0 {
			needed = append(needed, field)
		}
	}
	return needed
}

// A torrentField is one d.* getter, and how its value is read into a torrent.
type torrentField struct {
	getter string
	in     Fields // the parts of a torrent that need it
	read   func(*torrentParts, *xmlrpcValue) error
}

// torrentParts is a torrent being read, with the values of the fields that
// Torrent holds in another form.
type torrentParts struct {
	*Torrent
	active, complete, hashing, hashingFailed uint64
	multiFile, private, trackers, ratio      uint64
	wantedChunks, chunkSize, peers, seeds    uint64
}

func textField(getter string, in Fields, target func(*torrentParts) *string) torrentField {
	return torrentField{getter: getter, in: in, read: func(t *torrentParts, value *xmlrpcValue) (err error) {
		*target(t), err = value.stringValue()
		return err
	}}
}

func numberField(getter string, in Fields, target func(*torrentParts) *uint64) torrentField {
	return torrentField{getter: getter, in: in, read: func(t *torrentParts, value *xmlrpcValue) (err error) {
		*target(t), err = value.uint64Value()
		return err
	}}
}

// torrentFields are what lists ask of each torrent, in order.
var torrentFields = []torrentField{
	textField("d.hash", FieldHash, func(t *torrentParts) *string { return &t.Hash }),
	textField("d.name", FieldName, func(t *torrentParts) *string { return &t.Name }),
	numberField("d.down.rate", FieldSpeed, func(t *torrentParts) *uint64 { return &t.DownRate }),
	numberField("d.up.rate", FieldSpeed, func(t *torrentParts) *uint64 { return &t.UpRate }),
	numberField("d.size_bytes", FieldSize, func(t *torrentParts) *uint64 { return &t.Size }),
	numberField("d.completed_bytes", FieldSize, func(t *torrentParts) *uint64 { return &t.Completed }),
	numberField("d.ratio", FieldTotals, func(t *torrentParts) *uint64 { return &t.ratio }),
	numberField("d.up.total", FieldTotals, func(t *torrentParts) *uint64 { return &t.UpTotal }),
	numberField("d.down.total", FieldTotals, func(t *torrentParts) *uint64 { return &t.DownTotal }),
	numberField("d.load_date", FieldAdded, func(t *torrentParts) *uint64 { return &t.Age }),
	numberField("d.timestamp.started", FieldAdded, func(t *torrentParts) *uint64 { return &t.Started }),
	numberField("d.timestamp.finished", FieldFinished, func(t *torrentParts) *uint64 { return &t.Finished }),
	textField("d.message", FieldState, func(t *torrentParts) *string { return &t.Message }),
	numberField("d.is_active", FieldState, func(t *torrentParts) *uint64 { return &t.active }),
	numberField("d.hashing", FieldState, func(t *torrentParts) *uint64 { return &t.hashing }),
	numberField("d.hashing_failed", FieldState, func(t *torrentParts) *uint64 { return &t.hashingFailed }),
	numberField("d.complete", FieldState|FieldSize, func(t *torrentParts) *uint64 { return &t.complete }),
	numberField("d.wanted_chunks", FieldState|FieldSize, func(t *torrentParts) *uint64 { return &t.wantedChunks }),
	numberField("d.chunk_size", FieldSize, func(t *torrentParts) *uint64 { return &t.chunkSize }),
	textField("d.base_path", FieldPath, func(t *torrentParts) *string { return &t.Path }),
	textField("d.directory", FieldPath, func(t *torrentParts) *string { return &t.Directory }),
	numberField("d.is_multi_file", FieldPath, func(t *torrentParts) *uint64 { return &t.multiFile }),
	textField("d.custom1", FieldLabel, func(t *torrentParts) *string { return &t.Label }),
	numberField("d.is_private", FieldPrivate, func(t *torrentParts) *uint64 { return &t.private }),
	numberField("d.tracker_size", FieldPrivate, func(t *torrentParts) *uint64 { return &t.trackers }),
}

// cardFields are what GetTorrent asks of its torrent.
var cardFields = append(slices.Clone(torrentFields),
	numberField("d.peers_connected", 0, func(t *torrentParts) *uint64 { return &t.peers }),
	numberField("d.peers_complete", 0, func(t *torrentParts) *uint64 { return &t.seeds }),
)

func getters(fields []torrentField) []string {
	names := make([]string, len(fields))
	for i, field := range fields {
		names[i] = field.getter
	}
	return names
}

// parseTorrent reads the parts of a torrent from values, one for each of
// fields.
func parseTorrent(parts Fields, fields []torrentField, values []xmlrpcValue) (*Torrent, error) {
	read := torrentParts{Torrent: new(Torrent)}
	for i, field := range fields {
		if err := field.read(&read, &values[i]); err != nil {
			return nil, fmt.Errorf("rtapi: parse %s: %w", field.getter, err)
		}
	}
	t := read.Torrent
	t.Ratio = math.Round(float64(read.ratio)/10) / 100
	t.MultiFile = read.multiFile != 0
	t.Private = read.private != 0
	t.TrackerCount = int(min(read.trackers, math.MaxInt32))
	t.Peers = int(min(read.peers, math.MaxInt32))
	t.Seeds = int(min(read.seeds, math.MaxInt32))
	if parts.has(FieldSize) {
		if read.complete == 0 {
			// Chunks are all one size except the last, which can be smaller.
			t.Left = min(read.wantedChunks*read.chunkSize, t.Size-min(t.Completed, t.Size))
		}
		t.Percent = percentDone(t.Size, t.Completed)
		t.ETA = secondsLeft(t.Left, t.DownRate)
	}
	if parts.has(FieldState) {
		t.Active = read.active != 0
		t.Partial = read.complete == 0 && read.wantedChunks == 0
		t.State = read.state()
	}
	return t, nil
}

// percentDone is done as a percentage of size, with 100% kept for all of it.
func percentDone(size, done uint64) string {
	if size == 0 || done >= size {
		return "100%"
	}
	percentage := math.Round(float64(done)/float64(size)*1000) / 10
	return fmt.Sprintf("%.1f%%", min(percentage, 99.9))
}

// secondsLeft is how long left bytes take at rate, rounded up, or 0 when
// nothing is being downloaded.
func secondsLeft(left, rate uint64) uint64 {
	if rate == 0 || left == 0 {
		return 0
	}
	return (left-1)/rate + 1
}

// state is the torrent's State. rTorrent sets d.hashing_failed when it closes a
// torrent it will not run by itself again: because its disk is nearly full, or
// its data could not be checked, after which d.hashing stays set too.
func (t *torrentParts) state() string {
	switch active := t.active != 0; {
	case active && t.Message != "", !active && t.hashingFailed != 0:
		return Error
	case t.hashing != 0:
		return Hashing
	case active && t.complete != 0:
		return Seeding
	case active:
		return Leeching
	case t.stoppedByError():
		return Error
	case t.complete != 0:
		return Complete
	}
	return Stopped
}

// stoppedByError reports whether the Message of a torrent that does not run
// says why. What a tracker said last does not, and neither, since a later check
// found everything, does what a complete torrent once lacked: rTorrent 0.9
// keeps both.
func (t *torrentParts) stoppedByError() bool {
	return t.Message != "" && !strings.HasPrefix(t.Message, "Tracker: [") &&
		!(t.complete != 0 && strings.Contains(strings.ToLower(t.Message), "hash check"))
}

// Torrents returns every torrent, with its tracker. List is cheaper when the
// trackers are not needed.
func (r *Rtorrent) Torrents() (Torrents, error) {
	return r.TorrentsContext(context.Background())
}

// TorrentsContext is Torrents with a context.
func (r *Rtorrent) TorrentsContext(ctx context.Context) (Torrents, error) {
	return r.ListContext(ctx, ListOptions{Trackers: true})
}

// ListOptions chooses what List returns.
type ListOptions struct {
	// Trackers sets each torrent's Tracker, as Torrents does, which takes at
	// least a second request, and the parts of FieldPrivate.
	Trackers bool
	// Fields are the parts of each torrent to ask for besides its Hash; the
	// others keep their zero values. 0 asks for all of them.
	Fields Fields
	// Where says which torrents to return; the zero Condition is all of them.
	Where Condition
}

// List returns the torrents that options choose, which unless they say
// otherwise is every torrent, with everything but its Tracker.
func (r *Rtorrent) List(options ListOptions) (Torrents, error) {
	return r.ListContext(context.Background(), options)
}

// ListContext is List with a context.
func (r *Rtorrent) ListContext(ctx context.Context, options ListOptions) (Torrents, error) {
	parts := options.Fields
	if parts != 0 && options.Trackers {
		parts |= FieldPrivate // how many trackers there are says how to ask for them
	}
	fields := parts.getters()
	torrents, err := listRows(ctx, r, options.Where, getters(fields), func(row []xmlrpcValue) (*Torrent, error) {
		return parseTorrent(parts, fields, row)
	})
	if err != nil {
		return nil, err
	}
	if options.Trackers {
		if err := r.getTrackers(ctx, torrents); err != nil {
			return nil, err
		}
	}
	return torrents, nil
}

// Hashes returns the info-hash of every torrent, which is much cheaper than
// listing them for finding out which are loaded.
func (r *Rtorrent) Hashes() ([]string, error) {
	return r.HashesContext(context.Background())
}

// HashesContext is Hashes with a context.
func (r *Rtorrent) HashesContext(ctx context.Context) ([]string, error) {
	return listRows(ctx, r, Condition{}, []string{"d.hash"}, func(row []xmlrpcValue) (string, error) {
		hash, err := row[0].stringValue()
		if err != nil {
			return "", fmt.Errorf("rtapi: parse torrent hash: %w", err)
		}
		return hash, nil
	})
}

// Count returns how many torrents rTorrent has, which it knows without
// looking at them.
func (r *Rtorrent) Count() (int, error) {
	return r.CountContext(context.Background())
}

// CountContext is Count with a context.
func (r *Rtorrent) CountContext(ctx context.Context) (int, error) {
	value, err := r.call(ctx, "view.size", newStringValue(""), newStringValue("main"))
	if err != nil {
		return 0, err
	}
	count, err := value.uint64Value()
	if err != nil {
		return 0, fmt.Errorf("rtapi: parse torrent count: %w", err)
	}
	return int(min(count, math.MaxInt32)), nil
}

// A Transfer is how much of a torrent's data rTorrent has uploaded and
// downloaded, in bytes. It counts the torrent's own data, not the protocol
// messages exchanged with peers, which rTorrent's global totals include.
// rTorrent keeps both counts across restarts (from 0.9.8; 0.9.6 keeps only
// Up), and they start over if the torrent is removed and added again.
type Transfer struct {
	Hash     string
	Up, Down uint64
	// Started is when the torrent first started, as Torrent has it: all of a
	// torrent's transfers come after that.
	Started uint64
}

// Transfers returns every torrent's Transfer, which is much cheaper than
// listing them.
func (r *Rtorrent) Transfers() ([]Transfer, error) {
	return r.TransfersContext(context.Background())
}

// TransfersContext is Transfers with a context.
func (r *Rtorrent) TransfersContext(ctx context.Context) ([]Transfer, error) {
	fields := []string{"d.hash", "d.up.total", "d.down.total", "d.timestamp.started"}
	return listRows(ctx, r, Condition{}, fields, func(row []xmlrpcValue) (transfer Transfer, err error) {
		transfer.Hash, err = row[0].stringValue()
		for i, target := range []*uint64{&transfer.Up, &transfer.Down, &transfer.Started} {
			if err == nil {
				*target, err = row[i+1].uint64Value()
			}
		}
		if err != nil {
			return Transfer{}, fmt.Errorf("rtapi: parse torrent transfer: %w", err)
		}
		return transfer, nil
	})
}

// listRows requests what getters return of every torrent that where holds for,
// and returns what parse makes of each torrent's row, which begins with a value
// for each getter and is valid only during the call. parse may see a row twice,
// so it must not count them.
func listRows[T any](ctx context.Context, r *Rtorrent, where Condition, getters []string, parse func(row []xmlrpcValue) (T, error)) ([]T, error) {
	if where.always() {
		return everyRow(ctx, r, getters, parse)
	}
	if atomic.LoadInt32(&r.unfilteredMulticall) == 0 {
		rows, err := requestRows(ctx, r, "d.multicall.filtered", []string{where.command}, getters, parse)
		var fault *XMLRPCFault
		if !errors.As(err, &fault) {
			return rows, err
		}
		if fault.Code == noSuchMethod {
			atomic.StoreInt32(&r.unfilteredMulticall, 1)
		}
	}

	// This rTorrent does not choose torrents itself, so they are chosen here.
	asked := slices.Clone(getters)
	at := make(map[string]int, len(where.getters))
	for _, getter := range where.getters {
		if at[getter] = slices.Index(asked, getter); at[getter] < 0 {
			at[getter] = len(asked)
			asked = append(asked, getter)
		}
	}
	type choice struct {
		row    T
		chosen bool
	}
	choices, err := everyRow(ctx, r, asked, func(row []xmlrpcValue) (c choice, err error) {
		if c.chosen = where.holds(func(getter string) *xmlrpcValue { return &row[at[getter]] }); c.chosen {
			c.row, err = parse(row)
		}
		return c, err
	})
	if err != nil {
		return nil, err
	}
	rows := []T{}
	for _, c := range choices {
		if c.chosen {
			rows = append(rows, c.row)
		}
	}
	return rows, nil
}

// everyRow is listRows for every torrent.
//
// rTorrent plans to drop d.multicall2, an alias of d.multicall since 0.16, so
// a client whose rTorrent answers that it has no d.multicall2 switches.
func everyRow[T any](ctx context.Context, r *Rtorrent, getters []string, parse func(row []xmlrpcValue) (T, error)) ([]T, error) {
	method := "d.multicall2"
	if atomic.LoadInt32(&r.renamedMulticall) != 0 {
		method = "d.multicall"
	}
	rows, err := requestRows(ctx, r, method, nil, getters, parse)
	var fault *XMLRPCFault
	if method == "d.multicall2" && errors.As(err, &fault) && fault.Code == noSuchMethod {
		atomic.StoreInt32(&r.renamedMulticall, 1)
		return everyRow(ctx, r, getters, parse)
	}
	return rows, err
}

// requestRows calls method, one of the d.multicall family, with arguments
// before getters, and returns what parse makes of each row.
func requestRows[T any](ctx context.Context, r *Rtorrent, method string, arguments, getters []string, parse func(row []xmlrpcValue) (T, error)) ([]T, error) {
	req, err := buildDownloadMulticall(method, arguments, getters)
	if err != nil {
		return nil, err
	}
	payload, err := r.exchange(ctx, req)
	if err != nil {
		return nil, err
	}
	checked := func(row []xmlrpcValue) (T, error) {
		if len(row) < len(getters) {
			var none T
			return none, fmt.Errorf("rtapi: expected %d torrent fields, got %d", len(getters), len(row))
		}
		return parse(row)
	}
	if rows, ok, err := decodeFastRows(payload, checked); ok {
		return rows, err
	}
	resp, err := decodePayload(payload)
	if err != nil {
		return nil, err
	}
	values, err := resp.arrayParam()
	if err != nil {
		return nil, err
	}
	rows := make([]T, len(values))
	for i, value := range values {
		row, err := value.arrayValues()
		if err != nil {
			return nil, fmt.Errorf("rtapi: parse torrent: %w", err)
		}
		if rows[i], err = checked(row); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// noSuchMethod is the fault code of a call to a method rTorrent does not have.
const noSuchMethod = -506

// buildDownloadMulticall builds a call of method, one of the d.multicall
// family, for what getters return of the torrents in the view main, which has
// them all.
func buildDownloadMulticall(method string, arguments, getters []string) (string, error) {
	params := []xmlrpcParam{newStringParam(""), newStringParam("main")}
	for _, argument := range arguments {
		params = append(params, newStringParam(argument))
	}
	for _, getter := range getters {
		params = append(params, newStringParam(getter+"="))
	}
	return marshalMethodCall(xmlrpcMethodCall{MethodName: method, Params: params})
}

func buildTorrentsRequest() (string, error) {
	return buildDownloadMulticall("d.multicall2", nil, getters(torrentFields))
}

// GetTorrent returns the torrent with a hash, with its tracker and peers. The
// error matches ErrNotFound when rTorrent does not have it.
func (r *Rtorrent) GetTorrent(hash string) (*Torrent, error) {
	return r.GetTorrentContext(context.Background(), hash)
}

// GetTorrentContext is GetTorrent with a context.
func (r *Rtorrent) GetTorrentContext(ctx context.Context, hash string) (*Torrent, error) {
	torrents, err := r.GetTorrentsContext(ctx, hash)
	if err != nil {
		return nil, err
	}
	if len(torrents) == 0 {
		return nil, markedError{fmt.Errorf("rtapi: no torrent with hash %q", hash), ErrNotFound}
	}
	return torrents[0], nil
}

// GetTorrents returns the torrents with hashes, in their order, as GetTorrent
// does, without those that rTorrent does not have.
func (r *Rtorrent) GetTorrents(hashes ...string) (Torrents, error) {
	return r.GetTorrentsContext(context.Background(), hashes...)
}

// GetTorrentsContext is GetTorrents with a context.
func (r *Rtorrent) GetTorrentsContext(ctx context.Context, hashes ...string) (Torrents, error) {
	each := len(cardFields) + 1
	calls := make([]methodCall, 0, len(hashes)*each)
	for _, hash := range hashes {
		if strings.TrimSpace(hash) == "" {
			return nil, fmt.Errorf("rtapi: torrent hash must not be empty")
		}
		for _, field := range cardFields {
			calls = append(calls, newCall(field.getter, hash))
		}
		calls = append(calls, newCall("t.url", hash+":t0"))
	}
	if len(calls) == 0 {
		return nil, nil
	}
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return nil, err
	}
	torrents := make(Torrents, 0, len(hashes))
	for ; len(answers) > 0; answers = answers[each:] {
		torrent, err := parseCard(answers[:each])
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		torrents = append(torrents, torrent)
	}
	return torrents, nil
}

// parseCard reads a torrent from the answers to its cardFields and t.url. The
// error matches ErrNotFound when rTorrent does not have the torrent.
func parseCard(answers []answer) (*Torrent, error) {
	values := make([]xmlrpcValue, len(cardFields))
	for i, field := range cardFields {
		if answers[i].err != nil {
			return nil, fmt.Errorf("rtapi: get %s: %w", field.getter, answers[i].err)
		}
		var err error
		if values[i], err = answers[i].value.firstArrayValue(); err != nil {
			return nil, fmt.Errorf("rtapi: parse %s: %w", field.getter, err)
		}
	}
	torrent, err := parseTorrent(0, cardFields, values)
	if err != nil {
		return nil, err
	}
	if torrent.Tracker, err = parseTracker(answers[len(cardFields)]); err != nil {
		return nil, fmt.Errorf("rtapi: get tracker: %w", err)
	}
	return torrent, nil
}

// Trackers sets the Tracker of each of ts, for torrents listed without them.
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
	// to pay: only the first is wanted, and the list has them all.
	manyTrackers = 10
)

// getTrackers sets the Tracker of each of ts.
func (r *Rtorrent) getTrackers(ctx context.Context, ts Torrents) error {
	count := 0
	for _, torrent := range ts {
		count += torrent.TrackerCount // 0 when it was not asked for
	}
	if len(ts) >= listedTrackers && count < manyTrackers*len(ts) {
		err := r.listTrackers(ctx, ts)
		if err == nil || !errors.As(err, new(*XMLRPCFault)) && !errors.Is(err, errTooLong) {
			return err
		}
	}
	keys := make([]string, len(ts))
	for i := range ts {
		keys[i] = ts[i].Hash + ":t0"
	}
	answers, err := r.multicall(ctx, callEach("t.url", keys))
	if err != nil {
		return fmt.Errorf("rtapi: get trackers: %w", err)
	}
	for i, answer := range answers {
		if ts[i].Tracker, err = parseTracker(answer); err != nil {
			return fmt.Errorf("rtapi: get tracker %d: %w", i, err)
		}
	}
	return nil
}

// listTrackers sets the Tracker of each of ts from a list of every torrent's.
func (r *Rtorrent) listTrackers(ctx context.Context, ts Torrents) error {
	trackers := make(map[string]string, len(ts))
	// Nested in the list, t.multicall lists each torrent's trackers.
	_, err := listRows(ctx, r, Condition{}, []string{"d.hash", "t.multicall=,t.url"}, func(row []xmlrpcValue) (struct{}, error) {
		hash, err := row[0].stringValue()
		if err != nil {
			return struct{}{}, fmt.Errorf("rtapi: parse torrent hash: %w", err)
		}
		list, err := row[1].arrayValues()
		if err == nil && len(list) > 0 {
			var first xmlrpcValue
			if first, err = list[0].firstArrayValue(); err == nil {
				trackers[hash], err = first.stringValue()
			}
		}
		if err != nil {
			return struct{}{}, fmt.Errorf("rtapi: parse trackers: %w", err)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return err
	}
	for _, torrent := range ts {
		torrent.Tracker = trackerURL(trackers[torrent.Hash])
	}
	return nil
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
	values, err := answer.value.arrayValues()
	if err != nil || len(values) == 0 {
		return nil, err
	}
	address, err := values[0].stringValue()
	if err != nil {
		return nil, err
	}
	return trackerURL(address), nil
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

// Connections counts rTorrent's peer connections: those peers opened to it
// (Incoming), which they can only do when its port is reachable from their
// side, and those it opened to them (Outgoing).
type Connections struct {
	Incoming, Outgoing int
}

// hasPeers holds for torrents connected to a peer, which few of a library are.
var hasPeers = nonZero("d.peers_connected")

// Connections counts the connections to the peers of every torrent, in one
// request.
func (r *Rtorrent) Connections() (Connections, error) {
	return r.ConnectionsContext(context.Background())
}

// ConnectionsContext is Connections with a context.
func (r *Rtorrent) ConnectionsContext(ctx context.Context) (Connections, error) {
	// Nested in the list, p.multicall lists each torrent's peers.
	counts, err := listRows(ctx, r, hasPeers, []string{"p.multicall=,p.is_incoming"}, func(row []xmlrpcValue) (Connections, error) {
		count, err := countPeers(row[0])
		if err != nil {
			return Connections{}, fmt.Errorf("rtapi: parse peer connections: %w", err)
		}
		return count, nil
	})
	if err != nil {
		return Connections{}, err
	}
	var total Connections
	for _, count := range counts {
		total.Incoming += count.Incoming
		total.Outgoing += count.Outgoing
	}
	return total, nil
}

// countPeers counts the peers a nested p.multicall lists for a torrent.
func countPeers(peers xmlrpcValue) (count Connections, err error) {
	list, err := peers.arrayValues()
	if err != nil {
		return Connections{}, err
	}
	for _, peer := range list {
		value, err := peer.firstArrayValue()
		if err != nil {
			return Connections{}, err
		}
		incoming, err := value.uint64Value()
		if err != nil {
			return Connections{}, err
		}
		if incoming != 0 {
			count.Incoming++
		} else {
			count.Outgoing++
		}
	}
	return count, nil
}
