// Package metainfo reads and writes .torrent files: v1 (BEP 3), hybrids and
// v2 (BEP 52), plus the BEP 38 collection hints.
package metainfo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bencodecheck"
	"github.com/zeebo/bencode"
)

// Creator stamps torrents minted by NewBytes; set it to the client name.
var Creator string

// maxMetaInfoBytes bounds a torrent decoded by New. The engine's own limits
// (config.MaxTorrentSize, 10 MiB by default, and MaxMetadataSize, 30 MiB) are
// well below it, so the cap never rejects a torrent the engine accepts.
const maxMetaInfoBytes = 64 << 20

// MetaInfo is the decoded .torrent: info dict, tracker tiers, webseeds and,
// for v2, the top-level piece layers.
type MetaInfo struct {
	Info         Info
	AnnounceList [][]string
	URLList      []string
	// PieceLayers maps each v2 file's merkle root to its layer hashes
	// (BEP 52), binary. Empty for v1.
	PieceLayers map[string][]byte
}

// New decodes a .torrent stream, accepting v1, hybrid and v2-only payloads.
func New(r io.Reader) (*MetaInfo, error) {
	return newWithLimits(r, Limits{})
}

// NewWithLimits is New under the caller's file-count ceiling, applied to
// the v1 file list and the v2 file tree alike.
func NewWithLimits(r io.Reader, lim Limits) (*MetaInfo, error) {
	return newWithLimits(r, lim)
}

func newWithLimits(r io.Reader, lim Limits) (*MetaInfo, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxMetaInfoBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMetaInfoBytes {
		return nil, fmt.Errorf("torrent file too large: over %d bytes", maxMetaInfoBytes)
	}
	// Reject declared string lengths beyond the bytes actually present before
	// the decoder, which allocates the length up front, sees them: a small
	// crafted .torrent (or magnet metadata) must not be able to ask for
	// gigabytes and starve the daemon.
	if err := bencodecheck.Validate(data); err != nil {
		return nil, err
	}
	var t struct {
		Info         bencode.RawMessage `bencode:"info"`
		Announce     bencode.RawMessage `bencode:"announce"`
		AnnounceList bencode.RawMessage `bencode:"announce-list"`
		URLList      bencode.RawMessage `bencode:"url-list"`
		PieceLayers  bencode.RawMessage `bencode:"piece layers"`
		Collections  bencode.RawMessage `bencode:"collections"`
		Similar      bencode.RawMessage `bencode:"similar"`
	}
	if err := bencode.NewDecoder(bytes.NewReader(data)).Decode(&t); err != nil {
		return nil, err
	}
	if len(t.Info) == 0 {
		return nil, errors.New("no info dict in torrent file")
	}
	info, err := newInfo(t.Info, true, true, lim)
	switch {
	case errors.Is(err, ErrV2Only):
		info, err = buildV2(t.Info, t.PieceLayers, lim)
		if err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	ret := &MetaInfo{Info: *info}
	// BEP 38 hints may live at top level too; both places merge.
	ret.Info.Collections = mergeCollections(ret.Info.Collections, decodeCollections(t.Collections))
	ret.Info.Similar = mergeSimilar(ret.Info.Similar, decodeSimilar(t.Similar))
	ret.AnnounceList = supportedTrackers(t.Announce, t.AnnounceList)
	ret.URLList = supportedWebseeds(t.URLList)
	// BEP 52 layers ride top-level for v2 torrents.
	if len(t.PieceLayers) > 0 {
		var layers map[string][]byte
		if lerr := bencode.DecodeBytes(t.PieceLayers, &layers); lerr == nil {
			ret.PieceLayers = layers
		}
	}
	return ret, nil
}

// buildV2 assembles a v2-only info from its dict plus the top-level layers.
func buildV2(infoDict, layersRaw bencode.RawMessage, lim Limits) (*Info, error) {
	v2, err := newV2Info(infoDict, lim)
	if err != nil {
		return nil, err
	}
	var layers map[string][]byte
	if len(layersRaw) > 0 {
		if err := bencode.DecodeBytes(layersRaw, &layers); err != nil {
			return nil, err
		}
	}
	if err := v2.AttachV2Pieces(layers); err != nil {
		return nil, err
	}
	return v2, nil
}

// supportedTrackers collects the announce tiers, keeping UDP/HTTP(S) only
// and dropping emptied tiers; a lone announce becomes a single tier.
func supportedTrackers(announce, announceList bencode.RawMessage) [][]string {
	if len(announceList) > 0 {
		var ll [][]string
		if err := bencode.DecodeBytes(announceList, &ll); err != nil {
			ll = nil
		}
		var ret [][]string
		for _, tier := range ll {
			var ti []string
			for _, u := range tier {
				if isTrackerSupported(u) {
					ti = append(ti, u)
				}
			}
			if len(ti) > 0 {
				ret = append(ret, ti)
			}
		}
		// A list without a usable tracker (empty, or with an empty tier) does
		// not hide the "announce" next to it.
		if len(ret) > 0 {
			return ret
		}
	}
	var s string
	if err := bencode.DecodeBytes(announce, &s); err == nil && isTrackerSupported(s) {
		return [][]string{{s}}
	}
	return nil
}

// supportedWebseeds collects HTTP(S) webseeds from the string or list form.
func supportedWebseeds(urlList bencode.RawMessage) []string {
	if len(urlList) == 0 {
		return nil
	}
	if urlList[0] == 'l' {
		var l []string
		if err := bencode.DecodeBytes(urlList, &l); err != nil {
			return nil
		}
		var ret []string
		for _, s := range l {
			if isWebseedSupported(s) {
				ret = append(ret, s)
			}
		}
		return ret
	}
	var s string
	if err := bencode.DecodeBytes(urlList, &s); err == nil && isWebseedSupported(s) {
		return []string{s}
	}
	return nil
}

func isTrackerSupported(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "udp://")
}

func isWebseedSupported(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// NewBytes mints a .torrent from a bencoded info dict.
func NewBytes(info []byte, trackers [][]string, webseeds []string, comment string) ([]byte, error) {
	return NewBytesWithLayers(info, trackers, webseeds, nil, comment)
}

// NewBytesWithLayers adds the BEP 52 piece layers, so v2 torrents export
// with their layers intact.
func NewBytesWithLayers(info []byte, trackers [][]string, webseeds []string, layers map[string][]byte, comment string) ([]byte, error) {
	return NewBytesWithHints(info, trackers, webseeds, layers, comment, nil, nil)
}

// NewBytesWithHints further preserves the BEP 38 hints at top level, so an
// export keeps collections/similar even when the info dict lacks them.
func NewBytesWithHints(info []byte, trackers [][]string, webseeds []string, layers map[string][]byte, comment string, collections []string, similar [][20]byte) ([]byte, error) {
	similarStrings := make([]string, len(similar))
	for i, h := range similar {
		similarStrings[i] = string(h[:])
	}
	mi := struct {
		Info         bencode.RawMessage `bencode:"info"`
		PieceLayers  bencode.RawMessage `bencode:"piece layers,omitempty"`
		Collections  []string           `bencode:"collections,omitempty"`
		Similar      []string           `bencode:"similar,omitempty"`
		Announce     string             `bencode:"announce,omitempty"`
		AnnounceList [][]string         `bencode:"announce-list,omitempty"`
		URLList      bencode.RawMessage `bencode:"url-list,omitempty"`
		Comment      string             `bencode:"comment,omitempty"`
		CreationDate int64              `bencode:"creation date"`
		CreatedBy    string             `bencode:"created by,omitempty"`
	}{
		Info:         info,
		Collections:  collections,
		Similar:      similarStrings,
		Comment:      comment,
		CreationDate: time.Now().UTC().Unix(),
		CreatedBy:    Creator,
	}
	// A v2 torrent must carry "piece layers", even as an empty dictionary when
	// every file fits in one piece. A nil map means a v1 torrent, which has no
	// such field.
	if layers != nil {
		raw, err := bencode.EncodeBytes(layers)
		if err != nil {
			return nil, err
		}
		mi.PieceLayers = raw
	}
	switch {
	case len(trackers) == 1 && len(trackers[0]) == 1:
		mi.Announce = trackers[0][0]
	case len(trackers) > 0:
		mi.AnnounceList = trackers
	}
	switch {
	case len(webseeds) == 1:
		mi.URLList, _ = bencode.EncodeBytes(webseeds[0])
	case len(webseeds) > 1:
		mi.URLList, _ = bencode.EncodeBytes(webseeds)
	}
	return bencode.EncodeBytes(mi)
}
