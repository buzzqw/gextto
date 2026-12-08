#!/usr/bin/env bash
# Lightweight, side-effect-free checks for the two installers.
#
# Every invocation is either --help or --dry-run, so nothing is written and no
# service is touched: this is safe to run as a normal user and inside CI. It
# catches the regressions that are easy to introduce in shell (a broken flag, a
# dry-run that suddenly mutates, a missing key step).
#
# It deliberately does NOT use `set -e`: it counts failures and reports them all.
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
INSTALL="$ROOT/install.sh"
USER_INSTALL="$ROOT/scripts/install-user-service.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
# Keep the user-service checks far from the real unit file.
export XDG_CONFIG_HOME="$TMP/xdg"

failures=0
LAST_OUT=""
LAST_CODE=0

capture() { LAST_OUT="$("$@" 2>&1)"; LAST_CODE=$?; }
pass() { printf '  ok   %s\n' "$1"; }
fail() { printf '  FAIL %s\n' "$1"; failures=$((failures + 1)); }
# No pipe into `grep -q`: it exits at the first match, and with `pipefail` the
# SIGPIPE that `printf` gets from the closed pipe would turn a match into a
# failure (a flake seen on a busy CI runner).
contains() { grep -qF -- "$1" <<<"$LAST_OUT"; }

expect() {
  # expect <label> <exit-code> [must-contain]
  local label="$1" want="$2" needle="${3:-}"
  if [[ "$LAST_CODE" != "$want" ]]; then
    printf '       (exit %s, wanted %s)\n' "$LAST_CODE" "$want"
    printf '%s\n' "$LAST_OUT" | tail -3 | sed 's/^/       /'
    fail "$label"
    return
  fi
  if [[ -n "$needle" ]] && ! contains "$needle"; then
    printf '       (missing %q)\n' "$needle"
    fail "$label"
    return
  fi
  pass "$label"
}

check_common() {
  # check_common <label> <script>
  local label="$1" script="$2"

  capture bash -n "$script"
  expect "$label: syntax" 0

  capture bash "$script" --help
  expect "$label: --help exits 0" 0 "Usage:"

  capture bash "$script" --help
  if contains "--dry-run"; then pass "$label: --help documents --dry-run"; else fail "$label: --help documents --dry-run"; fi

  capture bash "$script" --definitely-not-a-flag
  expect "$label: unknown flag is rejected" 1 "unknown option"
}

check_install() {
  local label="install.sh"

  capture bash "$INSTALL" --dry-run --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --dry-run works" 0 "systemctl restart gextto.service"
  if contains "write /etc/systemd/system/gextto.service"; then
    pass "$label: --dry-run writes the unit"
  else
    fail "$label: --dry-run writes the unit"
  fi

  if contains "write /etc/systemd/system/gextto-update.path"; then
    pass "$label: --dry-run sets up in-app updates"
  else
    fail "$label: --dry-run sets up in-app updates"
  fi
  if contains "systemctl enable --now gextto-update.path"; then
    pass "$label: --dry-run enables the update path unit"
  else
    fail "$label: --dry-run enables the update path unit"
  fi

  # The documented `curl ... | sudo bash` reads the script from stdin.
  LAST_OUT="$(bash -s -- --dry-run --data-dir "$TMP/data" --install-dir "$TMP/opt" < "$INSTALL" 2>&1)"; LAST_CODE=$?
  expect "$label: works when piped into bash" 0 "systemctl restart gextto.service"

  capture bash "$INSTALL" --help
  if contains "--media-group"; then pass "$label: --help documents --media-group"; else fail "$label: --help documents --media-group"; fi
  if contains "--listen"; then pass "$label: --help documents --listen"; else fail "$label: --help documents --listen"; fi
  if contains "--no-media-tools"; then pass "$label: --help documents --no-media-tools"; else fail "$label: --help documents --no-media-tools"; fi

  capture bash "$INSTALL" --dry-run --data-dir "$TMP/data" --install-dir "$TMP/opt"
  if contains "distribution:" && contains "install system packages:"; then
    pass "$label: detects the distribution and plans its packages"
  else
    fail "$label: detects the distribution and plans its packages"
  fi
  if contains "install media tools:"; then
    pass "$label: plans the media tools"
  else
    fail "$label: plans the media tools"
  fi

  capture bash "$INSTALL" --dry-run --no-media-tools --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --no-media-tools is honoured" 0
  if contains "install media tools:"; then
    fail "$label: --no-media-tools skips the media tools"
  else
    pass "$label: --no-media-tools skips the media tools"
  fi

  capture bash "$INSTALL" --dry-run --media-group gextto-selftest-missing-group --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: a missing media group is skipped" 0 "does not exist; skipped"

  capture bash "$INSTALL" --dry-run --listen 127.0.0.1:5100 --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --listen is honoured" 0 "listening on 127.0.0.1:5100"

  capture bash "$INSTALL" --dry-run --listen not-a-port --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --listen without a port is rejected" 1 "must end with a port"

  # A path with a space or a % must not break the unit: systemd quotes
  # Environment=/ExecStart= values and doubles %, while a single-path setting
  # keeps its spaces and only doubles %.
  capture env GEXTTO_PRINT_UNIT=1 bash "$INSTALL" --dry-run \
    --data-dir "$TMP/data dir %x" --install-dir "$TMP/opt dir"
  expect "$label: --dry-run can print the unit" 0
  if contains "Environment=GEXTTO_DATA_DIR=\"$TMP/data dir %%x\""; then
    pass "$label: the data directory is quoted in Environment"
  else
    fail "$label: the data directory is quoted in Environment"
  fi
  if contains "ExecStart=\"$TMP/opt dir/gexttod\""; then
    pass "$label: the binary path is quoted in ExecStart"
  else
    fail "$label: the binary path is quoted in ExecStart"
  fi
  if contains "WorkingDirectory=$TMP/data dir %%x"; then
    pass "$label: WorkingDirectory keeps its spaces and escapes %"
  else
    fail "$label: WorkingDirectory keeps its spaces and escapes %"
  fi
  if contains "PathExists=$TMP/data dir %%x/update-request"; then
    pass "$label: the update trigger path is escaped"
  else
    fail "$label: the update trigger path is escaped"
  fi

  capture bash "$INSTALL" --dry-run --uninstall --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --dry-run --uninstall works" 0 "uninstalled"

  capture bash "$INSTALL" --dry-run --uninstall --purge --data-dir / --install-dir "$TMP/opt"
  expect "$label: purge refuses filesystem root" 1 "unsafe data directory target"

  capture bash "$INSTALL" --dry-run --purge --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: purge requires uninstall" 1 "--purge requires --uninstall"

  : > "$TMP/local.tar.gz"
  capture bash "$INSTALL" --dry-run --local-archive "$TMP/local.tar.gz" \
    --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --local-archive is honoured" 0 "use local payload"

  capture bash "$INSTALL" --dry-run --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: the pure Go build is installed" 0 "build: gx-torrent (pure Go)"
  if contains "-libtorrent.tar.gz"; then fail "$label: the libtorrent variant is gone"; else pass "$label: the libtorrent variant is gone"; fi

  capture bash "$INSTALL" --dry-run --version latest --data-dir "$TMP/data" --install-dir "$TMP/opt"
  expect "$label: --version latest selects the latest release" 0 "releases/latest/download"

  # The dry-run must not have created anything under the overridden paths.
  if [[ -e "$TMP/opt" ]]; then
    fail "$label: --dry-run left files behind"
  else
    pass "$label: --dry-run leaves no files"
  fi
}

check_user_install() {
  local label="install-user-service.sh"

  capture bash "$USER_INSTALL" --dry-run --data-dir "$TMP/udata"
  expect "$label: --dry-run works" 0 "systemctl --user restart gextto.service"
  if contains "write $XDG_CONFIG_HOME/systemd/user/gextto.service"; then
    pass "$label: --dry-run targets the user unit"
  else
    fail "$label: --dry-run targets the user unit"
  fi

  capture bash "$USER_INSTALL" --dry-run --uninstall --data-dir "$TMP/udata"
  expect "$label: --dry-run --uninstall works" 0 "uninstalled"

  capture bash "$USER_INSTALL" --dry-run --uninstall --purge --data-dir /
  expect "$label: purge refuses filesystem root" 1 "unsafe data purge target"

  capture bash "$USER_INSTALL" --dry-run --purge --data-dir "$TMP/udata"
  expect "$label: purge requires uninstall" 1 "--purge requires --uninstall"

  capture bash "$USER_INSTALL" --dry-run --port 8081 --data-dir "$TMP/udata"
  expect "$label: --port is applied" 0 "0.0.0.0:8081"

  capture bash "$USER_INSTALL" --dry-run --port 8081 --listen 127.0.0.1:8181 --data-dir "$TMP/udata"
  expect "$label: --listen overrides the port-derived address" 0 "127.0.0.1:8181"

  capture env GEXTTO_PRINT_UNIT=1 bash "$USER_INSTALL" --dry-run \
    --data-dir "$TMP/udata dir %x" --binary "$TMP/ubin dir/gexttod"
  expect "$label: --dry-run can print the unit" 0
  if contains "ExecStart=\"$TMP/ubin dir/gexttod\""; then
    pass "$label: the binary path is quoted in ExecStart"
  else
    fail "$label: the binary path is quoted in ExecStart"
  fi
  if contains "Environment=GEXTTO_DATA_DIR=\"$TMP/udata dir %%x\""; then
    pass "$label: the data directory is quoted in Environment"
  else
    fail "$label: the data directory is quoted in Environment"
  fi

  # Nothing may be written to the (overridden) unit directory by a dry-run.
  if [[ -e "$XDG_CONFIG_HOME/systemd/user/gextto.service" ]]; then
    fail "$label: --dry-run left a unit behind"
  else
    pass "$label: --dry-run leaves no unit"
  fi
}

check_package_script() {
  capture bash -n "$ROOT/scripts/package-linux.sh"
  expect "package-linux.sh: syntax" 0

  capture bash "$ROOT/scripts/package-linux.sh" --binary
  expect "package-linux.sh: missing option value is rejected" 2 "requires a value"

  capture bash -n "$ROOT/scripts/build-release.sh"
  expect "build-release.sh: syntax" 0
  capture bash "$ROOT/scripts/build-release.sh" --label
  expect "build-release.sh: missing option value is rejected" 2 "requires a value"

  capture bash -n "$ROOT/scripts/package-gx-torrent.sh"
  expect "package-gx-torrent.sh: syntax" 0
  capture bash "$ROOT/scripts/package-gx-torrent.sh" --output
  expect "package-gx-torrent.sh: missing option value is rejected" 2 "requires a value"

  capture bash -n "$ROOT/scripts/package-gx-torrent-windows.sh"
  expect "package-gx-torrent-windows.sh: syntax" 0
  capture bash "$ROOT/scripts/package-gx-torrent-windows.sh" --output
  expect "package-gx-torrent-windows.sh: missing option value is rejected" 2 "requires a value"

  capture bash -n "$ROOT/scripts/install-tmp-cleaner.sh"
  expect "install-tmp-cleaner.sh: syntax" 0
  capture env XDG_CONFIG_HOME="$TMP/tmpclean-xdg" bash "$ROOT/scripts/install-tmp-cleaner.sh" --dry-run
  expect "install-tmp-cleaner.sh: --dry-run prints the units" 0 'ExecStart="'
  if [[ -e "$TMP/tmpclean-xdg/systemd/user/tmp-clean.service" ]]; then
    fail "install-tmp-cleaner.sh: --dry-run wrote a unit"
  else
    pass "install-tmp-cleaner.sh: --dry-run writes nothing"
  fi

  capture bash "$ROOT/scripts/release-manifest.sh" --build 12 --commits 2 --output "$TMP/release.json"
  expect "release-manifest.sh: writes the manifest" 0 "manifest:"
  if grep -q '"app_version": "1.2.12"' "$TMP/release.json" 2>/dev/null && grep -q '"commits": \[' "$TMP/release.json"; then
    pass "release-manifest.sh: manifest has version and commits"
  else
    fail "release-manifest.sh: manifest has version and commits"
  fi
  # The third number is the build; the series changes only when raised by hand.
  capture bash "$ROOT/scripts/release-manifest.sh" --build 2000 --commits 1 --output "$TMP/release-2000.json"
  expect "release-manifest.sh: writes the large-build manifest" 0 "manifest:"
  if grep -q '"app_version": "1.2.2000"' "$TMP/release-2000.json" 2>/dev/null; then
    pass "release-manifest.sh: app_version keeps the build"
  else
    fail "release-manifest.sh: app_version keeps the build"
  fi

  capture bash -n "$ROOT/scripts/holepunch-netns-test.sh"
  expect "holepunch-netns-test.sh: syntax" 0
  capture bash "$ROOT/scripts/holepunch-netns-test.sh" --help
  expect "holepunch-netns-test.sh: --help exits 0" 0 "Usage:"
}

# check_launcher <label> <package script> <binary name>: builds the real archive
# from a stand-in binary (the packaging script only checks that it is
# executable) and drives the run.sh inside it. The launcher must take the menu
# choice as an argument: `./run.sh 1` used to hand the "1" to the daemon, which
# ignores an argument it does not know, so the choice looked ignored.
check_launcher() {
  local label="$1" script="$2" binary="$3"
  local src="$TMP/launcher-$label" out="$TMP/launcher-$label.tar.gz" dir="$TMP/launcher-$label.d"
  mkdir -p "$src" "$dir"
  printf '#!/bin/sh\necho "daemon started with: $*"\n' > "$src/$binary"
  chmod +x "$src/$binary"
  # package-linux.sh ships gx-torrent beside gexttod and refuses to package
  # without it.
  [[ "$binary" == "gexttod" ]] && cp "$src/$binary" "$src/gx-torrent"

  capture bash "$script" --binary "$src/$binary" --output "$out" --arch test
  expect "$label: archive built" 0 "archive:"
  tar xzf "$out" -C "$dir"

  capture bash "$dir/run.sh" --help
  expect "$label run.sh: --help exits 0" 0 "usage:"

  capture bash "$dir/run.sh" 9
  expect "$label run.sh: an unknown choice is rejected" 2 "unknown choice"

  capture bash "$dir/run.sh" 1
  expect "$label run.sh: option 1 starts the daemon" 0 "daemon started with:"

  # No argument and no terminal is how the systemd unit runs it.
  capture bash "$dir/run.sh"
  expect "$label run.sh: without a terminal it starts the daemon" 0 "daemon started with:"

  # Asking for the service when the installer is not in the archive must say so
  # instead of quietly starting the daemon.
  rm -f "$dir/install-service.sh"
  capture bash "$dir/run.sh" 2
  expect "$label run.sh: option 2 without the installer fails" 1 "not next to this script"
}

check_safe_cleanup() {
  mkdir -p "$TMP/safe-home"
  capture env HOME="$TMP/safe-home" GEXTTO_TEST_ROOT="$TMP/safe-home/.." bash "$ROOT/scripts/test-workdir.sh" clean
  expect "test-workdir.sh: canonical unsafe root is refused" 1 "refusing"
  capture env HOME="$TMP/safe-home" GX_TEST_DIR="$TMP/safe-home/.." bash "$ROOT/scripts/gx-core-test.sh" clean
  expect "gx-core-test.sh: canonical unsafe directory is refused" 1 "refusing"
  capture env HOME="$TMP/safe-home" GEXTTO_SHOTS_WORK="$TMP/safe-home/.." bash "$ROOT/scripts/screenshots.sh"
  expect "screenshots.sh: canonical unsafe directory is refused" 1 "refusing"
  capture env HOME="$TMP/safe-home" bash "$ROOT/scripts/tmp-smart-clean.sh" --dry-run --paths "$TMP/safe-home"
  expect "tmp-smart-clean.sh: home is refused" 1 "refusing"
  capture env HOME="$TMP/safe-home" GX_COMPARE_DIR="$TMP/safe-home/.." python3 "$ROOT/scripts/compare/run.py" clean
  expect "compare/run.py: canonical unsafe directory is refused" 1 "refusing"
}

printf 'installer self-test\n'
check_common "install.sh" "$INSTALL"
check_common "install-user-service.sh" "$USER_INSTALL"
check_install
check_user_install
check_safe_cleanup
check_package_script
check_launcher "gextto" "$ROOT/scripts/package-linux.sh" "gexttod"
check_launcher "gx-torrent" "$ROOT/scripts/package-gx-torrent.sh" "gx-torrent"

capture bash -n "$ROOT/scripts/verify-release-assets.sh"
expect "verify-release-assets.sh: syntax" 0
capture bash -n "$ROOT/scripts/publish-github-release.sh"
expect "publish-github-release.sh: syntax" 0
capture bash -n "$ROOT/scripts/installer-transaction-selftest.sh"
expect "installer-transaction-selftest.sh: syntax" 0
capture bash -n "$ROOT/scripts/release-assets-selftest.sh"
expect "release-assets-selftest.sh: syntax" 0
capture bash -n "$ROOT/scripts/publish-github-release-selftest.sh"
expect "publish-github-release-selftest.sh: syntax" 0
capture bash "$ROOT/scripts/installer-transaction-selftest.sh"
expect "installer transaction: stages, commits and rolls back the whole payload" 0 "transaction checks passed"
capture bash "$ROOT/scripts/release-assets-selftest.sh"
expect "release assets: complete set and checksums are enforced" 0 "verification checks passed"
capture bash "$ROOT/scripts/publish-github-release-selftest.sh"
expect "publish flow: existing and missing releases are published without retries" 0 "publish flow checks passed"

if (( failures > 0 )); then
  printf '\n%d check(s) failed\n' "$failures" >&2
  exit 1
fi
printf '\nall installer checks passed\n'
