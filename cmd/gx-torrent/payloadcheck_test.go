package main

import "testing"

func files(paths ...string) []payloadFile {
	out := make([]payloadFile, len(paths))
	for i, p := range paths {
		out[i] = payloadFile{Path: p, Size: 100}
	}
	return out
}

// TestInspectPayloadStrongSigns: what a fake download looks like when it is
// obvious. These hold the torrent.
func TestInspectPayloadStrongSigns(t *testing.T) {
	cases := []struct {
		name  string
		title string
		files []payloadFile
	}{
		{"double extension", "Serie.S01E02.1080p.mkv", files("Serie.S01E02.1080p.mkv.exe")},
		{"invisible extension", "Serie.S01E02.1080p.mkv", files("Serie.S01E02.1080\u202Ep.exe")},
		{"only a program", "Un film qualunque", files("installa.exe", "leggimi.txt")},
		{"a name that promises a video", "Film.2024.1080p.BluRay.x264", files("Film.2024.1080p.BluRay.x264.rar")},
		{"a locked archive", "Film.2024.1080p", files("Film.2024.1080p.rar", "password.txt")},
	}
	for _, c := range cases {
		v := inspectPayload(c.title, c.files)
		if !v.Strong || len(v.Reasons) == 0 {
			t.Errorf("%s: verdict = %+v, want a strong sign", c.name, v)
		}
	}
}

// TestInspectPayloadWeakSigns: suspicious but plausible; the torrent downloads
// and is only marked.
func TestInspectPayloadWeakSigns(t *testing.T) {
	cases := []struct {
		name  string
		title string
		files []payloadFile
	}{
		{"the only video is wmv", "Film 2024", files("Film.2024.wmv")},
		{"a link beside the video", "Serie.S01E02.1080p", files("Serie.S01E02.1080p.mkv", "guarda qui.url")},
	}
	for _, c := range cases {
		v := inspectPayload(c.title, c.files)
		if v.Strong {
			t.Errorf("%s: verdict = %+v, want a weak sign only", c.name, v)
		}
		if len(v.Reasons) == 0 {
			t.Errorf("%s: no reason recorded", c.name)
		}
	}
}

// TestInspectPayloadLeavesRealTorrentsAlone: a check that cries wolf is worse
// than none, so the ordinary shapes of a real release must stay clean.
func TestInspectPayloadLeavesRealTorrentsAlone(t *testing.T) {
	cases := []struct {
		name  string
		title string
		files []payloadFile
	}{
		{"an episode", "Serie.2x05.Il.Titolo.ITA.1080p.WEB-DL.mkv", files("Serie.2x05.Il.Titolo.ITA.1080p.WEB-DL.mkv")},
		{"a season", "Serie.S02.ITA.1080p", files("Serie.S02E01.mkv", "Serie.S02E02.mkv", "Subs/Ita.srt")},
		{"an album", "Artista - Album (2024) [FLAC]", files("01 - Brano.flac", "02 - Brano.flac", "cover.jpg")},
		{"a course with a program", "Corso di fotografia", files("lezione1.mp4", "esercizio.zip")},
		{"a book", "Autore - Libro (2020).epub", files("Autore - Libro (2020).epub")},
		{"a video and a program together", "Film 2024 1080p", files("Film.2024.1080p.mkv", "codec-pack.exe")},
	}
	for _, c := range cases {
		v := inspectPayload(c.title, c.files)
		if len(v.Reasons) != 0 {
			t.Errorf("%s: verdict = %+v, want no sign", c.name, v)
		}
	}
}
