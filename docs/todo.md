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
features). 0 + 2 + 8 + 3 = 13 items.

## Now

Nothing open: the last items landed.

## Measure

- **Benchmark — refresh the whole client table**: the other clients' images, the kernel and Docker have moved on since the published full round, so a round of gx-torrent alone can no longer replace its rows in `docs/measurements.md`. Gate: a quiet night with the media server's library scan out of the small hours, a full round of every client, and every table replaced.
- **Persistence — transactions**: replace the remaining whole-library read-modify-write paths with patch transactions or revisions. Gate: concurrent save tests beyond the series/movie endpoints.

## Plan

- **Quality profiles — movie and series scope** *(decision)*: the same profile serves both libraries and the request-manager picker cannot filter by type. Gate: decide whether to add a `kind` field (movie/series/both, default both) and filter the pickers.
- **Quality profiles — linked titles** *(decision)*: a profile is copied into a title at save time and titles do not store its id, so editing a profile never reaches existing titles. Gate: decide whether to keep copy-only semantics or add a "re-apply to linked titles" action with a preview of the affected titles.
- **qBittorrent-compatible API — rules** *(decision)*: the native page keeps rules only as an advanced fallback, but `/api/v2/rss/rules/*` still exposes them to external clients, and the one-time migration switches stored rules off for those clients too. Gate: decide whether external clients still need that surface or the API should report no rules and the compatibility note in `gx-core.md` be updated.
- **Gextto UI — the other pages in the new frame**: the frame and the Dashboard moved to the new layout, the other pages still use the old panels (Scarico, Serie TV and Film, Configurazione, Salute, Log). Gate: one page at a time, starting from Scarico, with the same tiles, rows with a poster thumbnail and summary figures at the top.
- **Gextto UI — status colours and progress bars**: `--ok` still equals `--accent` in all four themes and three different progress bar grammars remain between Gextto and the daemon. Gate: an accessibility check of the new hues in every theme before separating the success colour from the selection colour.
- **Gextto UI — accessibility beyond the automatic guards**: sorted headers, row checkboxes, placeholder posters and the detail tabs are labelled correctly, but axe still skips several pages and `docs/ACCESSIBILITY.md` asks for a manual screen-reader pass. Gate: an accessibility round with axe extended to the skipped pages and a keyboard/screen-reader check of the pages the suite does not visit.
- **Gextto UI — navigation that loses the place**: row actions and the Guided/Expert switch reload the whole page, and the settings search only changes the hash, so a refresh returns to the old section. Gate: decide how many routes to convert to in-place swaps, keeping the in-app unsaved-changes message.
- **Gextto UI — operational state that is easy to misread**: starting a cycle only shows a toast that expires, and the two log viewers refresh differently. Gate: the operator picks which of the two remaining indicators to land first.

## Later

- **Upgrades — season budget and pack preference**: per-series auto/singles/wait-for-pack strategies are available; the remaining work is to cap episode-by-episode upgrade cost, prefer a full-season replacement when enough episodes would change, and accept a partial pack only when it covers every known gap. Gate: a coverage model shared by approval, inspection, staging and upgrade preview.
- **Movies — editions**: model director's cuts, extended editions and different-language cuts as distinct versions of the same movie instead of forcing them into one upgrade ladder. Gate: metadata and database migration, library naming rules and a decision on whether to keep multiple editions side by side.
- **gx-torrent — repository of its own** *(decision)*: gx-torrent lives inside a repository that presents itself as a media-acquisition tool, and the engine under `internal/` cannot be imported by other Go projects, so the standalone client is hard to find and to adopt. Gate: a review of the standalone interface for wording that only makes sense to its author; then a public repository with its own README and releases, mirrored from this one, and only if it draws users a real split of the module (engine as a public package, shared packages such as `rss`, `torznab` and `settings` moved or exported, Gextto pinning a gx-torrent version).
