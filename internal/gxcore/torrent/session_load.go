package torrent

import (
	"fmt"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/resumer/boltdbresumer"
	"github.com/buzzqw/gextto/internal/gxcore/internal/webseedsource"
	"go.etcd.io/bbolt"
)

// loadExistingTorrents revives every resume record, collecting the invalid
// ids on the side. Started torrents restart right away when configured.
func (s *Session) loadExistingTorrents(ids []string) {
	var loaded int
	var started []*Torrent
	for _, id := range ids {
		t, hasStarted, err := s.loadExistingTorrent(id)
		if err != nil {
			s.log.Error(err)
			s.invalidTorrentIDs = append(s.invalidTorrentIDs, id)
			continue
		}
		s.log.Debugf("loaded existing torrent: #%s %s", id, t.Name())
		loaded++
		if hasStarted {
			started = append(started, t)
		}
	}
	s.log.Infof("loaded %d existing torrents", loaded)
	if s.config.ResumeOnStartup {
		for _, t := range started {
			t.torrent.Start()
		}
	}
}

// parseInfo decodes a stored info dict of the given resume version (UTF-8
// keys and padding visibility evolved across versions) and caps the piece
// count against hostile records.
func (s *Session) parseInfo(b []byte, version int, layers map[string][]byte) (*metainfo.Info, error) {
	var useUTF8Keys, hidePaddings bool
	switch version {
	case 1:
	case 2:
		useUTF8Keys = true
	case 3:
		useUTF8Keys = true
		hidePaddings = true
	default:
		return nil, fmt.Errorf("unknown resume data version: %d", version)
	}
	i, err := metainfo.ParseInfoWithLimits(b, useUTF8Keys, hidePaddings, layers, metainfo.Limits{MaxFiles: s.config.MaxFiles})
	if err != nil {
		return nil, err
	}
	if i.NumPieces > s.config.MaxPieces {
		return nil, fmt.Errorf("too many pieces: %d", i.NumPieces)
	}
	if err := s.checkFileCount(len(i.Files)); err != nil {
		return nil, err
	}
	return i, nil
}

// checkFileCount caps the file list against the session ceiling. The parser
// already enforces the same configured ceiling (Limits); this stays as
// belt-and-braces for any path that builds its file list outside it.
func (s *Session) checkFileCount(files int) error {
	if s.config.MaxFiles > 0 && uint32(files) > s.config.MaxFiles {
		return fmt.Errorf("too many files: %d", files)
	}
	return nil
}

// loadResumeBitfield adopts a correctly sized resume bitfield. A malformed
// length is not enough to condemn the whole torrent: drop it and let startup
// verify the data from scratch. A correctly sized bitfield cannot prove that
// its bytes survived a crash, so it remains trusted under the normal
// snapshot → sync → persist ordering.
func (s *Session) loadResumeBitfield(id string, raw []byte, numPieces uint32) *bitfield.Bitfield {
	if len(raw) == 0 {
		return nil
	}
	bf, err := bitfield.NewBytes(raw, numPieces)
	if err != nil {
		s.log.Warningf("ignoring invalid resume bitfield for torrent %s: %s", id, err)
		return nil
	}
	return bf
}

// loadExistingTorrent rebuilds one torrent from its resume spec: info dict
// plus piece layers, saved bitfield, storage, trackers, stats and flags. A
// corrupt leg other than a malformed bitfield aborts the torrent but keeps its
// started flag, so the caller still knows it wanted to run.
func (s *Session) loadExistingTorrent(id string) (tt *Torrent, hasStarted bool, err error) {
	spec, err := s.resumer.Read(id)
	if err != nil {
		return
	}
	hasStarted = spec.Started
	var info *metainfo.Info
	var layers map[string][]byte
	var bf *bitfield.Bitfield
	var private bool
	if len(spec.Info) > 0 {
		layers, _ = metainfo.DecodePieceLayers(spec.PieceLayers)
		info2, err2 := s.parseInfo(spec.Info, spec.Version, layers)
		if err2 != nil {
			return nil, spec.Started, err2
		}
		info = info2
		private = info.Private
		// A persisted rename (qBittorrent renameFile/renameFolder) overrides the
		// storage paths before allocation.
		info.SetFilePaths(spec.FilePaths)
		bf = s.loadResumeBitfield(id, spec.Bitfield, info.NumPieces)
	}
	sto, err := s.storage.GetStorage(id)
	if err != nil {
		return
	}
	if s.sharedPort() {
		spec.Port = int(s.config.ListenPort)
	}
	t, err := newTorrent(
		s,
		id,
		spec.AddedAt,
		spec.InfoHash,
		sto,
		spec.Name,
		spec.Port,
		s.parseTrackers(spec.Trackers, private),
		spec.FixedPeers,
		info,
		bf,
		resumer.Stats{
			BytesDownloaded: spec.BytesDownloaded,
			BytesUploaded:   spec.BytesUploaded,
			BytesWasted:     spec.BytesWasted,
			SeededFor:       int64(spec.SeededFor),
		},
		webseedsource.NewList(spec.URLList),
		spec.StopAfterDownload,
		spec.StopAfterMetadata,
		spec.CompleteCmdRun,
		spec.Sequential,
		spec.FirstLast,
		spec.SuperSeeding,
	)
	if err != nil {
		return
	}
	t.rawTrackers = spec.Trackers
	t.rawWebseedSources = spec.URLList
	t.pieceLayers = layers
	t.filePaths = append([]string(nil), spec.FilePaths...)
	t.displayName = spec.DisplayName
	t.contentLayout = spec.ContentLayout
	t.seedMode = spec.SeedMode
	// A check interrupted by a restart continues where it stopped.
	t.verifiedPrefix = resumedCheckPrefix(spec)
	t.applyPeerOptions(spec.BandwidthWeight, spec.NoDHT, spec.NoPEX)
	go s.checkTorrent(t)
	delete(s.availablePorts, spec.Port)

	tt = s.insertTorrent(t)
	return
}

// resumedCheckPrefix is the prefix a torrent loaded from the resume database
// continues its file check from: the pieces an interrupted check already
// proved (nil when no check was interrupted).
func resumedCheckPrefix(spec *boltdbresumer.Spec) []byte {
	if len(spec.CheckPrefix) == 0 {
		return nil
	}
	return append([]byte(nil), spec.CheckPrefix...)
}

// CleanDatabase drops the records of torrents that failed to load.
// Rarely needed; invalid ids accumulate only across crashes mid-write.
func (s *Session) CleanDatabase() error {
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(torrentsBucket)
		for _, id := range s.invalidTorrentIDs {
			if err := b.DeleteBucket([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.invalidTorrentIDs = nil
	return nil
}
