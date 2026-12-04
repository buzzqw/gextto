package torrent

import (
	"crypto/rand"
	"strings"
)

// Peer id tails, shaped like the client the prefix names. A tracker that reads
// the whole id sees the form that client really sends, not a prefix followed
// by binary noise.
const (
	// libtorrent (qBittorrent) draws its tail from the URL-safe printable set.
	libtorrentPeerIDChars = "1234567890abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_.!~*()"
	// Transmission draws from base 36 and ends with a check character.
	transmissionPeerIDChars = "0123456789abcdefghijklmnopqrstuvwxyz"
	// gx-core writes letters and digits: readable in any log or tracker page.
	gxPeerIDChars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

// fillPeerIDSuffix fills id[n:] after the prefix already copied into id[:n].
// Rain and anacrolix/torrent send random bytes, so those identities keep them.
func fillPeerIDSuffix(id []byte, n int) error {
	tail := id[n:]
	if len(tail) == 0 {
		return nil
	}
	if _, err := rand.Read(tail); err != nil {
		return err
	}
	prefix := string(id[:n])
	switch {
	case strings.HasPrefix(prefix, "-qB"):
		mapToCharset(tail, libtorrentPeerIDChars)
	case strings.HasPrefix(prefix, "-TR"):
		// tr_peerIdInit: random base-36 characters, the last chosen so that
		// the values of the whole tail add up to a multiple of 36.
		mapToCharset(tail[:len(tail)-1], transmissionPeerIDChars)
		total := 0
		for _, c := range tail[:len(tail)-1] {
			total += strings.IndexByte(transmissionPeerIDChars, c)
		}
		tail[len(tail)-1] = transmissionPeerIDChars[(36-total%36)%36]
	case strings.HasPrefix(prefix, "-GX"):
		mapToCharset(tail, gxPeerIDChars)
	}
	return nil
}

// mapToCharset turns random bytes into characters of set. The modulo bias
// (256 is not a multiple of the set sizes) does not matter for an identifier.
func mapToCharset(b []byte, set string) {
	for i, c := range b {
		b[i] = set[int(c)%len(set)]
	}
}
