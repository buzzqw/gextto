package metainfo

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/buzzqw/gextto/internal/gxcore/internal/bencodecheck"
	"github.com/buzzqw/gextto/internal/gxcore/internal/logger"
	"github.com/zeebo/bencode"
)

var (
	errInvalidPieceData = errors.New("invalid piece data")
	errZeroPieceLength  = errors.New("torrent has zero piece length")
	errZeroPieces       = errors.New("torrent has zero pieces")
	errPieceLength      = errors.New("piece length must be multiple of 16K")
	errPieceLengthBig   = errors.New("piece length is too large")
	// errParsedPieceTooBig refuses a torrent whose pieces are larger than any
	// real client creates: the piece buffers are sized from this number, so a
	// hostile .torrent or magnet could otherwise ask for gigabytes of memory.
	errParsedPieceTooBig  = fmt.Errorf("piece length is larger than %d MiB", maxParsedPieceLength>>20)
	errNegativeFileLength = errors.New("torrent file length is negative")
	errFileLengthOverflow = errors.New("torrent file length sum overflows")
	errPieceCountOverflow = errors.New("torrent piece count overflows")
	errTooManyFiles       = errors.New("torrent has too many files")
	errPathTooDeep        = errors.New("torrent file path has too many components")
	errPathTooLong        = errors.New("torrent file path is too long")
	// ErrV2Only marks a v2-only torrent (BEP 52): meta version 2 with a file
	// tree but no v1 pieces.
	ErrV2Only = errors.New("torrent is BitTorrent v2 only")
	// ErrUnknownMetaVersion marks a newer, unsupported meta version.
	ErrUnknownMetaVersion = errors.New("unsupported meta version")
)

// maxPieceLength caps a requested piece size: the standard v1 ceiling is
// 16 MiB and the calculator never exceeds it, so a crafted create-torrent
// request cannot force a giant hash buffer.
const maxPieceLength = 16 << 20

// maxParsedPieceLength caps the piece size of a torrent read from a file, a
// magnet or the resume data. It is above the 128 MiB pieces libtorrent's
// automatic sizing makes for multi-terabyte torrents, and far below the size
// at which a piece buffer alone would exhaust the memory of a small host.
const maxParsedPieceLength = 256 << 20

const (
	maxInt64      = int64(1<<63 - 1)
	maxPieceCount = uint64(1<<32 - 1)
)

// Caps on a crafted info dict. A 10 MiB torrent can declare hundreds of
// thousands of files and paths with hundreds of thousands of components;
// without ceilings the parse pays quadratic work per level (ancestor walks,
// parent concatenation) and the allocator exhausts file descriptors creating
// them all. No real torrent comes near these: a season pack is thousands of
// files, a handful of components deep. Every entry point (file, magnet
// metadata, resume) is under these caps; the file-count cap can be raised or
// lowered by the caller through Limits (see effectiveMaxFiles).
const (
	maxTorrentFiles   = 100000
	maxPathComponents = 64
	maxPathLength     = 4096
)

// Limits carries the caller ceilings a parse must enforce in place of the
// parser defaults. MaxFiles above zero is the effective file-count ceiling
// everywhere the parser counts files (v1 list, v2 file tree), above and
// below the parser default; zero keeps the default (maxTorrentFiles).
type Limits struct {
	MaxFiles uint32
}

// effectiveMaxFiles resolves a configured file ceiling: the caller's value
// when set, the parser default otherwise.
func effectiveMaxFiles(configured uint32) int {
	if configured > 0 {
		return int(configured)
	}
	return maxTorrentFiles
}

// Info is the decoded info dictionary: piece layout, files, hashes and the
// v2/BEP 38 extensions.
type Info struct {
	PieceLength uint32
	Name        string
	Hash        [20]byte
	Length      int64
	Padding     int64
	NumPieces   uint32
	Bytes       []byte
	Private     bool
	Files       []File
	// MetaVersion is the BEP 52 meta version (0 when absent, i.e. v1).
	MetaVersion int64
	// V2Hash is the SHA-256 of the info dict when MetaVersion >= 2; the
	// handshake and tracker use its first 20 bytes.
	V2Hash [32]byte
	// HasV2 reports a meta version or file tree in the dict.
	HasV2 bool
	// V2Files are the BEP 52 file-tree files in tree order (NewV2Info only).
	V2Files []V2File
	// V2 marks v2 torrents: per-file pieces with short tails, no padding,
	// SHA-256 merkle verification.
	V2 bool
	// MultiFile reports the layout the info dictionary describes: a folder
	// holding its files, even when that folder holds exactly one. A single
	// file torrent (v1 with no "files", or a v2 tree whose only entry is the
	// name) is not. Web seeds need it: a multi-file base URL is a folder.
	MultiFile bool
	// PieceHashLen is one hash's bytes (0 = 20 SHA-1; 32 = v2 SHA-256).
	PieceHashLen uint32
	// Collections/Similar are the BEP 38 hints, merged from info and
	// top-level dicts.
	Collections []string
	Similar     [][20]byte
	pieces      []byte
}

// File is one torrent file.
type File struct {
	Length int64
	Path   string
	// https://www.bittorrent.org/beps/bep_0047.html
	Padding bool
}

// SetFilePaths overrides the storage paths of the files, in order, when the
// list matches the file count. It returns false otherwise. Used by the resume
// loader to apply a persisted rename (qBittorrent renameFile/renameFolder):
// the info dict is untouched, so the info hash stays the original.
//
// Every path must stay inside the torrent storage: a list holding an absolute
// path or ".." (a hand-edited resume, a rename written by an older version) is
// refused as a whole instead of being applied. The renamed layout is also
// re-checked for a file used as another's folder ("a" and "a/b"), the same
// refusal the parser applies; a colliding rename is refused as a whole and
// the previous paths stay in place. Duplicate-name resolution is not redone
// here: callers persist the rename list they passed in (resume FilePaths),
// so silently suffixing a name inside Info would make the stored list and
// the in-memory paths diverge on the next load.
func (i *Info) SetFilePaths(paths []string) bool {
	if len(paths) != len(i.Files) {
		return false
	}
	for _, p := range paths {
		if !localStoragePath(p) || validateStoragePath(p) != nil {
			return false
		}
	}
	previous := make([]string, len(i.Files))
	for j := range i.Files {
		previous[j] = i.Files[j].Path
		i.Files[j].Path = paths[j]
	}
	if err := checkFileDirCollisions(i.Files); err != nil {
		for j := range i.Files {
			i.Files[j].Path = previous[j]
		}
		return false
	}
	return true
}

// file is the bencoded file entry.
type file struct {
	Length   int64    `bencode:"length"`
	Path     []string `bencode:"path"`
	PathUTF8 []string `bencode:"path.utf-8,omitempty"`
	Attr     string   `bencode:"attr"`
}

// isPadding reports BEP 47 pad files and the BitComet out-of-spec
// "_____padding_file" convention.
func (f *file) isPadding() bool {
	if strings.ContainsRune(f.Attr, 'p') {
		return true
	}
	if len(f.Path) > 0 && strings.HasPrefix(f.Path[len(f.Path)-1], "_____padding_file") {
		return true
	}
	return false
}

// infoType is the bencoded info dictionary shape.
type infoType struct {
	PieceLength uint32             `bencode:"piece length"`
	Pieces      []byte             `bencode:"pieces"`
	Name        string             `bencode:"name"`
	NameUTF8    string             `bencode:"name.utf-8,omitempty"`
	Private     bencode.RawMessage `bencode:"private"`
	Length      int64              `bencode:"length"` // Single File Mode
	Files       []file             `bencode:"files"`  // Multiple File mode
	// BEP 52 (BitTorrent v2)
	MetaVersion int64              `bencode:"meta version"`
	FileTree    bencode.RawMessage `bencode:"file tree"`
	// BEP 38 hints inside the info dict.
	Collections []string `bencode:"collections"`
	Similar     []string `bencode:"similar"`
	// maxFiles is the caller-configured file ceiling (0 = parser default),
	// set on the value before decoding so UnmarshalBencode validates
	// against it. Not part of the wire shape.
	maxFiles uint32
}

// effectiveMaxFiles resolves this decode's file ceiling.
func (ib *infoType) effectiveMaxFiles() int { return effectiveMaxFiles(ib.maxFiles) }

// UnmarshalBencode validates the shared info dictionary as it is decoded. Both
// NewInfo and NewV2Info use this type, so negative lengths, overflowing sums and
// piece/file mismatches fail before either parser builds a piece mapping.
func (ib *infoType) UnmarshalBencode(b []byte) error {
	type plainInfo infoType
	var decoded plainInfo
	if err := bencode.DecodeBytes(b, &decoded); err != nil {
		return err
	}
	// The freshly decoded value carries no ceiling; validate against the
	// one the caller set on ib before decoding.
	decoded.maxFiles = ib.maxFiles
	if err := validateInfoLengths(infoType(decoded)); err != nil {
		return err
	}
	*ib = infoType(decoded)
	return nil
}

func validateInfoLengths(ib infoType) error {
	if ib.MetaVersion > 2 {
		return ErrUnknownMetaVersion
	}
	if ib.Length < 0 {
		return fmt.Errorf("%w: single-file length %d", errNegativeFileLength, ib.Length)
	}
	if len(ib.Name) > maxPathLength {
		return fmt.Errorf("%w: torrent name is %d bytes", errPathTooLong, len(ib.Name))
	}
	if len(ib.Files) > ib.effectiveMaxFiles() {
		return fmt.Errorf("%w: %d files", errTooManyFiles, len(ib.Files))
	}
	var total int64
	if len(ib.Files) > 0 {
		for _, f := range ib.Files {
			if err := validateV1Path(ib.Name, f.Path); err != nil {
				return err
			}
			if len(f.PathUTF8) > 0 {
				if err := validateV1Path(ib.Name, f.PathUTF8); err != nil {
					return err
				}
			}
			if err := addFileLength(&total, f.Length); err != nil {
				return fmt.Errorf("file %q: %w", filepath.Join(f.Path...), err)
			}
		}
	} else {
		total = ib.Length
	}
	if len(ib.Pieces) > 0 {
		if ib.PieceLength == 0 {
			return errZeroPieceLength
		}
		if len(ib.Pieces)%sha1.Size != 0 {
			return errInvalidPieceData
		}
		numPieces := uint64(len(ib.Pieces) / sha1.Size)
		if numPieces > maxPieceCount {
			return errPieceCountOverflow
		}
		want := piecesForLength(total, ib.PieceLength)
		if numPieces != want {
			return fmt.Errorf("%w: got %d piece hashes for %d bytes, want %d", errInvalidPieceData, numPieces, total, want)
		}
	}
	if len(ib.FileTree) > 0 {
		files, err := parseFileTree(ib.FileTree, ib.effectiveMaxFiles())
		if err != nil {
			return err
		}
		if err := validateV2FileLengths(files, ib.PieceLength, ib.effectiveMaxFiles()); err != nil {
			return err
		}
	}
	return nil
}

// validateV1Path caps one v1 file path before any per-level work runs on it:
// the torrent name counts as the first component of the storage path.
func validateV1Path(name string, parts []string) error {
	if len(parts)+1 > maxPathComponents {
		return fmt.Errorf("%w: %d components", errPathTooDeep, len(parts)+1)
	}
	length := len(name) + len(parts) // separators
	for _, part := range parts {
		length += len(part)
		if length > maxPathLength {
			return fmt.Errorf("%w: over %d bytes", errPathTooLong, maxPathLength)
		}
	}
	return nil
}

// validateStoragePath caps a joined storage path on the same terms.
func validateStoragePath(p string) error {
	if len(p) > maxPathLength {
		return fmt.Errorf("%w: over %d bytes", errPathTooLong, maxPathLength)
	}
	if n := strings.Count(p, string(filepath.Separator)) + 1; n > maxPathComponents {
		return fmt.Errorf("%w: %d components", errPathTooDeep, n)
	}
	return nil
}

func validateV2FileLengths(files []V2File, pieceLength uint32, maxFiles int) error {
	if len(files) > maxFiles {
		return fmt.Errorf("%w: %d files", errTooManyFiles, len(files))
	}
	var total int64
	// A pieces root is the root of the merkle tree over the file's blocks and
	// depends on its length (the tail blocks are padded), so two files of
	// different sizes cannot share one. libtorrent refuses such torrents, and
	// the hash exchange and local merging key a file by its root, so one could
	// answer for or adopt the other's data.
	roots := make(map[[32]byte]int64, len(files))
	for _, f := range files {
		if err := addFileLength(&total, f.Length); err != nil {
			return fmt.Errorf("v2 file %q: %w", f.Path, err)
		}
		if f.Length == 0 || !f.HasRoot {
			continue
		}
		if prev, ok := roots[f.PiecesRoot]; ok && prev != f.Length {
			return fmt.Errorf("v2 files of different sizes (%d and %d) share a pieces root", prev, f.Length)
		}
		roots[f.PiecesRoot] = f.Length
	}
	if pieceLength == 0 {
		return nil
	}
	var pieces uint64
	for _, f := range files {
		n := piecesForLength(f.Length, pieceLength)
		if n > maxPieceCount-pieces {
			return fmt.Errorf("%w: v2 file %q needs %d pieces", errPieceCountOverflow, f.Path, n)
		}
		pieces += n
	}
	return nil
}

func addFileLength(total *int64, length int64) error {
	if length < 0 {
		return errNegativeFileLength
	}
	if length > maxInt64-*total {
		return errFileLengthOverflow
	}
	*total += length
	return nil
}

// piecesForLength counts pieces without adding pieceLength-1 to a potentially
// huge file length. pieceLength must be nonzero.
func piecesForLength(length int64, pieceLength uint32) uint64 {
	if length == 0 {
		return 0
	}
	return uint64(length-1)/uint64(pieceLength) + 1
}

// overrideUTF8Keys prefers the utf-8 path spellings when present.
func (ib *infoType) overrideUTF8Keys() {
	if len(ib.NameUTF8) > 0 {
		ib.Name = ib.NameUTF8
	}
	for i := range ib.Files {
		if len(ib.Files[i].PathUTF8) > 0 {
			ib.Files[i].Path = ib.Files[i].PathUTF8
		}
	}
}

// rawPieces returns the blob of the "pieces" value inside the bencoded info
// dict, so the decoded Info does not keep a second copy of every piece hash
// beside the raw dict it keeps for the info hash and ut_metadata. It gives up
// (and the caller keeps the decoded blob) if the bytes do not match: the search
// could have found "6:pieces" inside a file name.
func rawPieces(b, decoded []byte) []byte {
	key := []byte("6:pieces")
	at := bytes.Index(b, key)
	if at < 0 || len(decoded) == 0 {
		return nil
	}
	value := at + len(key)
	digits := value
	for digits < len(b) && b[digits] >= '0' && b[digits] <= '9' {
		digits++
	}
	if digits == value || digits >= len(b) || b[digits] != ':' {
		return nil
	}
	n, err := strconv.Atoi(string(b[value:digits]))
	if err != nil || n != len(decoded) || digits+1+n > len(b) {
		return nil
	}
	blob := b[digits+1 : digits+1+n]
	if !bytes.Equal(blob, decoded) {
		return nil
	}
	return blob
}

// NewInfo decodes b into an Info: v1, hybrid or (via ErrV2Only) v2-only.
// Validation runs meta-version first, then piece data, then file names.
func NewInfo(b []byte, utf8 bool, pad bool) (*Info, error) {
	return newInfo(b, utf8, pad, Limits{})
}

// NewInfoWithLimits is NewInfo under the caller's file-count ceiling: a
// MaxFiles above zero governs in the parser itself, below and above the
// parser default, so a session configured past the default is not silently
// capped there.
func NewInfoWithLimits(b []byte, utf8 bool, pad bool, lim Limits) (*Info, error) {
	return newInfo(b, utf8, pad, lim)
}

func newInfo(b []byte, utf8 bool, pad bool, lim Limits) (*Info, error) {
	if err := bencodecheck.Validate(b); err != nil {
		return nil, err
	}
	var ib infoType
	ib.maxFiles = lim.MaxFiles
	if err := bencode.DecodeBytes(b, &ib); err != nil {
		return nil, err
	}
	if ib.MetaVersion > 2 {
		return nil, ErrUnknownMetaVersion
	}
	if ib.MetaVersion == 2 && len(ib.Pieces) == 0 {
		return nil, ErrV2Only
	}
	if ib.PieceLength == 0 {
		return nil, errZeroPieceLength
	}
	if ib.PieceLength > maxParsedPieceLength {
		return nil, errParsedPieceTooBig
	}
	if len(ib.Pieces)%sha1.Size != 0 {
		return nil, errInvalidPieceData
	}
	numPieces := len(ib.Pieces) / sha1.Size
	if numPieces == 0 {
		return nil, errZeroPieces
	}
	if utf8 {
		ib.overrideUTF8Keys()
	}
	for _, file := range ib.Files {
		for _, part := range file.Path {
			if strings.TrimSpace(part) == ".." {
				return nil, fmt.Errorf("invalid file name: %q", filepath.Join(file.Path...))
			}
		}
	}
	// The raw dict stays in i.Bytes for the info hash and ut_metadata, so take
	// the piece hashes out of it instead of holding a second copy.
	pieces := rawPieces(b, ib.Pieces)
	if pieces == nil {
		pieces = ib.Pieces
	}
	i := Info{
		PieceLength: ib.PieceLength,
		NumPieces:   uint32(numPieces),
		pieces:      pieces,
		Name:        ib.Name,
		Private:     parsePrivateField(ib.Private),
		MetaVersion: ib.MetaVersion,
		HasV2:       ib.MetaVersion != 0 || len(ib.FileTree) > 0,
		Collections: normalizeCollections(ib.Collections),
		Similar:     normalizeSimilar(ib.Similar),
	}
	multiFile := len(ib.Files) > 0
	i.MultiFile = multiFile
	if multiFile {
		for _, f := range ib.Files {
			i.Length += f.Length
			if f.isPadding() {
				i.Padding += f.Length
			}
		}
	} else {
		i.Length = ib.Length
	}
	if delta := int64(i.PieceLength)*int64(i.NumPieces) - i.Length; delta >= int64(i.PieceLength) || delta < 0 {
		return nil, errInvalidPieceData
	}
	i.Bytes = b

	i.Hash = sha1.Sum(b)
	if i.HasV2 {
		i.V2Hash = sha256.Sum256(b)
	}
	if ib.Name != "" {
		i.Name = ib.Name
	} else {
		i.Name = hex.EncodeToString(i.Hash[:])
	}
	if err := i.buildFiles(ib.Files, multiFile, pad); err != nil {
		return nil, err
	}
	if err := i.resolveDuplicatePaths(); err != nil {
		return nil, err
	}
	return &i, nil
}

// buildFiles maps the bencoded entries onto cleaned storage paths and any path
// that would leave the torrent storage. Duplicate names are resolved later
// (resolveDuplicatePaths), case-insensitively too: pad files legitimately share
// ".pad/<length>" per BEP 47, and two names that differ only in case are two
// files on Linux but one on Windows.
func (i *Info) buildFiles(entries []file, multiFile, pad bool) error {
	if !multiFile {
		name := storageSegment(i.Name)
		if !localStoragePath(name) {
			return fmt.Errorf("unsafe torrent name: %q", i.Name)
		}
		i.Files = []File{{Path: name, Length: i.Length}}
		return nil
	}
	i.Files = make([]File, len(entries))
	for j, f := range entries {
		parts := make([]string, 0, len(f.Path)+1)
		parts = append(parts, storageSegment(i.Name))
		for _, p := range f.Path {
			parts = append(parts, storageSegment(p))
		}
		joinedPath := filepath.Join(parts...)
		// The name is the first component of every path and is not screened
		// like the path entries: a torrent whose name is ".." (or, on Windows,
		// a name or entry carrying "..\\") would otherwise write above the
		// download folder. IsLocal is the lexical check for every platform.
		if !localStoragePath(joinedPath) {
			return fmt.Errorf("unsafe file name: %q", joinedPath)
		}
		if err := validateStoragePath(joinedPath); err != nil {
			return fmt.Errorf("file %q: %w", joinedPath, err)
		}
		i.Files[j] = File{
			Path:    joinedPath,
			Length:  f.Length,
			Padding: pad && f.isPadding(),
		}
	}
	return nil
}

// checkFileDirCollisions refuses a layout where a file's path is also a
// folder of another file ("a" and "a/b"): one of them could not be created,
// and the storage would fail half way instead of at the start.
func checkFileDirCollisions(files []File) error {
	paths := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !f.Padding {
			paths[f.Path] = struct{}{}
		}
	}
	// One pass over each path's separators finds every ancestor: repeated
	// filepath.Dir calls rescanned the whole string per level, so a path with
	// a hundred thousand components cost quadratic time before path caps.
	for _, f := range files {
		if f.Padding {
			continue
		}
		for i := 0; i < len(f.Path); i++ {
			if f.Path[i] != filepath.Separator {
				continue
			}
			if dir := f.Path[:i]; dir != "" {
				if _, ok := paths[dir]; ok {
					return fmt.Errorf("file name used as a folder too: %q", dir)
				}
			}
		}
	}
	return nil
}

// storageSegment is cleanName for one path component that must stay a
// component: an empty or "." segment would vanish when the path is joined,
// moving the file up a level (a file named "" would become the torrent's own
// folder), so it is written as "_".
func storageSegment(s string) string {
	c := cleanName(s)
	if c == "" || c == "." {
		return "_"
	}
	return c
}

// localStoragePath reports whether a torrent-relative storage path stays
// inside the download folder: not empty, not ".", not absolute and without a
// ".." component. On Windows it also refuses the separators, drive-relative
// and reserved names filepath.IsLocal knows about; elsewhere a backslash is an
// ordinary character in a file name.
func localStoragePath(p string) bool {
	if p == "" || p == "." {
		return false
	}
	return filepath.IsLocal(p)
}

// cleanName sanitizes one path segment for storage: valid UTF-8, bounded
// length with the extension kept, invalid sequences stripped, no separators.
func cleanName(s string) string {
	s = strings.ToValidUTF8(s, string(unicode.ReplacementChar))
	s = trimName(s, 255)
	s = strings.ToValidUTF8(s, "")
	return replaceSeparator(s)
}

// trimName caps length keeping the extension when it fits.
func trimName(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	ext := path.Ext(s)
	if len(ext) > maxLen {
		return s[:maxLen]
	}
	return s[:maxLen-len(ext)] + ext
}

// replaceSeparator neutralizes embedded slashes.
func replaceSeparator(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' {
			return '_'
		}
		return r
	}, s)
}

// parsePrivateField reads the loosely-typed private flag: missing is false,
// integers test non-zero, strings test non-empty and non-"0", undecodable
// values default to private (fail closed).
func parsePrivateField(s bencode.RawMessage) bool {
	if len(s) == 0 {
		return false
	}
	var intVal int64
	if err := bencode.DecodeBytes(s, &intVal); err == nil {
		return intVal != 0
	}
	var stringVal string
	if err := bencode.DecodeBytes(s, &stringVal); err != nil {
		return true
	}
	return stringVal != "" && stringVal != "0"
}

// NewInfoBytes hashes the files on disk into an info dict.
func NewInfoBytes(root string, paths []string, private bool, pieceLength uint32, name string, log logger.Logger) ([]byte, error) {
	single, err := resolveCreationLayout(root, paths, &name)
	if err != nil {
		return nil, err
	}
	totalLength, err := findTotalLength(paths)
	if err != nil {
		return nil, err
	}
	if totalLength == 0 {
		return nil, errors.New("no files")
	}
	if pieceLength == 0 {
		pieceLength = calculatePieceLength(totalLength)
		log.Infof("Calculated piece length: %d K", pieceLength>>10)
	} else if pieceLength%(16<<10) != 0 {
		return nil, errPieceLength
	}
	if pieceLength > maxPieceLength {
		return nil, errPieceLengthBig
	}
	files, pieces, err := hashFiles(root, paths, pieceLength, log)
	if err != nil {
		return nil, err
	}
	b := struct {
		Name        string `bencode:"name"`
		Private     bool   `bencode:"private"`
		PieceLength uint32 `bencode:"piece length"`
		Pieces      []byte `bencode:"pieces"`
		Length      int64  `bencode:"length,omitempty"` // Single File Mode
		Files       []file `bencode:"files,omitempty"`  // Multiple File mode
	}{
		Name:        name,
		Private:     private,
		PieceLength: pieceLength,
		Pieces:      pieces,
	}
	if single {
		b.Length = totalLength
	} else {
		b.Files = files
	}
	return bencode.EncodeBytes(b)
}

// resolveCreationLayout validates the creation arguments and defaults the
// name, reporting whether the result is a single-file torrent.
func resolveCreationLayout(root string, paths []string, name *string) (bool, error) {
	switch len(paths) {
	case 0:
		return false, errors.New("no path specified")
	case 1:
		if *name == "" {
			*name = filepath.Base(paths[0])
		}
		fi, err := os.Stat(paths[0])
		if err != nil {
			return false, err
		}
		return !fi.IsDir(), nil
	default:
		if root == "" {
			return false, errors.New("no root specified")
		}
		if *name == "" {
			return false, errors.New("no name specified")
		}
		return false, nil
	}
}

// hashFiles walks every path, hashing the concatenated bytes into piece
// hashes and collecting the file entries.
func hashFiles(root string, paths []string, pieceLength uint32, log logger.Logger) ([]file, []byte, error) {
	buf := make([]byte, pieceLength)
	offset := 0
	remaining := func() []byte { return buf[offset:] }
	hash := sha1.New()
	var files []file
	var pieces []byte
	for _, path := range paths {
		relroot := path
		if root != "" {
			relroot = root
		}
		visit := func(vpath string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if fi.IsDir() {
				return nil
			}
			f, err := os.Open(vpath)
			if err != nil {
				return err
			}
			defer f.Close()
			relpath, err := filepath.Rel(relroot, vpath)
			log.Infof("Adding %q", relpath)
			if err != nil {
				return err
			}
			files = append(files, file{Path: strings.Split(relpath, string(os.PathSeparator)), Length: fi.Size()})
			for {
				n, err := io.ReadFull(f, remaining())
				offset += n
				if err == io.ErrUnexpectedEOF || err == io.EOF {
					return nil // file finished, continue with next file
				}
				if err != nil {
					return err
				}
				_, _ = hash.Write(buf)
				pieces = hash.Sum(pieces)
				hash.Reset()
				offset = 0
			}
		}
		if err := filepath.Walk(path, visit); err != nil {
			return nil, nil, err
		}
	}
	if offset > 0 {
		_, _ = hash.Write(buf[:offset])
		pieces = hash.Sum(pieces)
	}
	return files, pieces, nil
}

// PieceHash returns piece index's hash bytes.
func (i *Info) PieceHash(index uint32) []byte {
	n := i.hashLen()
	begin := index * n
	return i.pieces[begin : begin+n]
}

// hashLen is one hash's bytes: 20 SHA-1 unless set for v2.
func (i *Info) hashLen() uint32 {
	if i.PieceHashLen > 0 {
		return i.PieceHashLen
	}
	return sha1.Size
}

func findTotalLength(paths []string) (n int64, err error) {
	for _, path := range paths {
		err = filepath.Walk(path, func(path string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if fi.IsDir() {
				return nil
			}
			if err := addFileLength(&n, fi.Size()); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			return
		}
	}
	return
}

// calculatePieceLength targets ~2000 pieces between 32 KiB and 16 MiB,
// rounded up to a power of two.
func calculatePieceLength(totalLength int64) uint32 {
	const maxPieces = 2000
	pieceLength := totalLength / maxPieces
	switch {
	case pieceLength < 32<<10:
		return 32 << 10
	case pieceLength > 16<<20:
		return 16 << 20
	default:
		v := uint32(pieceLength)
		v--
		v |= v >> 1
		v |= v >> 2
		v |= v >> 4
		v |= v >> 8
		v |= v >> 16
		v++
		return v
	}
}
