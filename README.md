# rtapi

`rtapi` is a small Go client for rTorrent's XML-RPC interface over SCGI. It is
the library used by [rtelegram](https://github.com/pyed/rtelegram).

## Requirements

- Go 1.26 or newer.
- rTorrent built with XML-RPC support. rtapi is tested with 0.9.8, 0.16.12, and
  the newest. Of 0.16, run 0.16.19 or newer: up to 0.16.12 it can freeze when a
  tracker answers, until it is restarted, and up to 0.16.18 crash when a torrent
  is erased while it runs.
- A local SCGI endpoint such as a protected Unix socket or
  `scgi_port = 127.0.0.1:5000`.

The rTorrent RPC endpoint has no authentication and exposes powerful methods.
Prefer a permission-protected Unix socket. Never expose SCGI directly to an
untrusted network; see rTorrent's
[official XML-RPC security guidance](https://github.com/rakshasa/rtorrent-doc/blob/master/RPC-Setup-XMLRPC.md).

## Install

```sh
go get github.com/pyed/rtapi@latest
```

## Example

```go
package main

import (
	"fmt"
	"log"

	"github.com/pyed/rtapi"
)

func main() {
	rt, err := rtapi.NewRtorrent("/run/user/1000/rtorrent.sock")
	if err != nil {
		log.Fatal(err)
	}

	torrents, err := rt.Torrents()
	if err != nil {
		log.Fatal(err)
	}
	for _, torrent := range torrents {
		fmt.Printf("%s: %d/%d bytes\n", torrent.Name, torrent.Completed, torrent.Size)
	}
}
```

TCP addresses such as `127.0.0.1:5000` are also accepted, with or without
`scgi://` before them, as are `http://` and
`https://` XML-RPC URLs for rTorrent behind a web server, such as
`https://user:password@seedbox.example/RPC2`. Credentials in the URL are sent
with HTTP basic authentication and kept out of error messages; requests use
`Rtorrent.HTTPClient` when it is set, as for a proxy or a certificate
authority of one's own, and `http.DefaultClient`, which honors `HTTPS_PROXY`,
otherwise. Basic authentication over plain `http://` sends the password
readably; use `https://` beyond the local machine.

`NewRtorrent` asks rTorrent for its version, so it fails while rTorrent is
down. `NewClient` asks nothing, for programs that may start before rTorrent;
`GetVersion` asks for the version later. An address that is neither a URL nor
`host:port` is a socket path, whether or not the socket exists yet.

Every method has a `...Context` variant, such as `TorrentsContext`, and
`NewRtorrentContext`. Cancelling the context interrupts the request.
Cancellations and timeouts match `context.Canceled` and
`context.DeadlineExceeded` with `errors.Is`. Every SCGI request is
bounded by `rtapi.DefaultTimeout` (30 seconds) unless `Rtorrent.Timeout` is set.
Responses default to a 16 MiB safety bound; set `Rtorrent.MaxResponseSize` when
a legitimately large library needs more. Transport errors, malformed responses,
and XML-RPC faults are returned to the caller; `errors.As` can inspect an
`*rtapi.XMLRPCFault`, or the `*rtapi.HTTPError` of a web server that answers for
rTorrent, as when the credentials are wrong or rTorrent is down. Errors of
requests that got no answer, or only a part of one, match `rtapi.ErrNoAnswer`
with `errors.Is`: rTorrent may have done what they asked.

Calls that change torrents, such as `Stop`, `SetLabel`, and `DeleteMetadata`,
take any number of them, and try every one. When some fail, the error is a
`*rtapi.BatchError`, whose `Failed` holds why rTorrent refused each torrent it
refused, and whose `Unconfirmed` lists those it did not answer about because a
request failed. Calls on thousands of torrents go out as several requests, to
stay within the 512 KiB rTorrent accepts by default.

## API notes

- Transfer fields (`Size`, `Completed`, `Left`, `UpTotal`, and `DownTotal`)
  contain exact byte counts.
- `Left` is what is still to be downloaded, without the files that are set to
  be skipped, and `ETA` how long that takes. `Partial` is set for a torrent
  that has every file it was told to download while others are skipped;
  rTorrent keeps calling such a torrent leeching.
- `Path` (`d.base_path`) is empty until rTorrent opens a torrent. `Directory`
  and `MultiFile` are always reported: `Directory` is the data directory of a
  multi-file torrent, or the directory containing a single-file torrent's file.
- `SpeedsWithError` returns the current transfer rates.
- `DownloadRaw` loads torrent bytes directly, avoiding credential-bearing
  intermediary URLs. `DownloadWithOptions` remains available for URL loading.
  Set `DotTorrentWithOptions.Stopped` to load a torrent without starting it. An
  empty `Dir` or `Label` leaves rTorrent's default. rTorrent parses them as
  command arguments and runs one that starts with `$` as a command, so loads
  refuse such values, and those with control characters or invalid UTF-8,
  with `ErrCommandArgument`. URL loads use rTorrent's verbose load commands,
  so rTorrent logs why a link failed to load.
- A `.torrent` file over some 380 KB is more than rTorrent accepts in a request
  by default, and `DownloadRaw` fails with `ErrRequestTooLarge`.
  `SetRequestLimit` raises the limit until rTorrent restarts. Before 0.10,
  rTorrent takes at most 2 MiB, some 1.5 MB of `.torrent` file, whatever the
  limit.
- `Torrents` lists every torrent, with everything about it. rTorrent answers on
  the thread that moves its data, so with thousands of torrents, ask for less
  wherever less will do. `List` returns what its `ListOptions` say: `Fields`
  names the parts of each torrent to ask for, such as
  `rtapi.FieldName | rtapi.FieldState`, and `Where` has rTorrent choose the
  torrents: those with a message (`HasMessage`), that may be in the state
  `Error` (`MayHaveError`), that download (`IsDownloading`), upload or download
  right now (`IsTransferring`), have their data checked (`IsChecking`), run or
  not (`IsActive`, `IsInactive`), or finished lately (`FinishedSince`).
  rTorrent 0.9.6 cannot choose, so there `List` asks for every torrent and
  chooses itself.
- `List` leaves out the trackers unless `ListOptions.Trackers` is set, and
  `Trackers` fills them in later for the torrents that need them.
- `Count` says how many torrents there are, and `Hashes` which. `Transfers`
  lists how much of each torrent's data has been uploaded and downloaded.
  Those counts leave out the protocol messages exchanged with peers, which
  rTorrent's global totals (`Stats`) include; a seeding library alone receives
  hundreds of megabytes of those a day.
- `GetTorrent` asks for one torrent rather than listing them all, and
  `GetTorrents` for several. They add how many peers a torrent is connected to
  (`Peers`), and how many of those have all of it (`Seeds`).
- Errors of calls on a torrent rTorrent does not have, such as one removed
  since it was listed, match `ErrNotFound` with `errors.Is`; timeouts and
  other faults do not.
- `Torrent.Finished` is when a torrent completed and `Torrent.Started` when it
  first started, in Unix seconds, or 0 until then; rTorrent keeps both across
  restarts. `Torrent.Age` is when rTorrent loaded the torrent, which it does
  again for every torrent each time it starts, so `Started` is the better
  guide to when a torrent was added. `Torrent.Added` is `Started`, or `Age`
  for a torrent that never started, and `ByAdded` sorts by it; `ByAge`
  orders torrents by the time they were loaded. `LoadDates` asks for just
  that time for the hashes you give it.
- `Torrent.State` is `Error` for a torrent that runs and has a `Message`, as
  when its tracker does not answer, and for one that rTorrent stopped because
  its disk filled up or data it had is gone. `Torrent.Active` says whether
  rTorrent runs it.
- rTorrent ignores being told to start a torrent it has down as started, though
  that can be paused, or closed for want of disk space. `Start` stops those
  first, so it starts them too.
- rTorrent makes only the last folder of a torrent's directory. With more of it
  missing, the torrent does not start, and rTorrent does not say why: it is
  `Stopped`, with `Started` still 0. `MakeDirectory` makes the folders, and
  `Start` then starts it.
- `MoveData` moves the data of a torrent, or of several that share it, to
  another folder on rTorrent's machine, where rTorrent goes on with it. It
  stops the torrent and has its trackers told, as `DeleteMetadata` does, and
  then renames its data and starts it again within one request. When any of that
  fails, everything is where it was. Data is never copied or overwritten, so
  both folders have to be on one file system.
- `Metainfo` returns the `.torrent` file that rTorrent keeps of a torrent in its
  session directory, magnet links included once they have their metadata. It
  holds what rTorrent has no command for, such as the hashes of the pieces.
- `Torrent.TrackerCount` is how many trackers a torrent lists. `Message` is
  what the last tracker to answer said, which need not be the first.
  `Tracker` is the address of the first tracker that is enabled. Of an address
  that does not parse, it keeps the scheme and host, so that one malformed
  tracker does not hide a library. `GetTorrent` also says how that tracker
  answers (`MainTracker`), `GetTrackers` does for all trackers of a torrent, and
  `AllTrackers` lists the addresses of every torrent's.
- `ReplaceTrackers` gives trackers other addresses, as when one moved to another
  domain, or gave its user another passkey. rTorrent has no command for that, so
  it adds the new address, disables the old one, and changes the `.torrent` files
  in rTorrent's session directory, where the new one would otherwise be missing
  after rTorrent has restarted twice. Until it restarts, the old address is
  listed, disabled, and `d.save_full_session` would write it back. Leave
  the full save to rTorrent on load. A second one may still be waiting to
  run when you change the tracker.
- `Announce` has torrents announce themselves to their trackers now rather than
  when they are next due, as after a tracker was down.
- `Torrent.Label` is `d.custom1`, where ruTorrent keeps its label, and
  `SetLabel` sets it. ruTorrent stores labels percent-encoded, as
  JavaScript's `encodeURIComponent` writes them, and decodes them to show
  them; rtapi passes labels through as they are.
- `Files` lists a torrent's files, and `SetFilePriorities` skips or prioritizes
  them by index (`FileSkip`, `FileNormal`, `FileHigh`).
- `Stats` has rTorrent's totals and settings: among them its process ID, the
  directory where it keeps its torrents across restarts (`Session`), and what
  its clock says (`Time`), which torrents' times are by.
- `GlobalLimits` and `SetGlobalLimits` read and set the global download and
  upload rate limits, in bytes per second; zero means unlimited.
- `FreeDiskSpace` reports the free space on the filesystem holding a torrent,
  and `FreeDiskSpaces` that of several torrents in one request. rTorrent
  knows where that is only for torrents it has opened, such as active ones,
  and reports 0 for the rest.
- `Connections` counts peer connections in one request: those peers opened
  to rTorrent, which they can only do when its port is reachable, and those
  rTorrent opened.
- `Torrents.Sort` takes an explicit `rtapi.Sorting` value. Sorting is stable
  and compares names case-insensitively.
- `DeleteMetadata` erases torrents from rTorrent and checks that rTorrent
  acknowledged every one. It stops them first, and gives rTorrent up to 5
  seconds to tell their trackers: that is how those learn what was uploaded
  since the last announcement, which rTorrent 0.16 otherwise drops.
- rtapi never deletes data: the data belongs to the rTorrent host, so an
  application that offers it must enforce its own containment policy there.

## Versions

From v1.0.0, rtapi follows semantic versioning: v1 releases add to the API but
do not break it.

v1.1.0 adds `List`, `Trackers`, and `Hashes`, and decodes responses several
times faster with a fraction of the memory, which matters for libraries of
thousands of torrents. If rTorrent drops `d.multicall2`, as it plans to,
listing switches to `d.multicall`.

v1.2.0 adds `Torrent.Started`, and v1.3.0 adds `Transfers`, `Stats.PID`
(rTorrent's process ID, which a container can reuse after a restart),
`Torrent.Private`, `SetLabel`, `FreeDiskSpaces`, and `Connections`.

v1.4.0 refuses a load's `Dir` or `Label` that rTorrent would run as a command
(`ErrCommandArgument`), and adds `ErrNotFound`, `NewClient` and `GetVersion`,
`Rtorrent.HTTPClient`, `Torrent.Added` with `ByAdded` sorting, and
`Torrent.TrackerCount`. Socket paths count as sockets before the socket
exists.

v1.5.0 makes calls on more than 2,000 torrents work with rTorrent's default
request limit, and lists with malformed tracker addresses. `ErrNotFound` works
with rTorrent 0.10 and later, too, which word that fault differently, and a
torrent without a tracker no longer makes `GetTorrent`, `Torrents`, and
`Trackers` fail. `Start` also starts torrents that are paused, that rTorrent
closed, or that failed to start before, and torrents rTorrent stopped for an
error are in the state `Error`. `Files` knows that a finished torrent's files
are complete before rTorrent has opened it. It adds `BatchError`, `HTTPError`,
`ErrNoAnswer`, `ErrRequestTooLarge` and `SetRequestLimit`, `Announce`,
`MakeDirectory`, `MoveData`, `Metainfo`, `GetTrackers`, `AllTrackers`, and
`ReplaceTrackers`, `ListOptions.Fields` and `ListOptions.Where`, `Count`,
`GetTorrents`, `LoadDates`, `Transfer.Started`, `Stats.Session` and `Stats.Time`, and
`Torrent`'s `Active`, `DownTotal`, `Left`, `MainTracker`, `Partial`, `Peers`,
and `Seeds`. `ETA` no longer counts skipped files, and `Tracker` skips trackers
that are disabled. Lists use less than half the memory, and the trackers of a
large library come in one request that takes rTorrent a fraction of the time.
`scgi://` and `unix://` addresses work.

Upgrading from v0:

- `Speeds` is gone; use `SpeedsWithError` or `SpeedsContext`, which report
  failures instead of returning zero.
- `Delete` and `ErrUnsafeDataDelete` are gone; use `DeleteMetadata`.
- The process-global `CurrentSorting` variable is gone; pass an
  `rtapi.Sorting` to `Torrents.Sort`.

## Development

```sh
go test ./...
go vet ./...
go build ./...
```
