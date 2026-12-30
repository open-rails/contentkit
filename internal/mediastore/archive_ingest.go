package mediastore

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/uuidv7"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

const archiveImageLimit = 2000

const archiveCommitBatch = 8

const archiveExpandedLimit = int64(2 << 30)

var errArchiveChanged = errors.New("media: archive source changed during ingestion")

// IngestArchives expands the configured ZIP uploads of an item. Placement
// precedes this call. All entries are validated in one streaming pass before
// any attachment, then bounded batches extract their pages again from the
// ZIP in tempDir and commit with stable identities inside this same ingest
// job: scratch is the ZIP plus one page. Each committed batch records
// observable progress. The original ZIP remains.
func (m *Manifests) IngestArchives(ctx context.Context, ref contentref.ContentRef, tempDir string) error {
	item, err := m.reg.Item(ref)
	if err != nil {
		return err
	}
	current, _, err := m.Get(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, source := range current.Files {
		if !source.IsUpload() || source.Fail() != nil || item.Kind().ArchiveDestination(source.Path) == "" {
			continue
		}
		digest := sourceDigest(source)
		if digest != "" && source.Meta["archive_completed_sha256"] == digest {
			continue
		}
		if source.Blob == "" {
			return uploadErr(media.CodeNotUploaded, "archive is still being placed")
		}
		err := m.ingestArchive(ctx, item, source, tempDir)
		if errors.Is(err, errArchiveChanged) || errors.Is(err, ErrNotFound) {
			continue
		}
		var refusal *media.UploadError
		if errors.As(err, &refusal) {
			if _, failure := m.EditExisting(ctx, ref, func(cur *Manifest) error {
				if i := cur.Find(source.Path); i >= 0 && cur.Files[i].Source() == source.Source() {
					cur.Files[i].Failed = NewFailure(cur.Files[i], err)
				}
				return nil
			}); failure != nil {
				return failure
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// FailIngest settles uploads that placement or archive ingestion left unfinished.
func (m *Manifests) FailIngest(ctx context.Context, ref contentref.ContentRef, cause error) error {
	item, err := m.reg.Item(ref)
	if err != nil {
		return err
	}
	_, err = m.EditExisting(ctx, ref, func(cur *Manifest) error {
		for _, f := range cur.Files {
			if f.IsUpload() && f.Fail() == nil && (f.Staged != "" || statusArchivePending(item.Kind(), f)) {
				cur.SetFailed(f.Path, cause)
			}
		}
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

type archivePageSource struct {
	entry                      *zip.File
	folder                     []string // its folder in the archive, cleaned, under the ZIP's directory
	name, typ                  string
	sum                        []byte
	size                       int64
	blob                       string
	uploadIndex                int
	retainedPath, retainedBlob string
}

func (m *Manifests) ingestArchive(ctx context.Context, item Item, source media.File, tempDir string) (resultErr error) {
	if source.Admission == nil {
		return uploadErr(media.CodeConflict, "archive lacks a verified upload admission; recommit the ZIP through the upload API")
	}
	admission := *source.Admission
	k := item.Kind()
	destination := k.ArchiveDestination(source.Path)
	target := k.uploadIndex(destination)
	if target < 0 {
		return uploadErr(media.CodeInvalid, "archive destination is not a configured upload")
	}
	if admission.Target != destination {
		return uploadErr(media.CodeForbidden, "archive destination changed after upload admission; recommit the ZIP")
	}
	rule := k.Uploads[target]
	zipPath, expected, err := m.downloadAndVerifyArchive(ctx, item, source, tempDir)
	if err != nil {
		return err
	}
	defer os.Remove(zipPath)
	zr, err := openValidatedArchive(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	pages, folders, cleaned, err := collectArchivePages(zr, rule, source)
	if err != nil {
		return err
	}
	digest := hex.EncodeToString(expected)
	// Load current manifest once: check upload/folder caps before decompressing
	// up to 2 GiB, and index already-imported pages for alias reuse.
	current, _, err := m.Get(ctx, item.Ref())
	if err != nil {
		return err
	}
	retained := indexArchiveRetained(k, current, target, digest)
	if current.uploads()+max(0, len(pages)-len(retained)) > media.MaxUploads {
		return tooManyFiles(media.MaxUploads, "archive exceeds item upload limit")
	}
	if err := fitFolders(current.Directories, source.Dir, folders); err != nil {
		return err
	}
	if err := validateArchiveEntries(ctx, pages, cleaned, rule, retained); err != nil {
		return err
	}
	operation := uuidv7.Name(item.at(), uuid.NameSpaceOID, "contentkit:archive-ingest:v2:"+item.Ref().String()+":"+source.Blob+":"+source.Path+":"+admission.Generation)
	for batchStart := 0; batchStart < len(pages); batchStart += archiveCommitBatch {
		batchEnd := min(batchStart+archiveCommitBatch, len(pages))
		if err := m.commitArchiveBatch(ctx, item, source, admission, destination, target, rule, digest, operation, tempDir, folders, pages, batchStart, batchEnd); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifests) downloadAndVerifyArchive(ctx context.Context, item Item, source media.File, tempDir string) (string, []byte, error) {
	key, err := item.Blob(source.Blob)
	if err != nil {
		return "", nil, err
	}
	rc, obj, err := m.store.Get(ctx, key, media.GetOptions{})
	if err != nil {
		return "", nil, err
	}
	zipFile, err := os.CreateTemp(tempDir, "contentkit-archive-*")
	if err != nil {
		rc.Close()
		return "", nil, err
	}
	zipPath := zipFile.Name()
	rawHash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(zipFile, rawHash), io.LimitReader(archiveContextReader{ctx, rc}, source.Size+1))
	closeErr := errors.Join(rc.Close(), zipFile.Close())
	if copyErr != nil {
		_ = os.Remove(zipPath)
		return "", nil, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(zipPath)
		return "", nil, closeErr
	}
	expected, valid := layout.BlobDigest(source.Blob)
	if !valid || n != source.Size || obj.Size != source.Size || !bytes.Equal(rawHash.Sum(nil), expected) {
		_ = os.Remove(zipPath)
		return "", nil, uploadErr(media.CodeInvalid, "archive source checksum or size differs from its manifest")
	}
	return zipPath, expected, nil
}

func openValidatedArchive(zipPath string) (*zip.ReadCloser, error) {
	if err := validateArchiveDirectory(zipPath); err != nil {
		return nil, err
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		var disk *os.PathError
		if errors.As(err, &disk) {
			return nil, err
		}
		return nil, uploadErr(media.CodeInvalid, "invalid ZIP archive: %v", err)
	}
	return zr, nil
}

func collectArchivePages(zr *zip.ReadCloser, rule media.Upload, source media.File) ([]archivePageSource, [][]string, []string, error) {
	pages := []archivePageSource{}
	var declared uint64
	for _, entry := range zr.File {
		base := path.Base(entry.Name)
		if entry.FileInfo().IsDir() || strings.HasPrefix(base, ".") || strings.Contains(entry.Name, "__MACOSX/") || !archiveImageName(base) {
			continue
		}
		if rule.MaxBytes > 0 && entry.UncompressedSize64 > uint64(rule.MaxBytes) {
			return nil, nil, nil, uploadErr(media.CodeTooLarge, "ZIP entry %s exceeds %d-byte limit", entry.Name, rule.MaxBytes)
		}
		if len(pages) >= archiveImageLimit || entry.UncompressedSize64 > uint64(archiveExpandedLimit)-declared {
			return nil, nil, nil, uploadErr(media.CodeTooLarge, "ZIP exceeds %d images or %d expanded bytes", archiveImageLimit, archiveExpandedLimit)
		}
		declared += entry.UncompressedSize64
		pages = append(pages, archivePageSource{entry: entry, uploadIndex: len(pages) + 1})
	}
	if len(pages) == 0 {
		return nil, nil, nil, uploadErr(media.CodeInvalid, "ZIP contains no supported images")
	}
	uploaded, _ := source.Meta["source_name"].(string)
	if err := archiveFolders(pages, uploaded); err != nil {
		return nil, nil, nil, err
	}
	// Folders become directories in the order the archive first lists them.
	seenFolders := map[string]bool{}
	var folders [][]string
	for _, page := range pages {
		fk := folderKey(page.folder)
		if !seenFolders[fk] {
			seenFolders[fk] = true
			folders = append(folders, page.folder)
		}
	}
	slices.SortStableFunc(pages, func(a, b archivePageSource) int {
		// Without the extension, "01 (2).png" follows "01.png".
		before, _ := splitExt(a.entry.Name)
		after, _ := splitExt(b.entry.Name)
		if natLess(before, after) {
			return -1
		}
		if natLess(after, before) {
			return 1
		}
		return strings.Compare(a.entry.Name, b.entry.Name)
	})
	// Names are cleaned per folder: each folder is its own batch of pages.
	byFolder := make(map[string][]int, len(folders))
	for i := range pages {
		fk := folderKey(pages[i].folder)
		byFolder[fk] = append(byFolder[fk], i)
	}
	cleaned := make([]string, len(pages))
	for _, folder := range folders {
		at := byFolder[folderKey(folder)]
		names := make([]string, len(at))
		for j, idx := range at {
			names[j] = path.Base(pages[idx].entry.Name)
		}
		for j, name := range CleanPageBatchNames(names) {
			cleaned[at[j]] = name
		}
	}
	return pages, folders, cleaned, nil
}

func indexArchiveRetained(k *RegisteredKind, current *Manifest, target int, digest string) map[int]media.File {
	retained := map[int]media.File{}
	for _, file := range current.Files {
		if !file.IsUpload() {
			continue
		}
		g, _, _, _, ok := k.upload(file.Path)
		if !ok || g != target {
			continue
		}
		pm, _ := pageMetadata(file.Meta)
		if pm["archive_sha256"] != digest {
			continue
		}
		if index := archiveSourceIndex(pm); index >= 1 {
			retained[index] = file
		}
	}
	return retained
}

func archiveSourceIndex(pm map[string]any) int {
	switch n := pm["source_index"].(type) {
	case int:
		return n
	case float64:
		return int(n)
	default:
		return 0
	}
}

// validateArchiveEntries hashes every entry in one streaming pass without
// writing blobs and binds already-attached retained pages to their entries.
func validateArchiveEntries(ctx context.Context, pages []archivePageSource, cleaned []string, rule media.Upload, retained map[int]media.File) error {
	var expanded int64
	for i := range pages {
		decoded, err := readArchiveEntry(ctx, pages[i].entry, io.Discard, min(rule.MaxBytes, archiveExpandedLimit-expanded))
		if err != nil {
			return err
		}
		if err := allows(rule, decoded.typ, decoded.size); err != nil {
			return err
		}
		pages[i].sum, pages[i].size, pages[i].typ = decoded.sum, decoded.size, decoded.typ
		pages[i].name = cleaned[i]
		expanded += decoded.size
		if file, ok := retained[i+1]; ok {
			pm, _ := pageMetadata(file.Meta)
			if sourceDigest(file) != hex.EncodeToString(decoded.sum) || pm["source_entry"] != pages[i].entry.Name {
				return uploadErr(media.CodeConflict, "previous imported archive page changed")
			}
			pages[i].retainedPath, pages[i].retainedBlob = file.Path, file.Blob
		}
	}
	return nil
}

func (m *Manifests) commitArchiveBatch(
	ctx context.Context,
	item Item,
	source media.File,
	admission media.SourceAdmission,
	destination string,
	target int,
	rule media.Upload,
	digest string,
	operation uuid.UUID,
	tempDir string,
	folders [][]string,
	pages []archivePageSource,
	batchStart, batchEnd int,
) error {
	k := item.Kind()
	// Pages are written under their hash before the manifest names them;
	// a page a crash leaves unnamed is an orphan the next GC removes.
	for i := batchStart; i < batchEnd; i++ {
		if pages[i].retainedPath != "" {
			continue
		}
		pages[i].blob = layout.BlobRef(k.Area(""), pages[i].sum)
		if err := m.putArchivePage(ctx, item, pages[i], tempDir); err != nil {
			return err
		}
	}
	_, err := m.EditWith(ctx, item.Ref(), EditOptions{Existing: true, Op: uuidv7.Child(operation, strconv.Itoa(batchStart)).String(), Reserve: k.Unwritten}, func(cur *Manifest) error {
		return applyArchiveBatch(cur, item, source, admission, destination, target, rule, digest, operation, folders, pages, batchStart, batchEnd)
	})
	return err
}

func applyArchiveBatch(
	cur *Manifest,
	item Item,
	source media.File,
	admission media.SourceAdmission,
	destination string,
	target int,
	rule media.Upload,
	digest string,
	operation uuid.UUID,
	folders [][]string,
	pages []archivePageSource,
	batchStart, batchEnd int,
) error {
	k := item.Kind()
	i := cur.Find(source.Path)
	if i < 0 || cur.Files[i].Source() != source.Source() {
		return errArchiveChanged
	}
	if cur.Files[i].Admission == nil || *cur.Files[i].Admission != admission {
		return errArchiveChanged
	}
	archiveUnattached, dir := cur.Files[i].Unattached, cur.Files[i].Dir
	objects := make(map[string]media.Object, batchEnd-batchStart)
	for _, page := range pages[batchStart:batchEnd] {
		if page.retainedPath != "" {
			if old, ok := cur.Get(page.retainedPath); !ok || old.Blob != page.retainedBlob {
				return errArchiveChanged
			}
			continue
		}
		objects[page.blob] = media.Object{Size: page.size, ContentType: page.typ}
	}
	runner := &opRun{k: k, m: cur, ref: item.Ref(), objects: objects, trusted: true}
	within := make(map[string]string, len(folders))
	for _, folder := range folders {
		id, err := runner.folder(operation, dir, folder)
		if err != nil {
			return err
		}
		within[folderKey(folder)] = id
	}
	taken, named, existing := indexBatchTarget(k, cur, target, digest)
	for n, page := range pages[batchStart:batchEnd] {
		idx := batchStart + n
		if old, ok := existing[idx+1]; ok {
			if sourceDigest(old) != hex.EncodeToString(page.sum) {
				return uploadErr(media.CodeConflict, "previous imported archive page changed")
			}
			if old.Unattached && !archiveUnattached {
				if err := runner.apply(-1, media.Op{Op: media.OpAttach, Path: old.Path}); err != nil {
					return err
				}
			}
			continue
		}
		if page.blob == "" {
			return errArchiveChanged
		}
		if err := putArchivePageOp(runner, cur, admission, destination, rule, digest, operation, within[folderKey(page.folder)], idx, page, archiveUnattached, taken, named); err != nil {
			return err
		}
	}
	i = cur.Find(source.Path)
	meta := maps.Clone(cur.Files[i].Meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["archive_pages_total"] = len(pages)
	if batchEnd == len(pages) {
		meta["archive_completed_sha256"] = digest
	}
	cur.Files[i].Meta = meta
	if cur.uploads() > media.MaxUploads {
		return tooManyFiles(media.MaxUploads, "archive exceeds item upload limit")
	}
	return nil
}

func indexBatchTarget(k *RegisteredKind, cur *Manifest, target int, digest string) (taken map[string]bool, named map[string]map[string]bool, existing map[int]media.File) {
	taken = map[string]bool{}
	named = map[string]map[string]bool{}
	existing = map[int]media.File{}
	for _, file := range cur.Files {
		if !file.IsUpload() {
			continue
		}
		g, _, _, _, ok := k.upload(file.Path)
		if !ok || g != target {
			continue
		}
		taken[k.NameOf(file.Path)] = true
		if named[file.Dir] == nil {
			named[file.Dir] = map[string]bool{}
		}
		named[file.Dir][pageDisplayName(k, file)] = true
		pm, _ := pageMetadata(file.Meta)
		if name, ok := pm["name"].(string); ok {
			taken[name] = true
		}
		if pm["archive_sha256"] == digest {
			if idx := archiveSourceIndex(pm); idx > 0 {
				existing[idx] = file
			}
		}
	}
	return taken, named, existing
}

func putArchivePageOp(
	runner *opRun,
	cur *Manifest,
	admission media.SourceAdmission,
	destination string,
	rule media.Upload,
	digest string,
	operation uuid.UUID,
	in string,
	idx int,
	page archivePageSource,
	archiveUnattached bool,
	taken map[string]bool,
	named map[string]map[string]bool,
) error {
	if named[in] == nil {
		named[in] = map[string]bool{}
	}
	name := UniquePageName(strings.TrimSuffix(page.name, path.Ext(page.name)), named[in])
	stem := UniquePageName(name, taken)
	named[in][name], taken[stem] = true, true
	createID := uuidv7.Child(operation, strconv.Itoa(idx)+":"+page.entry.Name).String()
	if rule.Named {
		stem = media.NamedPrefix + createID
		name = stem
	}
	targetPath := strings.TrimSuffix(destination, "{name}") + stem + strings.ToLower(path.Ext(page.name))
	meta := withPageSource(nil, name, page.entry.Name)
	pm, _ := pageMetadata(meta)
	if _, from, to, ok := CanonicalPageName(page.name); ok {
		pm["span"] = map[string]int{"from": from, "to": to}
		delete(pm, "flags")
	}
	if name != CleanName(strings.TrimSuffix(page.name, path.Ext(page.name))) {
		flags, _ := pm["flags"].([]string)
		pm["flags"] = append(flags, "duplicate_source_name")
	}
	pm["archive_sha256"], pm["source_entry"], pm["source_sha256"] = digest, page.entry.Name, hex.EncodeToString(page.sum)
	pm["source_index"], pm["upload_index"] = idx+1, page.uploadIndex
	if page.name != path.Base(page.entry.Name) {
		flags, _ := pm["flags"].([]string)
		pm["flags"] = append(flags, "source_name_cleaned")
	}
	meta["page"] = pm
	appendAt := media.MaxUploads
	if err := runner.apply(-1, media.Op{Op: media.OpPut, Path: targetPath, Blob: page.blob, SourceName: path.Base(page.entry.Name), CreateID: createID, Meta: meta, Index: &appendAt, Unattached: archiveUnattached, Dir: &in}); err != nil {
		return err
	}
	if j := cur.Find(targetPath); j >= 0 {
		adm := admission
		cur.Files[j].Admission = &adm
	}
	return nil
}

func sourceDigest(f media.File) string {
	if sum, ok := layout.BlobDigest(f.Blob); ok {
		return hex.EncodeToString(sum)
	}
	return ""
}

func archiveImageName(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".heic", ".heif", ".tif", ".tiff":
		return true
	}
	return false
}

type decodedArchiveEntry struct {
	typ  string
	size int64
	sum  []byte
}

// readArchiveEntry decompresses entry into sink, at most limit bytes, and
// reports its size, digest and sniffed type.
func readArchiveEntry(ctx context.Context, entry *zip.File, sink io.Writer, limit int64) (decodedArchiveEntry, error) {
	if limit <= 0 {
		return decodedArchiveEntry{}, uploadErr(media.CodeTooLarge, "ZIP exceeds its expanded byte limit")
	}
	rc, err := entry.Open()
	if err != nil {
		var disk *os.PathError
		if errors.As(err, &disk) {
			return decodedArchiveEntry{}, err
		}
		return decodedArchiveEntry{}, uploadErr(media.CodeInvalid, "ZIP entry %s: %v", entry.Name, err)
	}
	defer rc.Close()
	prefix := &prefixWriter{limit: 64 << 10}
	n, sum, err := copyArchiveEntry(ctx, rc, io.MultiWriter(prefix, sink), limit)
	if err != nil {
		return decodedArchiveEntry{}, err
	}
	if n > limit || uint64(n) != entry.UncompressedSize64 {
		return decodedArchiveEntry{}, uploadErr(media.CodeTooLarge, "ZIP entry %s exceeds its size limit", entry.Name)
	}
	return decodedArchiveEntry{typ: archiveContentType(prefix.b), size: n, sum: sum}, nil
}

// putArchivePage extracts one validated page from the ZIP on disk again and
// writes it under its hash: scratch holds at most one page beside the ZIP.
func (m *Manifests) putArchivePage(ctx context.Context, item Item, page archivePageSource, tempDir string) error {
	spool, err := os.CreateTemp(tempDir, "contentkit-archive-page-*")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	again, err := readArchiveEntry(ctx, page.entry, spool, page.size)
	if err != nil {
		return err
	}
	if again.size != page.size || !bytes.Equal(again.sum, page.sum) {
		return fmt.Errorf("media: ZIP entry %s changed on the scratch disk since validation", page.entry.Name)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	physical, err := item.Blob(page.blob)
	if err != nil {
		return err
	}
	// Identical bytes under the same name: a repeated PUT is harmless.
	_, err = m.store.Put(ctx, physical, spool, page.size, media.PutOptions{ContentType: page.typ, ChecksumSHA256: page.sum})
	return err
}

// prefixWriter keeps the first limit bytes written to it.
type prefixWriter struct {
	b     []byte
	limit int
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	if room := w.limit - len(w.b); room > 0 {
		w.b = append(w.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// copyArchiveEntry keeps sink failures separate from malformed compressed
// input. Disk/cancellation errors are retryable infrastructure failures.
func copyArchiveEntry(ctx context.Context, source io.Reader, destination io.Writer, limit int64) (int64, []byte, error) {
	sink := &archiveSink{writer: destination}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(sink, hash), io.LimitReader(archiveContextReader{ctx, source}, limit+1))
	if sink.failure != nil {
		return n, nil, sink.failure
	}
	if err != nil {
		if ctx.Err() != nil {
			return n, nil, ctx.Err()
		}
		var disk *os.PathError
		if errors.As(err, &disk) {
			return n, nil, err
		}
		return n, nil, uploadErr(media.CodeInvalid, "ZIP entry stream: %v", err)
	}
	return n, hash.Sum(nil), nil
}

type archiveSink struct {
	writer  io.Writer
	failure error
}

func (s *archiveSink) Write(p []byte) (int, error) {
	n, err := s.writer.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.failure = err
	}
	return n, err
}

type archiveContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r archiveContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// archiveContentType recognizes the supported raster containers without
// guessing from an extension. Native image processing still validates/decodes
// the actual codec and enforces frame/pixel limits before producing renditions.
func archiveContentType(body []byte) string {
	if len(body) >= 16 && string(body[4:8]) == "ftyp" {
		size := int(binary.BigEndian.Uint32(body[:4]))
		if size >= 16 && size <= len(body) {
			brands := []string{string(body[8:12])}
			for i := 16; i+4 <= size; i += 4 {
				brands = append(brands, string(body[i:i+4]))
			}
			if slices.Contains(brands, "avif") || slices.Contains(brands, "avis") {
				return "image/avif"
			}
			for _, brand := range brands {
				switch brand {
				case "heic", "heix", "hevc", "hevx":
					return "image/heic"
				}
			}
			if slices.Contains(brands, "mif1") || slices.Contains(brands, "msf1") {
				return "image/heif"
			}
		}
	}
	if len(body) >= 4 && (bytes.Equal(body[:4], []byte{'I', 'I', 42, 0}) || bytes.Equal(body[:4], []byte{'M', 'M', 0, 42})) {
		return "image/tiff"
	}
	return http.DetectContentType(body)
}

// archiveFolders sets each page's folder: its archive directory's names,
// cleaned. A traversal or a name that cleans to nothing refuses the
// archive. A ZIP whose images all sit in one folder named as the uploaded
// file is ("My Title.zip" holding "My Title/") is that folder's contents,
// an editor's archive of a folder; any other folder is kept, so a
// downloaded ZIP, named for its content, uploads back to the same tree.
func archiveFolders(pages []archivePageSource, uploaded string) error {
	for i := range pages {
		name := strings.ReplaceAll(pages[i].entry.Name, "\\", "/")
		var folder []string
		for _, segment := range strings.Split(path.Dir(name), "/") {
			switch segment {
			case "", ".":
				continue
			case "..":
				return uploadErr(media.CodeInvalid, "ZIP entry %q leaves its archive", pages[i].entry.Name)
			}
			clean := CleanName(segment)
			if clean == "" || clean == "." {
				return uploadErr(media.CodeInvalid, "ZIP folder %q of %q has no usable name", segment, pages[i].entry.Name)
			}
			folder = append(folder, clean)
		}
		pages[i].folder = folder
	}
	stem := "" // an upload of unknown name keeps its folder
	if uploaded != "" {
		stem = CleanName(strings.TrimSuffix(path.Base(uploaded), path.Ext(uploaded)))
	}
	wrapped := stem != "" && stem != "." && len(pages[0].folder) > 0 && strings.EqualFold(pages[0].folder[0], stem)
	for _, page := range pages {
		wrapped = wrapped && len(page.folder) > 0 && strings.EqualFold(page.folder[0], stem)
	}
	if wrapped {
		for i := range pages {
			pages[i].folder = pages[i].folder[1:]
		}
	}
	return nil
}

// folderKey is a folder's identity: its names, ignoring case, as
// directories' names are unique among their siblings.
func folderKey(folder []string) string { return strings.ToLower(strings.Join(folder, "/")) }

// fitFolders refuses folders that would nest past MaxDirectoryDepth under
// parent or add more directories than a version holds.
func fitFolders(dirs []media.Directory, parent string, folders [][]string) error {
	o := &opRun{m: &Manifest{Directories: slices.Clone(dirs)}}
	base := o.depth(parent)
	added := 0
	for _, folder := range folders {
		if base+len(folder) > media.MaxDirectoryDepth {
			return uploadErr(media.CodeInvalid, "ZIP folder %q nests deeper than %d directories", strings.Join(folder, "/"), media.MaxDirectoryDepth)
		}
		at := parent
		for _, name := range folder {
			child := o.child(at, name)
			if child == "" {
				child = fmt.Sprintf("new:%d", added)
				o.m.Directories = append(o.m.Directories, media.Directory{ID: child, Name: name, Parent: at})
				added++
			}
			at = child
		}
	}
	if len(dirs)+added > media.MaxDirectories {
		return tooManyFiles(media.MaxDirectories, "the ZIP's folders would pass the version's %d directories", media.MaxDirectories)
	}
	return nil
}

// child is parent's subdirectory named name, ignoring case, or "".
func (o *opRun) child(parent, name string) string {
	for _, d := range o.m.Directories {
		if d.Parent == parent && strings.EqualFold(d.Name, name) {
			return d.ID
		}
	}
	return ""
}

// folder is the directory holding an archive folder under parent: each
// level reused by name, else created, with an id the ingest derives so a
// retry finds it.
func (o *opRun) folder(operation uuid.UUID, parent string, folder []string) (string, error) {
	at := parent
	for j, name := range folder {
		child := o.child(at, name)
		if child == "" {
			child = uuidv7.Child(operation, "directory:"+folderKey(folder[:j+1])).String()
			if err := o.apply(-1, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: child, Name: name, Parent: at}}); err != nil {
				return "", err
			}
		}
		at = child
	}
	return at, nil
}
