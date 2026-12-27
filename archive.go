package gextto

import (
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
	"github.com/buzzqw/gextto/internal/models"
	"github.com/buzzqw/gextto/internal/utils"
	"modernc.org/sqlite"
)

// Archive is the durable catalogue of every release that passed through the
// daemon, backed by its own SQLite database with an FTS5 index over titles.
type Archive struct {
	db   *sql.DB
	path string
	// readDB is a second handle used by the read paths: search, browse, the
	// counters and the SQL preview. The write handle keeps a single connection,
	// so a long scan used to hold it — and the whole daemon — for its whole
	// duration. WAL lets a reader work while a write or another scan runs. It is
	// nil when the second handle could not be opened, and every read path then
	// falls back to db.
	readDB *sql.DB
}

// Close closes the underlying SQLite connections (see Database.Close).
func (a *Archive) Close() error {
	if a == nil || a.db == nil {
		return nil
	}
	if a.readDB != nil {
		_ = a.readDB.Close()
		a.readDB = nil
	}
	return a.db.Close()
}

// reader returns the handle the read paths must use: the second connection when
// it is available, the main one otherwise.
func (a *Archive) reader() *sql.DB {
	if a.readDB != nil {
		return a.readDB
	}
	return a.db
}

// RowCount returns the number of rows stored in the archive database.
func (a *Archive) RowCount() int64 {
	if a == nil {
		return 0
	}
	return ConnectionRowCount(a.db)
}

// ArchiveEntry is one row of the archive with the parsed release attached.
type ArchiveEntry struct {
	ID           int64           `json:"id"`
	Title        string          `json:"title"`
	Magnet       string          `json:"magnet"`
	Source       string          `json:"source"`
	QualityScore int64           `json:"quality_score"`
	AddedAt      string          `json:"added_at"`
	Release      *models.Release `json:"release,omitempty"`
}

// ArchivePage is a page of archive entries plus pagination metadata.
type ArchivePage struct {
	Items []ArchiveEntry `json:"items"`
	Total int64          `json:"total"`
	Page  int            `json:"page"`
	Pages int            `json:"pages"`
}

// archiveSchema creates the archive. A release is unique by its exact magnet
// (or `.torrent` URL), enforced through magnet_key, a 16-byte digest of it: a
// UNIQUE index on the magnet text itself (≈400 bytes with the tracker list)
// was 207 MB of a 572 MB archive. Titles are searched through archive_fts; the
// index on lower(title) only recognises a title already archived.
// feed_url is the feed line a listing came from (see models.Release.FeedURL):
// it is what lets the archive stop trying the `.torrent` links of a feed
// removed from Sources. Empty for the rows archived before it existed and for
// the indexer results.
const archiveSchema = `CREATE TABLE IF NOT EXISTS archive (id INTEGER PRIMARY KEY, title TEXT NOT NULL, magnet TEXT NOT NULL, magnet_key BLOB NOT NULL UNIQUE, magnet_hash TEXT, source TEXT, feed_url TEXT DEFAULT '', quality_score INTEGER, added_at TEXT NOT NULL); CREATE INDEX IF NOT EXISTS idx_archive_added ON archive(added_at DESC); CREATE VIRTUAL TABLE IF NOT EXISTS archive_fts USING fts5(title, content='archive', content_rowid='id'); CREATE TRIGGER IF NOT EXISTS archive_fts_ai AFTER INSERT ON archive BEGIN INSERT INTO archive_fts(rowid,title) VALUES (new.id,new.title); END; CREATE TRIGGER IF NOT EXISTS archive_fts_ad AFTER DELETE ON archive BEGIN INSERT INTO archive_fts(archive_fts,rowid,title) VALUES('delete',old.id,old.title); END; CREATE TRIGGER IF NOT EXISTS archive_fts_au AFTER UPDATE OF title ON archive BEGIN INSERT INTO archive_fts(archive_fts,rowid,title) VALUES('delete',old.id,old.title); INSERT INTO archive_fts(rowid,title) VALUES(new.id,new.title); END;`

// archiveMagnetKeySQL is the SQL function computing magnet_key.
const archiveMagnetKeySQL = "gextto_magnet_key"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(archiveMagnetKeySQL, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch value := args[0].(type) {
		case string:
			return archiveMagnetKeyString(value), nil
		case []byte:
			return archiveMagnetKey(value), nil
		case nil:
			return nil, nil
		default:
			return archiveMagnetKey([]byte(fmt.Sprint(value))), nil
		}
	})
}

// archiveMagnetKey is the first 16 bytes of the SHA-256 of the exact magnet:
// collision-free in practice, so the dedup is the same as on the full text.
func archiveMagnetKey(magnet []byte) []byte {
	sum := sha256.Sum256(magnet)
	return sum[:16]
}

// archiveMagnetKeyString is archiveMagnetKey for a string, hashing through a
// stack buffer so a typical magnet costs no copy on the heap.
func archiveMagnetKeyString(magnet string) []byte {
	var buf [1024]byte
	if len(magnet) > len(buf) {
		return archiveMagnetKey([]byte(magnet))
	}
	return archiveMagnetKey(append(buf[:0], magnet...))
}

// archiveGUIDIdentity is the stable identity of one indexer listing. The source
// is part of it so two indexers that happen to reuse a numeric guid cannot
// collapse into one row.
func archiveGUIDIdentity(source, guid string) string {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return ""
	}
	return "guid:" + strings.TrimSpace(source) + "\n" + guid
}

// archiveIdentity is what magnet_key hashes: the magnet when there is one, the
// indexer's stable guid for a `.torrent`-only listing, otherwise the download
// URL. Jackett regenerates the `/dl/?path=...` URL at every request, so the
// URL alone would archive the same listing again and again. The magnet comes
// first: it names the torrent, while a feed may reuse one guid for another
// torrent (a REPACK replacing a release), and keying that by the guid would
// give the old row the new title and drop the new torrent.
func archiveIdentity(release *models.Release) string {
	if release == nil {
		return ""
	}
	if magnet := strings.TrimSpace(release.Magnet); magnet != "" {
		return magnet
	}
	if guid := archiveGUIDIdentity(release.Source, release.GUID); guid != "" {
		return guid
	}
	if release.TorrentURL != nil {
		return strings.TrimSpace(*release.TorrentURL)
	}
	return ""
}

// migrateArchiveMagnetKey rebuilds an archive created before magnet_key: the
// rows (ids included, so the FTS index stays valid) move to the new table, the
// unused title index goes, and a VACUUM returns the freed pages to the disk.
func migrateArchiveMagnetKey(db *sql.DB) error {
	columns, err := tableColumns(db, "archive")
	if err != nil || len(columns) == 0 || columns["magnet_key"] {
		return err
	}
	started := time.Now()
	logging.Info("archive: rebuilding the table with a compact magnet key (one-off)")
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	steps := []string{
		"CREATE TABLE archive_new (id INTEGER PRIMARY KEY, title TEXT NOT NULL, magnet TEXT NOT NULL, magnet_key BLOB NOT NULL UNIQUE, magnet_hash TEXT, source TEXT, quality_score INTEGER, added_at TEXT NOT NULL)",
		"INSERT OR IGNORE INTO archive_new(id,title,magnet,magnet_key,magnet_hash,source,quality_score,added_at) SELECT id,title,magnet," + archiveMagnetKeySQL + "(magnet),magnet_hash,source,quality_score,added_at FROM archive",
		"DROP TABLE archive",
		"ALTER TABLE archive_new RENAME TO archive",
	}
	for _, step := range steps {
		if _, err := tx.Exec(step); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("archive migration: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := db.Exec(archiveSchema); err != nil {
		return fmt.Errorf("archive schema: %w", err)
	}
	if _, err := db.Exec("VACUUM"); err != nil {
		// The data is migrated; only the file size waits for the next VACUUM.
		logging.Warn("archive: VACUUM after the migration failed", "error", err.Error())
	}
	logging.Info(fmt.Sprintf("The release archive was rebuilt in %s", logDuration(time.Since(started))))
	return nil
}

// archiveInfoHash is the archive's content identity of a magnet: its infohash,
// with a base32 v1 hash turned into the usual 40-char hex so the two spellings
// of the same torrent are one.
func archiveInfoHash(magnet string) (string, bool) {
	hash, ok := utils.MagnetHash(magnet)
	if !ok {
		return "", false
	}
	return normalizeArchiveHash(hash), true
}

// normalizeArchiveHash lowercases a hash and turns a 32-char base32 v1 hash
// into hex; anything else is returned lowercased as it is.
func normalizeArchiveHash(hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if len(hash) == 32 {
		if raw, err := base32.StdEncoding.DecodeString(strings.ToUpper(hash)); err == nil && len(raw) == 20 {
			return hex.EncodeToString(raw)
		}
	}
	return hash
}

// migrateArchiveOneRowPerHash makes the infohash unique in the archive. Rows
// with the same infohash are the same torrent: the same content, listed again
// with another tracker list, another source or a slightly different title.
// Only the newest one is kept, the row Search and the orchestrator already
// picked first, and idx_archive_hash keeps it that way. Rows without a hash
// (`.torrent` URLs) cannot be compared, so they are never touched.
func migrateArchiveOneRowPerHash(db *sql.DB) error {
	var present int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_archive_hash'").Scan(&present); err != nil || present > 0 {
		return err
	}
	started := time.Now()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	rows, err := tx.Query("SELECT id, magnet_hash FROM archive WHERE length(magnet_hash)=32")
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	type spelled struct {
		id   int64
		hash string
	}
	var base32Rows []spelled
	for rows.Next() {
		var row spelled
		if err := rows.Scan(&row.id, &row.hash); err != nil {
			rows.Close()
			_ = tx.Rollback()
			return err
		}
		base32Rows = append(base32Rows, row)
	}
	rows.Close()
	for _, row := range base32Rows {
		if _, err := tx.Exec("UPDATE archive SET magnet_hash=?1 WHERE id=?2", normalizeArchiveHash(row.hash), row.id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	result, err := tx.Exec("DELETE FROM archive WHERE magnet_hash<>'' AND id NOT IN (SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY magnet_hash ORDER BY added_at DESC, id DESC) AS rn FROM archive WHERE magnet_hash<>'') WHERE rn=1)")
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("archive dedup: %w", err)
	}
	removed, _ := result.RowsAffected()
	if _, err := tx.Exec("CREATE UNIQUE INDEX idx_archive_hash ON archive(magnet_hash) WHERE magnet_hash<>''"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("archive dedup index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if removed > 0 {
		if _, err := db.Exec("VACUUM"); err != nil {
			logging.Warn("archive: VACUUM after the dedup failed", "error", err.Error())
		}
		logging.Info(fmt.Sprintf("The release archive now keeps one row per torrent: %s removed in %s",
			countLabel(removed, "duplicate", "duplicates"), logDuration(time.Since(started))))
	}
	return nil
}

// OpenArchive opens (creating if needed) the archive database at path.
func OpenArchive(path string) (*Archive, error) {
	db, err := OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	if err := HardenConnection(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateArchiveMagnetKey(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(archiveSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("archive schema: %w", err)
	}
	// Existing archives learn the feed of the rows archived from now on; the
	// old rows keep an empty value and behave as before.
	if err := ensureColumn(db, "archive", "feed_url", "TEXT DEFAULT ''"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("archive schema: %w", err)
	}
	if err := migrateArchiveOneRowPerHash(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The plain title index is never used (titles are matched through FTS or
	// lower(title) LIKE): it only cost space and write time. The one on
	// lower(title) answers archiveInsertLinkSQL, which would otherwise read the
	// whole archive for every new link.
	_, _ = db.Exec("DROP INDEX IF EXISTS idx_archive_title")
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_archive_title_lower ON archive(lower(title))"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("archive title index: %w", err)
	}
	var archiveCount int64
	if err := db.QueryRow("SELECT COUNT(*) FROM archive").Scan(&archiveCount); err != nil {
		_ = db.Close()
		return nil, err
	}
	var indexedCount int64
	if err := db.QueryRow("SELECT COUNT(*) FROM archive_fts").Scan(&indexedCount); err != nil {
		_ = db.Close()
		return nil, err
	}
	// I conteggi possono coincidere mentre l'indice è disallineato (es. rebuild
	// interrotto): FTS5 con content= mantiene una riga vuota per le righe non
	// indicizzate, quindi il solo COUNT non basta. Verifichiamo l'indice contro
	// la tabella dei contenuti e ricostruiamo solo se davvero necessario.
	needsRebuild := archiveCount != indexedCount
	if !needsRebuild {
		if _, err := db.Exec("INSERT INTO archive_fts(archive_fts, rank) VALUES('integrity-check', 1)"); err != nil {
			needsRebuild = true
		}
	}
	if needsRebuild {
		logging.Warn("archive FTS index out of sync; rebuilding", "rows", archiveCount)
		if _, err := db.Exec("INSERT INTO archive_fts(archive_fts) VALUES ('rebuild')"); err != nil {
			_ = db.Close()
			return nil, err
		}
		logging.Info("archive FTS index rebuilt", "rows", archiveCount)
	}
	// Hashes are stored normalized (lowercase hex), so the lookups by hash use
	// idx_archive_hash: the older expression index only cost write time.
	_, _ = db.Exec("DROP INDEX IF EXISTS idx_archive_magnet_lower")
	return &Archive{db: db, path: path, readDB: openArchiveReader(path)}, nil
}

// openArchiveReader opens the second handle for the archive's read paths, or
// returns nil when it cannot be opened: the archive then keeps reading on the
// main connection, exactly as before, instead of failing.
//
// It is not opened with mode=ro on purpose. A WAL database needs its -shm file,
// and a read-only handle cannot create it; the connection is opened read-write
// and immediately restricted with query_only, so it behaves as a reader while
// SQLite keeps its normal WAL bookkeeping.
func openArchiveReader(path string) *sql.DB {
	dsn := sqliteDSN(path, false,
		"busy_timeout(10000)",
		"query_only(1)",
		"cache_size("+sqliteCacheSizeKiB+")",
	)
	reader, err := sql.Open("sqlite", dsn)
	if err != nil {
		logging.Debug("the archive will be read on the main connection: the second handle is not available", "error", err)
		return nil
	}
	// Two readers serve the UI and one background job; more would only multiply
	// the page cache measured in sqlite.go.
	reader.SetMaxOpenConns(2)
	if err := reader.Ping(); err != nil {
		_ = reader.Close()
		logging.Debug("the archive will be read on the main connection: the second handle is not available", "error", err)
		return nil
	}
	return reader
}

// archiveInsertSQL and archiveRefreshSQL archive one release: ?1 title, ?2
// magnet or `.torrent` URL, ?3 infohash or NULL, ?4 source, ?5 quality score,
// ?6 identity key, ?7 feed line. The key is the infohash magnet, the indexer
// guid for a `.torrent`-only listing, or the URL as a last resort (see
// archiveIdentity). The refresh runs only when the insert was ignored. A single
// upsert with two conflict targets measured 71 ms per 1000 releases against
// 54 ms.
//
// archiveRefreshSQL keeps magnet_key: the key belongs to the listing, so a
// magnet arriving from another source must not steal it. archiveRefreshKeySQL
// refreshes a listing by that stable key and upgrades a guid-keyed row from
// its ephemeral URL to the magnet once one is known. The feed line follows the
// source, because it describes the link the row holds: a listing re-archived
// from an indexer clears it.
const (
	archiveInsertSQL = "INSERT OR IGNORE INTO archive(title,magnet,magnet_key,magnet_hash,source,feed_url,quality_score,added_at) VALUES (?1,?2,?6,?3,?4,?7,?5,datetime('now'))"
	// archiveInsertLinkSQL is archiveInsertSQL for a listing with only a
	// `.torrent` link: it enters only when its title is not already there with a
	// magnet or with a link seen in the last day. Without it every cycle wrote
	// again the thousands of copies the night merge had just removed. An older
	// link may be gone from its indexer, so there the new one is let in and the
	// night keeps it.
	archiveInsertLinkSQL = `INSERT OR IGNORE INTO archive(title,magnet,magnet_key,magnet_hash,source,feed_url,quality_score,added_at)
		SELECT ?1,?2,?6,?3,?4,?7,?5,datetime('now') WHERE trim(?1)='' OR NOT EXISTS (
			SELECT 1 FROM archive WHERE lower(title)=lower(?1) AND (magnet LIKE 'magnet:%' OR added_at>=datetime('now','-1 day')))`
	// A link-only listing of a torrent already archived must not replace its
	// durable magnet with an ephemeral URL: keep the magnet, refresh the rest.
	archiveRefreshSQL    = "UPDATE archive SET title=?1, magnet=CASE WHEN ?2 LIKE 'magnet:%' THEN ?2 ELSE magnet END, source=?4, feed_url=?7, quality_score=?5, added_at=datetime('now') WHERE magnet_hash<>'' AND magnet_hash=?3 AND magnet_key<>?6"
	archiveRefreshKeySQL = "UPDATE OR IGNORE archive SET title=?1, magnet=CASE WHEN COALESCE(magnet_hash,'')='' THEN ?2 ELSE magnet END, magnet_hash=COALESCE(NULLIF(magnet_hash,''), ?3), source=?4, feed_url=?7, quality_score=?5, added_at=datetime('now') WHERE magnet_key=?6"
	// The same torrent is already archived under another listing: a link-only
	// copy that has just learned its infohash is redundant and must go, or the
	// archive keeps a second row without a magnet and the archive pass keeps
	// proposing the ephemeral link.
	archiveDeleteLinkSQL = "DELETE FROM archive WHERE magnet_key=?1 AND COALESCE(magnet_hash,'')='' AND EXISTS (SELECT 1 FROM archive AS other WHERE other.magnet_hash=?2 AND other.magnet_key<>?1)"
)

// archiveIdentityProbe bounds the parameters of one identity lookup: a short
// statement keeps the plan on the unique index whatever the batch size.
const archiveIdentityProbe = 400

// archivePlaceholders writes "?,?,?" for n bound values.
func archivePlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// knownArchiveIdentities asks about the identities of this batch only. A cycle
// sees the same releases again and again, and skipping their write also skips
// the FTS5 rewrite the ignored insert used to trigger; reading the whole
// archive to find them, though, cost more than the writes it saved once the
// archive was large (2026-11-06: a 1000-row batch into a 50,000-row archive
// went from 38 to 125 ms and from 3 to 17 MiB). These probes run on the two
// unique indexes, which is what the write would have resolved anyway.
func (a *Archive) knownArchiveIdentities(keys [][]byte, hashes []string) (map[string]struct{}, map[string]struct{}) {
	knownKeys, err := a.probeArchiveKeys(keys)
	if err != nil {
		logging.Debug("the archived listings could not be checked; the batch writes every release", "error", err)
		return nil, nil
	}
	knownHashes, err := a.probeArchiveHashes(hashes)
	if err != nil {
		logging.Debug("the archived torrents could not be checked; the batch writes every release", "error", err)
		return nil, nil
	}
	return knownKeys, knownHashes
}

// probeArchiveKeys returns the keys of this batch that the archive holds.
func (a *Archive) probeArchiveKeys(keys [][]byte) (map[string]struct{}, error) {
	found := make(map[string]struct{}, len(keys))
	for start := 0; start < len(keys); start += archiveIdentityProbe {
		end := start + archiveIdentityProbe
		if end > len(keys) {
			end = len(keys)
		}
		part := keys[start:end]
		args := make([]any, len(part))
		for i := range part {
			args[i] = part[i]
		}
		rows, err := a.reader().Query("SELECT magnet_key FROM archive WHERE magnet_key IN ("+archivePlaceholders(len(part))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key []byte
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			found[string(key)] = struct{}{}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// probeArchiveHashes returns the infohashes of this batch that the archive holds.
func (a *Archive) probeArchiveHashes(hashes []string) (map[string]struct{}, error) {
	found := make(map[string]struct{}, len(hashes))
	for start := 0; start < len(hashes); start += archiveIdentityProbe {
		end := start + archiveIdentityProbe
		if end > len(hashes) {
			end = len(hashes)
		}
		part := hashes[start:end]
		args := make([]any, len(part))
		for i := range part {
			args[i] = part[i]
		}
		rows, err := a.reader().Query("SELECT magnet_hash FROM archive WHERE magnet_hash<>'' AND magnet_hash IN ("+archivePlaceholders(len(part))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				rows.Close()
				return nil, err
			}
			found[hash] = struct{}{}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// SaveBatch archives releases: one row per magnet/listing and per infohash.
func (a *Archive) SaveBatch(releases []models.Release, cfg *Config) error {
	// Spezza il batch in transazioni più piccole: un'unica transazione da
	// migliaia di righe con l'indice FTS5 generava un WAL enorme (osservato
	// ~458 MB) e una finestra di scrittura molto lunga. Con chunk da 1000
	// righe il WAL resta nell'ordine di pochi MB e un crash recupera un
	// insieme di transazioni più piccolo (l'atomicità resta per chunk).
	for start := 0; start < len(releases); start += 1000 {
		end := start + 1000
		if end > len(releases) {
			end = len(releases)
		}
		if err := a.saveChunk(releases[start:end], cfg); err != nil {
			return err
		}
		// Trunca il WAL tra i chunk: la write amplification FTS5 non si
		// accumula fino al riavvio.
		_ = a.Checkpoint()
	}
	return nil
}

// archivePending is one release of a chunk with the values the write needs.
// The pre-pass computes them once, for the identity probe and for the insert,
// so a release cannot be skipped for a different reason in the two places.
type archivePending struct {
	args      []any
	key       []byte
	hash      any
	hashText  string
	hasMagnet bool
}

// pendingArchiveRows turns the chunk into the rows the write will consider,
// in the same order and with the same filters a direct pass would apply.
func pendingArchiveRows(releases []models.Release, cfg *Config) []archivePending {
	pending := make([]archivePending, 0, len(releases))
	for i := range releases {
		r := &releases[i]
		// Content filters are also an archive-ingestion boundary: releases that
		// the user marked as excluded must not accumulate in the durable archive
		// just because the scrape found them before candidate evaluation.
		if cfg != nil && titleIsContentFiltered(r.Title, cfg.ContentFilters) {
			continue
		}
		// RSS sources such as Jackett can expose only a `.torrent` URL.
		// Do not collapse all those releases into one empty unique magnet.
		source := r.Magnet
		if strings.TrimSpace(source) == "" {
			if r.TorrentURL != nil {
				source = *r.TorrentURL
			} else {
				source = ""
			}
		}
		if strings.TrimSpace(source) == "" {
			continue
		}
		var hash any
		if value, ok := archiveInfoHash(source); ok {
			hash = value
		} else if declared := canonicalInfoHash(r.InfoHash); declared != "" {
			// The indexer declared the infohash next to a `.torrent` link: the
			// link is still needed for the transfer, but the torrent is already
			// known and must be recognised without downloading it again.
			hash = normalizeArchiveHash(declared)
		}
		identity := archiveIdentity(r)
		if identity == "" {
			continue
		}
		key := archiveMagnetKeyString(identity)
		hashText, _ := hash.(string)
		pending = append(pending, archivePending{
			args:      []any{r.Title, source, hash, r.Source, cfg.ReleaseScore(r), key, strings.TrimSpace(r.FeedURL)},
			key:       key,
			hash:      hash,
			hashText:  hashText,
			hasMagnet: strings.TrimSpace(r.Magnet) != "",
		})
	}
	return pending
}

// saveChunk writes one 1000-row transaction. The identities are probed for this
// chunk only (nil when the probe failed): a release whose exact key is already
// archived needs no write, and one whose hash is there only refreshes that row.
func (a *Archive) saveChunk(releases []models.Release, cfg *Config) error {
	pending := pendingArchiveRows(releases, cfg)
	if len(pending) == 0 {
		return nil
	}
	keys := make([][]byte, len(pending))
	hashes := make([]string, 0, len(pending))
	for i := range pending {
		keys[i] = pending[i].key
		if pending[i].hashText != "" {
			hashes = append(hashes, pending[i].hashText)
		}
	}
	knownKeys, knownHashes := a.knownArchiveIdentities(keys, hashes)
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	// Prepared once per chunk: compiling the SQL again for every release was
	// a measurable part of a feed pass.
	insert, err := tx.Prepare(archiveInsertSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer insert.Close()
	// Who keeps the duplicate titles at night keeps them here too.
	insertLinkSQL := archiveInsertSQL
	if maintenanceArchiveDedupEnabled(cfg) {
		insertLinkSQL = archiveInsertLinkSQL
	}
	insertLink, err := tx.Prepare(insertLinkSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer insertLink.Close()
	refresh, err := tx.Prepare(archiveRefreshSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer refresh.Close()
	refreshKey, err := tx.Prepare(archiveRefreshKeySQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer refreshKey.Close()
	deleteLink, err := tx.Prepare(archiveDeleteLinkSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer deleteLink.Close()
	for i := range pending {
		p := &pending[i]
		key, hash, hashText, args := p.key, p.hash, p.hashText, p.args
		// The probes make the common case cheap: an exact listing needs no
		// write at all, and a torrent known by hash only refreshes its row.
		if knownKeys != nil {
			if _, exists := knownKeys[string(key)]; exists {
				if p.hasMagnet {
					// The exact magnet is already archived: the ignored insert
					// would have refreshed no row.
					continue
				}
				// A link-only row may have learned its hash: the torrent may
				// already be archived under another listing, in which case the
				// link-only copy is the redundant one.
				if hash != nil {
					refreshed, err := refresh.Exec(args...)
					if err != nil {
						_ = tx.Rollback()
						return err
					}
					if affected, _ := refreshed.RowsAffected(); affected > 0 {
						if _, err := deleteLink.Exec(key, hash); err != nil {
							_ = tx.Rollback()
							return err
						}
						continue
					}
				}
				if _, err := refreshKey.Exec(args...); err != nil {
					_ = tx.Rollback()
					return err
				}
				continue
			}
			if hashText != "" {
				if _, exists := knownHashes[hashText]; exists {
					refreshed, err := refresh.Exec(args...)
					if err != nil {
						_ = tx.Rollback()
						return err
					}
					if affected, _ := refreshed.RowsAffected(); affected > 0 {
						if !p.hasMagnet {
							if _, err := deleteLink.Exec(key, hash); err != nil {
								_ = tx.Rollback()
								return err
							}
						}
						continue
					}
					if !p.hasMagnet {
						if _, err := refreshKey.Exec(args...); err != nil {
							_ = tx.Rollback()
							return err
						}
					}
					continue
				}
			}
		}
		statement := insert
		if !p.hasMagnet {
			statement = insertLink
		}
		result, err := statement.Exec(args...)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if inserted, _ := result.RowsAffected(); inserted > 0 {
			if knownKeys != nil {
				knownKeys[string(key)] = struct{}{}
			}
			if knownHashes != nil && hashText != "" {
				knownHashes[hashText] = struct{}{}
			}
			continue
		}
		// The insert was ignored: the row appeared after the preload (another
		// writer), its key changed, or its title is already archived. The
		// refresh path handles the first two and touches nothing in the third.
		if hash != nil {
			refreshed, err := refresh.Exec(args...)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if affected, _ := refreshed.RowsAffected(); affected > 0 {
				// This link-only listing duplicates a torrent already
				// archived under another key: drop the copy instead of
				// keeping a row the archive pass cannot match by hash.
				if !p.hasMagnet {
					if _, err := deleteLink.Exec(key, hash); err != nil {
						_ = tx.Rollback()
						return err
					}
				}
				continue
			}
		}
		// A link-only listing may still hold the previous ephemeral URL (or
		// no magnet yet). For a release with a magnet the insert was ignored
		// because that exact row is already there, and an extra UPDATE would
		// just cost a write.
		if !p.hasMagnet {
			if _, err := refreshKey.Exec(args...); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
	}
	return tx.Commit()
}

// QuickCheck runs `PRAGMA quick_check` (see `QuickCheck` in database.go).
func (a *Archive) QuickCheck() ([]string, error) {
	return QuickCheck(a.db)
}

// RemoveHash removes every archived listing for a rejected infohash. Indexers
// can publish the same torrent under conflicting season/title metadata, so
// leaving the rows visible would make the bad release return on every archive
// pass even after it has been blocklisted.
func (a *Archive) RemoveHash(hash string) (int, error) {
	result, err := a.db.Exec(
		"DELETE FROM archive WHERE magnet_hash<>'' AND magnet_hash=?1",
		normalizeArchiveHash(hash),
	)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(removed), nil
}

// CanonicalizeTorrentURL replaces an ephemeral `.torrent` URL with its durable
// infohash magnet once the torrent has been downloaded successfully. If the
// same magnet or torrent is already archived, the obsolete URL row is removed.
func (a *Archive) CanonicalizeTorrentURL(torrentURL, magnet string) error {
	return a.canonicalizeTorrentURL(torrentURL, magnet, "", "")
}

// CanonicalizeRelease is CanonicalizeTorrentURL for a release that still knows
// its listing guid. The guid is the same key SaveBatch used, so the row is
// found even when Jackett has already regenerated the download URL.
func (a *Archive) CanonicalizeRelease(release *models.Release, magnet string) error {
	if release == nil || release.TorrentURL == nil {
		return nil
	}
	return a.canonicalizeTorrentURL(strings.TrimSpace(*release.TorrentURL), magnet, release.Source, release.GUID)
}

// ResolveListing replaces a `.torrent`-only listing with the magnet and the
// real torrent name learned by opening it. The row is found by its current
// link text: the caller is a search result, which does not carry the listing
// key (a guid), and the URL identifies the row anyway. When another row
// already holds that torrent the link-only copy is dropped, not rewritten: it
// is the same listing seen twice and only one row may carry an infohash. It
// reports whether a row changed.
func (a *Archive) ResolveListing(torrentURL, magnet, title string, qualityScore int64) (bool, error) {
	torrentURL = strings.TrimSpace(torrentURL)
	magnet = strings.TrimSpace(magnet)
	if torrentURL == "" || magnet == "" {
		return false, nil
	}
	hash, ok := archiveInfoHash(magnet)
	if !ok {
		return false, nil
	}
	tx, err := a.db.Begin()
	if err != nil {
		return false, err
	}
	// The row to rewrite is the newest link-only listing of this URL: a feed
	// that listed it again must not be left with an older copy.
	var id int64
	if err := tx.QueryRow(
		"SELECT id FROM archive WHERE magnet=?1 AND COALESCE(magnet_hash,'')='' ORDER BY id DESC LIMIT 1",
		torrentURL,
	).Scan(&id); err != nil {
		_ = tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	// Another row already carries this torrent: that one stays, and the
	// link-only listing is dropped. Comparing by id is what keeps the check
	// honest — a row can hold both the link and the infohash the indexer
	// declared next to it, and rewriting the link-only copy too would collide
	// with the unique index on magnet_hash.
	var duplicate int
	if err := tx.QueryRow(
		"SELECT COUNT(*) FROM archive WHERE magnet_hash=?1 AND id<>?2",
		hash, id,
	).Scan(&duplicate); err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if duplicate > 0 {
		result, err := tx.Exec("DELETE FROM archive WHERE id=?1", id)
		if err != nil {
			_ = tx.Rollback()
			return false, err
		}
		affected, _ := result.RowsAffected()
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return affected > 0, nil
	}
	result, err := tx.Exec(
		"UPDATE archive SET title=CASE WHEN ?2<>'' THEN ?2 ELSE title END, magnet=?3, magnet_hash=?4, quality_score=?5 WHERE id=?1",
		id, strings.TrimSpace(title), magnet, hash, qualityScore,
	)
	if err != nil {
		_ = tx.Rollback()
		if archiveUniqueViolation(err) {
			// Another listing of the same torrent was resolved meanwhile (two
			// links of one search pointing at the same file): that row stays
			// and this link-only copy goes, as in the duplicate case above.
			result, delErr := a.db.Exec("DELETE FROM archive WHERE id=?1", id)
			if delErr != nil {
				return false, delErr
			}
			affected, _ := result.RowsAffected()
			return affected > 0, nil
		}
		return false, err
	}
	affected, _ := result.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return affected > 0, nil
}

// archiveUniqueViolation reports a write refused by a unique index: the row it
// wanted to create already exists.
func archiveUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (a *Archive) canonicalizeTorrentURL(torrentURL, magnet, source, guid string) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	var hash any
	hashText := ""
	if value, ok := archiveInfoHash(magnet); ok {
		hash, hashText = value, value
	}
	urlKey := archiveMagnetKeyString(torrentURL)
	key := urlKey
	if identity := archiveGUIDIdentity(source, guid); identity != "" {
		key = archiveMagnetKeyString(identity)
	}
	// The URL-only row goes when the magnet, or another listing of the same
	// torrent, is already archived. A row already converted to its magnet is
	// left alone even if canonicalisation runs again.
	if _, err := tx.Exec(
		"DELETE FROM archive WHERE magnet_key IN (?1,?2) AND COALESCE(magnet_hash,'')='' AND EXISTS (SELECT 1 FROM archive WHERE (magnet_key=?3 AND magnet=?4) OR (?5<>'' AND magnet_hash=?5))",
		key, urlKey, archiveMagnetKeyString(magnet), magnet, hashText,
	); err != nil {
		_ = tx.Rollback()
		return err
	}
	// Keep the key: it belongs to the listing (guid or URL), not to the magnet.
	if _, err := tx.Exec(
		"UPDATE OR IGNORE archive SET magnet=?1, magnet_hash=?2 WHERE magnet_key IN (?3,?4)",
		magnet, hash, key, urlKey,
	); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ArchiveListing is one archived listing as returned by SearchEntries.
// InfoHash is the infohash known for the torrent: the magnet's own, or the one
// the indexer declared next to a `.torrent`-only listing. The latter is kept
// even though the transfer still needs the link, so callers can recognise the
// torrent (blocklist, duplicates) without downloading it again.
type ArchiveListing struct {
	Title    string
	Magnet   string
	Source   string
	InfoHash string
	// FeedURL is the feed the listing came from, empty for indexer results and
	// for the rows archived before it was stored.
	FeedURL string
}

// archiveSearchLimit is how many newest listings one archive search returns.
// A caller that widens the query (one search per season instead of one per
// episode) must fall back to the exact query when it gets this many rows: the
// rest of the match may be beyond the limit.
const archiveSearchLimit = 200

// SearchEntries returns up to archiveSearchLimit newest archived listings
// matching the FTS5 query, with the infohash each row already knows. Ordering
// by discovery time ensures recently released episodes are not hidden behind
// older catalogue entries when a monitored title has more matches.
func (a *Archive) SearchEntries(query string) ([]ArchiveListing, error) {
	term := ftsQuery(query)
	if term == "" {
		return []ArchiveListing{}, nil
	}
	rows, err := a.reader().Query("SELECT archive.title,archive.magnet,COALESCE(archive.source,'archive'),COALESCE(archive.magnet_hash,''),COALESCE(archive.feed_url,'') FROM archive JOIN archive_fts ON archive_fts.rowid=archive.id WHERE archive_fts MATCH ?1 ORDER BY archive.added_at DESC,archive.id DESC LIMIT ?2", term, archiveSearchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := []ArchiveListing{}
	for rows.Next() {
		var entry ArchiveListing
		if err := rows.Scan(&entry.Title, &entry.Magnet, &entry.Source, &entry.InfoHash, &entry.FeedURL); err != nil {
			continue
		}
		results = append(results, entry)
	}
	return results, rows.Err()
}

// Search returns up to 200 newest (title, magnet, source) tuples matching an
// FTS5 query. See SearchEntries for the same rows with their infohash.
func (a *Archive) Search(query string) ([][3]string, error) {
	entries, err := a.SearchEntries(query)
	if err != nil {
		return nil, err
	}
	results := make([][3]string, 0, len(entries))
	for _, entry := range entries {
		results = append(results, [3]string{entry.Title, entry.Magnet, entry.Source})
	}
	return results, nil
}

// RecentEntries returns the most recent `limit` (title, magnet, source) tuples
// using the index on `added_at`: it avoids loading the whole archive (hundreds
// of thousands of rows) into memory on every feed-status computation.
func (a *Archive) RecentEntries(limit int) ([][3]string, error) {
	limit = clampInt(limit, 1, 500_000)
	rows, err := a.reader().Query(
		"SELECT title,magnet,COALESCE(source,'archive') FROM archive ORDER BY added_at DESC LIMIT ?1",
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := [][3]string{}
	for rows.Next() {
		var title, magnet, source string
		if err := rows.Scan(&title, &magnet, &source); err != nil {
			continue
		}
		results = append(results, [3]string{title, magnet, source})
	}
	return results, rows.Err()
}

// Optimize runs VACUUM or ANALYZE (see `OptimizeConnection`).
func (a *Archive) Optimize(action string) error {
	return OptimizeConnection(a.db, action)
}

// SizeBytes returns the estimated database size in bytes.
func (a *Archive) SizeBytes() int64 {
	return ConnectionSizeBytes(a.db)
}

// Checkpoint truncates the WAL after a checkpoint (see
// `CheckpointConnection`).
func (a *Archive) Checkpoint() error {
	return CheckpointConnection(a.db)
}

// Count returns the number of archived rows.
func (a *Archive) Count() (int64, error) {
	var count int64
	if err := a.reader().QueryRow("SELECT COUNT(*) FROM archive").Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// Browse returns up to `limit` archive entries, optionally filtered by an FTS5
// query.
func (a *Archive) Browse(query string, limit int) ([]ArchiveEntry, error) {
	// FTS5 `MATCH` cannot be used inside an `OR` expression (SQLite raises
	// "unable to use function MATCH in the requested context"), so the
	// filtered and unfiltered queries are kept separate.
	term := ftsQuery(query)
	limit = clampInt(limit, 1, 500)
	if term == "" {
		rows, err := a.reader().Query("SELECT id,title,magnet,COALESCE(source,'archive'),COALESCE(quality_score,0),added_at FROM archive ORDER BY added_at DESC LIMIT ?1", limit)
		if err != nil {
			return nil, err
		}
		return scanArchiveEntries(rows)
	}
	rows, err := a.reader().Query("SELECT archive.id,archive.title,archive.magnet,COALESCE(archive.source,'archive'),COALESCE(archive.quality_score,0),archive.added_at FROM archive JOIN archive_fts ON archive_fts.rowid=archive.id WHERE archive_fts MATCH ?1 ORDER BY archive.added_at DESC LIMIT ?2", term, limit)
	if err != nil {
		return nil, err
	}
	return scanArchiveEntries(rows)
}

// InfoHashesByID returns the info hash the archive knows for each id, for the
// rows whose link is a `.torrent` URL: the hash is learned when the file is
// read, and the browse queries do not carry it. Ids without a valid hash are
// left out.
func (a *Archive) InfoHashesByID(ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if len(ids) > 500 {
		ids = ids[:500]
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := a.reader().Query("SELECT id, magnet_hash FROM archive WHERE magnet_hash IS NOT NULL AND id IN ("+marks+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, err
		}
		hash = strings.ToLower(strings.TrimSpace(hash))
		if archiveSwarmHashValid(hash) {
			out[id] = hash
		}
	}
	return out, rows.Err()
}

// ListingByID returns the link and source of one archived row.
func (a *Archive) ListingByID(id int64) (link, source string, err error) {
	err = a.reader().QueryRow("SELECT magnet, COALESCE(source,'') FROM archive WHERE id=?1", id).Scan(&link, &source)
	return link, source, err
}

// SetListingHash records the infohash of a `.torrent`-only row, learned by
// opening its link; the link stays, so a private passkey or tracker list is
// not lost. A row that already has a hash, or a hash another row already
// carries, is left as it is.
func (a *Archive) SetListingHash(id int64, hash string) error {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if !archiveSwarmHashValid(hash) {
		return fmt.Errorf("invalid infohash")
	}
	_, err := a.db.Exec("UPDATE OR IGNORE archive SET magnet_hash=?1 WHERE id=?2 AND COALESCE(magnet_hash,'')=''", hash, id)
	return err
}

// BrowsePage returns one page of archive entries with the total count.
func (a *Archive) BrowsePage(query string, page, limit int) (*ArchivePage, error) {
	return a.BrowsePageOrdered(query, page, limit, "", "")
}

// archiveOrderSQL is the ORDER BY of a page sorted by key ("quality_score",
// "added_at") in dir ("asc", "desc"); the newest first otherwise. Only these
// fixed clauses reach the SQL. prefix qualifies the columns in a join.
func archiveOrderSQL(prefix, key, dir string) string {
	direction := "DESC"
	if dir == "asc" {
		direction = "ASC"
	}
	switch key {
	case "quality_score":
		return "COALESCE(" + prefix + "quality_score,0) " + direction + "," + prefix + "added_at DESC," + prefix + "id DESC"
	case "added_at":
		return prefix + "added_at " + direction + "," + prefix + "id " + direction
	}
	return prefix + "added_at DESC"
}

// BrowsePageOrdered is BrowsePage sorted over the whole result, not one page:
// by score or by date (see archiveOrderSQL).
func (a *Archive) BrowsePageOrdered(query string, page, limit int, sortKey, dir string) (*ArchivePage, error) {
	limit = clampInt(limit, 1, 500)
	if page < 1 {
		page = 1
	}
	includes, excludes := parseArchiveFilter(query)
	pageOf := func(total int64) (int, int64) {
		pages := (int(total) + limit - 1) / limit
		if pages < 1 {
			pages = 1
		}
		top := page - 1
		if top > pages-1 {
			top = pages - 1
		}
		return pages, int64(top * limit)
	}

	// Con termini positivi si usa l'indice FTS (con NOT per le esclusioni).
	if len(includes) > 0 {
		term := ftsMatchExpression(includes, excludes)
		var total int64
		if err := a.reader().QueryRow(
			"SELECT COUNT(*) FROM archive JOIN archive_fts ON archive_fts.rowid=archive.id WHERE archive_fts MATCH ?1",
			term,
		).Scan(&total); err != nil {
			return nil, err
		}
		pages, offset := pageOf(total)
		rows, err := a.reader().Query("SELECT archive.id,archive.title,archive.magnet,COALESCE(archive.source,'archive'),COALESCE(archive.quality_score,0),archive.added_at FROM archive JOIN archive_fts ON archive_fts.rowid=archive.id WHERE archive_fts MATCH ?1 ORDER BY "+archiveOrderSQL("archive.", sortKey, dir)+" LIMIT ?2 OFFSET ?3", term, limit, offset)
		if err != nil {
			return nil, err
		}
		items, err := scanArchiveEntries(rows)
		if err != nil {
			return nil, err
		}
		return &ArchivePage{Items: items, Total: total, Page: page, Pages: pages}, nil
	}

	// Solo esclusioni (o nessun filtro): FTS5 non può iniziare con NOT, si
	// filtra la tabella con NOT LIKE.
	var whereSQL string
	var filterBinds []any
	for _, word := range excludes {
		if whereSQL == "" {
			whereSQL = " WHERE "
		} else {
			whereSQL += " AND "
		}
		filterBinds = append(filterBinds, "%"+word+"%")
		whereSQL += fmt.Sprintf("lower(title) NOT LIKE ?%d", len(filterBinds))
	}
	var total int64
	if err := a.reader().QueryRow("SELECT COUNT(*) FROM archive"+whereSQL, filterBinds...).Scan(&total); err != nil {
		return nil, err
	}
	pages, offset := pageOf(total)
	filterBinds = append(filterBinds, limit, offset)
	count := len(filterBinds)
	sql := fmt.Sprintf(
		"SELECT id,title,magnet,COALESCE(source,'archive'),COALESCE(quality_score,0),added_at FROM archive%s ORDER BY %s LIMIT ?%d OFFSET ?%d",
		whereSQL, archiveOrderSQL("", sortKey, dir), count-1, count,
	)
	rows, err := a.reader().Query(sql, filterBinds...)
	if err != nil {
		return nil, err
	}
	items, err := scanArchiveEntries(rows)
	if err != nil {
		return nil, err
	}
	return &ArchivePage{Items: items, Total: total, Page: page, Pages: pages}, nil
}

// BrowseContentFilteredPage returns archive rows whose titles match the text
// query and at least one selected content filter. The regular expression and
// Unicode-script rules intentionally share titleIsContentFiltered with intake.
func (a *Archive) BrowseContentFilteredPage(query string, filters []string, page, limit int) (*ArchivePage, error) {
	if len(filters) == 0 {
		return nil, fmt.Errorf("select at least one pre-filter")
	}
	if page < 1 {
		page = 1
	}
	limit = clampInt(limit, 1, 500)
	rows, err := a.contentFilterCandidates(query)
	if err != nil {
		return nil, err
	}
	var total int64
	start := int64((page - 1) * limit)
	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !titleIsContentFiltered(title, filters) {
			continue
		}
		if total >= start && len(ids) < limit {
			ids = append(ids, id)
		}
		total++
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	items, err := a.entriesByIDs(ids)
	if err != nil {
		return nil, err
	}
	pages := int((total + int64(limit) - 1) / int64(limit))
	if pages < 1 {
		pages = 1
	}
	return &ArchivePage{Items: items, Total: total, Page: page, Pages: pages}, nil
}

// DeleteContentFiltered removes every archive row matching the text query and
// at least one selected content filter. Filters are kept explicit so bulk
// deletion cannot accidentally target the entire catalogue.
func (a *Archive) DeleteContentFiltered(query string, filters []string) (int, error) {
	if len(filters) == 0 {
		return 0, fmt.Errorf("select at least one pre-filter")
	}
	rows, err := a.contentFilterCandidates(query)
	if err != nil {
		return 0, err
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if titleIsContentFiltered(title, filters) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	return a.DeleteIDs(ids)
}

// contentFilterCandidates returns id and title of every archived release
// matching the text query. Titles are all the content filter needs: the magnet
// column alone is about 140 MB on a full archive, and copying it for every
// candidate on every page view was the bulk of the work.
func (a *Archive) contentFilterCandidates(query string) (*sql.Rows, error) {
	includes, excludes := parseArchiveFilter(query)
	selectSQL := "SELECT archive.id,archive.title FROM archive"
	if len(includes) > 0 {
		return a.reader().Query(selectSQL+" JOIN archive_fts ON archive_fts.rowid=archive.id WHERE archive_fts MATCH ?1 ORDER BY archive.added_at DESC,archive.id DESC", ftsMatchExpression(includes, excludes))
	}
	if len(excludes) == 0 {
		return a.reader().Query(selectSQL + " ORDER BY archive.added_at DESC,archive.id DESC")
	}
	where := make([]string, len(excludes))
	args := make([]any, len(excludes))
	for index, word := range excludes {
		where[index] = fmt.Sprintf("lower(archive.title) NOT LIKE ?%d", index+1)
		args[index] = "%" + word + "%"
	}
	return a.reader().Query(selectSQL+" WHERE "+strings.Join(where, " AND ")+" ORDER BY archive.added_at DESC,archive.id DESC", args...)
}

// entriesByIDs loads the full rows of the given archive ids, keeping the order
// of the ids. It exists because the content-filter scan reads only id and title
// of every row and then needs the whole row for the few rows it shows.
func (a *Archive) entriesByIDs(ids []int64) ([]ArchiveEntry, error) {
	if len(ids) == 0 {
		return []ArchiveEntry{}, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for index, id := range ids {
		placeholders[index] = "?" + strconv.Itoa(index+1)
		args[index] = id
	}
	rows, err := a.reader().Query("SELECT id,title,magnet,COALESCE(source,'archive'),COALESCE(quality_score,0),added_at FROM archive WHERE id IN ("+strings.Join(placeholders, ",")+")", args...)
	if err != nil {
		return nil, err
	}
	entries, err := scanArchiveEntries(rows)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]ArchiveEntry, len(entries))
	for _, entry := range entries {
		byID[entry.ID] = entry
	}
	ordered := make([]ArchiveEntry, 0, len(ids))
	for _, id := range ids {
		if entry, ok := byID[id]; ok {
			ordered = append(ordered, entry)
		}
	}
	return ordered, nil
}

// DeleteIDs deletes the given row ids, ignoring non-positive ids.
func (a *Archive) DeleteIDs(ids []int64) (int, error) {
	const batchSize = 500 // stay below SQLite's portable bind-variable limit
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return 0, nil
	}
	tx, err := a.db.Begin()
	if err != nil {
		return 0, err
	}
	removed := 0
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		placeholders := make([]string, end-start)
		args := make([]any, end-start)
		for index, id := range unique[start:end] {
			placeholders[index] = fmt.Sprintf("?%d", index+1)
			args[index] = id
		}
		result, err := tx.Exec("DELETE FROM archive WHERE id IN ("+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		removed += int(count)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return removed, nil
}

// DeleteMatching removes every archive listing matching a positive title query.
// Exclusions use the same syntax as BrowsePage; at least one positive term is
// required so a typo or an exclusion-only query cannot wipe the catalogue.
func (a *Archive) DeleteMatching(query string) (int, error) {
	includes, excludes := parseArchiveFilter(query)
	if len(includes) == 0 {
		return 0, fmt.Errorf("enter at least one word to search for")
	}
	term := ftsMatchExpression(includes, excludes)
	result, err := a.db.Exec(
		"DELETE FROM archive WHERE id IN (SELECT rowid FROM archive_fts WHERE archive_fts MATCH ?1)",
		term,
	)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return int(removed), err
}

// Delete removes the row matching the magnet or its infohash.
func (a *Archive) Delete(magnet string) (bool, error) {
	hash, ok := archiveInfoHash(magnet)
	var query string
	var args []any
	if ok {
		// Both sides use an index: the magnet key and the hash expression.
		query = "DELETE FROM archive WHERE (magnet_key=?1 AND magnet=?2) OR (magnet_hash<>'' AND magnet_hash=?3)"
		args = []any{archiveMagnetKeyString(magnet), magnet, hash}
	} else {
		// No usable magnet hash: match the exact link. The row can be keyed by
		// a listing guid instead of the link, so the key alone is not enough.
		query = "DELETE FROM archive WHERE magnet=?1"
		args = []any{magnet}
	}
	result, err := a.db.Exec(query, args...)
	if err != nil {
		return false, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return removed > 0, nil
}

// applyArchiveRetention runs the configured automatic release-archive cleanup.
// It only removes rows from the release catalogue: downloaded files, the
// library, the download history and the active torrents are separate and stay
// untouched. The housekeeping worker calls it on every pass; the
// /api/database/cleanup endpoint uses the same function.
func applyArchiveRetention(cfg *Config, archive *Archive) (int, error) {
	if cfg == nil || archive == nil || cfg.DryRun {
		return 0, nil
	}
	if !settingTruthy(cfg.Settings[settingArchiveCleanupEnabled]) {
		return 0, nil
	}
	days, ok := archiveRetentionDays(cfg.Settings)
	if !ok || days <= 0 {
		return 0, nil
	}
	keep := int64(0)
	if value, ok := cfg.Settings[settingArchiveKeepMin]; ok {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && parsed > 0 {
			keep = parsed
		}
	}
	removed, err := archive.CleanupOlderThanKeeping(days, keep)
	if err != nil {
		return 0, err
	}
	logging.Info(fmt.Sprintf("🧹 Release archive cleanup: %s older than %s removed, keeping at least %s",
		countLabel(removed, "release", "releases"), countLabel(days, "day", "days"), countLabel(keep, "release", "releases")))
	return removed, nil
}

// archiveRetentionDays reads `archive_max_age_days`, falling back to the
// legacy `archive_retention_days` name so an old database keeps working.
func archiveRetentionDays(settings map[string]string) (int64, bool) {
	for _, key := range []string{"archive_max_age_days", "archive_retention_days"} {
		value, ok := settings[key]
		if !ok {
			continue
		}
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

// CleanupOlderThan deletes archive rows older than `days` days.
func (a *Archive) CleanupOlderThan(days int64) (int, error) {
	return a.CleanupOlderThanKeeping(days, 0)
}

// CleanupOlderThanKeeping deletes archive rows older than `days` days, always
// keeping at least the `keepMin` most recent rows.
func (a *Archive) CleanupOlderThanKeeping(days, keepMin int64) (int, error) {
	days = maxInt64(days, 1)
	keepMin = maxInt64(keepMin, 0)
	result, err := a.db.Exec(
		"DELETE FROM archive WHERE added_at < datetime('now', ?1) AND id NOT IN (SELECT id FROM archive ORDER BY added_at DESC LIMIT ?2)",
		fmt.Sprintf("-%d days", days), keepMin,
	)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(removed), nil
}

// scanArchiveEntries collects every row into an ArchiveEntry slice.
func scanArchiveEntries(rows *sql.Rows) ([]ArchiveEntry, error) {
	defer rows.Close()
	entries := []ArchiveEntry{}
	for rows.Next() {
		var entry ArchiveEntry
		if err := rows.Scan(&entry.ID, &entry.Title, &entry.Magnet, &entry.Source, &entry.QualityScore, &entry.AddedAt); err != nil {
			return nil, err
		}
		entry.Release = ParseRelease(entry.Title, entry.Magnet, "archive:"+entry.Source)
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// parseArchiveFilter splits the archive filter into positive and negative
// terms: `-parola` excludes, everything else (even with `+`) includes. It is a
// "facilitated regex" without real regular expressions.
func parseArchiveFilter(query string) (includes, excludes []string) {
	for _, raw := range strings.Fields(query) {
		if raw == "" {
			continue
		}
		if word, ok := strings.CutPrefix(raw, "-"); ok {
			if word != "" {
				excludes = append(excludes, asciiLower(word))
			}
		} else if word, ok := strings.CutPrefix(raw, "+"); ok {
			if word != "" {
				includes = append(includes, asciiLower(word))
			}
		} else {
			includes = append(includes, asciiLower(raw))
		}
	}
	return includes, excludes
}

// ftsMatchExpression builds an FTS5 expression where positive terms are in AND
// and exclusions in NOT. It requires at least one positive term (FTS5 does not
// accept a leading NOT).
func ftsMatchExpression(includes, excludes []string) string {
	quote := func(word string) string {
		return fmt.Sprintf("\"%s\"*", strings.ReplaceAll(word, "\"", "\"\""))
	}
	positive := make([]string, len(includes))
	for i, word := range includes {
		positive[i] = quote(word)
	}
	joined := strings.Join(positive, " AND ")
	if len(excludes) == 0 {
		return joined
	}
	negative := make([]string, len(excludes))
	for i, word := range excludes {
		negative[i] = quote(word)
	}
	return fmt.Sprintf("(%s) NOT %s", joined, strings.Join(negative, " NOT "))
}

// ftsQuery builds an FTS5 query where every whitespace-separated term is
// required. Prefix matching keeps searches useful for partial words (e.g.
// `ocea`).
func ftsQuery(query string) string {
	parts := []string{}
	for _, word := range strings.Fields(query) {
		if word == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("\"%s\"*", strings.ReplaceAll(word, "\"", "\"\"")))
	}
	return strings.Join(parts, " AND ")
}

// asciiLower mirrors the `str::to_ascii_lowercase`.
func asciiLower(value string) string {
	bytes := []byte(value)
	for i, b := range bytes {
		if b >= 'A' && b <= 'Z' {
			bytes[i] = b + ('a' - 'A')
		}
	}
	return string(bytes)
}

// clampInt mirrors the `Ord::clamp`.
func clampInt(value, low, high int) int {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

// maxInt64 mirrors the `i64::max`.
func maxInt64(value, minimum int64) int64 {
	if value > minimum {
		return value
	}
	return minimum
}
