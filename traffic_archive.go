package gextto

// traffic_archive.go keeps the traffic of the last 30 days for the Dashboard
// chart's longer periods (24 hours, 7 days, 30 days). The in-memory history of
// uiweb_bandwidth_history.go holds the last half hour at full detail; here the
// same samples are folded into 10-minute averages with their peaks and saved
// in the data folder, so the long views survive a restart. The file is bounded:
// 30 days of 10-minute buckets is at most 4320 entries (a few hundred KB).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/buzzqw/gextto/internal/logging"
)

const (
	// trafficBucketSpan is the resolution of the saved history.
	trafficBucketSpan = 10 * time.Minute
	// trafficArchiveRetention is how far back the history goes.
	trafficArchiveRetention = 30 * 24 * time.Hour
	// trafficArchiveFile is the file in the data folder.
	trafficArchiveFile = "traffic_history.json"
)

// trafficBucket is one 10-minute slice: the average rates over the samples
// taken in it, and the highest single sample. Rates are bytes per second; Down
// and Up are the whole traffic (torrents, aMule, HTTP), the eD2k fields aMule's
// share of it.
type trafficBucket struct {
	Start    int64  `json:"t"`
	Down     uint64 `json:"d"`
	Up       uint64 `json:"u"`
	Ed2kDown uint64 `json:"ed,omitempty"`
	Ed2kUp   uint64 `json:"eu,omitempty"`
	PeakDown uint64 `json:"pd"`
	PeakUp   uint64 `json:"pu"`
	Samples  int    `json:"n"`
}

// trafficArchive accumulates the current bucket and keeps the closed ones.
type trafficArchive struct {
	mu      sync.Mutex
	path    string
	buckets []trafficBucket
	// The bucket being filled, with the running sums of its averages.
	current trafficBucket
	sums    [4]float64
}

// newTrafficArchive loads the saved history from path ("" keeps it in memory
// only, for tests). A missing or unreadable file starts an empty history.
func newTrafficArchive(path string) *trafficArchive {
	archive := &trafficArchive{path: path}
	if path == "" {
		return archive
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logging.Warn("The saved traffic history could not be read: the long chart periods start empty", "error", err)
		}
		return archive
	}
	if err := json.Unmarshal(raw, &archive.buckets); err != nil {
		logging.Warn("The saved traffic history is damaged: the long chart periods start empty", "error", err)
		archive.buckets = nil
	}
	archive.prune(time.Now())
	return archive
}

// record folds one sample into its bucket, closing the previous bucket when
// the sample belongs to a new one.
func (a *trafficArchive) record(sample rateSample) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	start := sample.At.Truncate(trafficBucketSpan).Unix()
	if a.current.Samples > 0 && a.current.Start != start {
		a.closeCurrentLocked()
		a.prune(sample.At)
		a.saveLocked()
	}
	if a.current.Samples == 0 {
		a.reopenLocked(start)
	}
	down, up := v2SampleDown(sample), v2SampleUp(sample)
	ed2kDown, ed2kUp := v2RateOrZero(sample.Ed2kDown), v2RateOrZero(sample.Ed2kUp)
	a.sums[0] += float64(down)
	a.sums[1] += float64(up)
	a.sums[2] += float64(ed2kDown)
	a.sums[3] += float64(ed2kUp)
	a.current.Samples++
	if down > a.current.PeakDown {
		a.current.PeakDown = down
	}
	if up > a.current.PeakUp {
		a.current.PeakUp = up
	}
}

// reopenLocked starts the bucket at start. After a restart inside the same 10
// minutes the saved bucket is taken back, so its samples are not counted twice
// or lost.
func (a *trafficArchive) reopenLocked(start int64) {
	a.current = trafficBucket{Start: start}
	a.sums = [4]float64{}
	if last := len(a.buckets) - 1; last >= 0 && a.buckets[last].Start == start {
		saved := a.buckets[last]
		a.buckets = a.buckets[:last]
		a.current = saved
		n := float64(saved.Samples)
		a.sums = [4]float64{float64(saved.Down) * n, float64(saved.Up) * n, float64(saved.Ed2kDown) * n, float64(saved.Ed2kUp) * n}
	}
}

// currentLocked is the bucket being filled, with its averages so far.
func (a *trafficArchive) currentLocked() trafficBucket {
	bucket := a.current
	if n := float64(bucket.Samples); n > 0 {
		bucket.Down = uint64(a.sums[0] / n)
		bucket.Up = uint64(a.sums[1] / n)
		bucket.Ed2kDown = uint64(a.sums[2] / n)
		bucket.Ed2kUp = uint64(a.sums[3] / n)
	}
	return bucket
}

func (a *trafficArchive) closeCurrentLocked() {
	if a.current.Samples == 0 {
		return
	}
	a.buckets = append(a.buckets, a.currentLocked())
	a.current = trafficBucket{}
	a.sums = [4]float64{}
}

// prune drops the buckets older than the retention.
func (a *trafficArchive) prune(now time.Time) {
	cutoff := now.Add(-trafficArchiveRetention).Unix()
	drop := 0
	for drop < len(a.buckets) && a.buckets[drop].Start < cutoff {
		drop++
	}
	if drop > 0 {
		a.buckets = append(a.buckets[:0], a.buckets[drop:]...)
	}
}

// flush saves the history with the bucket being filled, at shutdown.
func (a *trafficArchive) flush() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closeCurrentLocked()
	a.saveLocked()
}

// saveLocked writes the file atomically: a crash leaves the old one.
func (a *trafficArchive) saveLocked() {
	if a.path == "" {
		return
	}
	raw, err := json.Marshal(a.buckets)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.path), ".traffic_history-*.tmp")
	if err != nil {
		logging.Debug("traffic history not saved", "error", err)
		return
	}
	name := tmp.Name()
	_, writeErr := tmp.Write(raw)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(name, a.path) != nil {
		_ = os.Remove(name)
		logging.Debug("traffic history not saved", "path", a.path)
	}
}

// since returns the buckets that start at or after from, oldest first, with
// the bucket being filled at the end.
func (a *trafficArchive) since(from time.Time) []trafficBucket {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := from.Unix()
	out := make([]trafficBucket, 0, len(a.buckets)+1)
	for _, bucket := range a.buckets {
		if bucket.Start >= cutoff {
			out = append(out, bucket)
		}
	}
	if a.current.Samples > 0 && a.current.Start >= cutoff {
		out = append(out, a.currentLocked())
	}
	return out
}

// groupTrafficBuckets merges consecutive buckets into slices of span: the
// averages weighted by their samples, the peak the highest of the slice.
func groupTrafficBuckets(buckets []trafficBucket, span time.Duration) []trafficBucket {
	seconds := int64(span / time.Second)
	if seconds <= int64(trafficBucketSpan/time.Second) {
		return buckets
	}
	out := []trafficBucket{}
	var sums [4]float64
	flush := func() {
		last := len(out) - 1
		if last < 0 || out[last].Samples == 0 {
			return
		}
		n := float64(out[last].Samples)
		out[last].Down, out[last].Up = uint64(sums[0]/n), uint64(sums[1]/n)
		out[last].Ed2kDown, out[last].Ed2kUp = uint64(sums[2]/n), uint64(sums[3]/n)
	}
	for _, bucket := range buckets {
		start := bucket.Start - bucket.Start%seconds
		if len(out) == 0 || out[len(out)-1].Start != start {
			flush()
			out = append(out, trafficBucket{Start: start})
			sums = [4]float64{}
		}
		group := &out[len(out)-1]
		n := float64(bucket.Samples)
		sums[0] += float64(bucket.Down) * n
		sums[1] += float64(bucket.Up) * n
		sums[2] += float64(bucket.Ed2kDown) * n
		sums[3] += float64(bucket.Ed2kUp) * n
		group.Samples += bucket.Samples
		group.PeakDown = max(group.PeakDown, bucket.PeakDown)
		group.PeakUp = max(group.PeakUp, bucket.PeakUp)
	}
	flush()
	return out
}
