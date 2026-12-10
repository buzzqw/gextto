# Open items

The maintained list of work that is not done, in the order it should be done.
Each item names the area, the problem observed and the gate that unblocks it.
When an item lands it leaves this file; when a new one is accepted it is added
here. There is no history and no design essay: the state of the product is in
[`gx-torrent.md`](gx-torrent.md), [`gx-core.md`](gx-core.md) and the manuals, the
numbers in [`measurements.md`](measurements.md).

**Rule.** Only real work: an item names a problem that was observed (a bug, a
measurement, a request) and the work that solves it. An idea waiting for a
condition that nobody has seen is speculation and does not belong here. An
accepted idea goes in the section that matches its value; a product choice still
open is marked *decision*. An idea must not stay only in the chat. Do not add a
diary: a sentence that would still be true after the item lands does not belong
here.

The four sections are the triage: **Now** (clear value, low cost), **Measure**
(clear value, but a number or a refactor comes first), **Plan** (medium value: a
product decision or a UX improvement), **Later** (foundations and large
features). 1 + 3 + 7 + 3 = 14 items.

## Now

- **IP filter — download the list only when it changed**: the standalone daemon (and Gextto's own `gxEnsureIPFilter`) fetches the whole list every refresh interval and re-parses every rule, even when the server's copy is the same; the engine's `BlocklistURL` reloader does the same. Gate: send `If-None-Match`/`If-Modified-Since` from the stored validators, treat `304` as "unchanged" (refresh the timestamp, keep the loaded rules), and accept a body without `Content-Length` under the existing size cap.

## Measure

- **Benchmark — refresh the whole client table**: the other clients' images, the kernel and Docker have moved on since the published full round, so a round of gx-torrent alone can no longer replace its rows in `docs/measurements.md`. Gate: a quiet night with the media server's library scan out of the small hours, a full round of every client, and every table replaced.
- **Persistence — transactions**: replace the remaining whole-library read-modify-write paths with patch transactions or revisions. Gate: concurrent save tests beyond the series/movie endpoints.
- **Storage — a mount that goes away while a torrent runs**: `storageGone` catches the drive that is missing at the start (the torrent is held and looks again every 30 s), not the mount point that disappears mid-download: with the data folder on a mount, the folder is still there and new files would land on the filesystem underneath. All files are opened at allocation, so the exposure is narrower than a client that opens them lazily, but a check is missing. Gate: compare the storage root's device with the one recorded when the torrent started (Unix; Windows has no such check), hold the torrent with the same `files missing` state, and prove it on a real mounted folder.

## Plan

- **Gextto UI — the other pages in the new frame**: the frame and the Dashboard moved to the new layout, the other pages still use the old panels (Scarico, Serie TV and Film, Configurazione, Salute, Log). Gate: one page at a time, starting from Scarico, with the same tiles, rows with a poster thumbnail and summary figures at the top.
- **Gextto UI — status colours and progress bars**: `--ok` still equals `--accent` in all four themes and three different progress bar grammars remain between Gextto and the daemon. Gate: an accessibility check of the new hues in every theme before separating the success colour from the selection colour.
- **Gextto UI — navigation that loses the place**: row actions and the Guided/Expert switch reload the whole page, and the settings search only changes the hash, so a refresh returns to the old section. Gate: decide how many routes to convert to in-place swaps, keeping the in-app unsaved-changes message.
- **Gextto UI — operational state that is easy to misread**: starting a cycle only shows a toast that expires, and the two log viewers refresh differently. Gate: the operator picks which of the two remaining indicators to land first.
- **gx-torrent standalone — a pre-download check of the payload** *(decision)*: Gextto already reads a torrent's file names before downloading it (`content_guard.go`, `content_inspector.go` for magnets) and refuses a program dressed as a video, quarantining the video; the standalone daemon downloads whatever it is given. Gate: decide whether a client that is meant to run on its own should carry its own check, with the same "hold, then let the person decide" shape instead of a silent removal.
- **gx-torrent — say where the peers come from, and show the port**: the detail page lists trackers but not whether the DHT, PEX or a local discovery are working for the torrent, and the peer list keeps the port glued to the address, so a port or a peer's download speed cannot be sorted or read at a glance. Gate: one row per source (working/disabled and how many peers it found) and a port column, both fed by data the engine already has.
- **Both UIs — a file name cannot lie about what it is**: a crafted torrent can put a right-to-left override or an invisible character in a file name, and `program.exe` shows as `exe.mgramorp` in the Files tab and the daemon page, where the torrent *name* alone is cleaned (`stringutil.Printable`). Gate: one display helper for both UIs that writes such characters out (the way the reasons list already does) and folds runs of spaces, applied on rendering and never to the path the engine acts on.

## Later

- **Upgrades — season budget and pack preference**: per-series auto/singles/wait-for-pack strategies are available; the remaining work is to cap episode-by-episode upgrade cost, prefer a full-season replacement when enough episodes would change, and accept a partial pack only when it covers every known gap. Gate: a coverage model shared by approval, inspection, staging and upgrade preview.
- **Movies — editions**: model director's cuts, extended editions and different-language cuts as distinct versions of the same movie instead of forcing them into one upgrade ladder. Gate: metadata and database migration, library naming rules and a decision on whether to keep multiple editions side by side.
- **gx-torrent — repository of its own** *(decision)*: gx-torrent lives inside a repository that presents itself as a media-acquisition tool, and the engine under `internal/` cannot be imported by other Go projects, so the standalone client is hard to find and to adopt. Gate: a review of the standalone interface for wording that only makes sense to its author; then a public repository with its own README and releases, mirrored from this one, and only if it draws users a real split of the module (engine as a public package, shared packages such as `rss`, `torznab` and `settings` moved or exported, Gextto pinning a gx-torrent version).
