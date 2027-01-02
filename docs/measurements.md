# Measurements

Only figures: gx-torrent against qBittorrent, Transmission, Deluge, rain and
anacrolix/torrent, then Gextto on its own, the build and test times, and the designs a number
closed. Each row says what was run, the machine and the command; a new round replaces the
row it measures. No history, no before-and-after.

## Short answer

Measured on a low-power mini PC (Intel N97), in Docker, with the same torrents and limits
for every client.

| Question | 1st | 2nd | 3rd | 4th | 5th | 6th | Why it matters |
|---|---|---|---|---|---|---|---|
| Fastest download with nothing in the way | **gx-torrent**, 354.5 MB/s | Deluge, 297.5 MB/s | qBittorrent, 265.5 MB/s | anacrolix, 220.5 MB/s | rain, 191.7 MB/s | Transmission, 29.6 MB/s | a fast disk and a fast peer |
| Download on a 100 Mbit/s line, 4 peers, TCP | anacrolix, 11.52 MB/s | **gx-torrent**, 11.15 MB/s | Deluge, 10.83 MB/s | qBittorrent, 10.57 MB/s | Transmission, 9.03 MB/s | rain, 6.79 MB/s | the common case at home |
| The same line, uTP only | Deluge, 11.69 MB/s | qBittorrent, 11.52 MB/s | **gx-torrent**, 11.17 MB/s | anacrolix, 10.63 MB/s | Transmission, 4.53 MB/s | rain, no uTP | peers that prefer uTP |
| Smallest peak own memory while downloading at full speed | anacrolix, 10.5 MiB | Transmission, 15.7 MiB | **gx-torrent**, 20.1 MiB | rain, 23.5 MiB | qBittorrent, 96.6 MiB | Deluge, 142.8 MiB | what the client cannot give back to the system |
| Smallest peak own memory while downloading on a 100 Mbit/s line | qBittorrent, 7.9 MiB | anacrolix, 12.3 MiB | Transmission, 13.9 MiB | rain, 27 MiB | **gx-torrent**, 28.2 MiB | Deluge, 39 MiB | the same, when the line is the limit |
| Fastest upload | **gx-torrent**, 286 MB/s | qBittorrent, 240 MB/s | Deluge, 238 MB/s | anacrolix, 194 MB/s | rain, 118 MB/s | Transmission, 16 MB/s | only matters above a gigabit link |
| Fastest recheck of 4 GiB | **gx-torrent**, 3.52 s | Transmission, 3.91 s | anacrolix, 3.99 s | Deluge, 4.63 s | qBittorrent, 5.78 s | rain, 10.19 s | after a move or a crash |
| Lowest CPU at rest, nothing loaded | rain, 0.01 % | Transmission, 0.04 % | **gx-torrent**, 0.05 % | qBittorrent, 0.05 % | anacrolix, 0.06 % | Deluge, 0.30 % | a machine that is always on |
| Lowest CPU at rest, 100 torrents | anacrolix, 0.06 % | qBittorrent, 0.06 % | Transmission, 0.11 % | **gx-torrent**, 0.15 % | Deluge, 0.36 % | rain, 2.56 % | the same, with a long list |
| Lightest with 100 torrents | Transmission, 12.5 MB RSS | rain, 23.8 MB RSS | anacrolix, 25.4 MB RSS | **gx-torrent**, 30.5 MB RSS | qBittorrent, 40.3 MB RSS | Deluge, 67.3 MB RSS | a long seeding list |

The order is the order of the medians: where the ranges of two clients overlap the positions
are a tie, and a gap of a few percent is inside the spread of the rounds. The detailed tables
below give the ranges. **gx-torrent** is in bold.

**Own memory** is the anonymous memory the client really holds, without the file pages that
RSS also counts; the 100-torrent row is the only one that uses RSS. The full-speed row is the
4 GiB download from one peer, the 100 Mbit/s row the 512 MiB download from four peers shaped
to that line.

In short: gx-torrent is first at full speed (354.5 MB/s against 297.5 for Deluge), on upload
(286 against 240 MB/s) and at a recheck (3.52 s against 3.91 for Transmission), and it holds
20.1 MiB of own memory against 96.6 and 142.8 for the two libtorrent clients. On the shaped
line over TCP anacrolix is 3 % ahead (11.52 against 11.15 MB/s, inside the spread) and
Transmission spends the least CPU per GiB of the four that reach the line (16.45 s against
19.54 for gx-torrent). anacrolix/torrent is the lightest at full speed (10.5 MiB) and, with
qBittorrent, the quietest with a hundred torrents (0.06 % of a core against 0.15 for gx-torrent).

## What is best for me

One line per need, with the client that answers it and why. Every figure behind these lines is
in this document.

| Your need | Pick | Why |
|---|---|---|
| A library, not a downloader: episodes, gaps, renames, upgrades, archive | **Gextto** | it decides what to fetch and where it goes; none of the other clients does |
| One torrent from a browser, on a NAS, a server or a phone, with a qBittorrent-style API | **gx-torrent, standalone** | the same engine with its own page and `/api/v2`, no library to configure |
| The fastest download over TCP | **gx-torrent**, then Deluge or qBittorrent | 354.5 MB/s against 297.5 and 265.5, with 20.1 MiB of own memory against 96.6 and 142.8 |
| A recheck of a 4 GiB file without a long wait | **gx-torrent** | 3.52 s, against 3.91–10.19 for the others |
| Seeding on a fast LAN (gigabit and above) | **gx-torrent**, qBittorrent or Deluge | 238–286 MB/s; gx-torrent is first at 286 and uses the least CPU per GiB of the three (2.14 s against 2.40–2.52) |
| A call or a game while something downloads | **Gextto**, Auto with latency source `both` | the guard leaves room for the other flow and stops taking more as soon as the router sees it |
| The smallest memory at full speed | anacrolix/torrent, 10.5 MiB against 15.7–142.8 | the lightest client when the disk is the limit, but its own engine is not a library manager |
| The quietest client at rest | rain, then Transmission | 0.01 % and 0.04 % of a core against 0.05–0.30; with a hundred torrents rain spends 2.56 % and anacrolix 0.06 % |
| Ratio farming, a seedbox, no library | qBittorrent or Deluge | Gextto is a library: it seeds with ratio, day and idle rules and has super-seeding, which *lowers* the upload by design, but the on-demand `share_mode` is not offered |
| Windows | **gx-torrent, standalone** | native service, amd64 and arm64; Gextto itself is Unix |

## Compared with qBittorrent, Transmission, Deluge, rain and anacrolix/torrent

### What was run

Every client runs in its own container with the same limits, against the same reference
peers, on an isolated network. Each table is the **median of three interleaved rounds**,
with the range in brackets where it matters. Every downloaded file was compared byte by
byte with the original. The whole round took 133 minutes, with one failed Deluge
run repeated.

**A quiet host is a condition of the measurement, not a detail.** Before every run the
harness requires the load outside the test to stay below one core and no ffmpeg to be
running on the host; a disturbed run is thrown away and repeated. On a disk-bound scenario
such as the full-speed download, ordinary desktop activity can depress a client's figure by
tens of percent — that is why the gx-torrent rows were repeated in isolation (below) instead
of being published from a busy window. Treat these rows as comparable under the harness's
quiet rule, not as absolute limits of the hardware. `scripts/nightly-benchmarks.sh` stops
the host services that generate that background load (gextto and indexarr as user services;
Jackett, Prowlarr, FlareSolverr, aMule, Watchtower and Jellyfin as Docker containers) before
a round and puts back exactly the ones that were running, even if the round fails. Browser
activity is not a service and still has to be kept quiet by the operator.

All six clients were re-run together on 29 November 2026 from commit
`8ecaea36`: qBittorrent moved to 5.3.0 from the Debian backports, rain to v2.5.2
and anacrolix/torrent to v1.63.0, so those rows belong to the new versions. The
gx-torrent binary is the same as in the previous round (built from `68150bd4`);
the commit only adds the new client pins. The host now runs kernel 7.3.4 and
Docker 29.10.1, against 7.1.13 and 29.9.3 in the earlier full round. The gx-torrent rows were
then re-measured on the same host in three clean rounds from commit `fd132ee1`, the memory
cycle: that binary keeps the same speed and lower memory, and its rows replace the ones from
the interleaved round, where the host was busier. The other clients' rows remain their pinned
builds.

| Client | Version | Engine |
|---|---|---|
| gx-torrent | commit `fd132ee1` | gx-core, pure Go |
| qBittorrent | 5.3.0 (Debian 13 backports) | libtorrent |
| Transmission | 3.00 (Debian 12) | its own, with libutp |
| Deluge | 2.2.0 (Debian 13) | libtorrent 2.0.11 |
| rain | v2.5.2 (`github.com/cenkalti/rain/v2`) | its own, pure Go |
| anacrolix/torrent | v1.63.0, driven by `scripts/compare/anacrolix` | its own, pure Go |

| Item | Value |
|---|---|
| Machine | Intel N97 (4 cores), 15 GiB RAM, Lexar NM620 NVMe, ext4, Debian 13, kernel 7.3.4, Docker 29.10.1 |
| Client under test | CPUs 2–3, 4 GiB of memory limit |
| Reference peers | qBittorrent on CPUs 0–1, 1.5 GiB each, plaintext |
| Network | Docker bridge with no outside access; a private tracker; no DHT, PEX, LSD, UPnP or NAT-PMP |
| Host | ffmpeg stopped, the host checked quiet (under 1 core) for 3 s before every run; a run with more than 1 core busy outside the test is thrown away and repeated, at most three times |

Two kinds of memory appear below. **Own memory** (anonymous) is what the client really
holds. **RSS** also counts file pages mapped from disk, which the system takes back whenever
it needs them; that is why libtorrent clients and anacrolix show gigabytes on a 4 GiB file
without any memory pressure.

### At rest

One client, no torrents, 30 s after a 10 s settle.

| Client | CPU (% of a core) | Own memory | RSS |
|---|---|---|---|
| rain | 0.01 | 4.4 MiB | 15.4 MiB |
| Transmission | 0.04 | 1.8 MiB | 11.1 MiB |
| gx-torrent | 0.05 | 9.5 MiB | 25.3 MiB |
| qBittorrent | 0.05 | 7.1 MiB | 34.9 MiB |
| anacrolix | 0.06 | 4.5 MiB | 18.7 MiB |
| Deluge | 0.30 | 38 MiB | 62.5 MiB |

### Download at full speed

A 4 GiB file from one reference peer over TCP, with no rate limit and a cold disk cache: the
ceiling of each client on this machine.

| Client | Speed | Time | CPU per GiB | Peak own memory | Peak RSS |
|---|---|---|---|---|---|
| **gx-torrent** | **354.5 MB/s** (353.42–356.15) | 12.12 s | 2.80 s | 20.1 MiB | 36.0 MiB |
| Deluge | 297.5 MB/s (287.54–298.17) | 14.44 s | 3.21 s | 142.8 MiB | 3,967 MiB |
| qBittorrent | 265.5 MB/s (180.74–285.29) | 16.18 s | 3.22 s | 96.6 MiB | 3,985 MiB |
| anacrolix | 220.5 MB/s (208.1–338.31) | 19.48 s | 3.20 s | 10.5 MiB | 3,977 MiB |
| rain | 191.7 MB/s (190.93–210.97) | 22.41 s | 4.57 s | 23.5 MiB | 35.1 MiB |
| Transmission | 29.6 MB/s (29.34–29.57) | 145.27 s | 3.45 s | 15.7 MiB | 25.6 MiB |

The gx-torrent row is from the memory cycle; the other rows are their pinned builds from the
interleaved round. Transmission 3.00 remains four to twelve times slower than the others
here; the number repeats in every round.

### Download on a 100 Mbit/s line

A 512 MiB file from four peers, each shaped to 25 Mbit/s and 40 ms: a line of 12.5 MB/s
before protocol overhead.

| Client | Speed | Time | CPU (% of a core) | CPU per GiB | Peak own memory | Peak RSS |
|---|---|---|---|---|---|---|
| anacrolix | 11.52 MB/s | 46.6 s | 28.35 % | 26.44 s | 12.3 MiB | 531 MiB |
| **gx-torrent** | 11.15 MB/s | 48.16 s | 20.28 % | 19.54 s | 28.2 MiB | 44.3 MiB |
| Deluge | 10.83 MB/s | 49.55 s | 25.48 % | 25.22 s | 39 MiB | 570 MiB |
| qBittorrent | 10.57 MB/s | 50.78 s | 25.98 % | 26.37 s | 7.9 MiB | 547 MiB |
| Transmission | 9.03 MB/s | 59.49 s | 13.63 % | 16.45 s | 13.9 MiB | 23.7 MiB |
| rain | 6.79 MB/s | 79.11 s | 13.29 % | 21.06 s | 27 MiB | 38.2 MiB |

The first four are within 3 % of each other. Transmission spends the least CPU per GiB of
the four that reach the line (16.45 s against 19.54 for gx-torrent); rain stays at 6.8 MB/s.

### The same line, uTP only

The same four peers with TCP blocked at the peer.

| Client | Speed | Time | CPU (% of a core) | CPU per GiB | Peak own memory | Peak RSS |
|---|---|---|---|---|---|---|
| Deluge | 11.69 MB/s | 45.92 s | 46.15 % | 42.09 s | 39.4 MiB | 575 MiB |
| qBittorrent | 11.52 MB/s | 46.6 s | 41.64 % | 38.63 s | 8.4 MiB | 547 MiB |
| **gx-torrent** | 11.17 MB/s | 48.07 s | 40.35 % | 38.79 s | 30.2 MiB | 45.9 MiB |
| anacrolix | 10.63 MB/s | 50.52 s | 55.57 % | 56.15 s | 10.4 MiB | 524 MiB |
| Transmission | 4.53 MB/s | 118.6 s | 10.3 % | 24.43 s | 10.6 MiB | 20.2 MiB |
| rain | no uTP | — | — | — | — | — |

rain has no uTP transport at all, so its row stays empty. Transmission is pinned to 3.00
because the 4.x releases get the peers from the tracker but never open a uTP connection.
The four that reach the line are within 9 % of each other; anacrolix pays about 1.5 times
the CPU per GiB of the others on this path.

### Recheck and upload

Both start from the same 4 GiB file with the disk cache dropped: first an explicit recheck,
then an upload to one unshaped reference peer.

| Client | Recheck | CPU | Upload speed | CPU per GiB | Peak own memory | Peak RSS |
|---|---|---|---|---|---|---|
| **gx-torrent** | 3.52 s (1,220 MB/s) | 2.99 s | 286.0 MB/s (285.07–289.8) | 2.14 s | 18.1 MiB | 34.3 MiB |
| Transmission | 3.91 s (1,097.4 MB/s) | 2.51 s | 16.0 MB/s | 5.29 s | 2.4 MiB | 26.8 MiB |
| anacrolix | 3.99 s (1,077.4 MB/s) | 2.44 s | 193.7 MB/s | 1.91 s | 9.7 MiB | 4,074 MiB |
| Deluge | 4.63 s (927.7 MB/s) | 3.54 s | 237.9 MB/s | 2.40 s | 38.5 MiB | 4,094 MiB |
| qBittorrent | 5.78 s (742.9 MB/s) | 3.36 s | 240.2 MB/s | 2.52 s | 7.5 MiB | 4,103 MiB |
| rain | 10.19 s (421.6 MB/s) | 3.61 s | 118.4 MB/s | 4.73 s | **682.6 MiB** | 694 MiB |

gx-torrent is still the fastest at the recheck (3.52 s against 3.91 for Transmission) and on
upload (286 MB/s against 240 for qBittorrent and 238 for Deluge), with the lowest CPU per GiB
of the three (2.14 s against 2.40–2.52). rain pays for its caches with 682.6 MiB of own
memory. Transmission 3.00 sends 4 GiB in about four and a half minutes.

### 100 torrents

A hundred torrents of 2 MiB each, with their files already in place: time to add them, time
until all are seeding, then 30 s at rest after a 10 s settle and the time to come back after
a restart.

| Client | Add | All seeding | Restart | CPU at rest | Own memory | RSS |
|---|---|---|---|---|---|---|
| anacrolix | 1.03 s | 1.04 s | **0.47 s** | 0.06 % | 10.2 MiB | 25.4 MiB |
| Transmission | 0.84 s | 11.66 s | 0.6 s | 0.11 % | 2.8 MiB | **12.5 MiB** |
| gx-torrent | 1.62 s | 3.16 s | 0.47 s | 0.15 % | 14.0 MiB | 30.5 MiB |
| Deluge | 2.78 s | 2.78 s | 1.01 s | 0.36 % | 42.2 MiB | 67.3 MiB |
| rain | 1.49 s | 2.38 s | 2.55 s | **2.56 %** | 12 MiB | 23.8 MiB |
| qBittorrent | 0.91 s | 100.86 s | 2.05 s | 0.06 % | 11.4 MiB | 40.3 MiB |

gx-torrent seeds the hundred torrents in 3.16 s, close to anacrolix's 1.04 s and far ahead of
qBittorrent's 100.86 s; qBittorrent 5.3.0 still takes a hundred seconds to verify them.
rain spends 2.56 % of a core at rest with these torrents, about seventeen times gx-torrent,
and takes 2.55 s to restart.

### A thousand torrents at rest

The same 2 MiB files, a thousand of them, all seeding, with the production 3 s
tick and a 30 s window after a 10 s settle (`GX_MEASURE=1
GX_MEASURE_TORRENTS=1000 GX_TEST_TICK=3s`). Across repeated runs on this shared
host the total settles between **0.96 % and 2.7 % of a core**, with 76–78 MiB of
heap and 2015–2016 goroutines; the previous code measured 2.19 % and 78.5 MiB.
The run-to-run spread is scheduler noise (the profile is dominated by
`selectgo`/`netpoll`, not by the daemon), but the code-level work is gone: a
dirty tick's state save falls from ~4.5 ms under `d.mu` to ~14 ns (the marshal
and write happen once per 10 s window), the tick no longer materialises the peer
slice to count seeds, and the disk guard scans the folders on one tick out of
five. The heap stays flat because these torrents have no peers;
per-connection buffers are what change there.

### Why the anacrolix row is so light

The library's row is a different trade, not a better engine: it holds almost nothing, and it
pays for that in CPU. A few choices explain the 10.5 MiB of own memory at full speed against
gx-torrent's 20.1, and the 0.06 % of a core at rest against 0.05 % for gx-torrent and 0.04 %
for Transmission:

- **Writes go into a file mapping.** `storage.NewFile` (`client.go`) serves the pieces through
  `storage/file-io-mmap.go`: a received block is copied into the shared mapping, with no
  staging buffer and no write cache. gx-core writes through a buffer taken from a pool, keeps
  a write cache (1 GiB target) and a read cache (256 MiB default, 8 MiB floor in the daemon).
  That is more memory; on this round gx-torrent uploads at 286 MB/s against 194, and uses less
  CPU per GiB on the uTP path (38.79 s against 56.15, and on the shaped TCP line: 19.54 s
  against 26.44).
- **No read cache.** An upload reads back from the mapping, so the client reserves nothing for
  it; the mapped pages show in RSS (about 4 GB on a 4 GiB file) and not in own memory.
- **One cap on unverified bytes.** `MaxUnverifiedBytes` (64 MiB, `config.go`) limits the data
  received and not yet hashed and written, for the whole client. gx-core bounds a piece and a
  torrent, not the total.
- **Small units.** 16 KiB chunks (`global.go`) and one buffer per request (`peerconn.go`),
  against the 128 KiB blocks of our read cache and 1–2 MiB pieces.
- **Fewer wakeups.** No statistics tick, no automatic speed probe, no DLNA, LSD or SSE
  keepalive; with a hundred torrents it uses 0.06 % of a core, as qBittorrent, against 0.15 %
  for gx-torrent.

What gx-core keeps in exchange: a faster recheck (3.52 s against 3.99), a comparable download
on the shaped line (11.15 against 11.52 MB/s), a similar own-memory footprint while seeding,
a much higher ceiling on a fast disk (354.5 against 220.5 MB/s) and an on-demand `share_mode`
that is not offered here.

### What these numbers do not say

- **No ranking on a real swarm.** These runs use few peers, no encryption from the peers and
  no discovery. Behaviour among hundreds of peers, choking included, is not measured here.
- **Settings are defaults**, with three exceptions the setup needs: discovery off everywhere,
  a fixed peer port, and Transmission's uTP off in the TCP scenarios (it otherwise waits on
  uTP against a TCP-only peer).
- **Transmission is 3.00 from Debian 12**, not the 4.1.0 beta of Debian 13: that beta receives
  the peers from the tracker but never opens a uTP connection to them, so its uTP row would
  stay empty. The pinned image is in `scripts/compare/Dockerfile`.
- **anacrolix/torrent is a library**, not a client: its row is the library with its own
  defaults, driven by the small HTTP front end in `scripts/compare/anacrolix` that adds,
  rechecks and reports the torrents. It has no page, no queue and no library.
- **Small differences are not results.** A gap inside the ranges above means nothing.
- **Deluge's web front end** runs in a separate container, so its CPU and memory are not
  counted.

## How to repeat the comparison

```bash
make measure-compare     # at most 150 minutes (--max-minutes); the machine must be otherwise idle
python3 scripts/compare/run.py report --tag <tag>
```

The rule is in [`AGENTS.md`](https://github.com/buzzqw/gextto/blob/main/AGENTS.md), *Build
and test*: same torrents (generated from a fixed formula, info hashes pinned in
`scripts/compare/run.py`), same pinned images (`scripts/compare/Dockerfile`), same limits,
quiet host, three interleaved rounds. `scripts/compare/nightly.sh` is the unattended version:
it waits for the machine to be quiet, smoke-tests the clients it does not trust yet, measures
HEAD in a temporary worktree when the checkout has uncommitted changes, writes the tables and
cleans up. `scripts/nightly-benchmarks.sh` runs the Go benchmarks too, and a round of
gx-torrent alone that replaces only its rows is `--compare-only --clients gx-torrent`. Both
wait for a host without an ffmpeg of another program and stop the round when it stays busy:
a run marked disturbed is not a figure, and waiting out the budget for it is a lost night.
`bench-all.sh` samples the host for the whole Go pass too: a pass measured while something
else was using the machine is marked in its raw file and does not replace `latest.txt`.
Results are written to `gextto-data/bench/compare.jsonl`. Changing the machine, a
version, a limit or a payload starts a new baseline: run every client again and replace every
table above.

## Gextto and gx-torrent on their own

Same N97 machine, outside Docker unless stated. Every figure is the latest round on this
machine.

### Footprint

| What | At rest | Under load |
|---|---|---|
| gx-torrent 1.1.331, live (DHT on, full IP filter, 3 seeds) | 0.3–0.5 % of a core, 28–30 MB RSS (16–18 MB anon) | 18–37 % of a core at 8.2–8.8 MB/s with 116–132 peers, 2.0–4.3 s of CPU per 100 MB |
| gx-torrent, 10 torrents to a NAS | | about 507 MB outside the two caches, 1.1 GB peak with the NFS write cache |
| gexttod 1.2.2260, same host | 0.4 % of a core, 45 MB anon (70 MB RSS) just started; 97 MB anon (123 MB RSS) after a full search | peak 168 MB anon during a full cycle of 47,342 releases (series and movies), about 69 s of CPU, and back to the figure at rest; a series-only cycle of ~38,800 releases peaks at 149–157 MB anon and leaves 85 MB |

At-rest figures: three samples of 2, 5 and 10 minutes for gx-torrent (DHT on, full IP filter,
three seeds, nothing transferring) and 90 s for gexttod with the integrity check off and no
transfer. The gexttod row is a full cycle and a series-only cycle, with GOGC=50, transparent
huge pages off for the process and `GODEBUG=madvdontneed=1`.

- **After a burst** the daemon returns its piece buffers: with 7 torrents and no transfer the
  RSS falls from 550 MB to 35–40 MB.
- **The free heap comes back to the OS.** A series-only cycle of ~38,800 releases peaks at
  149–157 MB anon and settles at 85 MB; a full cycle of 47,342 releases peaks at 168 MB and
  settles at 97 MB. The explicit release after a cycle or a completed transfer returns 12–92 MB
  per call, and the 15-minute housekeeping call releases what the background workers free
  afterwards. Go does not compact, so the spans still pinned by live objects stay.
- **A cycle of ~38,800 releases allocates 1.37–1.43 GB**, the spread being the varying size of
  the feed and indexer replies. Of what is left, the XML tokenizer inside `encoding/xml` is
  about 170 MB of internal copies per cycle (7 % of the CPU), then the HTML parser.
- **Archive writes and gap queries**: a series cycle of ~38,900 releases costs 29 s of CPU on
  this host. The probe covers the batch, not the archive: 1,000 releases a large archive
  already holds cost **9.3 ms against 19.3 ms** with no probe at all, where reading the whole
  archive first cost 65 ms and grew with it (50,000 rows).
- **`systemctl status` shows a large number** that is mostly page cache, not the process;
  `anon` is the real figure (85 MB after a series search, 97 MB after a full one). A
  `MemoryMax` on the unit would count the file pages, so it must leave room for them.
- **At rest gexttod** opens no directory and writes nothing to the NAS, so its disks can spin
  down.
- **Where the CPU goes under load** (five public ISOs): about 50 % syscalls and scheduler
  wake-ups, 9–10 % MSE encryption, 5–7 % piece hashing, 2–3 % TLS of web seeds, 9 % the piece
  picker with about 200 peers.

### Name parsing

The quality/language reader runs on every release name and on every filename the library
touches. `BenchmarkParseQuality` over five typical names: **58.8 µs, 12.3 KB and 114
allocations** per name. The word, separator and episode scans answer the ten anchored
regexes, which a name with no season marker never reaches, and the SxxExx, date and pack
shapes are read without them; the subtitle scanner and the year reader use fixed arrays
and byte scans.

In a cycle the regexp share of the CPU is **8.6 %** (profile of a full search on 2026-11-10,
46,306 releases, 12 minutes); `ParseQuality` itself is about 2 % of a cycle.

### Reading a file to name it

To name a file Gextto reads it with `mediainfo`. The whole-file pass against the container
header alone, on 20 files from an archive on the local NVMe (Intel N97 mini PC):

| Read | 20 files | Median per file | Slowest file |
|---|---|---|---|
| Whole file (`--Output=JSON`) | 39.6 s | 1.98 s | 19.5 s |
| Header only (`--ParseSpeed=0`) | 1.03 s | 52 ms | 50 ms |

The figures naming uses — resolution, video codec, HDR, audio codec, channels and the
tracks' languages — were identical on every one of the 20 files. A container whose header
lists an audio track without describing it is read whole, so the figures never go missing.


### Matching a release with the monitored films

`BenchmarkFindMovieMatch` (35 films with 25 titles each, one release): **0.15 ms and 26
allocations** with 2.1 KB of memory: the reduced titles and the title lists are built once
per configuration, not for each film.

A full search on this host (2026-11-10/11, ~46,500 releases): **1.99 GB allocated and 49 s of
CPU**, half of what is left being the indexer and feed replies.

### The web page

The gx-torrent main page, rendered in German on this machine: **0.78 ms and
141 KB allocated** per page, 0.01 ms per small fragment, with the translations already in
place.

### Peer cap

CPU follows established peers (about 0.1 % of a core each) far more than bytes, when the line
is the limit. The daemon sizes the cap from the machine: **55 per torrent and 300 in all** on
this host. With nine public torrents, two interleaved rounds: **36 % fewer peers and 12 % less
CPU** than a fixed 55 per torrent, for 4 % fewer bytes, inside the ±10 % spread between rounds.

### Real swarms and the home line

| What | Result | Command |
|---|---|---|
| Ubuntu ISO on an FTTC 100/15 line | **9.3–9.4 MiB/s**, libtorrent 6.3–7.1 MiB/s on the same swarm; one campaign, so not a ranking | `make measure-realswarm` |
| Sharing the line (latency guard) | alone 8,503 KiB/s kept; another device downloading gets 55–66 % more | `TestMeasureLatencyGuard` |
| Seeding a fresh Ubuntu release (137 seeds, 8 leechers), inbound port closed | 0 bytes uploaded by gx-torrent and qBittorrent, 4 rounds; qBittorrent held 6–11 leechers, gx-torrent (10 seeding dials) 0–1 | by hand: `scripts/gx-core-test.sh` next to qBittorrent 5.2.3 |
| One seed, 20 downloaders at 2.4 MiB/s, loopback (N97, 2027-01-02) | **50.0 MB/s, 20 of 20 served**; with a 4 MiB/s limit 4.2 MB/s, 4 served | by hand: throttled leechers |
| Public DHT, 5 minutes | 389 nodes, 35.1 % of queries answered, no concentrated subnet | `make measure-dht` |
| Real libtorrent leecher, loopback | the whole 50 MiB file in 4.8 s | `make measure-choking` |
| Request queue at 50 ms RTT | 303 KiB/s with one block in flight, 6,743 KiB/s with the default queue | `make measure-pipeline` |
| Local swarm, 3 leechers | 3.00× the file uploaded; with leechers meshed the seed drops to 1.84× | `make measure-seeding` |
| Indexers, 30 titles | 110 s, 205 requests, 0 failed, 5,935 releases | `TestMeasureManagerLanes` |

### Reusing local data

A torrent sharing files with one already on disk fetches only what is missing. Real Debian
(756 MiB) and Arch (1.5 GiB) ISOs, source 75 % complete, one source piece in four corrupted:
**25.0 % from the network**, every piece verified, in 1.31 s and 2.71 s. The result is the
same after a restart, when the sibling is added later, and with a real libtorrent seeder. With
nothing to reuse the filter costs 265 ns over 32 torrents. `make measure-merge3`.

### Many files in one torrent

Over loopback from a second daemon (`TestMeasureManyFilesDownload`), CPU and memory of both
daemons together:

| Files | Size | Download | Average | CPU | Peak RSS |
|---|---|---|---|---|---|
| 1,000 | 0.15 GiB | 1.9 s | 85 MB/s | 0.65 core | 100 MiB |
| 6,000 | 0.92 GiB | 7.9 s | 125 MB/s | 0.88 core | 114 MiB |
| 6,500 | 3.72 GiB | 23.8 s | 168 MB/s | 1.37 cores | 121 MiB |

Each file costs one descriptor while the torrent runs, none after a stop. Checking 20,000
small files on disk takes 406 ms.

### Synology DS420j (a trial, not a supported target)

Realtek RTD1296 (4 × Cortex-A53), 987 MB RAM, HDD RAID, about 370 MB available before the
trial, `GOMEMLIMIT=250MiB`.

| Phase | gexttod RSS | gx-torrent RSS | Lowest available memory | Peak iowait |
|---|---|---|---|---|
| Idle, IP filter loaded | 37–66 MB | 20–21 MB | 318 MB | 7 % |
| Search of 4 titles, 1,703 releases | 66 MB | 129 MB | 240 MB | 22 % |
| 6 large torrents, 2 minutes | 37 MB | 209 MB | 160 MB | 48 % |
| 4 torrents, 8 minutes, 8–9 MB/s | 38 MB | 90 MB | 290 MB | 28 % |

Seeding, post-processing and several days of operation were not measured.

### The numbers behind engine decisions

A selection of the Go benchmarks: `make bench-all` runs all of them (six runs,
`GOMAXPROCS=2`) and writes the raw log and a `benchstat` table to `gextto-data/bench/`.
Compare numbers only within one round: the absolute values follow the machine's state more
than the code.

| Path | Cost | What it means |
|---|---|---|
| Disk write, buffered / mmap (`BenchmarkStorageWrite…`) | 5.5–5.6 / 7.0–7.2 GB/s | far above any network speed; mmap is opt-in |
| 16 KiB writes on NFS, batched durability | 81 MiB/s (35 without) | one fsync per piece removed |
| Recheck of 4 GiB, cold, gx-torrent 1.1.296 | 3.8–4.0 s, about 4 s of CPU | reading and hashing side by side, read-ahead on |
| Recheck of 512 MiB on the NAS (NFS 4.1, Gigabit), alone, plain / gentle | 35 / 34 MiB/s | the gentle check costs nothing; with a stream reading the NAS next to it the stream got 47–55 MiB/s against 41–48 |
| Upload to one peer, cold, gx-torrent 1.1.296 | 180–240 MB/s, 3.2 s of CPU per GiB | read-ahead on, next block loaded in the background |
| uTP download on a 100 Mbit/s line, gx-torrent 1.1.398 (27/11) | 11.2 MB/s, 36.7 s of CPU per GiB | state packets batched over 2 ms; the line, not the client, is the limit |
| Piece check, v1 / v2, 4 MiB | 2.6 / 2.1 GB/s | one hash per piece |
| uTP over loopback (`BenchmarkTransferLoopback`) | 178–188 MB/s | single connection |
| uTP on an emulated path, one connection (`BenchmarkTransferRTT`, 3/12 on this N97, three runs) | 236 MB/s at 0 ms, 168 at 20 ms, 94.5 at 40 ms, 49.0 at 80 ms round trip | window 4 MiB with a 4 MiB datagram buffer; the same code with the window pinned at 1 MiB gives 206 / 44.4 / 23.8 / 12.4 MB/s, and the code before the window and the buffer followed the socket gave 61 / 8.1 / 5.4 / 1.9 at the same delays |
| uTP over loopback, 1 / 4 / 16 connections (`BenchmarkTransferManyConnections`, 27/11 on this N97) | 133 / 480 MB/s / 2–5 MB/s | one socket per side, after per-connection locking; the shaped line stays at 11.2 MB/s because the line, not the lock, is the limit |
| uTP over loopback, 16 KiB writes | 11.2 µs of CPU per MB (3.7 s of system time for ~730 MB); throughput 126 MB/s | one segmented `sendmsg` per write (UDP GSO); the wall time is round-trip bound |
| Picker, rarest pick with 150 peers | 8.6 µs | one pick in a dense swarm |
| Peer departure, 27,250 pieces | 94–105 µs | touches only the pieces the peer held |
| Refill of 250 requests over TCP | 248–256 µs, about 5 writes instead of 250 | small messages batched |
| Read cache hit | 355–393 ns, no allocation | every uploaded block |
| Read cache miss, 16 KiB block | 675 ns and 168 B | the buffer of an evicted block is read into again; the remaining bytes are the benchmark's own key |
| Webseed, 8 files, 200 ms per request, 4 ranges | 0.8 s | one host serves four ranges at once; `GX_MEASURE=1 go test ./cmd/gx-torrent/ -run MeasureWebseed -v` |
| `state.json` save, 100 / 1,000 / 5,000 torrents | 0.5 / 4.3–5.0 / 20–25 ms | held under the daemon lock |
| IP filter load, 172,000 rules | 30–36 ms, 6.6 MB | at start |
| Blocked-IP lookup | 20 ns | every incoming address |
| Archive insert, 1,000 releases | 43–44 ms | per feed batch |
| Feed entry insert, 1,000 / 10,000 / 50,000 seen items (`BenchmarkMarkFeedSeenAmortised`) | 0.19–0.34 µs | the expiry scan runs once per 10 minutes, not per item, under the daemon lock |
| Archive search, 100,000 releases | 7.9–8.1 ms | standalone search |
| Re-score of 2,000 torrents | 55–57 ms | one transaction per 500 rows |
| Series & movies page data, 100 titles × 1,000 torrents | 7.1 ms, 1.4 MB allocated | one state read and one session copy for the whole page (`BenchmarkWantedPageRender`); the rows add 3 ms |
| Series match, 500 series | 122–138 µs | one release against the list |
| Prometheus scrape | 194–204 µs | only when scraped |

**Seed mode.** A torrent added in seed mode hashes a piece when a peer first asks for it. The
first block waits 0.19 ms at 256 KiB, 0.68 ms at 1 MiB, 3.4 ms at 4 MiB and 12.8 ms at 16 MiB
per piece (file in page cache; a cold read adds one piece of disk time). At most four checks
run at once per torrent.

## Build, tests and CI

| What | Time |
|---|---|
| `make build` from a cold Go cache | 42.5 s |
| `make fast`, one package changed / nothing changed | 7.1 s / 1.1 s |
| `make gx-torrent` | 0.5 s |
| `make test`, root package in 4 processes | 22–24 s (35 s with the test binary rebuilt, 15 s warm) |
| `make test-serial` | 34 s |
| `go test -count=1 ./...` from a cold cache | 117 s |
| `make test`, cold test cache, niced, N97 (2026-12-08) | 46 s |
| `make test-ui` (Playwright, Chromium, 199 tests in 3 groups, N97, 2026-12-08) | 144 s |
| CI (`ci.yml` / `continuous.yml` / `codeql.yml`), 2 vCPU runners | 411 s / 278 s / 210 s |

The suite has 3,910 Go test functions, 199 Playwright tests and 112 Go benchmarks.

## Verified without a benchmark

- **Accessibility.** Gextto: 87 browser tests pass, with axe `wcag2a`, `wcag2aa` and
  `best-practice` at 0 violations on 36 pages in the dark theme, 12 in the light and cream
  themes and the series and movie pages, plus a keyboard pass of 17 pages (N97,
  8 December 2026). The gx-torrent pages had 0 violations in light and dark themes. Method
  in [`ACCESSIBILITY.md`](ACCESSIBILITY.md).
- **Backup and restore.** Round trip on a copy of the live data: all 40 tables of the four
  databases identical, integrity ok. A missing download or temp folder after a restore is a
  warning you can fix from the interface.
- **eD2k.** The EC client passes against a real `amuled` 2.3.3, and aMule 3.1.0 in Docker
  completed a download started from the page. Two samples of 30 series put real fallback
  coverage at **7–13 %** with at least 3 sources, too low to justify an own transfer engine:
  Kad stays a manual search, `ed2k_fallback` stays off. Reopen on a much larger sample or a
  material change in metadata.
- **Gap fill on eD2k.** A series with 37 gaps across two seasons needed 2 season queries of
  about a minute each, returning 35 usable copies; one query per episode would have been 37
  waits. On the live installation (8 December 2026, 20 gaps, two names searched on Kad and
  the servers, 30 s configured) a season query takes **1 m 38 s**, 60 s of which is the search
  of the localized title that brings nothing, and returns a copy of every episode.
- **Upgrade decisions on the live library.** 0 of 1,861 archived episodes differ from a rescore
  or would re-download themselves. 259 feed releases replayed in a dry run took 1.46 s and
  would replace 2 episodes. `ffprobe` on a 1.9 GB file takes 274 ms cold, 81 ms warm.
- **Media integrity.** The full decode runs near real time (62 minutes of 4K in about 73
  minutes); the quick 4K check reads the file and decodes only keyframes, 4 m 09 s for a
  62.5-minute 5 GB episode, no false errors, and it can miss a small defect between two
  keyframes. A later pass costs one `stat` per unchanged file.
- **Robustness.** Lenient Torznab decoding costs nothing measurable, a short uTP header is
  refused instead of panicking, and the mmap fault guard turns a fault into an I/O error at
  the same write cost.

## Adding a measurement

- **Compare clients only** with `make measure-compare`, and replace all the tables.
- **Compare two versions of our code** with `-count` and `benchstat`, or interleaved runs. A
  single pass on a public swarm says a feature works, not which value is better.
- **Measure the system as it really runs**, on a quiet host, with queues and auto-management
  on.
- **Run both passes on a quiet night** with `scripts/nightly-benchmarks.sh`: it waits for the
  load to settle, turns media integrity off for the round and puts the previous value back.
- **Write the machine, date and command next to a number**, and replace the old row.
- **Keep this page readable.** A number goes here only if a reader can decide something from
  it; the rest stays in `gextto-data/bench/` and in the command that produces it.

The other harnesses are in the `Makefile` (`measure-*`, `bench-all`, `bench-all-docker`) and in
`scripts/measure-baseline.sh`. Profilers are opt-in on loopback: `GX_TORRENT_PPROF=127.0.0.1:6061`
and `GEXTTO_PPROF=127.0.0.1:6062`.
