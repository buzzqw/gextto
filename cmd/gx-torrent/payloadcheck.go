package main

// payloadcheck.go looks at a new torrent's file names and sizes before a byte
// is downloaded and decides whether the payload looks like something other
// than what its name promises: a program dressed as a video, a password-locked
// archive offered instead of the file. It only reads the file list, sends
// nothing anywhere and leaves the files themselves to the operator's antivirus.
//
// The idea comes from another client's pre-download check (Rookparcel's,
// itself inspired by an extension for another client); the rules here are our
// own and deliberately few, because a check of names that cries wolf is worse
// than none. A strong sign holds the torrent until the person decides; a weak
// one only marks it.

import (
	"path"
	"strings"

	"github.com/buzzqw/gextto/internal/display"
	"github.com/buzzqw/gextto/internal/gxcore/torrent"
)

// payloadCheckKey is the settings.json key of the pre-download check (on when
// absent).
const payloadCheckKey = "payload-check"

// payloadFile is one file of a torrent as the check needs it.
type payloadFile struct {
	Path string
	Size int64
}

// payloadVerdict is what the check found. Reasons are catalog keys (English),
// so the page shows them translated; Strong means "do not start this torrent
// on its own".
type payloadVerdict struct {
	Strong  bool
	Reasons []string
}

var programExtensions = map[string]bool{
	".exe": true, ".msi": true, ".scr": true, ".com": true, ".pif": true,
	".bat": true, ".cmd": true, ".vbs": true, ".vbe": true, ".js": true,
	".jse": true, ".wsf": true, ".wsh": true, ".ps1": true, ".jar": true,
	".apk": true, ".dll": true, ".cpl": true, ".hta": true, ".reg": true,
	".lnk": true, ".url": true,
}

var videoExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".m4v": true,
	".mpg": true, ".mpeg": true, ".ts": true, ".m2ts": true, ".vob": true,
	".webm": true, ".flv": true, ".wmv": true, ".asf": true, ".divx": true,
	".ogm": true, ".iso": true, ".img": true,
}

var audioExtensions = map[string]bool{
	".mp3": true, ".flac": true, ".wav": true, ".m4a": true, ".aac": true,
	".ogg": true, ".opus": true, ".wma": true, ".ape": true,
}

var bookExtensions = map[string]bool{
	".epub": true, ".mobi": true, ".azw3": true, ".pdf": true, ".cbz": true,
	".cbr": true, ".djvu": true,
}

var archiveExtensions = map[string]bool{
	".rar": true, ".zip": true, ".7z": true,
}

// passwordWords are the words a scam puts in a text file to ask for a password
// somewhere else. Matched in the file name only, lower case.
var passwordWords = []string{"password", "passwort", "senha", "contraseña", "contrasena", "hasło", "haslo", "passaggio", "mot-de-passe"}

// videoNameWords are the words a torrent name uses to promise a video.
var videoNameWords = []string{
	"1080p", "720p", "2160p", "480p", "bluray", "blu-ray", "bdrip", "web-dl",
	"webrip", "webdl", "hdtv", "dvdrip", "hdcam", "x264", "x265", "h264",
	"h265", "hevc", "xvid", "divx", "dts", "aac",
}

// inspectPayload reads a torrent's name and file list. It never looks at the
// bytes and never needs the network.
func inspectPayload(name string, files []payloadFile) payloadVerdict {
	var (
		verdict       payloadVerdict
		hasProgram    bool
		hasVideo      bool
		hasOtherMedia bool
		hasArchive    bool
		hasPassword   bool
		hasLinkFile   bool
		wmvOnly       = true
	)
	for _, file := range files {
		clean := strings.ToLower(display.Text(file.Path))
		base := path.Base(clean)
		ext := path.Ext(base)
		switch {
		case programExtensions[ext]:
			hasProgram = true
			if ext == ".lnk" || ext == ".url" {
				hasLinkFile = true
			}
			// A second extension that is a media one ("film.mp4.exe"): the
			// program is made to look like the file it is named after.
			inner := strings.TrimSuffix(base, ext)
			if videoExtensions[path.Ext(inner)] || audioExtensions[path.Ext(inner)] || bookExtensions[path.Ext(inner)] {
				verdict.Strong = true
				verdict.Reasons = append(verdict.Reasons, "a program is made to look like another file: a second extension hides an executable.")
			}
		case videoExtensions[ext]:
			hasVideo = true
			if ext != ".wmv" && ext != ".asf" {
				wmvOnly = false
			}
		case audioExtensions[ext], bookExtensions[ext]:
			hasOtherMedia = true
		case archiveExtensions[ext]:
			hasArchive = true
		}
		if strings.HasSuffix(ext, ".txt") || strings.HasSuffix(ext, ".nfo") || strings.HasSuffix(ext, ".html") || strings.HasSuffix(ext, ".htm") {
			for _, word := range passwordWords {
				if strings.Contains(base, word) {
					hasPassword = true
					break
				}
			}
		}
	}

	if hasProgram && !hasVideo && !hasOtherMedia {
		verdict.Strong = true
		verdict.Reasons = append(verdict.Reasons, "the torrent holds only programs: no video, audio or book.")
	}
	if !hasVideo && (hasProgram || hasArchive) && namePromisesVideo(name) {
		verdict.Strong = true
		verdict.Reasons = append(verdict.Reasons, "the name promises a video (a quality or an episode) but the torrent holds no video.")
	}
	if hasArchive && hasPassword {
		verdict.Strong = true
		verdict.Reasons = append(verdict.Reasons, "an archive is locked and a text file asks for a password: the real file is somewhere else.")
	}

	if hasVideo && hasLinkFile {
		verdict.Reasons = append(verdict.Reasons, "a link file is inside the torrent: it opens something else, outside the download.")
	}
	if hasVideo && wmvOnly {
		verdict.Reasons = append(verdict.Reasons, "the only videos are .wmv or .asf, a format a release does not normally use.")
	}
	return verdict
}

// namePromisesVideo reports whether a torrent name is written the way a video
// release is (a quality tag, a codec, an S01E02 episode).
func namePromisesVideo(name string) bool {
	lower := strings.ToLower(display.Text(name))
	for _, word := range videoNameWords {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return episodeTag(lower)
}

// episodeTag matches S01E02, 1x02 and 102-style season/episode marks.
func episodeTag(lower string) bool {
	for i := 0; i+5 <= len(lower); i++ {
		if lower[i] != 's' || i+3 >= len(lower) || lower[i+3] != 'e' {
			continue
		}
		if isDigit(lower[i+1]) && isDigit(lower[i+2]) && isDigit(lower[i+4]) && isDigit(lower[i+5]) {
			return true
		}
	}
	for i := 0; i+3 <= len(lower); i++ {
		if isDigit(lower[i]) && lower[i+1] == 'x' && isDigit(lower[i+2]) && isDigit(lower[i+3]) {
			return true
		}
	}
	return false
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// inspectPayloadLocked runs the pre-download check on one torrent. The caller
// holds d.mu. A torrent still fetching its file list (a magnet) is left for
// the next tick; a strong sign pauses it, a weak one only marks it, and the
// reasons are recorded either way.
func (d *Daemon) inspectPayloadLocked(t *torrent.Torrent, meta *torrentMeta) {
	if meta == nil || meta.PayloadChecked || d.opts.Mode != ModeStandalone {
		return
	}
	if !d.settingBool(payloadCheckKey, true) {
		return
	}
	files, err := t.Files()
	if err != nil || len(files) == 0 {
		return
	}
	list := make([]payloadFile, 0, len(files))
	for _, file := range files {
		list = append(list, payloadFile{Path: file.Path(), Size: file.Length()})
	}
	verdict := inspectPayload(t.Stats().Name, list)
	meta.PayloadChecked = true
	d.dirty = true
	if len(verdict.Reasons) == 0 {
		return
	}
	meta.Suspicious = verdict.Reasons
	if verdict.Strong {
		meta.UserPaused = true
		logf("held before downloading: the files of %s do not look like what the name promises (%s)", t.Stats().Name, verdict.Reasons[0])
		return
	}
	logf("marked after a check of its files: %s (%s)", t.Stats().Name, verdict.Reasons[0])
}

// clearSuspicion forgets what the pre-download check found and lets the
// torrent run: the person looked at the reasons and chose to download it.
func (d *Daemon) clearSuspicion(key string) error {
	d.mu.Lock()
	t, meta := d.findLocked(key)
	if t == nil {
		d.mu.Unlock()
		return errNotFound
	}
	meta.Suspicious = nil
	meta.PayloadChecked = true
	meta.UserPaused = false
	d.dirty = true
	d.saveLocked()
	d.mu.Unlock()
	d.poke()
	return nil
}
