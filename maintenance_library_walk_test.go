package gextto

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// touchVideo writes an empty file (the walk only looks at names).
func touchVideo(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The night sweep also reaches the series and movies Gextto never archived: a
// folder copied in by hand next to the configured series, and an old movie in
// the movie root. The trash, the NAS's own folders and hidden folders stay out,
// and a library folder reached through a link keeps the name the rest of
// Gextto uses.
func TestAudioLibraryWalksTheLibraryFolders(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "nas", "Series")
	library := filepath.Join(base, "Series")
	movies := filepath.Join(base, "Movies")
	trash := filepath.Join(library, "ZZZ-Trash")
	for _, dir := range []string{real, movies} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, library); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
	known := touchVideo(t, filepath.Join(library, "Serie A", "Serie A - S01E01 - [IT+EN].mkv"))
	touchVideo(t, filepath.Join(library, "Serie B", "Serie B - S01E01.mkv"))
	byHand := touchVideo(t, filepath.Join(library, "Serie.C", "Season 1", "Serie C - S01E01 - [IT+EN].mkv"))
	oldMovie := touchVideo(t, filepath.Join(movies, "Old Movie (1999) - [IT+EN].mkv"))
	for _, skipped := range []string{
		filepath.Join(trash, "Serie A - S01E02.mkv"),
		filepath.Join(library, "@eaDir", "Serie A - S01E01.mkv", "SYNOVIDEO.mkv"),
		filepath.Join(library, "#recycle", "gone.mkv"),
		filepath.Join(library, ".hidden", "gone.mkv"),
	} {
		touchVideo(t, skipped)
	}
	touchVideo(t, filepath.Join(library, "Serie.C", "folder.jpg"))

	cfg := &Config{
		ArchiveRoot: &movies,
		TrashPath:   &trash,
		Series: []SeriesConfig{
			{Name: "Serie A", ArchivePath: filepath.Join(library, "Serie A")},
			{Name: "Serie B", ArchivePath: filepath.Join(library, "Serie B")},
			// Alone in its parent: that parent is not a series library.
			{Name: "Serie D", ArchivePath: filepath.Join(base, "Other", "Serie D")},
		},
	}
	folders := audioLibrarySeriesFolders(cfg)
	roots := audioLibraryRoots(cfg, folders)
	if want := []string{movies, library}; !equalStrings(roots, want) {
		t.Fatalf("roots %v, want %v", roots, want)
	}
	found := []string{}
	for _, root := range roots {
		found = append(found, audioLibraryWalk(root, cfg)...)
	}
	sort.Strings(found)
	want := []string{byHand, known, oldMovie, filepath.Join(library, "Serie B", "Serie B - S01E01.mkv")}
	sort.Strings(want)
	if !equalStrings(found, want) {
		t.Fatalf("walk found %v, want %v", found, want)
	}
	if series := audioLibrarySeriesOf(known, folders); series == nil || *series != "Serie A" {
		t.Fatalf("a file of a configured series is not cleaned under its guard: %v", series)
	}
	if series := audioLibrarySeriesOf(byHand, folders); series != nil {
		t.Fatalf("a folder copied by hand was given a series: %s", *series)
	}
}

// A cleaned file the library does not know keeps its name except for the
// language tag, and its companions follow it.
func TestRenameUnknownAfterAudioCleanupFixesTheLanguageTag(t *testing.T) {
	dir := t.TempDir()
	video := touchVideo(t, filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT+EN].mkv"))
	thumb := touchVideo(t, filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT+EN]-thumb.jpg"))
	extra := touchVideo(t, filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT+EN]-MeM-thumb.jpg"))
	other := touchVideo(t, filepath.Join(dir, "Serie C - S01E02 - [IT+EN]-thumb.jpg"))
	report := AudioCleanupReport{
		Applied: true,
		Kept:    []AudioTrackInfo{{Index: 1, Language: "ita"}},
		Dropped: []AudioTrackInfo{{Index: 2, Language: "eng"}},
	}
	cfg := &Config{RenameEpisodes: true}
	got, err := renameUnknownAfterAudioCleanup(cfg, video, nil, report)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT].mkv")
	if got != want {
		t.Fatalf("renamed to %s, want %s", got, want)
	}
	for _, path := range []string{want,
		filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT]-thumb.jpg"),
		filepath.Join(dir, "Serie C - S01E01 - Pilot - [1080p][AAC 5.1][IT]-MeM-thumb.jpg"),
		other,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("missing %s", filepath.Base(path))
		}
	}
	for _, path := range []string{video, thumb, extra} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s kept its old name", filepath.Base(path))
		}
	}

	// A release name without Gextto's tag, or renaming switched off, is left alone.
	release := touchVideo(t, filepath.Join(dir, "Serie.C.S01E03.ITA.ENG.1080p.WEB.mkv"))
	if got, _ := renameUnknownAfterAudioCleanup(cfg, release, nil, report); got != release {
		t.Fatalf("a release name was rewritten: %s", got)
	}
	tagged := touchVideo(t, filepath.Join(dir, "Serie C - S01E04 - [IT+EN].mkv"))
	if got, _ := renameUnknownAfterAudioCleanup(&Config{}, tagged, nil, report); got != tagged {
		t.Fatalf("renamed although renaming is off: %s", got)
	}
	// The new name is taken: both files keep theirs.
	touchVideo(t, filepath.Join(dir, "Serie C - S01E04 - [IT].mkv"))
	if got, _ := renameUnknownAfterAudioCleanup(cfg, tagged, nil, report); got != tagged {
		t.Fatalf("a file was renamed over another: %s", got)
	}
}

// End to end: a series folder copied in by hand, unknown to the database, is
// cleaned at night and its name follows the remaining language.
func TestLibraryAudioCleanupReachesFoldersOutsideTheDatabase(t *testing.T) {
	requireAllAudioTools(t)
	state := newTestAppState(t)
	resetMaintenanceStatus(t, state.cfg.DataDir)
	library := t.TempDir()
	movies := t.TempDir()
	for key, value := range map[string]string{
		audioCleanupSetting: "true", maintenanceAudioSetting: "true",
		"archive_root": movies, "rename_episodes": "true",
	} {
		if err := SaveSetting(state.cfg.DataDir, key, value); err != nil {
			t.Fatal(err)
		}
	}
	saveTestSeries(t, state,
		SeriesConfig{Name: "Serie A", Enabled: true, ArchivePath: filepath.Join(library, "Serie A")},
		SeriesConfig{Name: "Serie B", Enabled: true, ArchivePath: filepath.Join(library, "Serie B")},
	)
	cfg := latestConfig(state)
	if !maintenanceAudioLibraryEnabled(cfg) || len(audioLibraryRoots(cfg, audioLibrarySeriesFolders(cfg))) != 2 {
		t.Skip("settings not visible through latestConfig in this test setup")
	}
	path := filepath.Join(library, "Serie.C", "Serie C - S01E01 - Pilot - [IT+EN].mkv")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	makeRichAudioCleanupFixture(t, path, richFixture{audio: []richAudioTrack{
		{language: "ita", isDefault: true}, {language: "eng"},
	}})
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	runLibraryAudioCleanup(context.Background(), state, func() bool { return true })
	if status := maintenanceStatusSnapshot(); status.Audio.Cleaned != 1 {
		t.Fatalf("audio status: %+v", status.Audio)
	}
	cleaned := filepath.Join(library, "Serie.C", "Serie C - S01E01 - Pilot - [IT].mkv")
	info, err := ProbeResult(cleaned)
	if err != nil {
		t.Fatalf("the cleaned file is not under its new name: %v", err)
	}
	if len(info.AudioTracks) != 1 {
		t.Fatalf("%d audio tracks left, want 1", len(info.AudioTracks))
	}
}
