package mediastore

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	media "github.com/open-rails/contentkit/media"
)

// validDirectories checks a manifest's tree: canonical ids, each directory
// after its parent and at most MaxDirectoryDepth deep, clean names unique
// among siblings ignoring case.
func validDirectories(dirs []media.Directory) error {
	if len(dirs) > media.MaxDirectories {
		return fmt.Errorf("media: more than %d directories", media.MaxDirectories)
	}
	depth := map[string]int{"": 0}
	names := map[string][]string{}
	for _, d := range dirs {
		if _, repeated := depth[d.ID]; repeated || !canonicalID(d.ID) {
			return fmt.Errorf("media: directory %q: invalid or repeated id", d.ID)
		}
		parent, ok := depth[d.Parent]
		switch {
		case !ok:
			return fmt.Errorf("media: directory %q: parent %q does not precede it", d.ID, d.Parent)
		case parent >= media.MaxDirectoryDepth:
			return fmt.Errorf("media: directory %q: deeper than %d", d.ID, media.MaxDirectoryDepth)
		case !validDirectoryName(d.Name):
			return fmt.Errorf("media: directory %q: invalid name %q", d.ID, d.Name)
		case slices.ContainsFunc(names[d.Parent], func(n string) bool { return strings.EqualFold(n, d.Name) }):
			return fmt.Errorf("media: directory %q: a sibling is named %q", d.ID, d.Name)
		}
		names[d.Parent] = append(names[d.Parent], d.Name)
		depth[d.ID] = parent + 1
	}
	return nil
}

func canonicalID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

func validDirectoryName(name string) bool {
	return name != "" && name != "." && CleanName(name) == name
}

// preorder lists dirs as the tree reads: each directory, then its
// subdirectories, siblings in their order.
func preorder(dirs []media.Directory) []media.Directory {
	children := map[string][]media.Directory{}
	for _, d := range dirs {
		children[d.Parent] = append(children[d.Parent], d)
	}
	out := make([]media.Directory, 0, len(dirs))
	var walk func(string)
	walk = func(id string) {
		for _, d := range children[id] {
			out = append(out, d)
			walk(d.ID)
		}
	}
	walk("")
	return out
}

// DirectoryRanks are each directory's place in reading order, the top
// level 0: a directory's own pages read before its subdirectories'.
func DirectoryRanks(dirs []media.Directory) map[string]int {
	rank := make(map[string]int, len(dirs)+1)
	rank[""] = 0
	for i, d := range preorder(dirs) {
		rank[d.ID] = i + 1
	}
	return rank
}

// DirectoryPath is directory id's path of names from the top level ("" for
// the top level).
func DirectoryPath(dirs []media.Directory, id string) string {
	var names []string
	for id != "" {
		i := slices.IndexFunc(dirs, func(d media.Directory) bool { return d.ID == id })
		if i < 0 {
			break
		}
		names = append(names, dirs[i].Name)
		id = dirs[i].Parent
	}
	slices.Reverse(names)
	return strings.Join(names, "/")
}

// Filed reports an upload a directory may hold: a page or a ZIP of pages.
func (k *RegisteredKind) Filed(f media.File) bool {
	return k.IsPageUpload(f) || f.IsUpload() && k.ArchiveDestination(f.Path) != ""
}

func (o *opRun) directoryIndex(id string) int {
	return slices.IndexFunc(o.m.Directories, func(d media.Directory) bool { return d.ID == id })
}

// depth is how deep id is: 0 for the top level, 1 for its directories.
func (o *opRun) depth(id string) int {
	n := 0
	for id != "" {
		i := o.directoryIndex(id)
		if i < 0 {
			break
		}
		n++
		id = o.m.Directories[i].Parent
	}
	return n
}

// within reports id inside (or being) ancestor.
func (o *opRun) within(id, ancestor string) bool {
	for id != "" {
		if id == ancestor {
			return true
		}
		i := o.directoryIndex(id)
		if i < 0 {
			return false
		}
		id = o.m.Directories[i].Parent
	}
	return false
}

// height is the levels id and its subdirectories span: 1 for a leaf.
func (o *opRun) height(id string) int {
	h := 1
	for _, d := range o.m.Directories {
		if d.Parent == id {
			h = max(h, 1+o.height(d.ID))
		}
	}
	return h
}

// directory creates or changes op.Directory: its name, its parent and,
// with Index, its place among its siblings (a new one goes last, one moved
// to another parent last there, one staying keeps its place).
func (o *opRun) directory(op media.Op) error {
	k, m := o.k, o.m
	if k.Publish == nil || k.Publish.Pages == "" {
		return uploadErr(media.CodeInvalid, "kind %q has no pages to put in directories", k.Name)
	}
	d := *op.Directory
	d.Name = CleanName(d.Name)
	if !validDirectoryName(d.Name) {
		return uploadErr(media.CodeInvalid, "directory %s: a name is required", d.ID)
	}
	at := o.directoryIndex(d.ID)
	if at < 0 && len(m.Directories) >= media.MaxDirectories {
		return tooManyFiles(media.MaxDirectories, "a version holds at most %d directories", media.MaxDirectories)
	}
	if d.Parent != "" && (o.within(d.Parent, d.ID) || o.directoryIndex(d.Parent) < 0) {
		return uploadErr(media.CodeInvalid, "directory %s: no directory %s outside it to go in", d.ID, d.Parent)
	}
	height := 1
	if at >= 0 {
		height = o.height(d.ID)
	}
	if o.depth(d.Parent)+height > media.MaxDirectoryDepth {
		return uploadErr(media.CodeInvalid, "directory %s: directories nest at most %d deep", d.ID, media.MaxDirectoryDepth)
	}
	for _, x := range m.Directories {
		if x.ID != d.ID && x.Parent == d.Parent && strings.EqualFold(x.Name, d.Name) {
			return uploadErr(media.CodeConflict, "a directory named %q is already there", x.Name)
		}
	}
	list := slices.Clone(m.Directories)
	siblings := func() []int {
		var out []int
		for i, x := range list {
			if x.Parent == d.Parent {
				out = append(out, i)
			}
		}
		return out
	}
	place := -1
	if at >= 0 {
		if list[at].Parent == d.Parent {
			place = slices.Index(siblings(), at)
		}
		list = slices.Delete(list, at, at+1)
	}
	others := siblings()
	if place < 0 {
		place = len(others)
	}
	if op.Index != nil {
		place = min(max(*op.Index, 0), len(others))
	}
	to := len(list)
	if place < len(others) {
		to = others[place]
	}
	m.Directories = preorder(slices.Insert(list, to, d))
	o.orderPages()
	return nil
}

// removeDirectory removes an empty directory.
func (o *opRun) removeDirectory(op media.Op) error {
	id := op.Directory.ID
	at := o.directoryIndex(id)
	if at < 0 {
		return uploadErr(media.CodeNotFound, "no directory %s", id)
	}
	for _, f := range o.m.Files {
		if f.Dir == id {
			return uploadErr(media.CodeConflict, "directory %q holds %s: move or remove its pages first", o.m.Directories[at].Name, f.Path)
		}
	}
	for _, d := range o.m.Directories {
		if d.Parent == id {
			return uploadErr(media.CodeConflict, "directory %q holds directory %q", o.m.Directories[at].Name, d.Name)
		}
	}
	o.m.Directories = slices.Delete(slices.Clone(o.m.Directories), at, at+1)
	return nil
}

// fileIn puts upload f in directory dir ("" the top level).
func (o *opRun) fileIn(f *media.File, dir string) error {
	if dir != "" {
		if !o.k.Filed(*f) {
			return uploadErr(media.CodeInvalid, "upload %q: only pages go in a directory", f.Path)
		}
		if o.directoryIndex(dir) < 0 {
			return uploadErr(media.CodeInvalid, "upload %q: no directory %s", f.Path, dir)
		}
	}
	f.Dir = dir
	return nil
}

// freeName gives page f the next free name in its directory when another
// page there has its name. Its path stays.
func (o *opRun) freeName(f *media.File) {
	if !o.k.IsPageUpload(*f) {
		return
	}
	name, self := pageDisplayName(o.k, *f), uploadStem(f.Path)
	taken := map[string]bool{}
	for _, x := range o.m.Files {
		if uploadStem(x.Path) != self && x.Dir == f.Dir && o.k.IsPageUpload(x) {
			taken[pageDisplayName(o.k, x)] = true
		}
	}
	clash := false
	for n := range taken {
		clash = clash || strings.EqualFold(n, name)
	}
	if !clash {
		return
	}
	page, err := pageMetadata(f.Meta)
	if err != nil {
		return
	}
	page["name"] = UniquePageName(name, taken)
	f.Meta = maps.Clone(f.Meta)
	if f.Meta == nil {
		f.Meta = map[string]any{}
	}
	f.Meta["page"] = page
}

// named is the page in directory dir named name, or -1.
func (o *opRun) named(dir, name string) int {
	for i, f := range o.m.Files {
		if f.Dir == dir && o.k.IsPageUpload(f) && strings.EqualFold(pageDisplayName(o.k, f), name) {
			return i
		}
	}
	return -1
}

// pageDisplayName is a page's name in its directory: its recorded name,
// else its path's.
func pageDisplayName(k *RegisteredKind, f media.File) string {
	page, ok := f.Meta["page"].(map[string]any)
	if !ok {
		page, _ = pageMetadata(f.Meta)
	}
	if name, ok := page["name"].(string); ok && name != "" {
		return name
	}
	return k.NameOf(f.Path)
}

// orderPages keeps each filed Upload's uploads in reading order: a
// directory's own before its subdirectories', each keeping its order.
func (o *opRun) orderPages() {
	m := o.m
	if len(m.Directories) == 0 {
		return
	}
	rank := DirectoryRanks(m.Directories)
	groups := map[int][]int{}
	for i, f := range m.Files {
		if g, _, _, _, ok := o.k.upload(f.Path); ok && f.IsUpload() && o.k.Filed(f) {
			groups[g] = append(groups[g], i)
		}
	}
	for _, at := range groups {
		files := make([]media.File, len(at))
		for j, i := range at {
			files[j] = m.Files[i]
		}
		slices.SortStableFunc(files, func(a, b media.File) int { return rank[a.Dir] - rank[b.Dir] })
		for j, i := range at {
			m.Files[i] = files[j]
		}
	}
	m.index = nil
}

func uploadStem(p string) string {
	stem, _ := splitExt(p)
	return stem
}
