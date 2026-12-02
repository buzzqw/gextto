package torrent

import (
	"sync"
	"testing"

	"github.com/rcrowley/go-metrics"

	"github.com/buzzqw/gextto/internal/gxcore/internal/addrlist"
	"github.com/buzzqw/gextto/internal/gxcore/internal/bitfield"
	"github.com/buzzqw/gextto/internal/gxcore/internal/metainfo"
)

// TestAnnouncerFieldsConcurrentWithCompletion exercises announcerFields()
// alongside completion transitions so -race verifies mBitfield synchronization.
func TestAnnouncerFieldsConcurrentWithCompletion(t *testing.T) {
	tr := &torrent{
		session:         &Session{},
		completeC:       make(chan struct{}),
		addrList:        addrlist.New(16, nil, 0, nil),
		bitfield:        bitfield.New(2),
		bytesDownloaded: metrics.NewCounter(),
		bytesUploaded:   metrics.NewCounter(),
	}
	tr.infoPtr.Store(&metainfo.Info{Length: 32768, PieceLength: 16384, NumPieces: 2})
	tr.selectionMask, tr.selectionMaskSet = []bool{false, true}, true
	tr.bitfield.Set(0)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			tr.checkCompletion()
			tr.setCompleted(false)
			tr.completeC = make(chan struct{})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = tr.announcerFields()
		}
	}()
	wg.Wait()
}
