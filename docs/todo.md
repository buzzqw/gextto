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
features). 10 + 17 + 14 + 8 = 49 items.

## Now

- **Gextto — cache stampede and unbounded manual searches**: after a configuration change several callers reload it at once, health checks queue without rechecking the cache, and per-episode searches start one goroutine per key with the daemon's context. Gate: singleflight on the reloads and a bounded search scheduler tied to the request context.
- **Subtitles — CDN downloads and proxy/VPN** *(decision)*: the public transport used for provider download links deliberately ignores the configured proxy and outgoing interface so the destination address can be checked at dial time; an installation that requires a proxy or VPN therefore fetches those files directly. Gate: decide whether to keep the direct, address-checked path and document it, or validate the destination through the proxy without losing the private-address guard.
- **qBittorrent-compatible API — per-torrent limit `0`** *(verify, no code)*: the compatible API maps `0` to "inherit the global limit", which an audit called a bug; in qBittorrent a per-torrent `0` means no limit of its own while the global one still applies, which is what gx-torrent does now, and the audit's fix would bypass the global limit. Gate: check the behaviour against a real qBittorrent and close the item.
- **Docs — gx-core screenshots after the merge**: the manuals describe the single acquisition page, but the Series & movies screenshots still show the old state labels and the rules tab on the RSS page. Gate: regenerate `docs/screenshots/gx-core/{it,en}` from a running standalone daemon.
- **Gextto UI — focus and clicks lost across some HTMX swaps**: the torrent list restores focus by id per swap target, but polling still replaces whole panels (integrity, maintenance, update, jobs) where a click can land on a detached node. Gate: give those controls stable ids too, or update only the changed cell contents.
- **Gextto UI — search filters still reload the page**: the notification filter and the bulk eD2k add still use a full redirect, so a keyboard user starts again from the top. Gate: convert those endpoints to in-place HTMX swaps or restore focus from the URL.
- **qBittorrent-compatible API — name sort allocates per comparison**: `qbitSortTorrents` calls `strings.ToLower` on both names inside the comparator, so a sort allocates O(n log n) strings. Gate: fold the names once per row and sort on the cached key.
- **gx-torrent daemon — settings parsed on every use**: `indexers()`, `feeds()` and `rules()` decode the same JSON from settings on every call, including once per title in a wanted cycle. Gate: cache the parsed structures against a settings revision.
- **gx-torrent daemon — torrent history eviction scans all books**: after 2000 torrents with events, each new torrent's first event walks the whole map under the lock to find the oldest. Gate: keep a FIFO of least-recently-touched keys.
- **DHT — routing-table expvar entries never removed**: `reachableNodes` gets a new entry per node id, including ids regenerated after a restart or changed by BEP 42 adoption. Gate: update the existing value and delete ids that are no longer current when the table is persisted.

## Measure

- **Gextto — a long import copy stops the seed policy**: the completion handler copies the files synchronously inside the event worker's tick, so on a slow destination (an NFS library, tens of minutes for a pack) no tick reaches `EnforceSeedPolicy` and a torrent keeps seeding past its ratio and time limits. Gate: reproduce with a throttled destination, measure the time the tick is blocked, then move the copy off the worker loop without letting the seed policy act before the completion event is archived.
- **Gextto — library materialised for counts**: the Series and Movies pages and the automatic subtitle pass call `AllSeriesEpisodes`, which builds the whole library, to compute a few counts or a short target list; the movie page also matches every monitored film against every copy. Gate: aggregate SQL queries and a title index, measured on 50k episodes.
- **Gextto — matching and parsing done twice per cycle**: `RecordSeenBatch` scores every release against every title, the cycle then matches the candidates again, and gap filling parses the same listings once per episode. Gate: carry match and score on the release and group gaps by season, with a count of `ParseQuality` calls per cycle.
- **Gextto — archive and MediaInfo reads before the limit**: `MediaInfoBackfillTargets` loads every missing row before applying its limit, content filters with an empty query scan the whole archive, `BrowsePage` parses every row. Gate: paginated queries and a light list DTO, measured on 100k archive rows.
- **Gextto — single series and calendar doing global work**: `EpisodesForSeries` decodes every active torrent and filters in Go, and the ICS calendar holds its cache lock across network calls. Gate: per-series SQL predicates and a calendar built outside the lock.
- **Gextto — logger and acquisition history writes**: the logger holds its lock across the disk write and every acquisition event is its own SQLite transaction. Gate: a blocking-writer test and batched event commits.
- **Benchmark — refresh the whole client table**: the other clients' images, the kernel and Docker have moved on since the published full round, so a round of gx-torrent alone can no longer replace its rows in `docs/measurements.md`. Gate: a quiet night with the media server's library scan out of the small hours, a full round of every client, and every table replaced.
- **Persistence — transactions**: replace the remaining whole-library read-modify-write paths with patch transactions or revisions. Gate: concurrent save tests beyond the series/movie endpoints.
- **gx-torrent daemon — bulk actions save and rebuild once per torrent**: `applyQbitTorrentAction` and `handleUIBulk` call `withTorrent` for each hash, and each call writes state and republishes all views; a "pause all" is quadratic in the number of torrents. Gate: measure at the realistic 100-torrent size, then apply one patch and publish once per batch if it is felt.
- **gx-torrent daemon — view slice copied for every read**: `snapshotViews` copies the whole published list, and `handleGetTorrent` copies it to return one row. Gate: measure allocation at 100 torrents before moving to a generation-based immutable slice.
- **gx-torrent daemon — stats read holds the daemon lock across subsystems**: `d.stats()` calls the mapper, LSD, memory probe, session stats, DHT view and tracker snapshot with `d.mu` held on every qBittorrent poll. Gate: publish a snapshot from the tick and read that instead.
- **gx-core — verification HAVE fan-out can overflow the peer writer**: after a large recheck the engine queues one HAVE per verified piece for every connected peer, past the writer's 16384-message bound. Gate: reproduce with peers attached during a 100k-piece verification, then skip already-known pieces and pace the rest.
- **DHT — find_node replies repeat contacts**: `replyFindNode` tops up with an unfiltered lookup that includes the contacts it just returned, wasting bandwidth and crowding out useful nodes. Gate: deduplicate by id and address in the top-up.
- **DHT — contact recency scans query maps**: `wasContactedRecently` walks pending and past queries for every node of a routing lookup. Gate: a per-node map of last contact by infohash, bounded with the existing query history.
- **gx-core — one short-lived goroutine per piece write**: a full-speed download starts about a thousand writers a second, each posting one result to the run loop. Gate: measure against a bounded worker pool before changing the write pipeline.
- **gx-core — one IPv6 host can fill many peer slots**: connections are limited per address, but a single IPv6 host owns a whole /64 and can show up under many addresses of it, each taking a slot of the torrent. Gate: count connected peers per /64 on the live daemon over a day; if one prefix ever holds more than one slot, limit to one connection per /64 per torrent (address-based bans stay per address).
- **gx-core — banned-address strings allocated per candidate**: `filterBannedIPs` and `nextDialAddress` render each address to a string for map lookups. Gate: key the ban sets by a comparable address value and measure on a large announce batch.

## Plan

- **gx-core — peer id suffix of the client identities** *(decision)*: with a client identity other than gx-core the peer id carries that client's prefix followed by 12 random bytes, while qBittorrent and Transmission fill the rest with printable characters (Transmission also with a check digit), so a tracker that inspects the whole id can tell the identity apart. Gate: decide whether each identity should also reproduce its client's suffix shape.
- **TUI — selection and maintenance errors**: a refresh can move the selection after an HTTP/eD2k row is inserted, and a backup error is cleared by the next successful maintenance call. Gate: keep the selection by identity and record errors per endpoint.
- **Quality profiles — movie and series scope** *(decision)*: the same profile serves both libraries and the request-manager picker cannot filter by type. Gate: decide whether to add a `kind` field (movie/series/both, default both) and filter the pickers.
- **Quality profiles — linked titles** *(decision)*: a profile is copied into a title at save time and titles do not store its id, so editing a profile never reaches existing titles. Gate: decide whether to keep copy-only semantics or add a "re-apply to linked titles" action with a preview of the affected titles.
- **qBittorrent-compatible API — rules** *(decision)*: the native page keeps rules only as an advanced fallback, but `/api/v2/rss/rules/*` still exposes them to external clients, and the one-time migration switches stored rules off for those clients too. Gate: decide whether external clients still need that surface or the API should report no rules and the compatibility note in `gx-core.md` be updated.
- **Gextto UI — traffic history beyond 30 minutes**: the Dashboard chart and the sidebar bars only know the last 30 minutes, kept in memory, so the 24 h, 7 days and 30 days views of the new Dashboard are missing. Gate: an hourly aggregate of the rate samples saved on disk, with a bounded size, then the period switch on the chart.
- **Gextto UI — the other pages in the new frame**: the frame and the Dashboard moved to the new layout, the other pages still use the old panels (Scarico, Serie TV and Film, Configurazione, Salute, Log). Gate: one page at a time, starting from Scarico, with the same tiles, rows with a poster thumbnail and summary figures at the top.
- **Gextto UI — status colours and progress bars**: `--ok` still equals `--accent` in all four themes and three different progress bar grammars remain between Gextto and the daemon. Gate: an accessibility check of the new hues in every theme before separating the success colour from the selection colour.
- **Gextto UI — accessibility beyond the automatic guards**: sorted headers, row checkboxes, placeholder posters and the detail tabs are labelled correctly, but axe still skips several pages and `docs/ACCESSIBILITY.md` asks for a manual screen-reader pass. Gate: an accessibility round with axe extended to the skipped pages and a keyboard/screen-reader check of the pages the suite does not visit.
- **Gextto UI — navigation that loses the place**: row actions and the Guided/Expert switch reload the whole page, and the settings search only changes the hash, so a refresh returns to the old section. Gate: decide how many routes to convert to in-place swaps, keeping the in-app unsaved-changes message.
- **Gextto UI — operational state that is easy to misread**: starting a cycle only shows a toast that expires, and the two log viewers refresh differently. Gate: the operator picks which of the two remaining indicators to land first.
- **gx-torrent daemon — inspect and scrape block the request**: the peers tab does a settings read, a lock and a GeoIP lookup per peer, and a scrape holds the HTTP handler for up to 30 seconds. Gate: resolve the GeoIP source once per request and put scrapes behind a bounded worker with a short timeout.
- **gx-torrent daemon — torrent creation is synchronous**: the REST handler hashes the whole path inline while the compatible API already uses a bounded worker. Gate: route both through the same worker and measure a large folder.
- **gx-torrent daemon — wanted page rescans sessions per title**: the page compiles a regex per call, copies every view and copies both ledger maps for each title, and the poll repeats it. Gate: build one name-to-episode index per cycle and query the ledger by key.

## Later

- **Persistence — resume journal evolution**: associate layout generation and checksums with persisted piece state, and rehash selectively after unclean shutdown or sync failure. Gate: crash-consistency and resume-performance tests.
- **Lifecycle — supervision and transactions**: consolidate task/process supervision and repository transactions behind explicit unit-of-work and shutdown phases. Gate: lifecycle tests covering HTTP, jobs, watchdog, crossnet and managed processes.
- **Release — provenance**: publish signed, immutable build-once artifacts and promote the same verified bytes to stable; the dependency report and the reproducibility recipe are already in place. Gate: signature verification and promotion tests.
- **Queue — deadlines and preemption**: per-title high/normal/low priority is available; the remaining work is a finish-by time, preemption of lower-priority work when a deadline is at risk and protection of active streaming. Gate: scheduler tests for preemption, starvation and deadline safety.
- **Upgrades — season budget and pack preference**: per-series auto/singles/wait-for-pack strategies are available; the remaining work is to cap episode-by-episode upgrade cost, prefer a full-season replacement when enough episodes would change, and accept a partial pack only when it covers every known gap. Gate: a coverage model shared by approval, inspection, staging and upgrade preview.
- **Movies — editions**: model director's cuts, extended editions and different-language cuts as distinct versions of the same movie instead of forcing them into one upgrade ladder. Gate: metadata and database migration, library naming rules and a decision on whether to keep multiple editions side by side.
- **gx-core — block prefill removes from a slice by shifting**: `Prefill` searches and shifts the remaining-block slice for every reused block. Gate: measure on a piece with many prefilled blocks before indexing it.
- **gx-torrent daemon — immutable views and per-rid diffs**: copy-on-write publication and diffs for the qBittorrent sync snapshot, replacing the copied view slice and the retained full maps. Gate: a measured need at the product's realistic size, not at thousands of torrents.
