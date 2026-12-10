package gextto

// gxtorrent_runtime.go starts and supervises the gx-torrent daemon when that
// engine is active: the binary installed next to gexttod (make and
// install.sh keep it there; the PATH is the fallback) runs with its state in
// DATA_DIR/gx-torrent and the Gextto download directory as default save path.
// An external daemon already answering on the URL is used as-is.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/messages"
)

// gxManagedProcess is the managed daemon: one Gextto started (cmd) or one it
// found running from a previous Gextto run and adopted (pid only).
type gxManagedProcess struct {
	cmd    *exec.Cmd
	pid    int
	mu     sync.Mutex
	closed bool
	done   chan error
	// startTime is the procfs identity of the signalled PID. A watchdog never
	// signals a PID whose start time changed, because that PID now belongs to
	// another process. pid stays immutable because the adapter reads it without
	// this mutex; signalPID may move from a systemd-run launcher to the daemon.
	startTime   uint64
	signalPID   int
	fingerprint string
	// crashLog and crashOffset point at the file the Go runtime writes a panic
	// to, and at the size it had when this process started. An exit Gextto
	// treats as deliberate (a swap to a new binary, its own shutdown) would
	// otherwise leave a panic only there, with nothing in Gextto's log.
	crashLog    string
	crashOffset int64
}

// gxTorrentBinary finds the daemon executable: the one installed next to
// gexttod (make and install.sh keep it there), then the PATH.
func gxTorrentBinary() (string, error) {
	if self, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(self), "gx-torrent")
		if fileExists(candidate) {
			return candidate, nil
		}
	}
	if path, err := exec.LookPath("gx-torrent"); err == nil {
		return path, nil
	}
	return "", errors.New("gx-torrent binary not found: build it with `make gx-torrent` (it is installed next to gexttod)")
}

// gxTorrentPreviousBinary returns the path of the previous gx-torrent binary the
// updater keeps next to the current one, when it is a regular file. Empty when
// there is nothing to roll back to.
func gxTorrentPreviousBinary(binary string) string {
	if strings.TrimSpace(binary) == "" {
		return ""
	}
	prev := binary + ".prev"
	info, err := os.Lstat(prev)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return prev
}

// rollbackGxTorrentBinary restores the previous gx-torrent binary after the
// current one failed repeatedly. It renames the current binary to `.failed`
// (never deleting it, so it can be inspected) and the `.prev` binary back into
// place. It reports whether a rollback happened.
func rollbackGxTorrentBinary(binary string) (bool, error) {
	prev := gxTorrentPreviousBinary(binary)
	if prev == "" {
		return false, nil
	}
	failed := binary + ".failed"
	_ = os.Remove(failed)
	if err := os.Rename(binary, failed); err != nil {
		return false, fmt.Errorf("rollback gx-torrent: %w", err)
	}
	if err := os.Rename(prev, binary); err != nil {
		// Put the current binary back so the daemon still has something to run.
		if restoreErr := os.Rename(failed, binary); restoreErr != nil {
			return false, fmt.Errorf("gx-torrent rollback: %w (the current binary was not restored: %w)", err, restoreErr)
		}
		return false, fmt.Errorf("rollback gx-torrent: %w", err)
	}
	return true, nil
}

// gxUnresponsiveLimit is how long the managed daemon may keep its API
// unreachable while the process stays alive before the supervisor treats it as a
// failure and restarts it: a process that is alive but not answering is as
// useless as a crashed one.
const gxUnresponsiveLimit = 5 * time.Minute

// gxUnresponsive reports whether the daemon has been unresponsive for longer
// than the limit. Pure, so the policy is unit-testable.
func gxUnresponsive(lastOK, now time.Time) bool {
	return now.Sub(lastOK) >= gxUnresponsiveLimit
}

// gxProcessStartTime returns procfs field 22 (start ticks), the identity which
// distinguishes two processes that reused the same PID. The command name is
// read after the final ')' because it may itself contain spaces or parentheses.
func gxProcessStartTime(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	text := string(data)
	commandEnd := strings.LastIndex(text, ")")
	if commandEnd < 0 || commandEnd+2 > len(text) {
		return 0, false
	}
	fields := strings.Fields(text[commandEnd+2:])
	if len(fields) < 20 {
		return 0, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	return ticks, err == nil
}

func gxProcessMatches(pid int, startTime uint64) (alive, same bool) {
	if pid <= 0 {
		return false, false
	}
	current, ok := gxProcessStartTime(pid)
	if !ok {
		return gxPidAlive(pid), false
	}
	return true, startTime != 0 && current == startTime
}

var errGxProcessIdentityChanged = errors.New("gx-torrent process identity changed; not signalling the reused PID")

func (p *gxManagedProcess) pidLocked() int {
	if p.signalPID > 0 {
		return p.signalPID
	}
	return p.pid
}

func (p *gxManagedProcess) identity() (int, uint64, bool) {
	if p == nil {
		return 0, 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pidLocked(), p.startTime, !p.closed
}

func (p *gxManagedProcess) ensureIdentity() bool {
	pid, startTime, open := p.identity()
	if !open {
		return false
	}
	if startTime != 0 {
		return true
	}
	current, ok := gxProcessStartTime(pid)
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.pidLocked() != pid {
		return false
	}
	p.startTime = current
	return true
}

func (p *gxManagedProcess) identityMatches() bool {
	if !p.ensureIdentity() {
		return false
	}
	pid, startTime, open := p.identity()
	if !open {
		return false
	}
	alive, same := gxProcessMatches(pid, startTime)
	return alive && same
}

func (p *gxManagedProcess) signal(sig syscall.Signal) error {
	p.mu.Lock()
	pid, startTime := p.pidLocked(), p.startTime
	p.mu.Unlock()
	if pid <= 0 {
		return nil
	}
	if startTime == 0 {
		current, ok := gxProcessStartTime(pid)
		if !ok {
			return nil
		}
		p.mu.Lock()
		if p.pidLocked() != pid {
			p.mu.Unlock()
			return nil
		}
		p.startTime = current
		p.mu.Unlock()
		startTime = current
	}
	alive, same := gxProcessMatches(pid, startTime)
	if !alive {
		return nil
	}
	if !same {
		return errGxProcessIdentityChanged
	}
	return syscall.Kill(pid, sig)
}

// acceptHealth verifies that an answer belongs to this managed daemon before it
// can refresh the watchdog or rebind the PID. With systemd-run the child PID is
// the scope launcher; the daemon's own PID arrives in its first health answer.
func (p *gxManagedProcess) acceptHealth(cfg *Config, health gxHealth) bool {
	if p == nil || !health.OK || health.Pid <= 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	if p.fingerprint != "" && health.Fingerprint != p.fingerprint {
		return false
	}
	if cfg != nil && !health.ownedBy(cfg) {
		return false
	}
	if health.Pid != p.pidLocked() && p.fingerprint == "" {
		// An adopted process is never rebound to a different PID.
		return false
	}
	startTime, ok := gxProcessStartTime(health.Pid)
	if !ok {
		return false
	}
	if health.Pid == p.pidLocked() && p.startTime != 0 && startTime != p.startTime {
		return false
	}
	p.signalPID, p.startTime = health.Pid, startTime
	return true
}

// gxWatchdogInterval and gxWatchdogPingTimeout are variables so lifecycle tests
// can exercise cancellation without waiting half a minute.
var (
	gxWatchdogInterval    = 30 * time.Second
	gxWatchdogPingTimeout = 5 * time.Second
)

// pingContext is the cancellable health probe used by the watchdog. The regular
// adapter ping deliberately keeps its existing request timeout; shutdown must
// not wait for that longer timeout before the supervisor can restart or exit.
func (e *gxTorrentEngine) pingContext(ctx context.Context) (gxHealth, bool) {
	var health gxHealth
	if e == nil {
		return health, false
	}
	timeout := gxWatchdogPingTimeout
	if e.settings.Timeout > 0 && e.settings.Timeout < timeout {
		timeout = e.settings.Timeout
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, e.settings.BaseURL+"/api/v1/health", nil)
	if err != nil {
		return health, false
	}
	if e.settings.Token != "" {
		request.Header.Set("X-Gx-Token", e.settings.Token)
	}
	client := e.client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return health, false
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return health, false
	}
	const healthLimit = 64 << 10
	payload, err := readLimitedBody(io.LimitReader(response.Body, healthLimit+1), healthLimit)
	if err != nil || json.Unmarshal(payload, &health) != nil {
		return gxHealth{}, false
	}
	return health, health.OK && health.Version != ""
}

// watchManagedHealth kills the managed daemon when it stops answering its own
// health endpoint for longer than gxUnresponsiveLimit, so the supervisor sees an
// exit and counts it as a failure. It stops when the caller closes stop, which
// the supervisor does right after the process is reaped; it must not read
// process.done, which belongs to the supervisor's wait.
func (e *gxTorrentEngine) watchManagedHealth(process *gxManagedProcess, stop <-chan struct{}) {
	e.watchManagedHealthSince(process, stop, time.Now())
}

func (e *gxTorrentEngine) watchManagedHealthSince(process *gxManagedProcess, stop <-chan struct{}, lastOK time.Time) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	ticker := time.NewTicker(gxWatchdogInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		select {
		case <-stop:
			return
		default:
		}
		health, ok := e.pingContext(ctx)
		if ok && process.acceptHealth(e.cfg, health) {
			lastOK = time.Now()
			continue
		}
		if !gxUnresponsive(lastOK, time.Now()) {
			continue
		}
		// Stop may have closed while the network probe was in flight. Never
		// turn a deliberate shutdown into a kill, and never signal a PID which
		// was reused after this process exited.
		select {
		case <-stop:
			return
		default:
		}
		if !process.identityMatches() {
			return
		}
		logging.Error(fmt.Sprintf("gx-torrent is not answering the API although it is up: restarting it after %s without an answer",
			logDuration(time.Since(lastOK))))
		e.notifyEvent("engine_unresponsive", map[string]any{
			"unresponsive_seconds": int(time.Since(lastOK).Seconds()),
		})
		select {
		case <-stop:
			return
		default:
		}
		if !process.identityMatches() {
			return
		}
		_ = process.Stop()
		return
	}
}

// gxManagedListen returns the address the managed daemon must listen on.
// `gxtorrent_listen` chooses the interface (e.g. "0.0.0.0:8890" to expose the
// web page and the API on the LAN); its port is always aligned with the port of
// `gxtorrent_url`, because Gextto reaches the daemon there, so a mismatched
// port would make the managed daemon unreachable. When `gxtorrent_listen` is
// empty the daemon listens on the loopback address of `gxtorrent_url`.
func gxManagedListen(settings gxTorrentSettings) (string, error) {
	parsed, err := url.Parse(settings.BaseURL)
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("gxtorrent_url is not valid for a managed daemon")
	}
	if parsed.Scheme != "http" {
		return "", errors.New("the managed gx-torrent speaks plain HTTP on loopback: use an http:// URL")
	}
	urlPort := parsed.Port()
	if urlPort == "" {
		urlPort = "80"
	}
	if listen := strings.TrimSpace(settings.Listen); listen != "" {
		host, port, splitErr := net.SplitHostPort(listen)
		if splitErr != nil || strings.TrimSpace(port) == "" {
			return "", fmt.Errorf("gxtorrent_listen must be host:port, got %q", listen)
		}
		if port != urlPort {
			logging.Warn("The gx-torrent address and its URL use different ports; using the URL port so it stays reachable",
				"listen port", port, "URL port", urlPort)
			port = urlPort
		}
		return net.JoinHostPort(strings.TrimSpace(host), port), nil
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return "", errors.New("the managed gx-torrent must listen on localhost/loopback (set gxtorrent_listen to expose it on the LAN)")
	}
	return net.JoinHostPort(host, urlPort), nil
}

// listenIsLoopback reports whether an address is reachable only from this host.
// An empty host (all interfaces) is not loopback.
func listenIsLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// gxOrphanTimeout is how long a daemon kept running across Gextto restarts
// waits for Gextto to come back before stopping by itself.
const gxOrphanTimeout = 15 * time.Minute

// gxManagedCommand is everything needed to start the managed daemon.
type gxManagedCommand struct {
	binary      string
	args        []string
	env         []string
	dataDir     string
	listen      string
	fingerprint string
}

// buildManagedGxCommand prepares the daemon command line. The fingerprint
// covers the binary content and every option, so a running daemon is reused
// only when it is exactly the one this Gextto would start.
func buildManagedGxCommand(cfg *Config, settings gxTorrentSettings) (gxManagedCommand, error) {
	binary, err := gxTorrentBinary()
	if err != nil {
		return gxManagedCommand{}, err
	}
	listen, err := gxManagedListen(settings)
	if err != nil {
		return gxManagedCommand{}, err
	}
	dataDir := filepath.Join(cfg.DataDir, "gx-torrent")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return gxManagedCommand{}, err
	}
	args := []string{"-listen", listen, "-data", dataDir}
	if !listenIsLoopback(listen) && settings.Token == "" {
		// The daemon refuses a non-loopback listen without a token. Instead of
		// failing to start we opt into its documented `-insecure` mode, matching
		// Gextto's trusted-LAN default: the REST API is then reachable on the
		// whole network (set gxtorrent_token to protect it).
		args = append(args, "-insecure")
		logging.Debug("gx-torrent listens on the network without a token: set gxtorrent_token to protect its API", "listen", listen)
	}
	if id := strings.TrimSpace(cfg.Settings[settingGxtorrentClientIdentity]); id != "" && !strings.EqualFold(id, "gx-core") {
		args = append(args, "-client-identity", id)
	}
	if version := strings.TrimSpace(cfg.Settings[settingGxtorrentClientIdentityVersion]); version != "" {
		args = append(args, "-client-identity-version", version)
	}
	if settings.AnonymousMode {
		args = append(args, "-anonymous-mode")
	}
	if settings.RecheckOnComplete {
		args = append(args, "-recheck-on-complete")
	}
	if !settings.AnnounceAllInTier {
		args = append(args, "-announce-all-in-tier=false")
	}
	if dir := strings.TrimSpace(cfg.DownloadDir); dir != "" {
		if absolute, absErr := filepath.Abs(dir); absErr == nil {
			args = append(args, "-download-dir", absolute)
		}
	}
	// Make sure the configured IP filter is on disk before building the network
	// arguments, so gxNetworkArgs passes it with -ipfilter. A supervisor restart
	// reuses the cached file; the service-boot refresh is done by the caller.
	gxEnsureIPFilter(cfg, false)
	args = append(args, gxNetworkArgs(cfg)...)
	if settings.SafeMode {
		args = append(args, "-no-utp", "-no-holepunch")
	}
	args = append(args,
		"-log-file", filepath.Join(dataDir, "gx-torrent.log"),
		"-gextto-log", filepath.Join(cfg.DataDir, "gextto.log"),
		"-orphan-timeout", gxOrphanTimeout.String(),
	)
	if source := strings.TrimSpace(cfg.Transfer.IpFilterPath); source != "" {
		args = append(args, "-ipfilter-source", source)
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Settings[settingGxtorrentDlna]), "true") {
		args = append(args, "-dlna")
	}
	if v := strings.TrimSpace(cfg.Settings[settingGxtorrentDlnaListen]); v != "" {
		args = append(args, "-dlna-listen", v)
	}
	if v := strings.TrimSpace(cfg.Settings[settingGxtorrentDlnaName]); v != "" {
		args = append(args, "-dlna-name", v)
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Settings[settingGxtorrentDlna]), "true") {
		folders, exclude := gxDLNAFolders(cfg)
		for _, f := range folders {
			args = append(args, "-dlna-folder", f)
		}
		for _, x := range exclude {
			args = append(args, "-dlna-exclude", x)
		}
	}
	env := os.Environ()
	if settings.Token != "" {
		// Passed through the environment, not argv, so it never shows in ps.
		env = append(env, "GX_TORRENT_TOKEN="+settings.Token)
	}
	proxy := strings.TrimSpace(cfg.Settings[settingGxtorrentProxy])
	if proxy != "" {
		// May carry credentials: environment, not argv.
		env = append(env, "GX_TORRENT_PROXY="+proxy)
	}
	fingerprint, err := gxFingerprint(binary, args, settings.Token, proxy)
	if err != nil {
		return gxManagedCommand{}, err
	}
	// The page language stays out of the fingerprint: changing the interface
	// language must not restart the daemon and cut every transfer. A running
	// daemon keeps its language; a page can still pick one with ?lang=.
	args = append(args, "-lang", messages.Language(), "-fingerprint", fingerprint)
	return gxManagedCommand{binary: binary, args: args, env: env, dataDir: dataDir, listen: listen, fingerprint: fingerprint}, nil
}

// gxFingerprint hashes the binary content and the options (secrets included
// only as a hash, never in clear).
func gxFingerprint(binary string, args []string, token, proxy string) (string, error) {
	file, err := os.Open(binary)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	for _, part := range append(append([]string{}, args...), "token="+token, "proxy="+proxy) {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))[:24], nil
}

var (
	gxScopeOnce      sync.Once
	gxScopeAvailable bool
)

// gxCanUseScope reports whether the daemon can be started in its own systemd
// scope. Under the gextto systemd service this is what lets the daemon survive
// a Gextto restart: systemd stops every process of the service's cgroup, and
// the scope is a cgroup of its own.
func gxCanUseScope() bool {
	gxScopeOnce.Do(func() {
		if os.Getenv("INVOCATION_ID") == "" {
			return // not started by systemd
		}
		path, err := exec.LookPath("systemd-run")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		probe := exec.CommandContext(ctx, path, "--user", "--scope", "--quiet", "--collect", "true")
		gxScopeAvailable = probe.Run() == nil
		if !gxScopeAvailable {
			logging.Debug("systemd-run --user --scope unavailable: gx-torrent restarts with Gextto")
		}
	})
	return gxScopeAvailable
}

func startManagedGxTorrent(cfg *Config, settings gxTorrentSettings) (*gxManagedProcess, error) {
	spec, err := buildManagedGxCommand(cfg, settings)
	if err != nil {
		return nil, err
	}
	var command *exec.Cmd
	if gxCanUseScope() {
		// Nanoseconds, not seconds: a quick restart of the daemon (a crash
		// right after start) within the same second collided with the
		// previous scope's name and systemd refused the new one.
		scope := fmt.Sprintf("gextto-gx-torrent-%d", time.Now().UnixNano())
		command = exec.Command("systemd-run", append([]string{"--user", "--scope", "--quiet", "--collect", "--unit=" + scope, "--", spec.binary}, spec.args...)...)
	} else {
		command = exec.Command(spec.binary, spec.args...)
	}
	command.Dir = spec.dataDir
	command.Env = spec.env
	// Its own session: a signal to Gextto's process group does not reach it.
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// The daemon writes its own rotating log (-log-file); this file only
	// catches what the Go runtime prints on a crash.
	crashPath := filepath.Join(spec.dataDir, "gx-torrent.crash.log")
	crashLog, err := os.OpenFile(crashPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	crashOffset := int64(0)
	if info, statErr := crashLog.Stat(); statErr == nil {
		crashOffset = info.Size()
	}
	command.Stdout = crashLog
	command.Stderr = crashLog
	if err := command.Start(); err != nil {
		crashLog.Close()
		return nil, fmt.Errorf("avvio gx-torrent gestito: %w", err)
	}
	logging.Debug("gx-torrent avviato da Gextto", "binary", spec.binary, "listen", spec.listen, "data", spec.dataDir, "scope", gxCanUseScope())
	process := &gxManagedProcess{
		cmd: command, pid: command.Process.Pid, signalPID: command.Process.Pid, done: make(chan error, 1),
		crashLog: crashPath, crashOffset: crashOffset, fingerprint: spec.fingerprint,
	}
	process.startTime, _ = gxProcessStartTime(process.pid)
	go func() {
		defer recoverGoroutine("gx-torrent process wait")
		err := command.Wait()
		_ = crashLog.Close()
		process.done <- err
		close(process.done)
	}()
	return process, nil
}

// gxAdoptedPollInterval is how often an adopted daemon's pid is checked.
var gxAdoptedPollInterval = 2 * time.Second

// adoptGxProcess follows a daemon started by a previous Gextto run: it is not
// a child of this process, so its exit is detected by polling the pid.
func adoptGxProcess(pid int) *gxManagedProcess {
	process := &gxManagedProcess{pid: pid, signalPID: pid, done: make(chan error, 1)}
	process.startTime, _ = gxProcessStartTime(pid)
	startTime := process.startTime
	go func() {
		defer recoverGoroutine("gx-torrent adopted process watch")
		for {
			if startTime == 0 {
				if !gxPidAlive(pid) {
					break
				}
				if current, ok := gxProcessStartTime(pid); ok {
					startTime = current
				}
				time.Sleep(gxAdoptedPollInterval)
				continue
			}
			alive, same := gxProcessMatches(pid, startTime)
			if !alive || !same {
				break
			}
			time.Sleep(gxAdoptedPollInterval)
		}
		process.done <- errors.New("exited")
		close(process.done)
	}()
	return process
}

func gxPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (p *gxManagedProcess) wait() error {
	if p == nil || p.done == nil {
		return nil
	}
	err, ok := <-p.done
	if !ok {
		return nil
	}
	return err
}

// crashReportScanBytes bounds how much of the crash log is read looking for a
// panic banner: a real Go panic dumps every goroutine stack after it, and the
// banner is what matters.
const crashReportScanBytes = 8 << 20

// crashReport tells whether the daemon wrote a panic or a Go runtime failure
// to its crash log since this process started, and where the file is. Gextto
// treats a swap to a new binary and its own shutdown as deliberate stops and
// logs nothing about them, so this is the only trace of a panic during one.
// An adopted process has no starting offset: nothing is claimed about it.
func (p *gxManagedProcess) crashReport() (string, bool) {
	if p == nil || p.crashLog == "" {
		return "", false
	}
	file, err := os.Open(p.crashLog)
	if err != nil {
		return "", false
	}
	defer file.Close()
	if _, err := file.Seek(p.crashOffset, io.SeekStart); err != nil {
		return "", false
	}
	reader := bufio.NewReader(io.LimitReader(file, crashReportScanBytes))
	for {
		line, readErr := reader.ReadString('\n')
		if strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") {
			return p.crashLog, true
		}
		if readErr != nil {
			return "", false
		}
	}
}

// logGxCrashReport writes the one line that keeps a panic visible when the
// exit itself is a deliberate stop: without it the dump stays only in the
// daemon's crash log, where nobody looks after a restart that went well.
func logGxCrashReport(process *gxManagedProcess) {
	path, crashed := process.crashReport()
	if !crashed {
		return
	}
	logging.Warn(fmt.Sprintf("gx-torrent saved a crash report while it was stopping: the detail is in %s", path))
}

// managedShutdownGrace is how long the managed daemon gets to exit after
// SIGTERM. The engine flushes its resume data and closes the storage cleanly on a
// graceful stop, so a move or a verify in progress is not truncated; only after
// this window is the process killed.
const managedShutdownGrace = 45 * time.Second

// Stop asks the daemon to stop (SIGTERM) and waits for it so the engine can save
// its resume data; it is killed after managedShutdownGrace.
func (p *gxManagedProcess) Stop() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed || p.pid <= 0 {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	if err := p.signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, errGxProcessIdentityChanged) {
			return nil
		}
		return err
	}
	timer := time.NewTimer(managedShutdownGrace)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
	}
	// The PID may have exited and been reused during the grace period.
	if err := p.signal(syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, errGxProcessIdentityChanged) {
		return err
	}
	return nil
}

// Detach leaves the daemon running when Gextto exits: the next Gextto start
// adopts it (same binary and options) instead of restarting every transfer.
func (p *gxManagedProcess) Detach() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

// gxStopLeftoverDaemon stops a managed gx-torrent left running by a previous
// Gextto run when another engine is now active: it would hold the peer port
// and keep transferring outside Gextto's control. A daemon without a
// fingerprint was not started by Gextto and is left alone.
func gxStopLeftoverDaemon(cfg *Config) {
	settings, err := gxTorrentSettingsFromConfig(cfg)
	if err != nil {
		return
	}
	probe := &gxTorrentEngine{settings: settings, client: &http.Client{Timeout: 2 * time.Second}}
	probe.settings.Timeout = 2 * time.Second
	health, ok := probe.health()
	if !ok || !health.ownedBy(cfg) || !gxPidAlive(health.Pid) {
		return
	}
	logging.Info(fmt.Sprintf("⏹️ Stopping gx-torrent %s: another torrent engine is now active", health.Version))
	gxStopPid(health.Pid)
}

// gxStopPid stops a daemon known only by its pid and waits for it to exit. The
// start time is captured once and checked before every signal, so a PID reused
// during the grace period is never killed by this stop.
func gxStopPid(pid int) {
	startTime, ok := gxProcessStartTime(pid)
	if !ok || !gxPidAlive(pid) {
		return
	}
	signal := func(sig syscall.Signal) bool {
		alive, same := gxProcessMatches(pid, startTime)
		return alive && same && syscall.Kill(pid, sig) == nil
	}
	if !signal(syscall.SIGTERM) {
		return
	}
	deadline := time.Now().Add(managedShutdownGrace)
	for time.Now().Before(deadline) {
		alive, same := gxProcessMatches(pid, startTime)
		if !alive || !same {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	_ = signal(syscall.SIGKILL)
}

// gxCrashBudget records the failed life cycles of the managed daemon and
// decides when Gextto must stop restarting it. Only events inside the window
// count, so a daemon that stays up long enough earns back its retries. It is a
// pure helper so the policy is unit-testable without spawning processes.
type gxCrashBudget struct {
	window time.Duration
	max    int
	events []time.Time
}

// register adds one failure and reports whether the restart budget is spent.
func (b *gxCrashBudget) register(now time.Time) bool {
	b.events = append(b.events, now)
	kept := b.events[:0]
	for _, at := range b.events {
		if now.Sub(at) <= b.window {
			kept = append(kept, at)
		}
	}
	b.events = kept
	return len(b.events) >= b.max
}

// len reports how many failures are currently inside the window.
func (b *gxCrashBudget) len() int { return len(b.events) }

// notifyEvent sends a lifecycle notification when a notifier is wired. Best
// effort: a failure to notify must never affect supervision.
func (e *gxTorrentEngine) notifyEvent(event string, data map[string]any) {
	if e == nil || e.notifier == nil {
		return
	}
	notifier := e.notifier
	go func() {
		defer recoverGoroutine("gx-torrent notifier")
		if err := notifier.NotifyEvent(event, data); err != nil {
			logging.Warn("gx-torrent notification failed", "event", event, "error", err)
		}
	}()
}

// gxUnstablePauses are the waits before trying gx-torrent again, one per
// exhausted crash budget, when no other engine is available.
var gxUnstablePauses = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// gxUnstablePause returns the wait after the n-th exhausted crash budget
// (n from 0); the last pause repeats.
func gxUnstablePause(n int) time.Duration {
	if n >= len(gxUnstablePauses) {
		n = len(gxUnstablePauses) - 1
	}
	if n < 0 {
		n = 0
	}
	return gxUnstablePauses[n]
}

// gxStableUptime is how long the daemon must stay up before the unstable
// pauses start again from the shortest one.
const gxStableUptime = 30 * time.Minute

// superviseManagedProcess restarts the managed daemon after an unexpected exit
// or a failed start. Once the crash budget is exhausted the daemon is not
// recovering on its own: applyEngineFallback hands the transfers to qBittorrent
// (downloaded on demand), saving the setting and restarting the service. When
// no alternative is available it keeps gx-torrent, in safe mode and with growing
// pauses, instead of restarting the service in a loop.
func (e *gxTorrentEngine) superviseManagedProcess() {
	defer recoverGoroutine("gx-torrent supervisor")
	const restartPause = 5 * time.Second
	newBudget := func() gxCrashBudget { return gxCrashBudget{window: 10 * time.Minute, max: 6} }
	budget := newBudget()
	startSettings := e.settings
	unstable := 0
	startedAt := time.Now()
	rollbackTried := false
	// budgetExhausted reacts to an exhausted crash budget and reports whether
	// the supervisor must stop. It first tries the cheapest fix — restoring the
	// previous gx-torrent binary when the updater kept one — then hands the
	// transfers to qBittorrent when it can be made to work: the chain prefers
	// the managed qBittorrent-nox, downloaded on demand (see
	// engine_fallback.go). Only when no alternative is available does it keep
	// gx-torrent in safe mode with growing pauses, instead of restarting the
	// service in a loop.
	budgetExhausted := func() bool {
		if !rollbackTried {
			rollbackTried = true
			if binary, err := gxTorrentBinary(); err == nil {
				if rolled, rollErr := rollbackGxTorrentBinary(binary); rollErr != nil {
					logging.Error(fmt.Sprintf("Could not restore the previous gx-torrent binary: %v", rollErr))
				} else if rolled {
					logging.Error(fmt.Sprintf("❌ gx-torrent stopped %s in a short time: restoring the previous version of %s",
						countLabel(budget.len(), "time", "times"), binary))
					e.notifyEvent("engine_rollback", map[string]any{"binary": binary, "crashes": budget.len()})
					budget = newBudget()
					unstable = 0
					startSettings.SafeMode = false
					return false
				}
			}
		}
		if applyEngineFallback(context.Background(), e.cfg, BackendGxTorrent, e.notifier) {
			logging.Error(fmt.Sprintf("❌ gx-torrent stopped %s in %s: switching engine and restarting the service",
				countLabel(budget.len(), "time", "times"), logDuration(budget.window)))
			e.processMu.Lock()
			process := e.process
			e.processMu.Unlock()
			if process != nil {
				_ = process.Stop()
			}
			return true
		}
		pause := gxUnstablePause(unstable)
		unstable++
		startSettings.SafeMode = true
		logging.Error(fmt.Sprintf("❌ gx-torrent stopped %s in %s and no other engine is available: transfers are stopped and it is retried in safe mode (without uTP and holepunching) in %s; the reason is in %s",
			countLabel(budget.len(), "time", "times"), logDuration(budget.window), logDuration(pause),
			filepath.Join(e.cfg.DataDir, "gx-torrent", "gx-torrent.crash.log")))
		e.notifyEvent("engine_unstable", map[string]any{
			"crashes":       budget.len(),
			"retry_minutes": int(pause.Minutes()),
		})
		budget = newBudget()
		select {
		case <-e.supervisorStop:
			return true
		case <-time.After(pause):
			return false
		}
	}
	for {
		e.processMu.Lock()
		process := e.process
		closed := e.closed
		e.processMu.Unlock()
		if closed || process == nil {
			return
		}
		// Keep the daemon honest while it runs: a process that stops answering
		// its health endpoint is killed and counts as a failure, instead of
		// keeping the transfers frozen forever.
		watchStop := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			e.watchManagedHealth(process, watchStop)
		}()
		err := process.wait()
		close(watchStop)
		// A ping may still be in flight. Wait for its cancellation before any
		// restart so the old watchdog can never stop the new process.
		<-watchDone
		logGxCrashReport(process)
		e.processMu.Lock()
		closed = e.closed
		replacing := e.replacing
		e.replacing = false
		e.processMu.Unlock()
		if closed {
			return
		}
		if replacing {
			// A deliberate stop to run the updated daemon: start it at once,
			// it is not a crash.
			if restarted, err := startManagedGxTorrent(e.cfg, startSettings); err == nil {
				e.processMu.Lock()
				e.process = restarted
				e.processMu.Unlock()
				startedAt = time.Now()
				continue
			}
		}
		if time.Since(startedAt) >= gxStableUptime {
			unstable = 0
		}
		exit := ""
		if err != nil {
			exit = err.Error()
		}
		logExit := exit
		if logExit == "" {
			logExit = "unexpected exit"
		}
		logging.Error(gxExitText(logExit, budget.len()+1, budget.window))
		e.notifyEvent("engine_crashed", map[string]any{"error": exit, "restarts_in_window": budget.len() + 1})
		if budget.register(time.Now()) && budgetExhausted() {
			return
		}
		select {
		case <-e.supervisorStop:
			return
		case <-time.After(restartPause):
		}
		// Keep retrying the start without re-waiting on the old, already
		// reaped process: a daemon that cannot even be started is a failed
		// recovery too, and counts toward the fallback.
		var restarted *gxManagedProcess
		for {
			var startErr error
			restarted, startErr = startManagedGxTorrent(e.cfg, startSettings)
			if startErr == nil {
				break
			}
			logging.Error("restarting managed gx-torrent failed", "error", startErr, "restarts_in_window", budget.len()+1)
			if budget.register(time.Now()) && budgetExhausted() {
				return
			}
			select {
			case <-e.supervisorStop:
				return
			case <-time.After(restartPause):
			}
		}
		startedAt = time.Now()
		e.processMu.Lock()
		e.process = restarted
		closed = e.closed
		e.processMu.Unlock()
		if closed {
			_ = restarted.Stop()
			return
		}
		logging.Info("✅ gx-torrent is running again after the unexpected stop")
		e.notifyEvent("engine_restarted", map[string]any{"restarts_in_window": budget.len()})
	}
}

// gxListenInterface splits libtorrent's listen_interfaces ("0.0.0.0:6881-6891",
// "wg0:6881", "[::]:6881") into host and port range. The engine binds a single host,
// so the first specific interface wins; wildcard entries and the SSL suffix are
// dropped. Multiple entries no longer discard a usable host behind the first.
func gxListenInterface(value string) (host, ports string) {
	for _, raw := range strings.Split(value, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" || entry == "::" || entry == "*" || entry == "0.0.0.0" {
			continue
		}
		entryHost, entryPorts := splitListenEntry(entry)
		if host == "" && entryHost != "" && entryHost != "0.0.0.0" && entryHost != "::" {
			host = entryHost
		}
		if ports == "" && entryPorts != "" {
			ports = entryPorts
		}
	}
	return host, ports
}

// splitListenEntry parses one `host:port` (IPv6 in brackets) listen entry.
func splitListenEntry(entry string) (host, ports string) {
	if strings.HasPrefix(entry, "[") {
		if end := strings.Index(entry, "]"); end >= 0 {
			host = entry[1:end]
			ports = strings.TrimPrefix(entry[end+1:], ":")
			return host, strings.TrimSuffix(ports, "s")
		}
	}
	colon := strings.LastIndex(entry, ":")
	if colon < 0 {
		return entry, ""
	}
	host = strings.Trim(entry[:colon], "[]")
	ports = strings.TrimSpace(entry[colon+1:])
	return host, strings.TrimSuffix(ports, "s")
}

// gxNetworkArgs translates Gextto's libtorrent network settings into
// gx-torrent flags.
func gxNetworkArgs(cfg *Config) []string {
	lt := cfg.Transfer
	ports := ""
	if lt.PortMin > 0 {
		ports = fmt.Sprintf("%d-%d", lt.PortMin, max(lt.PortMin, lt.PortMax))
	}
	host, listenPorts := gxListenInterface(lt.ListenInterfaces)
	if listenPorts != "" {
		ports = listenPorts
	}
	var args []string
	if ports != "" {
		args = append(args, "-peer-ports", ports)
	}
	if host != "" {
		args = append(args, "-listen-interface", host)
	}
	if iface := strings.TrimSpace(lt.OutgoingInterface); iface != "" {
		args = append(args, "-outgoing-interface", iface)
	}
	encryption := lt.Encryption
	if encryption < 0 || encryption > 2 {
		encryption = 1
	}
	args = append(args, "-encryption", fmt.Sprint(encryption))
	if !lt.Dht {
		args = append(args, "-no-dht")
	}
	if !lt.Pex {
		args = append(args, "-no-pex")
	}
	if !lt.Utp {
		args = append(args, "-no-utp")
	}
	if !lt.Holepunch {
		args = append(args, "-no-holepunch")
	}
	if lt.LimitLanPeers {
		args = append(args, "-limit-lan-peers")
	}
	if !lt.SeedingOutgoingConnections {
		args = append(args, "-no-seeding-outgoing-connections")
	}
	if share := lt.UploadTradingShare; share > 0 && share < 100 {
		args = append(args, "-upload-trading-share", fmt.Sprint(share))
	}
	// The peer policies are on by default in the daemon too: their switches
	// are always passed, so turning one off in Gextto reaches it.
	args = append(args, fmt.Sprintf("-client-filter=%t", lt.ClientFilter))
	if lt.ClientFilter {
		var rules []string
		for _, rule := range strings.FieldsFunc(lt.ClientFilterList, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' || r == ';' }) {
			if rule = strings.TrimSpace(rule); rule != "" {
				rules = append(rules, rule)
			}
		}
		if len(rules) > 0 {
			args = append(args, "-client-filter-list", strings.Join(rules, ","))
		}
	}
	args = append(args, fmt.Sprintf("-tracker-list=%t", lt.TrackerList))
	if u := strings.TrimSpace(lt.TrackerListURL); lt.TrackerList && u != "" {
		args = append(args, "-tracker-list-url", u)
	}
	args = append(args, fmt.Sprintf("-peer-country=%t", lt.PeerCountry))
	if path := strings.TrimSpace(lt.GeoIPFile); lt.PeerCountry && path != "" {
		args = append(args, "-geoip-file", path)
	}
	if !lt.Lsd {
		args = append(args, "-no-lsd")
	}
	if !lt.Upnp {
		args = append(args, "-no-upnp")
	}
	if !lt.Natpmp {
		args = append(args, "-no-natpmp")
	}
	if path := gxIPFilterPath(cfg); path != "" {
		args = append(args, "-ipfilter", path)
	}
	args = append(args, fmt.Sprintf("-ipfilter-trackers=%t", lt.ApplyIpFilter))
	var bans []string
	for _, ban := range strings.FieldsFunc(lt.BannedIPs, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' || r == ';' }) {
		if ban = strings.TrimSpace(ban); ban != "" {
			bans = append(bans, ban)
		}
	}
	if len(bans) > 0 {
		args = append(args, "-banned-ips", strings.Join(bans, ","))
	}
	if bootstrap := strings.TrimSpace(lt.DhtBootstrapNodes); bootstrap != "" && lt.Dht {
		args = append(args, "-dht-bootstrap", bootstrap)
	}
	return args
}

// gxIPFilterPath is the local IP filter file: the configured path, or the
// copy Gextto downloads from a configured URL.
func gxIPFilterPath(cfg *Config) string {
	target := strings.TrimSpace(cfg.Transfer.IpFilterPath)
	if target == "" {
		return ""
	}
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		target = filepath.Join(cfg.DataDir, "ipfilter.dat")
	}
	if !fileExists(target) {
		return ""
	}
	return target
}

// gxEnsureIPFilter makes sure the configured IP filter is stored locally before
// the managed daemon starts, so it is passed with -ipfilter. A URL is downloaded
// (gzip/zip decoded); a local path is left to gxIPFilterPath. `force` downloads
// even when the cached file is recent: it is used at service boot, so the daemon
// always starts with a fresh list; a later supervisor restart reuses the file.
func gxEnsureIPFilter(cfg *Config, force bool) bool {
	if cfg == nil {
		return false
	}
	target := strings.TrimSpace(cfg.Transfer.IpFilterPath)
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		return false
	}
	path := filepath.Join(cfg.DataDir, "ipfilter.dat")
	if !force {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < 24*time.Hour {
			return false
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		logging.Warn("cannot create the data directory for the IP filter", "error", err)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	data, notModified, errMessage := fetchIpfilterNotModified(ctx, cfg.DataDir, path, target)
	if errMessage != "" {
		logging.Warn(fmt.Sprintf("⚠️ Could not download the IP filter from %s (%s): keeping the previous list", target, errMessage))
		return false
	}
	if notModified {
		// The server says the list is the one already on disk: refresh its
		// date so the next check is in a day, and leave the filter in force.
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		logging.Info("🛡️ IP filter unchanged on the server: keeping the list already in force")
		return true
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		logging.Warn(fmt.Sprintf("⚠️ Could not save the IP filter to %s: %v", path, err))
		return false
	}
	logging.Info(fmt.Sprintf("🛡️ IP filter updated: %s saved to %s", formatBytes(int64(len(data))), path))
	return true
}

// gxDLNAFolders returns the library folders the DLNA media server shows beside
// the torrents, and the folders inside them it must never show. The explicit
// gxtorrent_dlna_folders list (";"-separated) wins; when it is empty the
// library is derived from the configuration with no disk access: the archive
// root (movies, and series without an explicit path) and the folder holding
// each series' explicit archive path (on this setup SerieTVArchivio). Nested
// folders collapse into their outermost one. Gextto's trash is excluded.
func gxDLNAFolders(cfg *Config) (folders, exclude []string) {
	var candidates []string
	for _, f := range strings.Split(cfg.Settings[settingGxtorrentDlnaFolders], ";") {
		if f = strings.TrimSpace(f); f != "" {
			candidates = append(candidates, f)
		}
	}
	if len(candidates) == 0 {
		if cfg.ArchiveRoot != nil {
			candidates = append(candidates, *cfg.ArchiveRoot)
		}
		for i := range cfg.Series {
			if p := strings.TrimSpace(cfg.Series[i].ArchivePath); p != "" {
				candidates = append(candidates, filepath.Dir(p))
			}
		}
	}
	var cleaned []string
	for _, c := range candidates {
		if c = filepath.Clean(strings.TrimSpace(c)); filepath.IsAbs(c) && c != string(filepath.Separator) {
			cleaned = append(cleaned, c)
		}
	}
	sort.Strings(cleaned)
	for _, c := range cleaned {
		nested := false
		for _, kept := range folders {
			if c == kept || strings.HasPrefix(c, kept+string(filepath.Separator)) {
				nested = true
				break
			}
		}
		if !nested {
			folders = append(folders, c)
		}
	}
	if cfg.TrashPath != nil && strings.TrimSpace(*cfg.TrashPath) != "" {
		exclude = append(exclude, filepath.Clean(*cfg.TrashPath))
	}
	return folders, exclude
}
