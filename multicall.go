package rtapi

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
)

// maxMulticall bounds one system.multicall request, in bytes. An rTorrent
// built with xmlrpc-c refuses requests over 512 KiB until SetRequestLimit
// raises that, which a call for each of 2,000 torrents exceeds, and 0.9.8 and
// older drop those over 2 MiB whatever the limit. rTorrent also does nothing
// else while it answers a request, so several smaller ones let it get on with
// its transfers in between.
const maxMulticall = 256 << 10

const (
	multicallStart = xml.Header + "<methodCall><methodName>system.multicall</methodName>" +
		"<params><param><value><array><data>"
	multicallEnd = "</data></array></value></param></params></methodCall>"
)

// A methodCall is one call of a system.multicall.
type methodCall struct {
	method string
	params []xmlrpcValue
}

func newCall(method string, params ...string) methodCall {
	values := make([]xmlrpcValue, len(params))
	for i, param := range params {
		values[i] = newStringValue(param)
	}
	return methodCall{method, values}
}

// callEach is a call of method for each of hashes.
func callEach(method string, hashes []string) []methodCall {
	calls := make([]methodCall, len(hashes))
	for i, hash := range hashes {
		calls[i] = newCall(method, hash)
	}
	return calls
}

func (c methodCall) write(b *bytes.Buffer) {
	b.WriteString("<value><struct><member><name>methodName</name><value><string>")
	escapeText(b, c.method)
	b.WriteString("</string></value></member><member><name>params</name><value><array><data>")
	for _, param := range c.params {
		writeValue(b, param)
	}
	b.WriteString("</data></array></value></member></struct></value>")
}

// writeMulticall writes a system.multicall of as many of calls as fit in
// maxMulticall, but at least one, and returns how many that is.
func writeMulticall(b *bytes.Buffer, calls []methodCall) int {
	b.WriteString(multicallStart)
	count := 0
	for _, call := range calls {
		fits := b.Len()
		call.write(b)
		if count > 0 && b.Len()+len(multicallEnd) > maxMulticall {
			b.Truncate(fits)
			break
		}
		count++
	}
	b.WriteString(multicallEnd)
	return count
}

// An answer is rTorrent's answer to one call of a multicall: an array holding
// the call's result, or err when it is a fault.
type answer struct {
	value xmlrpcValue
	err   error
}

// multicall makes calls, in as many requests as maxMulticall takes, and
// returns their answers in order. When a request fails, it returns the
// answers of the requests before it with the error.
func (r *Rtorrent) multicall(ctx context.Context, calls []methodCall) ([]answer, error) {
	answers := make([]answer, 0, len(calls))
	var request bytes.Buffer
	for len(answers) < len(calls) {
		request.Reset()
		count := writeMulticall(&request, calls[len(answers):])
		resp, err := r.execute(ctx, request.String())
		if err != nil {
			return answers, err
		}
		values, err := resp.arrayParam()
		if err != nil {
			return answers, err
		}
		if len(values) != count {
			return answers, fmt.Errorf("rtapi: expected %d XML-RPC multicall results, got %d", count, len(values))
		}
		first := len(answers)
		for i, value := range values {
			fault, ok, err := faultFromValue(value)
			if err != nil {
				return answers[:first], fmt.Errorf("rtapi: decode XML-RPC multicall item %d: %w", first+i, err)
			}
			if ok {
				err = markFault(fault, fmt.Errorf("rtapi: XML-RPC multicall item %d: %w", first+i, fault))
			}
			answers = append(answers, answer{value, err})
		}
	}
	return answers, nil
}

// do makes calls that return nothing, and returns the first one's failure.
func (r *Rtorrent) do(ctx context.Context, calls []methodCall) error {
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return err
	}
	for _, answer := range answers {
		if answer.err != nil {
			return answer.err
		}
	}
	return nil
}

// get makes calls and stores their results, in order, in targets, each a
// *uint64, a *string, or, for an array, a *[]xmlrpcValue.
func (r *Rtorrent) get(ctx context.Context, calls []methodCall, targets ...any) error {
	answers, err := r.multicall(ctx, calls)
	if err != nil {
		return err
	}
	for i, answer := range answers {
		if answer.err != nil {
			return answer.err
		}
		value, err := answer.value.firstArrayValue()
		if err == nil {
			switch target := targets[i].(type) {
			case *uint64:
				*target, err = value.uint64Value()
			case *string:
				*target, err = value.stringValue()
			case *[]xmlrpcValue:
				*target, err = value.arrayValues()
			}
		}
		if err != nil {
			return fmt.Errorf("rtapi: parse %s: %w", calls[i].method, err)
		}
	}
	return nil
}

// BatchError is the error of a call that changes torrents, such as Stop or
// SetLabel, when it did not succeed for every one it was given. It names
// those it did not succeed for; rTorrent changed the rest.
type BatchError struct {
	// Err is the error of the request that failed, or else of the first
	// torrent rTorrent refused to change. errors.Is and errors.As examine it.
	Err error
	// Failed holds why rTorrent refused to change each torrent it refused, by
	// info-hash.
	Failed map[string]error
	// Unconfirmed are the info-hashes of torrents rTorrent did not answer
	// about, because a request failed. It may have changed some of them.
	Unconfirmed []string
}

func (e *BatchError) Error() string {
	if len(e.Unconfirmed) == 0 && len(e.Failed) > 1 {
		return fmt.Sprintf("%v (and %d more torrents)", e.Err, len(e.Failed)-1)
	}
	return e.Err.Error()
}

func (e *BatchError) Unwrap() error { return e.Err }

// change makes calls on each of ts, with its hash before their params, and
// returns a *BatchError unless rTorrent acknowledged the last of them for every
// torrent. Those before the last make way for it, and may fail.
func (r *Rtorrent) change(ctx context.Context, ts []*Torrent, calls ...methodCall) error {
	hashes, err := torrentHashes(ts)
	if err != nil || len(hashes) == 0 {
		return err
	}
	all := make([]methodCall, 0, len(hashes)*len(calls))
	for _, hash := range hashes {
		for _, call := range calls {
			params := append([]xmlrpcValue{newStringValue(hash)}, call.params...)
			all = append(all, methodCall{call.method, params})
		}
	}
	answers, err := r.multicall(ctx, all)
	answered := len(answers) / len(calls)
	batch := &BatchError{Err: err, Failed: make(map[string]error), Unconfirmed: hashes[answered:]}
	for i, hash := range hashes[:answered] {
		err := answers[(i+1)*len(calls)-1].err
		if err == nil {
			continue
		}
		batch.Failed[hash] = err
		if batch.Err == nil {
			batch.Err = err
		}
	}
	if batch.Err == nil {
		return nil
	}
	batch.Err = fmt.Errorf("rtapi: %s: %w", calls[len(calls)-1].method, batch.Err)
	return batch
}
