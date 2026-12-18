package gextto

import (
	"context"
	"fmt"
	"sync"

	"github.com/buzzqw/gextto/internal/logging"
)

// NewAppState builds the shared daemon state. It exists so `cmd/gexttod` (a
// different package) can construct the state whose fields stay unexported for
// the in-package web handlers.
func NewAppState(
	cfg *Config,
	configPath string,
	i18n *I18nDb,
	db *Database,
	archive *Archive,
	comics *ComicsDb,
	engine *Engine,
	notifier *Notifier,
	tmdb *TmdbClient,
) *AppState {
	backgroundContext, stopBackgroundContext := context.WithCancel(context.Background())
	state := &AppState{
		cfg:             cfg,
		config_path:     configPath,
		i18n:            i18n,
		db:              db,
		archive:         archive,
		comics:          comics,
		engine:          engine,
		torrent_events:  &EventLog{},
		notifier:        notifier,
		tmdb:            tmdb,
		last_cycle:      &CycleState{},
		cycle_lock:      &sync.Mutex{},
		rename_progress: &RenameProgress{},
		config_cache:    &ConfigCache{},
		jobs:            NewJobManager(2, 50),
		bgStop:          make(chan struct{}),
		bgContext:       backgroundContext,
		bgCancel:        stopBackgroundContext,
		rate_history:    newRateHistory(rateHistoryLen),
		latency_guard:   newLatencyGuard(),
		subtitle_auto:   newSubtitleAutoState(),
	}
	// Every notification attempt is recorded, so the Notifications page can
	// answer "did it arrive, and through which channel".
	InstallNotificationLog(db)
	// Install the configured transfer backend. A refused activation (invalid
	// path mappings, a missing binary, a port conflict) leaves the daemon with
	// the UI up and the transfers stopped; the engine supervisor then picks an
	// alternative engine or reports recovery (see engine_fallback.go).
	if err := ConfigureTorrentEngine(state, cfg); err != nil {
		logging.Warn("torrent backend activation refused; transfers stay stopped until the backend is fixed", "error", err)
		state.setActiveEngine(nil)
	}
	// gx-ed2k was retired in favour of aMule; stop a daemon an older Gextto
	// left running in its own scope (it would hold the Kad port aMule needs).
	// Its data folder goes too, once the daemon is stopped.
	retiredDataDir := ""
	if cfg != nil {
		retiredDataDir = cfg.DataDir
	}
	go func() {
		stopRetiredGxEd2k()
		removeRetiredGxEd2kData(retiredDataDir)
	}()
	// A pending migration manifest for the active backend is re-imported here:
	// re-adding is idempotent and the manifest is marked completed on success.
	if engine := ActiveTorrentBackend(state); engine.Name() != "none" {
		if imported, warnings, importErr := ImportMigrationManifest(state, cfg); importErr != nil {
			logging.Warn("migration import failed", "error", importErr)
		} else {
			for _, warning := range warnings {
				logging.Warn("migration import warning", "detail", warning)
			}
			if imported > 0 {
				logging.Info("migration import completed", "imported", imported)
			}
		}
	}
	// A scoring-weight change invalidates the stored quality scores: recompute
	// them now, before the first cycle, so an edited weight cannot look like an
	// upgrade and re-download the library. Runs only when the weights changed.
	if !cfg.DryRun {
		if updated, err := db.SyncScoresWithSettings(cfg); err != nil {
			logging.Warn("stored score refresh failed", "error", err)
		} else if updated > 0 {
			logging.Info(fmt.Sprintf("The scoring settings changed: %s updated", countLabel(updated, "stored score", "stored scores")))
		}
	}
	return state
}
