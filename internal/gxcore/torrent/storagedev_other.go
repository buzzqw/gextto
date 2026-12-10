//go:build !unix

package torrent

// storagedev_other.go: Windows and the other systems without a portable
// filesystem identity. The check that a mount did not change under a torrent
// is skipped there, as it is in libtorrent-based clients; a pulled drive still
// fails its writes and stops the torrent.

func storageDevice(string) (uint64, bool) { return 0, false }
