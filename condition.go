package rtapi

import (
	"slices"
	"strconv"
	"strings"
)

// A Condition says which torrents List returns. rTorrent works it out itself,
// in a small part of the time it takes to describe a torrent, so asking for
// the few torrents that matter keeps it from its transfers far less than
// listing them all. For an rTorrent that cannot, before 0.9.7, List does it.
//
// The zero Condition holds for every torrent.
type Condition struct {
	// command is what rTorrent evaluates for each torrent: the condition
	// holds when it gives a number other than 0, or any text.
	command string
	// getters are the d.* getters it reads, and holds works it out from the
	// values they return, in the same way.
	getters []string
	holds   func(value func(getter string) *xmlrpcValue) bool
}

var (
	// HasMessage holds for torrents with a Message, such as what their tracker
	// said when it refused them.
	HasMessage = nonZero("d.message")
	// MayHaveError holds for every torrent whose State is Error, and for a few
	// others: a torrent that is stopped keeps what its tracker said last.
	MayHaveError = anyOf(HasMessage, nonZero("d.hashing_failed"))
	// IsDownloading holds for active torrents that lack some of what they are
	// to download, whatever their Message.
	IsDownloading = allOf(nonZero("d.wanted_chunks"), nonZero("d.is_active"))
	// IsTransferring holds for torrents that upload or download right now.
	IsTransferring = anyOf(nonZero("d.up.rate"), nonZero("d.down.rate"))
	// IsChecking holds for torrents whose data rTorrent checks, or is about to.
	IsChecking = nonZero("d.hashing")
	// IsActive holds for torrents that are started, and not waiting for their
	// data to be checked.
	IsActive = nonZero("d.is_active")
	// IsInactive holds for the others.
	IsInactive = zero("d.is_active")
)

// FinishedSince holds for torrents that finished at time, in Unix seconds, or
// later.
func FinishedSince(time uint64) Condition {
	if time == 0 {
		return Condition{}
	}
	return moreThan("d.timestamp.finished", time-1)
}

// anyOf holds for torrents that at least one of conditions holds for. rTorrent
// stops at the first that does, so the commonest goes first.
func anyOf(conditions ...Condition) Condition {
	return combine("or", conditions, func(value func(string) *xmlrpcValue) bool {
		return slices.ContainsFunc(conditions, func(c Condition) bool { return c.holds(value) })
	})
}

// allOf holds for torrents that every one of conditions holds for. rTorrent
// stops at the first that does not, so the rarest goes first.
func allOf(conditions ...Condition) Condition {
	return combine("and", conditions, func(value func(string) *xmlrpcValue) bool {
		return !slices.ContainsFunc(conditions, func(c Condition) bool { return !c.holds(value) })
	})
}

func combine(command string, conditions []Condition, holds func(func(string) *xmlrpcValue) bool) Condition {
	combined := Condition{holds: holds}
	commands := make([]string, len(conditions))
	for i, c := range conditions {
		commands[i] = c.command
		if strings.ContainsAny(c.command, `,"`) {
			commands[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(c.command) + `"`
		}
		combined.getters = append(combined.getters, c.getters...)
	}
	combined.command = command + "={" + strings.Join(commands, ",") + "}"
	return combined
}

// nonZero holds for torrents of which getter returns something: a number other
// than 0, or text.
func nonZero(getter string) Condition {
	return Condition{getter + "=", []string{getter}, func(value func(string) *xmlrpcValue) bool { return something(value(getter)) }}
}

// zero holds for the torrents that nonZero does not hold for.
func zero(getter string) Condition {
	return Condition{"not=$" + getter + "=", []string{getter}, func(value func(string) *xmlrpcValue) bool { return !something(value(getter)) }}
}

// moreThan holds for torrents of which getter returns a number over limit.
func moreThan(getter string, limit uint64) Condition {
	return Condition{"greater=" + getter + "=,value=" + strconv.FormatUint(limit, 10), []string{getter}, func(value func(string) *xmlrpcValue) bool {
		number, err := value(getter).uint64Value()
		return err == nil && number > limit
	}}
}

// something reports whether rTorrent takes a value for true.
func something(value *xmlrpcValue) bool {
	if number, err := value.int64Value(); err == nil {
		return number != 0
	}
	text, err := value.stringValue()
	return err == nil && text != ""
}

// always reports whether the condition holds for every torrent.
func (c Condition) always() bool {
	return c.command == ""
}
