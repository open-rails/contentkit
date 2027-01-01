package mediastore

import (
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/uuidv7"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
)

// NewName is a fresh Named upload name: "i-{uuid}".
func NewName() string { return media.NamedPrefix + uuidv7.NewString() }

type opRule struct {
	pathOptional bool
	directory    bool
	allowDir     bool
	allowEdit    bool
	allowUnatt   bool
	allowTake    bool
	allowCreate  bool
	allowReplace bool
	check        func(media.Op, func(string, ...any) error) error
}

var opRules = map[string]opRule{
	media.OpPut: {
		allowDir: true, allowEdit: true, allowUnatt: true, allowCreate: true, allowReplace: true,
		check: func(op media.Op, bad func(string, ...any) error) error {
			if !layout.ValidBlobRef(op.Blob) && !layout.ValidStagedName(op.Blob) {
				return bad("blob must be a blob reference or a staged u-{uuid}")
			}
			return nil
		},
	},
	media.OpMove: {
		allowDir: true,
		check: func(op media.Op, bad func(string, ...any) error) error {
			if op.Index == nil {
				return bad("an index is required")
			}
			return nil
		},
	},
	media.OpRename: {
		check: func(op media.Op, bad func(string, ...any) error) error {
			if op.To == "" {
				return bad("to is required")
			}
			return nil
		},
	},
	media.OpCopy: {
		pathOptional: true, allowDir: true, allowEdit: true,
		check: func(op media.Op, bad func(string, ...any) error) error {
			if op.From == nil || op.From.ID == "" || op.From.Path == "" || op.From.Kind != "" {
				return bad("from {id, path} is required; kind is for frame")
			}
			return nil
		},
	},
	media.OpFrame: {
		allowEdit: true,
		check: func(op media.Op, bad func(string, ...any) error) error {
			if (op.T == nil) == !op.Auto || op.T != nil && *op.T < 0 {
				return bad("give t (seconds) or auto")
			}
			if op.From != nil && (op.From.ID == "" || op.From.Path == "") {
				return bad("from {id, path} names the video")
			}
			return nil
		},
	},
	media.OpEdit:       {allowEdit: true},
	media.OpRemove:     {allowTake: true},
	media.OpAttach:     {allowDir: true},
	media.OpMeta:       {pathOptional: true},
	media.OpRegenerate: {pathOptional: true},
	media.OpDirectory:  {pathOptional: true, directory: true},
	media.OpRemoveDirectory: {
		pathOptional: true, directory: true,
		check: func(op media.Op, bad func(string, ...any) error) error {
			if op.Index != nil {
				return bad("remove_directory takes no index")
			}
			return nil
		},
	},
}

func validateOp(op media.Op) error {
	bad := func(format string, a ...any) error {
		return uploadErr(media.CodeInvalid, "%s %q: "+format, append([]any{op.Op, op.Path}, a...)...)
	}
	rule, ok := opRules[op.Op]
	if !ok {
		return uploadErr(media.CodeInvalid, "unknown op %q", op.Op)
	}
	if op.Path == "" && !rule.pathOptional {
		return bad("a path is required")
	}
	if rule.directory != (op.Directory != nil) || rule.directory && (op.Path != "" || !canonicalID(op.Directory.ID)) {
		return bad("directory {id} (a canonical UUID), and no path, is for directory and remove_directory")
	}
	if op.Dir != nil && !rule.allowDir {
		return bad("only put, attach, copy and move take a dir")
	}
	if op.Dir != nil && *op.Dir != "" && !canonicalID(*op.Dir) {
		return bad("dir is a directory id or empty")
	}
	if op.Edit != nil && !rule.allowEdit {
		return bad("only put, edit, copy and frame take an edit")
	}
	if op.Unattached && !rule.allowUnatt {
		return bad("only put takes unattached")
	}
	if op.Takedown && !rule.allowTake {
		return bad("only remove takes takedown")
	}
	if op.CreateID != "" {
		id, err := uuid.Parse(op.CreateID)
		if !rule.allowCreate || err != nil || id == uuid.Nil || id.String() != op.CreateID {
			return bad("create_id requires a put and a canonical nonzero UUID")
		}
	}
	if op.Replace && (!rule.allowReplace || op.CreateID != "") {
		return bad("replace requires a put without create_id")
	}
	if rule.check != nil {
		if err := rule.check(op, bad); err != nil {
			return err
		}
	}
	if limit := metaLimit(op); metaBytes(op.Meta) > limit {
		return uploadErr(media.CodeTooLarge, "%s %q: meta is at most %d bytes of JSON", op.Op, op.Path, limit)
	}
	if err := op.Edit.Check(0, 0); err != nil {
		return bad("%v", err)
	}
	return nil
}

// metaLimit bounds op.Meta: the item's for a meta op, else an upload's.
func metaLimit(op media.Op) int {
	if op.Op == media.OpMeta {
		return media.MaxItemMetaBytes
	}
	return media.MaxMetaBytes
}

// opRun applies commit ops to a manifest of kind k.
type opRun struct {
	renames map[string]string
	removed []string
	k       *RegisteredKind
	m       *Manifest
	ref     contentref.ContentRef
	// objects are the put names, HEAD-checked in the item's folder.
	objects map[string]media.Object
	// copies are each copy op's source upload and outputs (by op index),
	// already copied into the item.
	copies map[int][]media.File
	// frames are the videos frame ops name in other items, by op index.
	frames map[int]media.File
	// exempt is an exempt grant: its takedown of a path already gone is a
	// retry, not an error.
	exempt         bool
	trusted        bool // in-process system commits may update reserved provenance
	admission      func(string, string) (*media.SourceAdmission, error)
	archiveAllowed func(string, string) error // verified source policy, only resolved when admitting a ZIP
	// authorizePath rechecks a collision allocation against host path policy.
	authorizePath func(string) error
}

func (o *opRun) apply(n int, op media.Op) error {
	switch op.Op {
	case media.OpMeta:
		o.m.Meta = maps.Clone(op.Meta)
		return nil
	case media.OpRegenerate:
		return o.regenerate(op)
	case media.OpDirectory:
		return o.directory(op)
	case media.OpRemoveDirectory:
		return o.removeDirectory(op)
	case media.OpPut:
		return o.put(op)
	case media.OpFrame:
		return o.frame(n, op)
	case media.OpCopy:
		src := o.copies[n]
		if op.From.ID == o.ref.ContentID {
			src = copyFiles(o.m, op.From.Path)
		}
		return o.copy(op, src)
	case media.OpEdit:
		return o.applyEdit(op)
	case media.OpMove:
		return o.applyMove(op)
	case media.OpAttach:
		return o.applyAttach(op)
	case media.OpRemove:
		return o.applyRemove(op)
	case media.OpRename:
		return o.applyRename(op)
	}
	return nil
}

func (o *opRun) regenerate(op media.Op) error {
	k, m := o.k, o.m
	if op.Preset != "" && k.private(op.Preset) == nil && k.public(op.Preset) == nil {
		return uploadErr(media.CodeNotFound, "kind %q has no preset %q", k.Name, op.Preset)
	}
	// Retry failures for the current source and edit, including staged uploads
	// awaiting placement and generated frames awaiting their first blob.
	for i, f := range m.Files {
		if !f.IsUpload() || f.Gone || f.Blob == "" && f.Staged == "" && f.Frame == nil || f.Fail() == nil {
			continue
		}
		presets := k.Presets(f.Path, false)
		if op.Preset != "" && !slices.Contains(presets, op.Preset) {
			continue
		}
		f.Failed, f.Pending = nil, presets
		m.Files[i] = f
	}
	return nil
}

// existingUpload locates op.Path as an upload; when allowMissing is true,
// returns (-1, false, nil) if already absent.
func (o *opRun) existingUpload(op media.Op, allowMissing bool) (int, bool, error) {
	i := o.m.Find(op.Path)
	if i < 0 && allowMissing {
		return -1, false, nil
	}
	if i < 0 || !o.m.Files[i].IsUpload() {
		return -1, false, uploadErr(media.CodeNotFound, "no upload %q", op.Path)
	}
	return i, true, nil
}

func (o *opRun) applyEdit(op media.Op) error {
	i, _, err := o.existingUpload(op, false)
	if err != nil {
		return err
	}
	f := o.m.Files[i]
	e, err := resolveImageEdit(o.k, f, op.Edit)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(e, f.Edit) {
		return nil
	}
	f.Edit = e
	f.Pending = o.k.Presets(f.Path, false)
	o.m.Files[i] = f
	o.m.index = nil
	return nil
}

func (o *opRun) applyMove(op media.Op) error {
	i, _, err := o.existingUpload(op, false)
	if err != nil {
		return err
	}
	f := o.m.Files[i]
	g, _, _, _, _ := o.k.upload(f.Path)
	o.m.Files = slices.Delete(o.m.Files, i, i+1)
	if op.Dir != nil {
		if err := o.fileIn(&f, *op.Dir); err != nil {
			return err
		}
		o.freeName(&f)
	}
	o.insert(g, f, op.Index, !f.Unattached)
	o.m.index = nil
	return nil
}

func (o *opRun) applyAttach(op media.Op) error {
	i, _, err := o.existingUpload(op, false)
	if err != nil {
		return err
	}
	f := o.m.Files[i]
	if !f.Unattached {
		return nil // attached already: a retry
	}
	if o.k.ArchiveDestination(f.Path) != "" {
		if err := o.attachArchiveBatch(f); err != nil {
			return err
		}
		i = o.m.Find(f.Path)
	}
	f.Unattached = false
	if len(op.Meta) > 0 {
		f.Meta = maps.Clone(f.Meta)
		if f.Meta == nil {
			f.Meta = map[string]any{}
		}
		maps.Copy(f.Meta, op.Meta)
		if metaBytes(f.Meta) > media.MaxMetaBytes {
			return uploadErr(media.CodeTooLarge, "attach %q: meta is at most %d bytes of JSON", f.Path, media.MaxMetaBytes)
		}
	}
	g, _, _, _, _ := o.k.upload(f.Path)
	o.m.Files = slices.Delete(o.m.Files, i, i+1)
	if op.Dir != nil {
		if err := o.fileIn(&f, *op.Dir); err != nil {
			return err
		}
		o.freeName(&f)
	}
	o.insert(g, f, op.Index, true)
	o.m.index = nil
	return nil
}

func (o *opRun) applyRemove(op media.Op) error {
	publicRemoval := op.Takedown && o.exempt || len(o.k.PublicFor(op.Path)) > 0
	i, found, err := o.existingUpload(op, publicRemoval)
	if err != nil || !found {
		return err
	}
	f := o.m.Files[i]
	if op.Meta[media.MetaAutoCover] == true && f.Meta[media.MetaAutoCover] != true {
		return uploadErr(media.CodeConflict, "an editor owns cover %q", f.Path)
	}
	gone := append([]string{f.Path}, o.cancelledArchivePages(f)...)
	if op.Takedown {
		// The frames grabbed from it show it too.
		stem, _ := splitExt(f.Path)
		for _, x := range o.m.Files {
			if g, _, _, _, ok := o.k.upload(x.Path); ok && x.IsUpload() && x.Frame != nil && x.Frame.From == nil && o.k.Uploads[g].Frames == stem {
				gone = append(gone, x.Path)
			}
		}
	}
	o.dropUploads(gone)
	return nil
}

func (o *opRun) applyRename(op media.Op) error {
	i, _, err := o.existingUpload(op, false)
	if err != nil {
		return err
	}
	return o.rename(o.m.Files[i], op.To)
}

func (o *opRun) dropUploads(paths []string) {
	if len(paths) == 0 {
		return
	}
	o.removed = append(o.removed, paths...)
	o.m.Files = slices.DeleteFunc(o.m.Files, func(file media.File) bool {
		return slices.Contains(paths, file.Path) || !file.IsUpload() && slices.Contains(paths, file.From)
	})
	o.m.index = nil
}

// resolveImageEdit validates and fits edit against upload f's kind bounds.
func resolveImageEdit(k *RegisteredKind, f media.File, edit *media.Edit) (*media.Edit, error) {
	if !isImageType(f.Type) {
		return nil, uploadErr(media.CodeInvalid, "upload %q: only images take an edit", f.Path)
	}
	e, err := fitEdit(k.EditBounds(f.Path), edit, f.W, f.H)
	if err != nil {
		return nil, editErr(err, "upload %q: %v", f.Path)
	}
	return e, nil
}

// validateUploadTarget matches targetPath against kind k's upload rules and
// verifies Named constraints, content type, and size bounds.
func validateUploadTarget(k *RegisteredKind, targetPath, contentType string, size int64, missingMsg func(string) error) (g int, stem, ext string, err error) {
	var name string
	var ok bool
	g, stem, name, ext, ok = k.upload(targetPath)
	if !ok {
		return 0, "", "", missingMsg(targetPath)
	}
	u := k.Uploads[g]
	if u.Named && !media.ValidNamed(name) {
		return 0, "", "", uploadErr(media.CodeInvalid, "upload %q: the server names %s uploads (presign)", targetPath, u.Path)
	}
	if err := allows(u, contentType, size); err != nil {
		return 0, "", "", err
	}
	return g, stem, ext, nil
}

// resolvePutPath resolves collision-safe path, directory, source name and
// page-naming flags for a put op.
func (o *opRun) resolvePutPath(op *media.Op) (dir, wanted, source string, collision, elsewhere bool, err error) {
	k, m := o.k, o.m
	requested := op.Path
	source = cmpOr(op.SourceName, requested)
	wanted = k.NameOf(op.Path)
	if op.Dir != nil {
		dir = *op.Dir
	}
	if k.IsPageUpload(media.File{Path: op.Path}) {
		found := false
		if op.CreateID != "" {
			for _, f := range m.Files {
				if k.IsPageUpload(f) && f.CreateID == op.CreateID {
					op.Path, found = f.Path, true
					break
				}
			}
		}
		if !found && op.Dir != nil {
			if i := o.named(dir, wanted); i >= 0 {
				op.Path, found = m.Files[i].Path, true
				if _, ext := splitExt(requested); ext != "" {
					stem, _ := splitExt(op.Path)
					op.Path = stem + "." + ext
				}
			}
		}
		stem, _ := splitExt(op.Path)
		if i := o.stem(stem); i >= 0 && !found && op.Dir != nil && m.Files[i].Dir != dir && !op.Replace {
			elsewhere = true // another directory's page has this path
		} else if i >= 0 {
			old := m.Files[i]
			if op.SourceName == "" && (op.CreateID == "" || op.CreateID == old.CreateID) {
				source = sourceName(old.Meta, old.Path)
			}
			collision = !op.Replace && (sourceName(old.Meta, old.Path) != sourceName(nil, source) ||
				op.CreateID != "" && op.CreateID != old.CreateID)
		} else {
			collision = pageNameUsed(k, m, dir, wanted)
		}
		if collision || elsewhere {
			op.Path = nextPagePath(k, m, op.Path)
		}
	}
	if op.Path != requested && o.authorizePath != nil {
		if err := o.authorizePath(op.Path); err != nil {
			return "", "", "", false, false, err
		}
	}
	return dir, wanted, source, collision, elsewhere, nil
}

// mergePutMeta builds upload f's final metadata in a single clone pass,
// merging prior upload state, page provenance, and source_name.
func (o *opRun) mergePutMeta(f *media.File, op media.Op, i int, wanted, source string, collision, elsewhere bool) error {
	k, m := o.k, o.m
	base := f.Meta
	if i >= 0 {
		old := m.Files[i]
		if old.Source() == f.Source() {
			f.W, f.H, f.Dur, f.Range = old.W, old.H, old.Dur, old.Range
		}
		if base == nil {
			base = old.Meta
		}
		if !o.trusted {
			base = preservePageMeta(base, old.Meta)
		}
		if o.trusted && op.CreateID == "" && old.Source() == f.Source() {
			f.CreateID = old.CreateID
		}
		f.Unattached = old.Unattached && op.Unattached
	}
	meta := maps.Clone(base)
	if meta == nil {
		meta = map[string]any{}
	}
	if i >= 0 {
		old := m.Files[i]
		if old.Source() != f.Source() {
			for _, key := range archiveStateKeys {
				delete(meta, key)
			}
		} else if k.ArchiveDestination(f.Path) != "" {
			for _, key := range archiveStateKeys {
				if value, ok := old.Meta[key]; ok {
					meta[key] = value
				}
			}
		}
	}
	if k.IsPageUpload(*f) {
		named := k.NameOf(f.Path)
		if elsewhere {
			named = wanted // its name in its directory; only its path differs
		}
		meta = withPageSource(meta, named, source)
		if collision {
			meta = pageCollisionMeta(meta, k.NameOf(f.Path))
		}
	}
	// Keep the supplied source basename for every upload, including ZIP,
	// audio and video. The virtual path is cleaned independently and physical
	// object names never use this metadata. A rename retains this value.
	if op.SourceName != "" || meta["source_name"] == nil {
		meta["source_name"] = path.Base(strings.ReplaceAll(source, "\\", "/"))
	}
	delete(meta, media.MetaAutoCover)
	if metaBytes(meta) > media.MaxMetaBytes {
		return uploadErr(media.CodeTooLarge, "page source metadata exceeds %d bytes", media.MaxMetaBytes)
	}
	f.Meta = meta
	return nil
}

// put adds or replaces an upload.
func (o *opRun) put(op media.Op) error {
	k, m := o.k, o.m
	dir, wanted, source, collision, elsewhere, err := o.resolvePutPath(&op)
	if err != nil {
		return err
	}
	obj, ok := o.objects[op.Blob]
	if !ok {
		return uploadErr(media.CodeNotUploaded, "%s has not been uploaded", op.Blob)
	}
	g, stem, ext, err := validateUploadTarget(k, op.Path, obj.ContentType, obj.Size, func(p string) error {
		return uploadErr(media.CodeNotFound, "kind %q has no upload path %q", k.Name, p)
	})
	if err != nil {
		return err
	}
	if ext == "" {
		ext = typeExt(obj.ContentType)
	}
	f := media.File{Path: stem + "." + ext, Type: obj.ContentType, Size: obj.Size, Meta: op.Meta, Unattached: op.Unattached, CreateID: op.CreateID}
	if layout.ValidStagedName(op.Blob) {
		f.Staged = op.Blob
	} else if area, _, _ := layout.SplitBlobRef(op.Blob); area != k.Area("") {
		return uploadErr(media.CodeInvalid, "upload %q: the blob is in %s/, the path's files in %s/", op.Path, area, k.Area(""))
	} else {
		f.Blob = op.Blob
	}
	i := o.stem(stem)
	if i >= 0 && op.Dir == nil {
		dir = m.Files[i].Dir
	}
	if err := o.fileIn(&f, dir); err != nil {
		return err
	}
	if err := o.mergePutMeta(&f, op, i, wanted, source, collision, elsewhere); err != nil {
		return err
	}
	if op.Edit != nil {
		e, err := resolveImageEdit(k, f, op.Edit)
		if err != nil {
			return err
		}
		f.Edit = e
	}
	if err := o.admitSource(&f, i); err != nil {
		return err
	}
	var cancelled []string
	if i >= 0 {
		if m.Files[i].Source() != f.Source() {
			cancelled = o.cancelledArchivePages(m.Files[i])
		}
		old := stripPending(m.Files[i])
		old.CreateID = f.CreateID
		if reflect.DeepEqual(old, f) {
			m.Files[i].CreateID = f.CreateID
			return nil // unchanged source and edit
		}
	}
	if i >= 0 && m.Files[i].Dir != f.Dir {
		o.freeName(&f) // an explicit replace moved it to another directory
	}
	f.Pending = k.Presets(f.Path, false)
	if err := o.place(g, i, f, op.Index); err != nil {
		return err
	}
	o.dropUploads(cancelled)
	if !f.Unattached && k.ArchiveDestination(f.Path) != "" {
		return o.attachArchiveBatch(f)
	}
	return nil
}

// fitEdit checks e against the upload's bounds and stores what the editor
// chose: a crop fitted to the aspect, or no crop (the producer centres one).
func fitEdit(bounds media.Image, e *media.Edit, w, h int) (*media.Edit, error) {
	e = e.Normalize()
	if e == nil {
		return nil, nil
	}
	fitted, err := bounds.Resolve(e, w, h)
	if err != nil || e.Crop != nil {
		return fitted, err
	}
	return e, nil
}

func stripPending(f media.File) media.File {
	f.Pending, f.Failed = nil, nil
	return f
}

// place puts upload f in group g: replacing file i (renaming its outputs'
// From when the extension changed), or inserted at index. A video it
// replaces has its frames grabbed again.
func (o *opRun) place(g, i int, f media.File, index *int) error {
	if u := o.k.Uploads[g]; i < 0 && u.Max > 0 && o.count(g) >= u.Max {
		return tooManyFiles(u.Max, "kind %q allows at most %d uploads at %s", o.k.Name, u.Max, u.Path)
	}
	m := o.m
	if i < 0 {
		o.insert(g, f, index, !f.Unattached)
		m.index = nil
		return nil
	}
	old := m.Files[i]
	m.Files[i] = f
	for j := range m.Files {
		if x := &m.Files[j]; !x.IsUpload() && x.From == old.Path {
			x.From = f.Path
		}
	}
	m.index = nil
	if old.Source() != f.Source() {
		o.regrab(old.Path)
	}
	return nil
}

// regrab resets the frames grabbed from the video upload at path.
func (o *opRun) regrab(path string) {
	k, m := o.k, o.m
	g, _, _, _, ok := k.upload(path)
	if !ok {
		return
	}
	for j := range m.Files {
		f := &m.Files[j]
		if !f.IsUpload() || f.Frame == nil || f.Frame.From != nil {
			continue
		}
		if u, _, _, _, ok := k.upload(f.Path); ok && k.Uploads[u].Frames == k.Uploads[g].Path {
			f.Blob, f.W, f.H, f.Size, f.Failed = "", 0, 0, 0, nil
			f.Frame = &media.Frame{T: f.Frame.T, Auto: f.Frame.Auto}
			f.Pending = k.Presets(f.Path, false)
		}
	}
}

// frame sets an upload declaring Upload.Frames to a frame grab of that
// video, or of the video op.From names.
func (o *opRun) frame(n int, op media.Op) error {
	k, m := o.k, o.m
	g, stem, _, _, ok := k.upload(op.Path)
	if !ok || k.Uploads[g].Frames == "" {
		return uploadErr(media.CodeInvalid, "upload %q takes no frames", op.Path)
	}
	if op.From != nil {
		v, ok := o.frames[n]
		if !ok { // this item's, read under its lock
			v, ok = uploadAt(m, op.From.Path)
			if err := frameVideo(v, ok, op); err != nil {
				return err
			}
		}
		from := &media.CopyFrom{Kind: cmpOr(op.From.Kind, k.Name), ID: op.From.ID, Path: v.Path}
		return o.placeFrame(g, stem, op, &media.Frame{Auto: op.Auto, From: from})
	}
	video := -1
	for j, f := range m.Files {
		if s, _ := splitExt(f.Path); f.IsUpload() && s == k.Uploads[g].Frames {
			video = j
		}
	}
	if video < 0 {
		return uploadErr(media.CodeNotFound, "no video at %s to grab a frame from", k.Uploads[g].Frames)
	}
	if m.Files[video].Unattached {
		return uploadErr(media.CodeConflict, "the video at %s is unattached: attach it first", k.Uploads[g].Frames)
	}
	if v := m.Files[video]; op.T != nil && v.Dur > 0 && *op.T > v.Dur {
		return uploadErr(media.CodeInvalid, "frame at %gs is past the video's %gs", *op.T, v.Dur)
	}
	return o.placeFrame(g, stem, op, &media.Frame{Auto: op.Auto})
}

func (o *opRun) placeFrame(g int, stem string, op media.Op, frame *media.Frame) error {
	f := media.File{Path: stem + ".png", Type: "image/png", Frame: frame, Edit: op.Edit.Normalize()}
	if op.T != nil {
		f.Frame.T = *op.T
	}
	i := o.stem(stem)
	if i >= 0 {
		f.Meta, f.Unattached = o.m.Files[i].Meta, o.m.Files[i].Unattached
	}
	f.Pending = o.k.Presets(f.Path, false)
	return o.place(g, i, f, nil)
}

// uploadAt is the upload at path, or whose path's stem is path.
func uploadAt(m *Manifest, path string) (media.File, bool) {
	if f, ok := m.Get(path); ok {
		return f, ok
	}
	for _, f := range m.Files {
		if s, _ := splitExt(f.Path); f.IsUpload() && s == path {
			return f, true
		}
	}
	return media.File{}, false
}

// frameVideo checks the video upload v (found: ok) a frame op's From names.
func frameVideo(v media.File, ok bool, op media.Op) error {
	if !ok || !v.IsUpload() || !isVideoType(v.Type) || v.Gone || v.Fail() != nil {
		return uploadErr(media.CodeNotFound, "no video upload %q in item %s", op.From.Path, op.From.ID)
	}
	if v.Unattached {
		return uploadErr(media.CodeConflict, "the video %q is unattached: attach it first", v.Path)
	}
	if v.Blob == "" {
		return uploadErr(media.CodeConflict, "video %q is still being placed; retry", v.Path)
	}
	if op.T != nil && v.Dur > 0 && *op.T > v.Dur {
		return uploadErr(media.CodeInvalid, "frame at %gs is past the video's %gs", *op.T, v.Dur)
	}
	return nil
}

// copyFiles snapshots an upload and its derived files before an edit moves them.
func copyFiles(m *Manifest, path string) []media.File {
	f, ok := m.Get(path)
	if !ok || !f.IsUpload() || f.Blob == "" {
		return nil
	}
	files := []media.File{f}
	for _, out := range m.Files {
		if !out.IsUpload() && out.From == f.Path {
			files = append(files, out)
		}
	}
	return files
}

// copy preserves current outputs within an upload group; a different group
// derives its own outputs from the copied original.
func (o *opRun) copy(op media.Op, src []media.File) error {
	k, m := o.k, o.m
	if len(src) == 0 {
		return uploadErr(media.CodeNotFound, "no upload %q in item %s", op.From.Path, op.From.ID)
	}
	f := src[0]
	f.Admission = nil // copied ZIPs must be admitted by their destination owner
	if op.Meta != nil {
		f.Meta = maps.Clone(op.Meta)
	} else if f.Meta[media.MetaAutoCover] != nil {
		f.Meta = maps.Clone(f.Meta)
		delete(f.Meta, media.MetaAutoCover)
	}
	to := cmpOr(op.To, f.Path)
	dir := "" // a page copied within the item stays in its directory unless dir moves it
	if op.Dir != nil {
		dir = *op.Dir
	} else if op.From.ID == o.ref.ContentID && k.IsPageUpload(media.File{Path: to}) {
		dir = f.Dir
	}
	if k.IsPageUpload(media.File{Path: to}) {
		stem, _ := splitExt(to)
		if o.stem(stem) >= 0 || pageNameUsed(k, m, dir, k.NameOf(to)) {
			to = nextPagePath(k, m, to)
		}
	}
	if to != cmpOr(op.To, src[0].Path) && o.authorizePath != nil {
		if err := o.authorizePath(to); err != nil {
			return err
		}
	}
	g, stem, ext, err := validateUploadTarget(k, to, f.Type, f.Size, func(p string) error {
		return uploadErr(media.CodeInvalid, "copy to %q: not an upload path", p)
	})
	if err != nil {
		return err
	}
	if ext == "" {
		_, ext = splitExt(f.Path)
	}
	from := f.Path
	f.Path, f.Unattached, f.CreateID = stem+"."+ext, false, ""
	if err := o.fileIn(&f, dir); err != nil {
		return err
	}
	if k.IsPageUpload(f) || f.Meta["page"] != nil {
		// A copied page is a new source entry, not the old page's manual
		// choice or logical identity. Its bytes remain traceable by digest.
		f.Meta = maps.Clone(f.Meta)
		original := sourceName(f.Meta, from)
		delete(f.Meta, "page")
		f.Meta = withPageSource(f.Meta, k.NameOf(f.Path), original)
	}
	f.Meta = clearArchiveState(f.Meta)
	if err := o.admitSource(&f, -1); err != nil {
		return err
	}
	if metaBytes(f.Meta) > media.MaxMetaBytes {
		return uploadErr(media.CodeTooLarge, "page source metadata exceeds %d bytes", media.MaxMetaBytes)
	}
	group, _, _, _, _ := k.upload(from)
	// Two pages can belong to different chapters after an order edit. Their
	// derived allocations must therefore move independently. Same-item copies
	// retain the internal original and render fresh outputs for the new path.
	if k.Versions && op.From.ID == o.ref.ContentID {
		if f.Gone {
			return uploadErr(media.CodeNotFound, "upload %q: original is no longer available", from)
		}
		f.Pending, f.Failed, f.Editor = k.Presets(f.Path, false), nil, nil
		src = src[:1]
	}
	if g != group || op.Edit != nil {
		if f.Gone {
			return uploadErr(media.CodeNotFound, "upload %q: original is no longer available", from)
		}
		f.Edit, f.Frame, f.Failed = nil, nil, nil
		if op.Edit != nil {
			e, err := resolveImageEdit(k, f, op.Edit)
			if err != nil {
				return err
			}
			f.Edit = e
		}
		f.Pending = k.Presets(f.Path, false)
		src = src[:1]
	}
	i := o.stem(stem)
	var cancelled []string
	if i >= 0 && m.Files[i].Source() != f.Source() {
		cancelled = o.cancelledArchivePages(m.Files[i])
	}
	if i >= 0 && op.Meta[media.MetaAutoCover] == true && m.Files[i].Meta[media.MetaAutoCover] != true {
		return uploadErr(media.CodeConflict, "an editor owns cover %q", m.Files[i].Path)
	}
	// Private outputs come along current; public ones render here.
	for _, p := range k.PublicFor(f.Path) {
		if !slices.Contains(f.Pending, p.Name) {
			f.Pending = append(slices.Clone(f.Pending), p.Name)
		}
	}
	if i >= 0 {
		old := m.Files[i].Path
		m.Files = slices.DeleteFunc(m.Files, func(x media.File) bool { return !x.IsUpload() && x.From == old })
		i = o.stem(stem)
	}
	if err := o.place(g, i, f, nil); err != nil {
		return err
	}
	o.dropUploads(cancelled)
	for _, out := range src[1:] {
		out.From = f.Path
		if p := k.private(out.Preset); p != nil {
			out.Path = rebase(out.Path, k.OutputPath(p, from), k.OutputPath(p, f.Path))
		}
		if m.Find(out.Path) >= 0 {
			return uploadErr(media.CodeConflict, "copy: output %q exists", out.Path)
		}
		m.Files = append(m.Files, out)
		m.index = nil
	}
	return nil
}

// rename renames upload f and re-paths its outputs.
func (o *opRun) rename(f media.File, to string) error {
	k := o.k
	g, stem, _, ext, ok := k.upload(to)
	if gf, _, _, _, _ := k.upload(f.Path); !ok || g != gf {
		return uploadErr(media.CodeInvalid, "rename %q to %q: not a path of the same upload", f.Path, to)
	}
	if ext == "" {
		_, ext = splitExt(f.Path)
	}
	to = stem + "." + ext
	if to == f.Path {
		return nil
	}
	if err := o.checkRenameConflict(f, g, stem, to); err != nil {
		return err
	}
	o.recordRename(f.Path, to)
	o.rewriteRenamedFiles(f.Path, to)
	return nil
}

func (o *opRun) checkRenameConflict(f media.File, g int, stem, to string) error {
	if o.stem(stem) >= 0 {
		return uploadErr(media.CodeConflict, "upload %q exists", to)
	}
	if o.k.Uploads[g].Named {
		return uploadErr(media.CodeInvalid, "named uploads keep their name")
	}
	if !o.k.IsPageUpload(f) {
		return nil
	}
	name := o.k.NameOf(to)
	for _, other := range o.m.Files {
		if other.Path == f.Path || !o.k.IsPageUpload(other) {
			continue
		}
		if strings.EqualFold(o.k.NameOf(other.Path), name) {
			return uploadErr(media.CodeConflict, "upload %q exists", to)
		}
		if other.Dir != f.Dir {
			continue // names are unique within a directory
		}
		page, err := pageMetadata(other.Meta)
		if err != nil {
			continue
		}
		if prior, ok := page["name"].(string); ok && strings.EqualFold(prior, name) {
			return uploadErr(media.CodeConflict, "upload %q exists", to)
		}
	}
	return nil
}

func (o *opRun) recordRename(oldPath, to string) {
	if o.renames == nil {
		o.renames = map[string]string{}
		for _, file := range o.m.Files {
			if file.IsUpload() {
				o.renames[file.Path] = file.Path
			}
		}
	}
	for before, after := range o.renames {
		if after == oldPath {
			o.renames[before] = to
		}
	}
}

func (o *opRun) rewriteRenamedFiles(oldPath, to string) {
	k, m := o.k, o.m
	for j := range m.Files {
		x := &m.Files[j]
		switch {
		case x.Path == oldPath:
			x.Path = to
			if !k.IsPageUpload(*x) {
				continue
			}
			page, err := pageMetadata(x.Meta)
			if err != nil {
				continue
			}
			page["name"] = k.NameOf(to)
			x.Meta = maps.Clone(x.Meta)
			if x.Meta == nil {
				x.Meta = map[string]any{}
			}
			x.Meta["page"] = page
		case !x.IsUpload() && x.From == oldPath:
			x.From = to
			if p := k.private(x.Preset); p != nil {
				x.Path = rebase(x.Path, k.OutputPath(p, oldPath), k.OutputPath(p, to))
			}
		case x.IsUpload() && x.Meta[media.MetaFor] == oldPath:
			x.Meta = maps.Clone(x.Meta)
			x.Meta[media.MetaFor] = to
		}
	}
	m.index = nil
}

// rebase moves p from template output old to new: a file renamed, or a
// path under a directory output moved.
func rebase(p, old, new string) string {
	if strings.HasSuffix(old, "/") {
		if rest, ok := strings.CutPrefix(p, old); ok {
			return new + rest
		}
		return p
	}
	if p == old {
		return new
	}
	return p
}

// created checks a create-only put against the current manifest. A retry
// preserves later changes unless a failed upload supplies a new source.
func (o *opRun) created(op media.Op) (bool, error) {
	if op.CreateID == "" {
		return false, nil
	}
	if o.k.IsPageUpload(media.File{Path: op.Path}) {
		for _, f := range o.m.Files {
			if o.k.IsPageUpload(f) && f.CreateID == op.CreateID {
				return f.Fail() == nil || f.Source() == op.Blob, nil
			}
		}
		return false, nil // a new create may receive a collision-safe path
	}
	stem, _ := splitExt(op.Path)
	i := o.stem(stem)
	if i < 0 {
		return false, nil
	}
	f := o.m.Files[i]
	if f.CreateID != op.CreateID {
		return false, uploadErr(media.CodeConflict, "upload %q already exists", op.Path)
	}
	return f.Fail() == nil || f.Source() == op.Blob, nil
}

// stem finds the upload whose path has stem, or -1.
func (o *opRun) stem(stem string) int {
	for i, f := range o.m.Files {
		if s, _ := splitExt(f.Path); f.IsUpload() && s == stem {
			return i
		}
	}
	return -1
}

// count is the uploads of group g.
func (o *opRun) count(g int) int {
	n := 0
	for _, f := range o.m.Files {
		if u, _, _, _, ok := o.k.upload(f.Path); f.IsUpload() && ok && u == g {
			n++
		}
	}
	return n
}

// insert puts upload f among group g's attached uploads (or its unattached
// ones): at index when given, else right after the last one whose name sorts
// naturally before f's, first when none does. In name order that is f's
// sorted place; an upload moved out of name order keeps its place and does
// not draw f to it.
func (o *opRun) insert(g int, f media.File, index *int, attached bool) {
	m := o.m
	var group, members []int
	for i, x := range m.Files {
		if u, _, _, _, ok := o.k.upload(x.Path); x.IsUpload() && ok && u == g && x.Unattached != attached {
			group = append(group, i)
			if x.Dir == f.Dir {
				members = append(members, i)
			}
		}
	}
	at := len(m.Files)
	if len(group) > 0 {
		at = group[len(group)-1] + 1
	}
	if len(members) == 0 && len(m.Directories) > 0 {
		// The first of its directory: before the uploads of directories
		// that read after it.
		rank := DirectoryRanks(m.Directories)
		for _, i := range group {
			if rank[m.Files[i].Dir] > rank[f.Dir] {
				at = i
				break
			}
		}
	} else if len(members) > 0 {
		at = members[len(members)-1] + 1
	}
	name, _ := splitExt(path.Base(f.Path))
	switch {
	case len(members) == 0:
	case index != nil:
		if n := max(*index, 0); n < len(members) {
			at = members[n]
		}
	case len(members) > 0:
		at = members[0]
		for _, i := range members {
			if before, _ := splitExt(path.Base(m.Files[i].Path)); natLess(before, name) {
				at = i + 1
			}
		}
	}
	m.Files = slices.Insert(m.Files, at, f)
	m.index = nil
}

// allows checks a file against its Upload's types and size cap.
func allows(u media.Upload, contentType string, size int64) error {
	if !slices.Contains(u.Types, contentType) {
		return &media.UploadError{Code: media.CodeType, Message: fmt.Sprintf("%s files are not allowed at %s; allowed: %s", contentType, u.Path, strings.Join(u.Types, ", ")),
			Details: &media.ErrorDetails{Type: contentType, Allowed: u.Types}}
	}
	if size <= 0 || size > u.MaxBytes {
		return &media.UploadError{Code: media.CodeTooLarge, Message: fmt.Sprintf("%s files at %s may be at most %d bytes; this one is %d", contentType, u.Path, u.MaxBytes, size),
			Details: &media.ErrorDetails{Type: contentType, Size: size, MaxBytes: u.MaxBytes}}
	}
	return nil
}
