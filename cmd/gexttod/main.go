// Command gexttod is the gextto daemon: a self-contained media acquisition and
// archiving service (Go implementation of gextto).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gextto "github.com/buzzqw/gextto"
	"github.com/buzzqw/gextto/internal/cache"
	"github.com/buzzqw/gextto/internal/constants"
	"github.com/buzzqw/gextto/internal/debugpprof"
	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/messages"
	"github.com/buzzqw/gextto/internal/tui"
)

func main() {
	command := gextto.Parse(os.Args[1:])
	switch command.Kind {
	case gextto.CommandVersion:
		fmt.Println(gextto.VersionString())
		return
	case gextto.CommandHelp:
		fmt.Print(gextto.Usage())
		return
	case gextto.CommandUpdate:
		if err := gextto.Run(context.Background(), command.Options); err != nil {
			fmt.Fprintln(os.Stderr, "update failed:", err)
			os.Exit(1)
		}
		return
	case gextto.CommandMigrate:
		report, err := gextto.MigrateDataDir(command.From, command.To)
		encoded, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(encoded))
		if err != nil {
			fmt.Fprintln(os.Stderr, "migrate failed:", err)
			os.Exit(1)
		}
		return
	case gextto.CommandTUI:
		err := tui.Run(context.Background(), tui.Options{
			URL:  command.TUIURL,
			Lang: command.TUILang,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "tui:", err)
			os.Exit(1)
		}
		return
	default:
		if err := runDaemon(command.DryRun, command.Config); err != nil {
			fmt.Fprintln(os.Stderr, "gexttod:", err)
			os.Exit(1)
		}
	}
}

func runDaemon(dryRun bool, configOption *string) error {
	// Before anything is allocated: the THP switch only covers pages collapsed
	// after it (thp_*.go), and the GC default decides how far the heap grows
	// over a search (gc.go).
	disableTransparentHugePages()
	applyGCDefault()
	configPath := "gextto.json"
	if configOption != nil {
		configPath = *configOption
	}

	cfg, err := gextto.LoadConfig(configPath)
	if err != nil {
		return err
	}
	if dryRun {
		cfg.DryRun = true
	}
	dirWarnings, err := cfg.PrepareDirsReport()
	if err != nil {
		return err
	}
	if err := gextto.CleanupMovieRequirements(cfg.DataDir); err != nil {
		logging.Warn("movie requirements cleanup failed", "error", err)
	} else if reloaded, err := gextto.LoadConfig(configPath); err == nil {
		// The cleanup may have rewritten movie rows: start from them.
		reloaded.DryRun = cfg.DryRun
		cfg = reloaded
	}

	cache.Init(cfg.DataDir)

	closeLog := logging.Init(cfg.DataDir, "gextto.log", 5*1024*1024, 4)
	defer closeLog()
	filter := "info"
	if cfg.DebugEnabled() {
		filter = "debug"
	}
	if env := os.Getenv("GEXTTO_LOG"); env != "" {
		filter = env
	}
	logging.SetLevel(filter)
	// The data-folder lock comes before the databases: a second instance must
	// stop here, not after opening SQLite, the archive and the acquisition
	// recorder. The interface port is checked at the same point: a process
	// that does not hold the lock can still be sitting on the address.
	releaseLock, err := gextto.AcquireInstanceLock(cfg.DataDir)
	if err != nil {
		logging.Error("Cannot start: the data folder is already in use by another Gextto. Stop that instance and try again.", "data folder", cfg.DataDir)
		return err
	}
	defer releaseLock()
	if conflicts := gextto.ListenConflicts(&cfg); len(conflicts) > 0 {
		logging.Error("Cannot start: another Gextto is already listening on the interface address. Stop it, or start this copy on other ports.", "address", strings.Join(conflicts, ", "))
		return fmt.Errorf("another Gextto is already listening on %s: stop it first (systemctl --user stop gextto, or systemctl stop gextto when it is the system service), or start this copy on other ports with GEXTTO_LISTEN and GEXTTO_ENGINE_LISTEN", strings.Join(conflicts, ", "))
	}
	gextto.WarnIfAudioCleanupUnavailable(&cfg)
	for _, warning := range dirWarnings {
		logging.Warn("a configured folder is not available; Gextto starts anyway, fix the path in Configuration", "folder", warning)
	}
	// Opt-in profiling on loopback only (GEXTTO_PPROF=127.0.0.1:6061).
	debugpprof.StartFromEnv("GEXTTO_PPROF", func(format string, args ...any) {
		logging.Info(fmt.Sprintf(format, args...))
	})

	db, err := gextto.OpenDatabase(filepath.Join(cfg.DataDir, constants.DefaultDBFile))
	if err != nil {
		return err
	}
	defer db.Close()
	// Where a trashed entry came from (so it can be restored) lives in the
	// database; the startup prune imports the old in-trash file, if any, and
	// drops the rows of entries no longer in the trash. In test mode nothing is
	// touched.
	gextto.SetTrashJournalDB(db)
	if !cfg.DryRun {
		gextto.PruneTrashJournal(cfg.ResolveTrashPath())
	}
	// Store the story of each download (log lines with a torrent hash); stopped
	// before the database closes, after flushing the pending events.
	stopAcquisitions := gextto.StartAcquisitionRecorder(db)
	defer stopAcquisitions()
	archive, err := gextto.OpenArchive(filepath.Join(cfg.DataDir, constants.DefaultArchiveFile))
	if err != nil {
		return err
	}
	defer archive.Close()
	comics, err := gextto.OpenComicsDb(filepath.Join(cfg.DataDir, "gextto_comics.db"))
	if err != nil {
		return err
	}
	defer comics.Close()
	engine := gextto.NewEngine().WithDB(db)
	i18n, err := gextto.OpenI18nDb(filepath.Join(cfg.DataDir, constants.DefaultConfigFile))
	if err != nil {
		return err
	}
	defer i18n.Close()
	if _, err := i18n.SeedDefaultTranslations(); err != nil {
		logging.Warn("translation seeding failed", "error", err)
	}
	if language, err := i18n.Language(); err == nil {
		messages.SetLanguage(language)
	}

	// Reclaim an oversized WAL and verify integrity, as the daemon does at
	// startup.
	logCheckpoint("series", db.Checkpoint)
	logCheckpoint("archive", archive.Checkpoint)
	logCheckpoint("comics", comics.Checkpoint)
	logCheckpoint("config", i18n.Checkpoint)

	for _, check := range []struct {
		name     string
		run      func() ([]string, error)
		rowCount func() int64
	}{
		{constants.DefaultDBFile, db.QuickCheck, db.RowCount},
		{constants.DefaultArchiveFile, archive.QuickCheck, archive.RowCount},
		{"gextto_comics.db", comics.QuickCheck, comics.RowCount},
		{constants.DefaultConfigFile, i18n.QuickCheck, i18n.RowCount},
	} {
		rows, checkErr := check.run()
		switch {
		case checkErr != nil:
			logging.Warn("integrity check not executed", "database", check.name, "error", checkErr)
		case len(rows) == 1 && rows[0] == "ok":
			size := int64(0)
			if info, statErr := os.Stat(filepath.Join(cfg.DataDir, check.name)); statErr == nil {
				size = info.Size()
			}
			logging.Debug("integrity check: ok", "database", check.name, "rows", check.rowCount(), "size", logging.HumanBytesI64(size))
		default:
			logging.Error("Database damaged: "+check.name+" failed its integrity check. Restore it from a backup (Maintenance → Backup)", "detail", joinRows(rows))
		}
	}

	if engine := gextto.ApplyEngineOverride(&cfg); engine != "" {
		logging.Info("torrent engine forced by the environment for this run", "engine", engine, "env", gextto.EngineOverrideEnv)
	}
	// Files whose audio cleanup the previous run did not finish are queued
	// again; the worker starts only when there is something to clean.
	gextto.ResumeAudioCleanup(&cfg, db)
	state := gextto.NewAppState(
		&cfg,
		configPath,
		i18n,
		db,
		archive,
		comics,
		engine,
		gextto.FromConfig(&cfg),
		gextto.NewTmdbClientWithLanguage(cfg.TmdbAPIKey, cfg.TmdbLanguage()),
	)
	// --dry-run is a command-line switch, not a setting: keep it in force even
	// when the operator changes dry-run from the interface.
	state.SetDryRunForced(dryRun)

	serveErr := gextto.Serve(state)
	if shutdownErr := gextto.ShutdownTorrentEngine(state); shutdownErr != nil {
		logging.Error("torrent engine shutdown failed", "error", shutdownErr)
	}
	logCheckpoint("series", db.Checkpoint)
	logCheckpoint("archive", archive.Checkpoint)
	logCheckpoint("comics", comics.Checkpoint)
	logCheckpoint("config", i18n.Checkpoint)
	if serveErr != nil {
		logging.Error(fmt.Sprintf("❌ The web interface stopped: %v", serveErr))
	}
	closeLog()
	return serveErr
}

// logCheckpoint runs a SQLite checkpoint and logs a warning on failure instead
// of silently ignoring it: a failed checkpoint (disk full, read-only database)
// is worth surfacing but must not prevent a clean shutdown.
func logCheckpoint(database string, checkpoint func() error) {
	if err := checkpoint(); err != nil {
		logging.Warn("SQLite checkpoint failed", "database", database, "error", err)
	}
}

func joinRows(rows []string) string {
	out := ""
	for index, row := range rows {
		if index > 0 {
			out += " | "
		}
		out += row
	}
	return out
}
