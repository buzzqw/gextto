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
features). 1 + 6 + 8 + 3 = 18 items.

## Now

- **Storage — the FAT32 4 GB limit before downloading**: a torrent with a file over 4 GiB on a FAT32 save path currently fails only at 4 GiB, with the data already downloaded; refuse it up front (or flag it in the pre-download check) with the reason. Gate: a filesystem-type helper shared by Linux and Windows and the daemon's pre-download check.

## Measure

- **Engine and daemon — session connection budget with many torrents**: the automatic cap raises the shared budget to the 15-connection floor for every torrent, so 233 seeding torrents are allowed about 3,500 connections against a 300 budget (the stall report behind Rookparcel #30 came from idle connections saturating a session limit). Gate: a measurement of CPU and peer count with many seeded torrents, then a decision on sharing below the floor and on freeing idle connections across torrents.
- **Engine — disk write pacing**: the write ring lets the network run ahead of a slow disk; on a memory card or USB stick a batched write paced to the measured disk rate (and fetching in order while the disk is the limit) would keep the transfer from stalling and dropping peers. Gate: a before/after measurement on a slow disk and a decision on whether the sequential switch belongs with it.
- **Benchmark — refresh the whole client table**: the other clients' images, the kernel and Docker have moved on since the published full round, so a round of gx-torrent alone can no longer replace its rows in `docs/measurements.md`. Gate: a quiet night with the media server's library scan out of the small hours, a full round of every client, and every table replaced.
- **Archive — DHT crawler as a source** *(decision)*: a crawl (BEP 51 samples, `get_peers` straight to the sampling node, peers geolocated, BEP 9 metadata read only from the first 16 KiB block) found about 850 Italian releases a day, but how many are not already in the Archive is unknown. Gate: a night-long crawl comparing its Italian finds with the Archive and with the episodes Wanted is missing; build it as an Archive source, marked less trusted, only if it finds what the feeds do not.
- **Missing search — cut the eD2k season wait**: one season query is slow because the series titles are searched one after another on both networks and an empty title waits the whole search timeout, so a multi-season search adds minutes even when eD2k has the files. Gate: a before/after timing with the current settings; stop at the first title that answers, end an empty server search after a short grace and cache recent eD2k season results so a repeated search does not re-query aMule.
- **Persistence — transactions**: replace the remaining whole-library read-modify-write paths with patch transactions or revisions. Gate: concurrent save tests beyond the series/movie endpoints.

## Plan

- **Engine, Gextto and gx-torrent — transfer cap** *(decision)*: stop transfers once a data allowance over the last 1-31 days or each month from a billing day is used up; uploads, downloads or both, a warning at 90 %, resume anyway, metered links/adapters and a daily history. Gate: decide whether Gextto needs it and that the cap lives in the engine so both share the accounting (headers included), then settings, UI and history.
- **Gextto UI — the other pages in the new frame**: the frame and the Dashboard moved to the new layout, the other pages still use the old panels (Scarico, Serie TV and Film, Configurazione, Salute, Log). Gate: one page at a time, starting from Scarico, with the same tiles, rows with a poster thumbnail and summary figures at the top.
- **Gextto UI — status colours and progress bars**: `--ok` still equals `--accent` in all four themes and three different progress bar grammars remain between Gextto and the daemon. Gate: an accessibility check of the new hues in every theme before separating the success colour from the selection colour.
- **Gextto UI — navigation that loses the place**: row actions and the Guided/Expert switch reload the whole page, and the settings search only changes the hash, so a refresh returns to the old section. Gate: decide how many routes to convert to in-place swaps, keeping the in-app unsaved-changes message.
- **Gextto UI — operational state that is easy to misread**: starting a cycle only shows a toast that expires, and the two log viewers refresh differently. Gate: the operator picks which of the two remaining indicators to land first.
- **Archive — file list and size on demand**: a row has no file list or size, so a fake (an `.exe` or a `.rar` in place of the video), a sample or a pack is visible only after queuing. Gate: fetch the metadata (BEP 9) through the engine when a row is opened in «Why not this one?» or queued by hand, and decide which checks it feeds.
- **Access — defaults for a trusted LAN** *(decision)*: login is off by default and, with the local bypass on, every private address has full privileges; the December 2026 audit added launch warnings and the Host allowlist but left the defaults unchanged. Gate: decide whether the first-start wizard should ask, and whether the bypass should become read-only.
- **Missing search — prewarm the slow search in the background**: while the operator is not searching, run the slow plane (eD2k and outside-profile copies) for monitored series with gaps and store the results, so «Search missing» shows them at once and only refreshes stale ones; start the slow job as soon as the archive and feed phase leaves a gap instead of waiting for the indexers, so the eD2k wait overlaps the online search. Gate: decide the background budget against the automatic cycle's searches and the result lifetime.

## Later

- **Upgrades — season budget and pack preference**: per-series auto/singles/wait-for-pack strategies are available; the remaining work is to cap episode-by-episode upgrade cost, prefer a full-season replacement when enough episodes would change, and accept a partial pack only when it covers every known gap. Gate: a coverage model shared by approval, inspection, staging and upgrade preview.
- **Movies — editions**: model director's cuts, extended editions and different-language cuts as distinct versions of the same movie instead of forcing them into one upgrade ladder. Gate: metadata and database migration, library naming rules and a decision on whether to keep multiple editions side by side.
- **gx-torrent — repository of its own** *(decision)*: gx-torrent lives inside a repository that presents itself as a media-acquisition tool, and the engine under `internal/` cannot be imported by other Go projects, so the standalone client is hard to find and to adopt. Gate: a review of the standalone interface for wording that only makes sense to its author; then a public repository with its own README and releases, mirrored from this one, and only if it draws users a real split of the module (engine as a public package, shared packages such as `rss`, `torznab` and `settings` moved or exported, Gextto pinning a gx-torrent version).
