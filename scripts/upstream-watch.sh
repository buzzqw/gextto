#!/usr/bin/env bash
# upstream-watch.sh — collect what the other BitTorrent clients fixed and were
# asked for, as the raw material of the monthly upstream review of gx-core.
#
# gx-core gets few reports of its own, so once a month we read the releases,
# merged pull requests and new issues of the best-known clients and check each
# idea against our engine (procedure: docs/DEVELOPERS.md, "Upstream review").
#
#   scripts/upstream-watch.sh                 # since the last review commit
#   scripts/upstream-watch.sh 2026-11-01      # since a given date
#
# Needs an authenticated `gh`. The output goes into the work area
# (scripts/test-workdir.sh new upstream-watch): one file per client with its
# releases, merged PRs and issues, then the path is printed. Remove it with
# `scripts/test-workdir.sh clean` once the review is committed.
set -euo pipefail

CHECKOUT="$(cd "$(dirname "$0")/.." && pwd)"

# Go clients first (closest to gx-core: rain is the base it was rewritten
# from), then the reference engines and the clients built on them.
REPOS=(
	cenkalti/rain
	anacrolix/torrent
	GopeedLab/gopeed
	YouROK/TorrServer
	Balls0fSteel/Rookparcel
	arvidn/libtorrent
	qbittorrent/qBittorrent
	transmission/transmission
	retransmission/retransmission
	aria2/aria2
	ikatson/rqbit
	deluge-torrent/deluge
	webtorrent/webtorrent
)

since="${1:-}"
if [ -z "$since" ]; then
	# The previous review is the last commit whose message says so.
	since="$(git -C "$CHECKOUT" log -1 --grep='upstream review' --format=%cs 2>/dev/null || true)"
fi
if [ -z "$since" ]; then
	since="$(date -d '-1 month' +%F)"
fi
if ! [[ "$since" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
	echo "upstream-watch: '$since' is not a date (YYYY-MM-DD)" >&2
	exit 1
fi
command -v gh >/dev/null || { echo "upstream-watch: gh is not installed" >&2; exit 1; }

out="$("$CHECKOUT/scripts/test-workdir.sh" new upstream-watch)"
echo "upstream-watch: collecting since $since into $out" >&2

for repo in "${REPOS[@]}"; do
	f="$out/$(echo "$repo" | tr / _).md"
	{
		echo "# $repo since $since"
		echo
		echo "## Releases"
		gh api "repos/$repo/releases?per_page=30" \
			--jq ".[] | select(.published_at >= \"$since\") | \"### \(.tag_name) \(.published_at[:10])\n\(.body // \"\")\n\"" || true
		echo
		echo "## Merged pull requests"
		gh search prs --repo "$repo" --merged-at ">=$since" --limit 1000 \
			--json number,title --jq '.[] | "- #\(.number) \(.title)"' || true
		echo
		echo "## Issues opened (most discussed first)"
		gh search issues --repo "$repo" --created ">=$since" --sort comments --limit 150 \
			--json number,title,state,commentsCount --jq '.[] | "- #\(.number) [\(.state)] (\(.commentsCount)) \(.title)"' || true
	} >"$f" 2>/dev/null
	printf '%-28s %5d lines\n' "$repo" "$(wc -l <"$f")" >&2
done
echo "$out"
