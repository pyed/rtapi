package rtapi

// Written for 'pyed/rtelegram'.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultTimeout bounds each connection, request, and response lifecycle.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxResponseSize bounds one SCGI response while allowing callers
	// with unusually large libraries to choose a larger explicit limit.
	DefaultMaxResponseSize int64 = 16 << 20
)

// The states a torrent can be in.
const (
	Leeching = "Leeching" // running, with some of its data still missing
	Seeding  = "Seeding"  // running, with all of it
	Complete = "Complete" // not running, with all of it
	Stopped  = "Stopped"  // not running, with some of it missing
	Hashing  = "Hashing"  // having its data checked, or in line for that
	// Error is a torrent that runs and has a Message, as when its tracker did
	// not answer or refused it, or that rTorrent does not run because of
	// something that went wrong: its disk filled up, or data it had is gone.
	// rTorrent does not always leave a Message about the latter.
	Error = "Error"
)

// Torrent represents a single torrent.
type Torrent struct {
	Name      string
	Hash      string
	DownRate  uint64
	UpRate    uint64
	Size      uint64
	Completed uint64
	Percent   string
	ETA       uint64 // seconds until Left is downloaded at DownRate, or 0 when nothing is
	Ratio     float64
	Age       uint64 // when rTorrent loaded the torrent, in Unix seconds; reset when rTorrent restarts, unlike Started
	UpTotal   uint64
	DownTotal uint64 // bytes downloaded, with any downloaded again; rTorrent 0.9.6 restarts it from 0
	State     string
	// Active is set while rTorrent runs the torrent, which is then Leeching,
	// Seeding, or an Error. rTorrent can fail to start a torrent without
	// saying so, as when it cannot make its folder: it then stays Stopped.
	Active  bool
	Message string
	Tracker *url.URL
	Path    string // d.base_path; empty until rTorrent opens the torrent
	Label   string // d.custom1, where ruTorrent keeps its label, percent-encoded
	// Directory is reported even for torrents rTorrent has not opened: it is
	// the data directory of a multi-file torrent, or the directory containing
	// a single-file torrent's file.
	Directory string
	MultiFile bool
	Finished  uint64 // when the torrent completed, in Unix seconds; 0 until it has
	Started   uint64 // when the torrent first started, in Unix seconds; 0 until it has
	// Private is set for a torrent from a private tracker, which finds its
	// peers only through its trackers.
	Private bool
	// TrackerCount is how many trackers the torrent lists. Message holds what
	// the last of them to answer said, which need not be the first.
	TrackerCount int
	// Left is how many bytes are still to be downloaded: those missing from
	// the files that are not set to be skipped.
	Left uint64
	// Partial is set for a torrent that has every file it was told to
	// download, and is incomplete only because others are skipped. While it is
	// active its State is Leeching, as rTorrent says, though it only uploads.
	Partial bool
	// Peers is how many peers the torrent is connected to, and Seeds how many
	// of those have all of it. Only GetTorrent and GetTorrents set them.
	Peers, Seeds int
}

// Added is when the torrent was added, as near as rTorrent says, in Unix
// seconds: when it first started, which rTorrent keeps across restarts, or,
// for a torrent that has never started, when rTorrent loaded it (Age).
func (t *Torrent) Added() uint64 {
	if t.Started != 0 {
		return t.Started
	}
	return t.Age
}

// Torrents is a slice of *Torrent.
type Torrents []*Torrent

type xmlrpcMethodCall struct {
	XMLName    xml.Name      `xml:"methodCall"`
	MethodName string        `xml:"methodName"`
	Params     []xmlrpcParam `xml:"params>param"`
}

type xmlrpcMethodResponse struct {
	XMLName xml.Name         `xml:"methodResponse"`
	Params  []xmlrpcParam    `xml:"params>param"`
	Fault   *xmlrpcFaultBody `xml:"fault"`
}

type xmlrpcFaultBody struct {
	Value xmlrpcValue `xml:"value"`
}

type xmlrpcParam struct {
	Value xmlrpcValue `xml:"value"`
}

type xmlrpcValue struct {
	String  *string       `xml:"string,omitempty"`
	Base64  *string       `xml:"base64,omitempty"`
	Array   *xmlrpcArray  `xml:"array,omitempty"`
	Struct  *xmlrpcStruct `xml:"struct,omitempty"`
	Int     *int64        `xml:"int,omitempty"`
	I4      *int64        `xml:"i4,omitempty"`
	I8      *int64        `xml:"i8,omitempty"`
	Double  *float64      `xml:"double,omitempty"`
	Boolean *bool         `xml:"boolean,omitempty"`
	Text    string        `xml:",chardata"`
}

type xmlrpcArray struct {
	Values []xmlrpcValue `xml:"data>value"`
}

type xmlrpcStruct struct {
	Members []xmlrpcMember `xml:"member"`
}

type xmlrpcMember struct {
	Name  string      `xml:"name"`
	Value xmlrpcValue `xml:"value"`
}

func newStringParam(val string) xmlrpcParam {
	return xmlrpcParam{Value: newStringValue(val)}
}

func newBase64Param(val []byte) xmlrpcParam {
	v := base64.StdEncoding.EncodeToString(val)
	return xmlrpcParam{Value: xmlrpcValue{Base64: &v}}
}

func newStringValue(val string) xmlrpcValue {
	v := val
	return xmlrpcValue{String: &v}
}

// newListValue is an array of strings.
func newListValue(vals ...string) xmlrpcValue {
	list := new(xmlrpcArray)
	for _, val := range vals {
		list.Values = append(list.Values, newStringValue(val))
	}
	return xmlrpcValue{Array: list}
}

func newIntValue(val int64) xmlrpcValue {
	return xmlrpcValue{I8: &val}
}

// DotTorrentWithOptions controls how a torrent is loaded. An empty Dir or
// Label leaves rTorrent's default, and Stopped loads the torrent without
// starting it. Link is used by DownloadWithOptions; Name is caller metadata.
type DotTorrentWithOptions struct {
	Link    string
	Name    string
	Dir     string
	Label   string
	Stopped bool
}

// Rtorrent is a client for one rTorrent instance, reached over SCGI (a Unix
// socket or host:port) or over HTTP(S) XML-RPC.
type Rtorrent struct {
	network, address string
	// endpoint and its credentials are set for http and https addresses.
	endpoint           *url.URL
	username, password string
	Version            string
	// Timeout bounds each request, from dialing to reading the response.
	// Non-positive values use DefaultTimeout.
	Timeout time.Duration
	// MaxResponseSize bounds response bytes. Non-positive values use DefaultMaxResponseSize.
	MaxResponseSize int64
	// HTTPClient sends requests to http and https addresses, for a proxy or a
	// certificate authority of one's own; nil uses http.DefaultClient. Timeout
	// still bounds each request.
	HTTPClient *http.Client
	// renamedMulticall is set, atomically, once rTorrent has answered that it
	// has no d.multicall2, and unfilteredMulticall once it has answered that it
	// has no d.multicall.filtered.
	renamedMulticall, unfilteredMulticall int32
}

// NewRtorrent connects to rTorrent at address: the path of an SCGI Unix
// socket, an SCGI host:port, or an http:// or https:// XML-RPC URL such as
// https://user:password@seedbox.example/RPC2. Credentials in a URL are sent
// with HTTP basic authentication. The forms other rTorrent clients use for
// SCGI, scgi://host:port, scgi:///path, and unix:///path, work as well.
func NewRtorrent(address string) (*Rtorrent, error) {
	return NewRtorrentContext(context.Background(), address)
}

// NewRtorrentContext is NewRtorrent with a context for the version request.
func NewRtorrentContext(ctx context.Context, address string) (*Rtorrent, error) {
	rt, err := NewClient(address)
	if err != nil {
		return nil, err
	}
	if rt.Version, err = rt.getVersion(ctx); err != nil {
		return nil, err
	}
	return rt, nil
}

// NewClient is NewRtorrent without the version request: it asks rTorrent
// nothing, so it succeeds while rTorrent is down, and Version stays empty
// (GetVersion asks for it). An address that is neither a URL nor host:port is
// a socket path, whether or not the socket exists yet.
func NewClient(address string) (*Rtorrent, error) {
	address = plainAddress(address)
	if strings.TrimSpace(address) == "" {
		return nil, fmt.Errorf("rtapi: address must not be empty")
	}

	rt := &Rtorrent{
		network:         "tcp",
		address:         address,
		Timeout:         DefaultTimeout,
		MaxResponseSize: DefaultMaxResponseSize,
	}
	if endpoint, err := url.Parse(address); err == nil &&
		(strings.EqualFold(endpoint.Scheme, "http") || strings.EqualFold(endpoint.Scheme, "https")) {
		if endpoint.Host == "" {
			return nil, fmt.Errorf("rtapi: %s address has no host", endpoint.Scheme)
		}
		if endpoint.User != nil {
			rt.username = endpoint.User.Username()
			rt.password, _ = endpoint.User.Password()
			endpoint.User = nil // keep credentials out of errors
		}
		rt.endpoint = endpoint
		rt.network, rt.address = "http", endpoint.String()
	} else if _, err := os.Stat(address); err == nil || !isHostPort(address) {
		rt.network = "unix"
	}
	return rt, nil
}

// plainAddress returns the host:port or socket path in an scgi:// or unix://
// address, and any other address as it is.
func plainAddress(address string) string {
	scheme, rest, ok := strings.Cut(address, "://")
	switch {
	case ok && strings.EqualFold(scheme, "scgi") && !strings.HasPrefix(rest, "/"):
		return strings.TrimRight(rest, "/")
	case ok && rest != "" && (strings.EqualFold(scheme, "scgi") || strings.EqualFold(scheme, "unix")):
		return rest
	}
	return address
}

// isHostPort reports whether address is a host and port, such as
// localhost:5000, rather than a path.
func isHostPort(address string) bool {
	host, port, err := net.SplitHostPort(address)
	return err == nil && port != "" && !strings.ContainsAny(host+port, `/\`)
}

// GetVersion asks rTorrent for its version and libtorrent's, in the form of
// Version, such as 0.9.8/0.13.8.
func (r *Rtorrent) GetVersion() (string, error) {
	return r.GetVersionContext(context.Background())
}

// GetVersionContext is GetVersion with a context.
func (r *Rtorrent) GetVersionContext(ctx context.Context) (string, error) {
	return r.getVersion(ctx)
}

// buildLoadRequest builds a load call for source, followed by the commands
// that set the new torrent's directory and label when they are given.
func buildLoadRequest(method string, source xmlrpcParam, dir, label string) (string, error) {
	params := []xmlrpcParam{newStringParam(""), source}
	for _, command := range []struct{ name, setter, value string }{
		{"directory", "d.directory.set=", dir},
		{"label", "d.custom1.set=", label},
	} {
		if command.value == "" {
			continue
		}
		argument, err := commandArgument(command.value)
		if err != nil {
			return "", fmt.Errorf("rtapi: %s %q: %w", command.name, command.value, err)
		}
		params = append(params, newStringParam(command.setter+argument))
	}
	return marshalMethodCall(xmlrpcMethodCall{MethodName: method, Params: params})
}

// ErrCommandArgument is the error for a load's directory or label, or a folder
// to make, that rTorrent cannot be given safely.
var ErrCommandArgument = errors.New("rTorrent cannot be given this value safely")

// commandArgument quotes value as one argument of an rTorrent command, such as
// the d.directory.set= a load runs on its torrent. rTorrent's parser makes the
// character after a backslash literal, and nothing else: \n is an n. It runs
// an argument that starts with $ as a command, quoted or not, and XML cannot
// carry control characters or invalid UTF-8, so those values are refused.
func commandArgument(value string) (string, error) {
	if strings.HasPrefix(value, "$") {
		return "", fmt.Errorf("%w: rTorrent runs a value that starts with $ as a command", ErrCommandArgument)
	}
	if err := checkText(value); err != nil {
		return "", err
	}
	var quoted strings.Builder
	quoted.Grow(len(value) + 2)
	quoted.WriteByte('"')
	for _, r := range value {
		if r == '"' || r == '\\' {
			quoted.WriteByte('\\')
		}
		quoted.WriteRune(r)
	}
	quoted.WriteByte('"')
	return quoted.String(), nil
}

// checkText refuses text that would not reach rTorrent as it is.
func checkText(value string) error {
	switch {
	case !utf8.ValidString(value):
		return fmt.Errorf("%w: it is not valid UTF-8", ErrCommandArgument)
	case strings.ContainsFunc(value, unicode.IsControl):
		return fmt.Errorf("%w: it contains control characters", ErrCommandArgument)
	}
	return nil
}

// marshalMethodCall writes request as encoding/xml would, without its
// reflection.
func marshalMethodCall(request xmlrpcMethodCall) (string, error) {
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString("<methodCall><methodName>")
	escapeText(&b, request.MethodName)
	b.WriteString("</methodName>")
	b.WriteString("<params>")
	for _, param := range request.Params {
		b.WriteString("<param>")
		writeValue(&b, param.Value)
		b.WriteString("</param>")
	}
	b.WriteString("</params>")
	b.WriteString("</methodCall>")
	return b.String(), nil
}

func writeValue(b *bytes.Buffer, v xmlrpcValue) {
	b.WriteString("<value>")
	writeText := func(element, text string) {
		b.WriteString("<" + element + ">")
		escapeText(b, text)
		b.WriteString("</" + element + ">")
	}
	if v.String != nil {
		writeText("string", *v.String)
	}
	if v.Base64 != nil {
		writeText("base64", *v.Base64)
	}
	if v.Array != nil {
		b.WriteString("<array><data>")
		for _, item := range v.Array.Values {
			writeValue(b, item)
		}
		b.WriteString("</data></array>")
	}
	if v.Struct != nil {
		b.WriteString("<struct>")
		for _, member := range v.Struct.Members {
			b.WriteString("<member>")
			writeText("name", member.Name)
			writeValue(b, member.Value)
			b.WriteString("</member>")
		}
		b.WriteString("</struct>")
	}
	for _, number := range []struct {
		element string
		value   *int64
	}{{"int", v.Int}, {"i4", v.I4}, {"i8", v.I8}} {
		if number.value != nil {
			writeText(number.element, strconv.FormatInt(*number.value, 10))
		}
	}
	if v.Double != nil {
		writeText("double", strconv.FormatFloat(*v.Double, 'g', -1, 64))
	}
	if v.Boolean != nil {
		writeText("boolean", strconv.FormatBool(*v.Boolean))
	}
	escapeText(b, v.Text)
	b.WriteString("</value>")
}

// escapeText writes s escaped as xml.EscapeText escapes it, without copying
// the common text that needs no escaping.
func escapeText(b *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7f || c == '"' || c == '\'' || c == '&' || c == '<' || c == '>' {
			xml.EscapeText(b, []byte(s))
			return
		}
	}
	b.WriteString(s)
}

func decodeMethodResponse(r io.Reader, limit int64) (*xmlrpcMethodResponse, error) {
	payload, err := readMethodResponse(r, limit, -1)
	if err != nil {
		return nil, err
	}
	return decodePayload(payload)
}

// errTooLong is the error of a response over MaxResponseSize.
var errTooLong = errors.New("response is too long")

// readMethodResponse reads a response of length bytes, or of unknown length
// when length is negative, and returns it from its methodResponse element on.
func readMethodResponse(r io.Reader, limit, length int64) ([]byte, error) {
	if limit <= 0 {
		limit = DefaultMaxResponseSize
	}
	payload, err := readResponse(r, limit, length)
	if err != nil {
		return nil, fmt.Errorf("rtapi: read response: %w", err)
	}
	if int64(len(payload)) > limit {
		return nil, fmt.Errorf("rtapi: %w: it exceeds %d bytes", errTooLong, limit)
	}
	start := bytes.Index(payload, []byte("<methodResponse"))
	if start == -1 {
		return nil, fmt.Errorf("rtapi: XML-RPC methodResponse not found")
	}
	return payload[start:], nil
}

// decodePayload decodes a methodResponse element, and returns its fault, if it
// is one, as an error.
func decodePayload(payload []byte) (*xmlrpcMethodResponse, error) {
	resp, ok := decodeFast(payload)
	if !ok {
		resp = new(xmlrpcMethodResponse)
		if err := xml.Unmarshal(payload, resp); err != nil {
			return nil, fmt.Errorf("rtapi: decode XML-RPC response: %w", err)
		}
	}
	if resp.Fault != nil {
		fault, ok, err := faultFromValue(resp.Fault.Value)
		if err != nil {
			return nil, fmt.Errorf("rtapi: decode XML-RPC fault: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("rtapi: malformed XML-RPC fault")
		}
		return nil, markFault(fault, fault)
	}
	if len(resp.Params) == 0 {
		return nil, fmt.Errorf("rtapi: XML-RPC response missing params")
	}

	return resp, nil
}

// readResponse reads r to its end, or to one byte past limit. A response
// that states its length, in length or in the Content-Length of the header
// rTorrent puts before SCGI responses, is read into a buffer allocated once at
// that size rather than grown as it fills; a large library's torrent list is
// megabytes.
func readResponse(r io.Reader, limit, length int64) ([]byte, error) {
	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	r = io.LimitReader(r, readLimit)
	var buf []byte
	if length >= 0 && length < readLimit {
		// One byte more than stated lets the read that finds the end fit.
		buf = make([]byte, 0, length+1)
	} else {
		head := make([]byte, 512)
		n, err := r.Read(head)
		head = head[:n]
		total, ok := scgiResponseLength(head)
		if !ok || total >= readLimit {
			if err != nil {
				return head, ignoreEOF(err)
			}
			return io.ReadAll(io.MultiReader(bytes.NewReader(head), r))
		}
		buf = append(make([]byte, 0, max(total+1, int64(n))), head...)
		if err != nil {
			return buf, ignoreEOF(err)
		}
	}
	for {
		if len(buf) == cap(buf) {
			// The stated length was wrong.
			buf = slices.Grow(buf, cap(buf))
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			return buf, ignoreEOF(err)
		}
	}
}

func ignoreEOF(err error) error {
	if err == io.EOF {
		return nil
	}
	return err
}

// scgiResponseLength returns the length of an SCGI response, header included,
// from the Content-Length in its header, which starts data.
func scgiResponseLength(data []byte) (int64, bool) {
	end := bytes.Index(data, []byte("\r\n\r\n"))
	if end < 0 {
		return 0, false
	}
	for line := range strings.SplitSeq(string(data[:end]), "\r\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			continue
		}
		length, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || length < 0 || length > math.MaxInt64-int64(end)-4 {
			return 0, false
		}
		return int64(end) + 4 + length, true
	}
	return 0, false
}

// ErrNotFound is what errors.Is finds in the errors of calls on a torrent
// rTorrent does not have, such as one removed since it was listed. Other
// failures, such as timeouts, do not match it.
var ErrNotFound = errors.New("rtapi: no such torrent")

// ErrRequestTooLarge is what errors.Is finds in the error of a request larger
// than rTorrent accepts, or than the web server in front of it does. Only the
// data of a large .torrent file (DownloadRaw) makes one. SetRequestLimit
// raises rTorrent's limit.
var ErrRequestTooLarge = errors.New("rtapi: request larger than rTorrent accepts")

// markedError is an error that also matches mark with errors.Is. Its text is
// the error's own.
type markedError struct {
	error
	mark error
}

func (e markedError) Is(target error) bool { return target == e.mark }
func (e markedError) Unwrap() error        { return e.error }

// markFault makes err, about fault, match ErrNotFound or ErrRequestTooLarge
// when that is what fault means.
func markFault(fault *XMLRPCFault, err error) error {
	switch {
	case isMissingTarget(fault):
		return markedError{err, ErrNotFound}
	case isTooLarge(fault):
		return markedError{err, ErrRequestTooLarge}
	}
	return err
}

// isMissingTarget reports rTorrent's fault for a hash it has not loaded, in the
// words of 0.9 or of later versions. The code tells nothing: it is -501 or
// -500, depending on the version and on how it was built.
func isMissingTarget(fault *XMLRPCFault) bool {
	return fault.says("could not find info-hash") || fault.says("info-hash not found")
}

// isTooLarge reports the fault for a request over network.xmlrpc.size_limit,
// in the words of xmlrpc-c, which gives it the code of malformed XML, or of
// rTorrent's own XML-RPC.
func isTooLarge(fault *XMLRPCFault) bool {
	return strings.Contains(fault.Message, "request too large") || strings.Contains(fault.Message, "Content size exceeds")
}

// HTTPError is what the web server at an http or https address answers when it
// does not pass on what rTorrent says: that the credentials are wrong, say, or
// that rTorrent behind it does not answer.
type HTTPError struct {
	Address    string // without credentials
	Status     string // such as "502 Bad Gateway"
	StatusCode int
}

func (e *HTTPError) Error() string { return "POST " + e.Address + ": " + e.Status }

// XMLRPCFault is an error returned by rTorrent.
type XMLRPCFault struct {
	Code    int64
	Message string
}

// says reports whether the fault's message contains words, given in lower case.
func (f *XMLRPCFault) says(words string) bool {
	return strings.Contains(strings.ToLower(f.Message), words)
}

func (f *XMLRPCFault) Error() string {
	return fmt.Sprintf("rtapi: XML-RPC faultCode %d: faultString %q", f.Code, f.Message)
}

func faultFromValue(v xmlrpcValue) (*XMLRPCFault, bool, error) {
	if v.Struct == nil {
		return nil, false, nil
	}

	var fault XMLRPCFault
	var hasCode, hasMessage bool
	for _, member := range v.Struct.Members {
		switch member.Name {
		case "faultCode":
			code, err := member.Value.int64Value()
			if err != nil {
				return nil, true, fmt.Errorf("faultCode: %w", err)
			}
			fault.Code, hasCode = code, true
		case "faultString":
			message, err := member.Value.stringValue()
			if err != nil {
				return nil, true, fmt.Errorf("faultString: %w", err)
			}
			fault.Message, hasMessage = message, true
		}
	}

	if !hasCode && !hasMessage {
		return nil, false, nil
	}
	if !hasCode || !hasMessage {
		return nil, true, fmt.Errorf("fault is missing faultCode or faultString")
	}
	return &fault, true, nil
}

func (resp *xmlrpcMethodResponse) arrayParam() ([]xmlrpcValue, error) {
	if resp == nil || len(resp.Params) == 0 {
		return nil, fmt.Errorf("rtapi: xmlrpc response missing params")
	}

	array := resp.Params[0].Value.Array
	if array == nil {
		return nil, fmt.Errorf("rtapi: expected array value in response param")
	}

	return array.Values, nil
}

func (v *xmlrpcValue) arrayValues() ([]xmlrpcValue, error) {
	if v.Array == nil {
		return nil, fmt.Errorf("rtapi: expected array value")
	}
	return v.Array.Values, nil
}

func (v *xmlrpcValue) firstArrayValue() (xmlrpcValue, error) {
	values, err := v.arrayValues()
	if err != nil {
		return xmlrpcValue{}, err
	}
	if len(values) == 0 {
		return xmlrpcValue{}, fmt.Errorf("rtapi: expected value in array")
	}
	return values[0], nil
}

func (v *xmlrpcValue) stringValue() (string, error) {
	if v.String != nil {
		return *v.String, nil
	}
	if v.Base64 == nil && v.Array == nil && v.Struct == nil && v.Int == nil &&
		v.I4 == nil && v.I8 == nil && v.Double == nil && v.Boolean == nil {
		return v.Text, nil
	}
	return "", fmt.Errorf("rtapi: expected string value")
}

func (v *xmlrpcValue) int64Value() (int64, error) {
	switch {
	case v.I8 != nil:
		return *v.I8, nil
	case v.I4 != nil:
		return *v.I4, nil
	case v.Int != nil:
		return *v.Int, nil
	}
	return 0, fmt.Errorf("rtapi: expected integer value")
}

func (v *xmlrpcValue) uint64Value() (uint64, error) {
	n, err := v.int64Value()
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("rtapi: expected non-negative integer value")
	}
	return uint64(n), nil
}

// execute sends req and decodes rTorrent's response.
func (r *Rtorrent) execute(ctx context.Context, req string) (*xmlrpcMethodResponse, error) {
	payload, err := r.exchange(ctx, req)
	if err != nil {
		return nil, err
	}
	return decodePayload(payload)
}

// scgiDropSize is the request size, in bytes, over which rTorrent 0.9.8 and
// older close an SCGI connection without an answer.
const scgiDropSize = 2 << 20

// exchange sends req and returns the methodResponse element of the response.
func (r *Rtorrent) exchange(ctx context.Context, req string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("rtapi: nil rTorrent client")
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.ReadCloser
	var err error
	length := int64(-1)
	if r.endpoint != nil {
		body, length, err = r.post(ctx, req)
	} else {
		body, err = r.send(ctx, encode(req))
	}
	var payload []byte
	if err != nil {
		err = fmt.Errorf("rtapi: send request: %w", err)
	} else {
		defer body.Close()
		payload, err = readMethodResponse(body, r.MaxResponseSize, length)
	}
	if err == nil {
		return payload, nil
	}
	err = contextError(ctx, err)
	if r.endpoint == nil && len(req) > scgiDropSize && dropped(err) {
		err = markedError{fmt.Errorf("%w (rTorrent before 0.10 drops requests over 2 MiB, and this one is %d bytes)", err, len(req)), ErrRequestTooLarge}
	}
	return nil, err
}

// dropped reports whether err means that rTorrent accepted a connection and
// then closed it, rather than that it was not there or took too long.
func dropped(err error) bool {
	var op *net.OpError
	return !(errors.As(err, &op) && op.Op == "dial") &&
		!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)
}

// contextError adds the context's error to a request that was cancelled or
// timed out, so callers can match it with errors.Is.
func contextError(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if ctxErr == nil && errors.Is(err, os.ErrDeadlineExceeded) {
		// Connection deadlines come from ctx, but their timer can fire before
		// the context's own.
		ctxErr = context.DeadlineExceeded
	}
	if ctxErr != nil {
		return fmt.Errorf("%w (%w)", err, ctxErr)
	}
	return err
}

// call sends one method call and returns its result.
func (r *Rtorrent) call(ctx context.Context, method string, params ...xmlrpcValue) (xmlrpcValue, error) {
	call := xmlrpcMethodCall{MethodName: method}
	for _, param := range params {
		call.Params = append(call.Params, xmlrpcParam{Value: param})
	}
	req, err := marshalMethodCall(call)
	if err != nil {
		return xmlrpcValue{}, err
	}
	resp, err := r.execute(ctx, req)
	if err != nil {
		return xmlrpcValue{}, err
	}
	return resp.Params[0].Value, nil
}

// FreeDiskSpace returns the free space, in bytes, on the filesystem holding a
// torrent's data. rTorrent learns where that is when it opens the torrent,
// as it does to start it, and reports 0 for torrents it has not opened.
func (r *Rtorrent) FreeDiskSpace(hash string) (uint64, error) {
	return r.FreeDiskSpaceContext(context.Background(), hash)
}

// FreeDiskSpaceContext is FreeDiskSpace with a context.
func (r *Rtorrent) FreeDiskSpaceContext(ctx context.Context, hash string) (uint64, error) {
	if strings.TrimSpace(hash) == "" {
		return 0, fmt.Errorf("rtapi: torrent hash must not be empty")
	}
	value, err := r.call(ctx, "d.free_diskspace", newStringValue(hash))
	if err != nil {
		return 0, fmt.Errorf("rtapi: free disk space: %w", err)
	}
	free, err := value.uint64Value()
	if err != nil {
		return 0, fmt.Errorf("rtapi: parse free disk space: %w", err)
	}
	return free, nil
}

// FreeDiskSpaces is FreeDiskSpace for several torrents in one request, in the
// order of hashes.
func (r *Rtorrent) FreeDiskSpaces(hashes ...string) ([]uint64, error) {
	return r.FreeDiskSpacesContext(context.Background(), hashes...)
}

// FreeDiskSpacesContext is FreeDiskSpaces with a context.
func (r *Rtorrent) FreeDiskSpacesContext(ctx context.Context, hashes ...string) ([]uint64, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	free := make([]uint64, len(hashes))
	targets := make([]any, len(hashes))
	for i, hash := range hashes {
		if strings.TrimSpace(hash) == "" {
			return nil, fmt.Errorf("rtapi: torrent hash %d must not be empty", i)
		}
		targets[i] = &free[i]
	}
	if err := r.get(ctx, callEach("d.free_diskspace", hashes), targets...); err != nil {
		return nil, fmt.Errorf("rtapi: free disk space: %w", err)
	}
	return free, nil
}

// Download takes URL to a .torrent file to start downloading it.
func (r *Rtorrent) Download(url string) error {
	return r.DownloadContext(context.Background(), url)
}

// DownloadContext is Download with a context.
func (r *Rtorrent) DownloadContext(ctx context.Context, url string) error {
	return r.DownloadWithOptionsContext(ctx, &DotTorrentWithOptions{Link: url})
}

// DownloadWithOptions takes *DotTorrentWithOptions downloading it.
func (r *Rtorrent) DownloadWithOptions(tFile *DotTorrentWithOptions) error {
	return r.DownloadWithOptionsContext(context.Background(), tFile)
}

// DownloadWithOptionsContext is DownloadWithOptions with a context.
func (r *Rtorrent) DownloadWithOptionsContext(ctx context.Context, tFile *DotTorrentWithOptions) error {
	if tFile == nil {
		return fmt.Errorf("rtapi: torrent options must not be nil")
	}
	if strings.TrimSpace(tFile.Link) == "" {
		return fmt.Errorf("rtapi: download URL must not be empty")
	}

	// The verbose loads make rTorrent log why a link failed to load.
	method := "load.start_verbose"
	if tFile.Stopped {
		method = "load.verbose"
	}
	req, err := buildLoadRequest(method, newStringParam(tFile.Link), tFile.Dir, tFile.Label)
	if err != nil {
		return fmt.Errorf("rtapi: build download request: %w", err)
	}
	if _, err := r.execute(ctx, req); err != nil {
		return fmt.Errorf("rtapi: download: %w", err)
	}
	return nil
}

// DownloadRaw loads torrent metadata without requiring rTorrent to fetch a URL.
func (r *Rtorrent) DownloadRaw(data []byte, options *DotTorrentWithOptions) error {
	return r.DownloadRawContext(context.Background(), data, options)
}

// DownloadRawContext is DownloadRaw with a context.
func (r *Rtorrent) DownloadRawContext(ctx context.Context, data []byte, options *DotTorrentWithOptions) error {
	if len(data) == 0 {
		return fmt.Errorf("rtapi: torrent data must not be empty")
	}
	if options == nil {
		options = &DotTorrentWithOptions{}
	}

	// rTorrent 0.9.6 has no load.raw_start_verbose, so raw loads stay quiet.
	method := "load.raw_start"
	if options.Stopped {
		method = "load.raw"
	}
	req, err := buildLoadRequest(method, newBase64Param(data), options.Dir, options.Label)
	if err != nil {
		return fmt.Errorf("rtapi: build raw download request: %w", err)
	}
	if _, err := r.execute(ctx, req); err != nil {
		return fmt.Errorf("rtapi: raw download: %w", err)
	}
	return nil
}

// makeDirectory makes the folder $2 inside $1, which it does not make.
const makeDirectory = `cd "$1" && mkdir -p -- "$2"`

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
// minutes to run anything, during which it does nothing else, so this is for
// when a torrent does not start rather than for every load.
func (r *Rtorrent) MakeDirectory(base, folder string) error {
	return r.MakeDirectoryContext(context.Background(), base, folder)
}

// MakeDirectoryContext is MakeDirectory with a context.
func (r *Rtorrent) MakeDirectoryContext(ctx context.Context, base, folder string) error {
	inside := path.Clean(folder)
	switch {
	case !path.IsAbs(base):
		return fmt.Errorf("rtapi: make directory: %q is not an absolute path", base)
	case folder == "" || path.IsAbs(inside) || inside == ".." || strings.HasPrefix(inside, "../"):
		return fmt.Errorf("rtapi: make directory: %q is not a path inside a folder", folder)
	}
	params := []xmlrpcValue{newStringValue("")}
	for _, argument := range []string{"sh", "-c", makeDirectory, "sh", base, inside} {
		if err := checkText(argument); err != nil {
			return fmt.Errorf("rtapi: make directory: %w", err)
		}
		params = append(params, newStringValue(argument))
	}
	if _, err := r.call(ctx, "execute.throw", params...); err != nil {
		return fmt.Errorf("rtapi: make directory: %w", err)
	}
	return nil
}

func torrentHashes(ts []*Torrent) ([]string, error) {
	hashes := make([]string, len(ts))
	for i, torrent := range ts {
		if torrent == nil {
			return nil, fmt.Errorf("rtapi: torrent %d must not be nil", i)
		}
		if strings.TrimSpace(torrent.Hash) == "" {
			return nil, fmt.Errorf("rtapi: torrent %d hash must not be empty", i)
		}
		hashes[i] = torrent.Hash
	}
	return hashes, nil
}

// Stop takes a *Torrent or more to 'd.stop' it/them.
func (r *Rtorrent) Stop(ts ...*Torrent) error {
	return r.StopContext(context.Background(), ts...)
}

// StopContext is Stop with a context.
func (r *Rtorrent) StopContext(ctx context.Context, ts ...*Torrent) error {
	return r.change(ctx, ts, newCall("d.stop"))
}

var (
	// notRunning holds for torrents that rTorrent neither runs nor has in line
	// for a check of their data, after which it runs those that are started.
	notRunning = allOf(zero("d.is_active"), anyOf(zero("d.hashing"), nonZero("d.hashing_failed")))
	// stale holds for those that rTorrent may have open as they no longer are.
	// It keeps a torrent it failed to start open without its files, so that it
	// fails again even when the folder that was missing is there. And it does
	// not look at the files of an open torrent again, so it would download data
	// that is back, as when a disk is mounted after all.
	stale = allOf(notRunning, anyOf(nonZero("d.state"), zero("d.complete")))
	// restart has rTorrent put a torrent that does not run in a state from
	// which d.start starts it, with the data there is. rTorrent ignores d.start
	// for one it has down as started, so those are stopped, and stale ones are
	// closed, after which rTorrent looks at their files before it starts them.
	restart = methodCall{"branch", []xmlrpcValue{
		newStringValue(stale.command), newListValue("d.close=", "d.stop="),
		newStringValue(notRunning.command), newStringValue("d.stop="),
	}}
)

// Start takes a *Torrent or more to 'd.start' it/them. That alone does nothing
// for a torrent that rTorrent was told to start before and does not run, because
// it is paused, or was closed when its disk filled up, or could not be started.
// Start starts those as well. Data that is back since rTorrent missed it is
// checked first, rather than downloaded again.
func (r *Rtorrent) Start(ts ...*Torrent) error {
	return r.StartContext(context.Background(), ts...)
}

// StartContext is Start with a context.
func (r *Rtorrent) StartContext(ctx context.Context, ts ...*Torrent) error {
	return r.change(ctx, ts, restart, newCall("d.start"))
}

// Check takes a *Torrent or more to 'd.check_hash' it/them.
func (r *Rtorrent) Check(ts ...*Torrent) error {
	return r.CheckContext(context.Background(), ts...)
}

// CheckContext is Check with a context.
func (r *Rtorrent) CheckContext(ctx context.Context, ts ...*Torrent) error {
	return r.change(ctx, ts, newCall("d.check_hash"))
}

// Announce has each of ts, if it is active, announce itself to its trackers
// now, as soon as they allow, rather than when it is next due.
func (r *Rtorrent) Announce(ts ...*Torrent) error {
	return r.AnnounceContext(context.Background(), ts...)
}

// AnnounceContext is Announce with a context.
func (r *Rtorrent) AnnounceContext(ctx context.Context, ts ...*Torrent) error {
	return r.change(ctx, ts, newCall("d.tracker_announce"))
}

// DeleteMetadata removes torrent metadata from rTorrent after validating the
// XML-RPC acknowledgement.
func (r *Rtorrent) DeleteMetadata(ts ...*Torrent) error {
	return r.DeleteMetadataContext(context.Background(), ts...)
}

// DeleteMetadataContext is DeleteMetadata with a context.
func (r *Rtorrent) DeleteMetadataContext(ctx context.Context, ts ...*Torrent) error {
	return r.change(ctx, ts, newCall("d.erase"))
}

// SetLabel sets the label of torrents, which is d.custom1; an empty label
// removes it. ruTorrent keeps its labels percent-encoded, as JavaScript's
// encodeURIComponent writes them, and decodes them to show them, so labels
// shared with ruTorrent should be set encoded.
func (r *Rtorrent) SetLabel(label string, ts ...*Torrent) error {
	return r.SetLabelContext(context.Background(), label, ts...)
}

// SetLabelContext is SetLabel with a context.
func (r *Rtorrent) SetLabelContext(ctx context.Context, label string, ts ...*Torrent) error {
	return r.change(ctx, ts, newCall("d.custom1.set", label))
}

// SpeedsWithError returns current Down/Up rates and preserves transport and RPC failures.
func (r *Rtorrent) SpeedsWithError() (down, up uint64, err error) {
	return r.SpeedsContext(context.Background())
}

// SpeedsContext is SpeedsWithError with a context.
func (r *Rtorrent) SpeedsContext(ctx context.Context) (down, up uint64, err error) {
	err = r.get(ctx, []methodCall{
		newCall("throttle.global_down.rate", ""),
		newCall("throttle.global_up.rate", ""),
	}, &down, &up)
	if err != nil {
		return 0, 0, fmt.Errorf("rtapi: get speeds: %w", err)
	}
	return down, up, nil
}

// Stats describes rTorrent's aggregate transfer and listener state.
type Stats struct {
	ThrottleUp, ThrottleDown, TotalUp, TotalDown uint64
	Port, Directory                              string
	// PID is rTorrent's process ID, which changes when rTorrent restarts.
	PID int
	// Session is the directory where rTorrent keeps its torrents across
	// restarts, or "" when it has none and forgets them.
	Session string
	// Time is what rTorrent's clock says, to the second. The times of torrents
	// are by it.
	Time time.Time
}

// Stats returns aggregate rTorrent information.
func (r *Rtorrent) Stats() (*Stats, error) {
	return r.StatsContext(context.Background())
}

// StatsContext is Stats with a context.
func (r *Rtorrent) StatsContext(ctx context.Context) (*Stats, error) {
	st := new(Stats)
	var port, pid, now uint64
	err := r.get(ctx, []methodCall{
		newCall("throttle.up.max", "", ""),
		newCall("throttle.down.max", "", ""),
		newCall("throttle.global_up.total"),
		newCall("throttle.global_down.total"),
		newCall("network.listen.port"),
		newCall("directory.default"),
		newCall("system.pid"),
		newCall("session.path"),
		newCall("system.time_seconds"),
	}, &st.ThrottleUp, &st.ThrottleDown, &st.TotalUp, &st.TotalDown, &port, &st.Directory, &pid, &st.Session, &now)
	if err != nil {
		return nil, fmt.Errorf("rtapi: get stats: %w", err)
	}
	st.Port, st.PID, st.Time = strconv.FormatUint(port, 10), int(pid), time.Unix(int64(now), 0)
	return st, nil
}

// getVersion returns rTorrent's and libtorrent's versions, as in Version.
func (r *Rtorrent) getVersion(ctx context.Context) (string, error) {
	var client, library string
	err := r.get(ctx, []methodCall{
		newCall("system.client_version", ""),
		newCall("system.library_version", ""),
	}, &client, &library)
	if err != nil {
		return "", err
	}
	return client + "/" + library, nil
}

// send writes SCGI-formatted data and returns the connection to read the
// response from. Cancelling ctx interrupts any read or write in progress.
func (r *Rtorrent) send(ctx context.Context, data []byte) (io.ReadCloser, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, r.network, r.address)
	if err != nil {
		return nil, fmt.Errorf("dial %s %q: %w", r.network, r.address, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			conn.Close()
			return nil, fmt.Errorf("set connection deadline: %w", err)
		}
	}
	response := &scgiResponse{Conn: conn}
	response.stop = context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })

	written, err := writeAll(conn, data)
	if err != nil {
		response.Close()
		return nil, fmt.Errorf("write SCGI request after %d of %d bytes: %w", written, len(data), err)
	}
	if written != len(data) {
		response.Close()
		return nil, fmt.Errorf("write SCGI request: wrote %d of %d bytes", written, len(data))
	}

	return response, nil
}

// post sends an XML-RPC request over HTTP and returns the response body and
// its length, or -1 when unknown. It uses HTTPClient, or http.DefaultClient,
// which honors HTTPS_PROXY and, on Unix, SSL_CERT_FILE.
func (r *Rtorrent) post(ctx context.Context, req string) (io.ReadCloser, int64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.address, strings.NewReader(req))
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Content-Type", "text/xml")
	if r.username != "" || r.password != "" {
		request.SetBasicAuth(r.username, r.password)
	}
	client := r.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		var err error = &HTTPError{Address: r.address, Status: response.Status, StatusCode: response.StatusCode}
		if response.StatusCode == http.StatusRequestEntityTooLarge {
			err = markedError{err, ErrRequestTooLarge}
		}
		return nil, 0, err
	}
	return response.Body, response.ContentLength, nil
}

type scgiResponse struct {
	net.Conn
	stop func() bool
}

func (s *scgiResponse) Close() error {
	s.stop()
	return s.Conn.Close()
}

func writeAll(w io.Writer, data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n, err := w.Write(data)
		if n < 0 || n > len(data) {
			return written, fmt.Errorf("invalid write count %d", n)
		}
		written += n
		data = data[n:]
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrNoProgress
		}
	}
	return written, nil
}

// encode puts the data in scgi format.
func encode(data string) []byte {
	headers := fmt.Sprintf("CONTENT_LENGTH%c%d%cSCGI%c1%c", 0, len(data), 0, 0, 0)
	headers = fmt.Sprintf("%d:%s,", len(headers), headers)
	return append(append(make([]byte, 0, len(headers)+len(data)), headers...), data...)
}
