package critical_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/contentref"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/versions"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// TestVersionDirectories follows a version's pages through directories:
// organization only, filed by commit ops and by an import, kept in reading
// order, returned by the reader plan, laid out by the ZIP and governed by
// the version's access alone.
func TestVersionDirectories(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	b := attachBilling(t, w, a)
	storage := attachMedia(t, w, a, func(c *ck.Config) {
		k := &c.Media.Kinds[0]
		k.Uploads[0].Max = 40
		k.Uploads = append(k.Uploads, media.Upload{Path: "import/{name}", Types: []string{"application/zip"}, MaxBytes: 4 << 20})
		k.Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}, Import: "import/{name}"}
	})
	admin := a.engine.Client()
	seed := uint8(7)
	bodies := map[string][]byte{}
	page := func(key string) []byte {
		seed += 29
		bodies[key] = chapterImage(t, seed)
		return bodies[key]
	}
	in := func(id string) *string { return &id }
	commit := func(ref versionRef, ops ...media.Op) (media.CommitReply, error) {
		return admin.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: ops})
	}
	put := func(ref versionRef, name, dir, key string) media.Op {
		op := stageFile(t, admin, ref.Media(), "pages/"+name+".png", page(key))
		op.Dir = in(dir)
		return op
	}
	refused := func(t *testing.T, code string, ref versionRef, ops ...media.Op) {
		t.Helper()
		_, err := commit(ref, ops...)
		var failure *ck.Error
		if !errors.As(err, &failure) || failure.Code != code {
			t.Fatalf("commit %+v = %v, want %s", ops, err, code)
		}
	}
	editor := func(ref versionRef) media.ReadResult {
		t.Helper()
		read, err := admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		return read
	}
	// tree is each page upload as "{directory path}/{name}" in manifest
	// order, and each directory's path in the read's order.
	tree := func(read media.ReadResult) (pages, dirs []string) {
		byID := map[string]media.Directory{}
		for _, d := range read.Directories {
			byID[d.ID] = d
		}
		pathOf := func(id string) string {
			var parts []string
			for id != "" {
				d, ok := byID[id]
				if !ok {
					return "?" + id
				}
				parts = append([]string{d.Name}, parts...)
				id = d.Parent
			}
			return strings.Join(parts, "/")
		}
		for _, d := range read.Directories {
			dirs = append(dirs, pathOf(d.ID))
		}
		for _, f := range read.Files {
			if !f.Upload || !strings.HasPrefix(f.Path, "pages/") {
				continue
			}
			meta, _ := f.Meta["page"].(map[string]any)
			name, _ := meta["name"].(string)
			if p := pathOf(f.Dir); p != "" {
				name = p + "/" + name
			}
			pages = append(pages, name)
		}
		return pages, dirs
	}
	expect := func(t *testing.T, read media.ReadResult, pages, dirs []string) {
		t.Helper()
		gotPages, gotDirs := tree(read)
		if !slices.Equal(gotPages, pages) || !slices.Equal(gotDirs, dirs) {
			t.Fatalf("pages %q in directories %q, want %q in %q", gotPages, gotDirs, pages, dirs)
		}
		paths := map[string]bool{}
		for _, f := range read.Files {
			if f.Upload && paths[f.Path] {
				t.Fatalf("two uploads share path %s", f.Path)
			}
			paths[f.Path] = true
		}
	}
	plan := func(t *testing.T, client *ck.Client, ref versionRef) versions.ReaderPlan {
		t.Helper()
		reply, err := client.GetContentReader(t.Context(), ref.ID, ck.GetContentReaderQuery{V: ref.Version})
		must(t, err)
		if reply.Status != http.StatusOK {
			t.Fatalf("reader plan returned %d: %s", reply.Status, reply.Body)
		}
		var out versions.ReaderPlan
		must(t, reply.Decode(&out))
		return out
	}
	planPages := func(p versions.ReaderPlan) []string {
		out := []string{}
		for _, segment := range p.Segments {
			for _, pg := range segment.Pages {
				out = append(out, pg.Name)
			}
		}
		return out
	}
	planDirs := func(p versions.ReaderPlan) []string {
		out := []string{}
		for _, d := range p.Directories {
			parent := ""
			if d.Parent != "" {
				parent = d.Parent[:8] + ">"
			}
			out = append(out, parent+d.Name+":"+strconv.Itoa(d.Start)+"-"+strconv.Itoa(d.End))
		}
		return out
	}
	download := func(t *testing.T, client *ck.Client, ref versionRef) map[string][]byte {
		t.Helper()
		var grant versions.FileDownload
		waitForWithin(t, 45*time.Second, func() bool {
			reply, err := client.GetVersionDownload(t.Context(), ref.Version)
			must(t, err)
			if reply.Status == http.StatusAccepted {
				return false
			}
			if reply.Status != http.StatusOK {
				t.Fatalf("download grant returned %d: %s", reply.Status, reply.Body)
			}
			must(t, reply.Decode(&grant))
			return grant.URL != ""
		})
		name := grant.Name
		base, err := url.Parse(a.server.URL + "/content/v1/versions/" + ref.Version + "/download")
		must(t, err)
		relative, err := url.Parse(grant.URL)
		must(t, err)
		response, err := http.Get(base.ResolveReference(relative).String())
		must(t, err)
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		must(t, err)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("archive returned %d: %s", response.StatusCode, body)
		}
		archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		must(t, err)
		out := map[string][]byte{}
		var order []string
		for _, entry := range archive.File {
			r, err := entry.Open()
			must(t, err)
			data, err := io.ReadAll(r)
			r.Close()
			must(t, err)
			out[entry.Name] = data
			order = append(order, entry.Name)
		}
		out["\x00order"], out["\x00raw"], out["\x00name"] = []byte(strings.Join(order, "|")), body, []byte(name)
		return out
	}
	publish := func(t *testing.T, ref versionRef) {
		t.Helper()
		_, err := admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	}

	gallery := galleryRef(t, admin, "Gallery with directories")
	var imported versionRef // CK-J42-S05's, which CK-J42-S09 downloads and uploads again
	bonus, sketches, extras := uuid.NewString(), uuid.NewString(), uuid.NewString()

	t.Run("CK-J42-S01_one_commit_creates_nested_directories_and_files_pages_in_reading_order", func(t *testing.T) {
		// Written out of order: the manifest keeps the tree's order, a
		// directory's own pages before its subdirectories'.
		ops := []media.Op{
			{Op: media.OpDirectory, Directory: &media.Directory{ID: bonus, Name: "Bonus"}},
			{Op: media.OpDirectory, Directory: &media.Directory{ID: sketches, Name: "Sketches", Parent: bonus}},
			put(gallery, "01", sketches, "sketches/01"),
			put(gallery, "02", bonus, "bonus/02"),
			put(gallery, "01", bonus, "bonus/01"),
			put(gallery, "02", "", "02"),
			put(gallery, "01", "", "01"),
		}
		reply, err := commit(gallery, ops...)
		must(t, err)
		if len(reply.Directories) != 2 || reply.Directories[1].Parent != bonus {
			t.Fatalf("commit reply directories = %+v", reply.Directories)
		}
		awaitMediaReady(t, admin, gallery.Media())
		expect(t, editor(gallery), []string{"01", "02", "Bonus/01", "Bonus/02", "Bonus/Sketches/01"}, []string{"Bonus", "Bonus/Sketches"})
	})

	t.Run("CK-J42-S02_directory_edits_reorder_rename_and_move_pages_and_refuse_losing_any", func(t *testing.T) {
		zero, one, two := 0, 1, 2
		read := editor(gallery)
		pathOf := func(want string) string {
			pages, _ := tree(read)
			uploads := []string{}
			for _, f := range read.Files {
				if f.Upload && strings.HasPrefix(f.Path, "pages/") {
					uploads = append(uploads, f.Path)
				}
			}
			i := slices.Index(pages, want)
			if i < 0 {
				t.Fatalf("no page %s among %q", want, pages)
			}
			return uploads[i]
		}
		sketch, second := pathOf("Bonus/Sketches/01"), pathOf("02")
		_, err := commit(gallery,
			media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: extras, Name: "Extras"}, Index: &zero},
			media.Op{Op: media.OpMove, Path: sketch, Dir: in(extras), Index: &zero},
			media.Op{Op: media.OpMove, Path: second, Dir: in(bonus), Index: &two},
			media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: sketches, Name: "Sketch book"}, Index: &one})
		must(t, err)
		// "02" is taken in Bonus, so the moved page takes the next free name.
		expect(t, editor(gallery), []string{"01", "Extras/01", "Bonus/01", "Bonus/02", "Bonus/02 (2)"}, []string{"Extras", "Sketch book", "Bonus"})

		refused(t, media.CodeConflict, gallery, media.Op{Op: media.OpRemoveDirectory, Directory: &media.Directory{ID: bonus}})
		refused(t, media.CodeConflict, gallery, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: uuid.NewString(), Name: "bonus"}})
		refused(t, media.CodeInvalid, gallery, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: bonus, Name: "Bonus", Parent: bonus}})
		refused(t, media.CodeInvalid, gallery, media.Op{Op: media.OpMove, Path: pathOf("01"), Dir: in(uuid.NewString()), Index: &zero})
		cover := stageFile(t, admin, gallery.Media(), "cover.png", page("cover"))
		cover.Dir = in(bonus)
		refused(t, media.CodeInvalid, gallery, cover)
		read = editor(gallery)
		expect(t, read, []string{"01", "Extras/01", "Bonus/01", "Bonus/02", "Bonus/02 (2)"}, []string{"Extras", "Sketch book", "Bonus"})

		_, err = commit(gallery, media.Op{Op: media.OpRemoveDirectory, Directory: &media.Directory{ID: sketches}})
		must(t, err)
		expect(t, editor(gallery), []string{"01", "Extras/01", "Bonus/01", "Bonus/02", "Bonus/02 (2)"}, []string{"Extras", "Bonus"})
	})

	t.Run("CK-J42-S03_the_reader_plan_returns_each_directory's_pages_in_reading_order", func(t *testing.T) {
		publish(t, gallery)
		reader := a.client("")
		got := plan(t, reader, gallery)
		if names := planPages(got); !slices.Equal(names, []string{"01", "01", "01", "02", "02 (2)"}) {
			t.Fatalf("plan pages %q", names)
		}
		if dirs := planDirs(got); !slices.Equal(dirs, []string{"Extras:1-2", "Bonus:2-5"}) {
			t.Fatalf("plan directories %q", dirs)
		}
		// A rename is organization: readers see it without a republication.
		_, err := commit(gallery, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: bonus, Name: "Bonus art"}})
		must(t, err)
		waitForWithin(t, 30*time.Second, func() bool {
			return slices.Equal(planDirs(plan(t, reader, gallery)), []string{"Extras:1-2", "Bonus art:2-5"})
		})
	})

	t.Run("CK-J42-S04_the_download_lays_pages_out_in_their_directories", func(t *testing.T) {
		entries := download(t, a.client(""), gallery)
		want := []string{"01.png", "Extras/01.png", "Bonus art/01.png", "Bonus art/02.png", "Bonus art/02 (2).png"}
		if order := string(entries["\x00order"]); order != strings.Join(want, "|") {
			t.Fatalf("archive entries %s, want %q", order, want)
		}
		for name, key := range map[string]string{"01.png": "01", "Extras/01.png": "sketches/01", "Bonus art/01.png": "bonus/01", "Bonus art/02.png": "bonus/02", "Bonus art/02 (2).png": "02"} {
			if !bytes.Equal(entries[name], bodies[key]) {
				t.Fatalf("archive entry %s holds another page's bytes", name)
			}
		}
	})

	t.Run("CK-J42-S05_an_import_files_legacy_pages_under_a_directory_in_one_commit", func(t *testing.T) {
		ref := galleryRef(t, admin, "Imported gallery with a sub-folder")
		imported = ref
		folder := media.Directory{ID: contentref.LegacyID("legacy", "folder", 456, time.Time{}), Name: "Bonus"}
		omake := media.Directory{ID: contentref.LegacyID("legacy", "folder", 457, time.Time{}), Name: "omake", Parent: folder.ID}
		files := func() []ck.MediaFile {
			return []ck.MediaFile{
				{Path: "pages/001.png", Type: "image/png", Body: bytes.NewReader(bodies["import/001"])},
				{Path: "pages/002.png", Type: "image/png", Body: bytes.NewReader(bodies["import/002"])},
				{Path: "pages/001.png", Type: "image/png", Body: bytes.NewReader(bodies["import/bonus/001"]), Dir: folder.ID},
				{Path: "pages/002.png", Type: "image/png", Body: bytes.NewReader(bodies["import/bonus/002"]), Dir: folder.ID},
				{Path: "pages/001.png", Type: "image/png", Body: bytes.NewReader(bodies["import/bonus/omake/001"]), Dir: omake.ID},
			}
		}
		for _, key := range []string{"import/001", "import/002", "import/bonus/001", "import/bonus/002", "import/bonus/omake/001"} {
			page(key)
		}
		_, err := admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), files(), folder, omake)
		must(t, err)
		first := awaitMediaReady(t, admin, ref.Media())
		expect(t, first, []string{"001", "002", "Bonus/001", "Bonus/002", "Bonus/omake/001"}, []string{"Bonus", "Bonus/omake"})
		// Re-sent, the same import finds every page in its directory.
		_, err = admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), files(), folder, omake)
		must(t, err)
		again := editor(ref)
		expect(t, again, []string{"001", "002", "Bonus/001", "Bonus/002", "Bonus/omake/001"}, []string{"Bonus", "Bonus/omake"})
		uploads := func(read media.ReadResult) []string {
			var out []string
			for _, f := range read.Files {
				if f.Upload {
					out = append(out, f.Path+"@"+f.PageID+"@"+f.Dir)
				}
			}
			return out
		}
		if !slices.Equal(uploads(first), uploads(again)) {
			t.Fatalf("a re-sent import changed the uploads: %q, then %q", uploads(first), uploads(again))
		}
		publish(t, ref)
		// The ZIP has the version's folders, nested as they are.
		entries := download(t, a.client(""), ref)
		want := "001.png|002.png|Bonus/001.png|Bonus/002.png|Bonus/omake/001.png"
		if order := string(entries["\x00order"]); order != want {
			t.Fatalf("archive entries %s, want %s", order, want)
		}
		for name, key := range map[string]string{"001.png": "import/001", "002.png": "import/002", "Bonus/001.png": "import/bonus/001", "Bonus/002.png": "import/bonus/002", "Bonus/omake/001.png": "import/bonus/omake/001"} {
			if !bytes.Equal(entries[name], bodies[key]) {
				t.Fatalf("archive entry %s is missing or holds another page: %s", name, entries["\x00order"])
			}
		}
	})

	t.Run("CK-J42-S06_a_directory_has_no_access_of_its_own", func(t *testing.T) {
		ref := galleryRef(t, admin, "Paid gallery with a sub-folder")
		_, err := admin.PatchVersion(t.Context(), ref.Version, catalog.VersionInput{Access: &access.Rule{Level: access.PPV}})
		must(t, err)
		extra := uuid.NewString()
		_, err = commit(ref,
			media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: extra, Name: "Extra"}},
			put(ref, "1", "", "paid/1"), put(ref, "2", extra, "paid/extra/2"))
		must(t, err)
		awaitMediaReady(t, admin, ref.Media())
		publish(t, ref)
		locked := plan(t, a.client(""), ref)
		if names := planPages(locked); len(names) != 0 {
			t.Fatalf("a locked reader got pages %q", names)
		}
		if dirs := planDirs(locked); !slices.Equal(dirs, []string{"Extra:1-2"}) {
			t.Fatalf("a locked reader's directories %q", dirs)
		}
		reply, err := a.client("").GetVersionDownload(t.Context(), ref.Version)
		if err == nil && reply.Status == http.StatusOK {
			t.Fatal("a locked reader was granted the download")
		}

		key, err := access.VersionKey(a.cfg.Scope.AppID.String(), ref.Version)
		must(t, err)
		product := b.product(t, "paid-directories", "Paid directories", key.String())
		user, credential := w.person(t, 0)
		customer, err := billing.ParseCustomerID(user.ID)
		must(t, err)
		must(t, b.merchant.Customers().Ensure(t.Context(), []billing.CustomerID{customer}))
		_, err = b.merchant.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: product.ID}}, openrails.WithIdempotencyKey(uuid.NewString()))
		must(t, err)
		buyer := a.client(credential)
		opened := plan(t, buyer, ref)
		if names := planPages(opened); !slices.Equal(names, []string{"1", "2"}) {
			t.Fatalf("the buyer's pages %q", names)
		}
		if dirs := planDirs(opened); !slices.Equal(dirs, []string{"Extra:1-2"}) {
			t.Fatalf("the buyer's directories %q", dirs)
		}
		entries := download(t, buyer, ref)
		if !bytes.Equal(entries["1.png"], bodies["paid/1"]) || !bytes.Equal(entries["Extra/2.png"], bodies["paid/extra/2"]) {
			t.Fatalf("the buyer's archive %s", entries["\x00order"])
		}
	})

	t.Run("CK-J42-S07_a_page_name_that_is_not_a_file_name_is_refused", func(t *testing.T) {
		ref := galleryRef(t, admin, "Gallery with a page named out of its folder")
		for _, name := range []string{"../../../escaped", "a/b", "..", ""} {
			op := put(ref, "1", "", "refused/1")
			op.Meta = map[string]any{"page": map[string]any{"name": name}}
			refused(t, media.CodeInvalid, ref, op)
		}
	})

	t.Run("CK-J42-S08_a_stored_page_name_never_leaves_its_directory_in_the_download", func(t *testing.T) {
		ref := galleryRef(t, admin, "Gallery whose stored page name escapes")
		inside := uuid.NewString()
		_, err := commit(ref, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: inside, Name: "Inside"}}, put(ref, "1", inside, "stored/1"))
		must(t, err)
		awaitMediaReady(t, admin, ref.Media())
		// An earlier writer's manifest, edited past the commit API.
		config, err := a.cfg.MediaKinds()
		must(t, err)
		registry, err := mediastore.NewRegistry(config, mediastore.Hooks{})
		must(t, err)
		target, err := registry.Ref(ref.Kind, ref.Version)
		must(t, err)
		_, err = mustManifests(t, storage.store, registry).Edit(t.Context(), target, func(m *mediastore.Manifest) error {
			for i, f := range m.Files {
				if f.IsUpload() && f.Dir == inside {
					meta, page := maps.Clone(f.Meta), map[string]any{}
					if stored, ok := meta["page"].(map[string]any); ok {
						page = maps.Clone(stored)
					}
					page["name"] = "../../../escaped"
					meta["page"] = page
					m.Files[i].Meta = meta
				}
			}
			return nil
		})
		must(t, err)
		// A commit through the engine moves its cache to that revision.
		_, err = commit(ref, media.Op{Op: media.OpMeta, Meta: map[string]any{"title": "Stored name"}})
		must(t, err)
		publish(t, ref)
		entries := download(t, a.client(""), ref)
		if order := string(entries["\x00order"]); order != "Inside/escaped.png" || !bytes.Equal(entries["Inside/escaped.png"], bodies["stored/1"]) {
			t.Fatalf("archive entries %s, want Inside/escaped.png", order)
		}
		if names := planPages(plan(t, a.client(""), ref)); !slices.Equal(names, []string{"escaped"}) {
			t.Fatalf("plan pages %q", names)
		}
	})

	t.Run("CK-J42-S09_a_downloaded_zip_uploads_back_to_the_same_tree", func(t *testing.T) {
		if imported.ID == "" {
			t.Fatal("CK-J42-S05 left no gallery to download")
		}
		first := download(t, a.client(""), imported)
		ref := galleryRef(t, admin, "Gallery uploaded from a download")
		reupload := func(ref versionRef, archive map[string][]byte) media.ReadResult {
			t.Helper()
			_, err := admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "import/" + string(archive["\x00name"]), Type: "application/zip", Body: bytes.NewReader(archive["\x00raw"])}})
			must(t, err)
			return awaitMediaReady(t, admin, ref.Media())
		}
		_, err := admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "import/" + string(first["\x00name"]), Type: "application/zip", Body: bytes.NewReader(first["\x00raw"])}})
		must(t, err)
		expect(t, awaitMediaReady(t, admin, ref.Media()), []string{"001", "002", "Bonus/001", "Bonus/002", "Bonus/omake/001"}, []string{"Bonus", "Bonus/omake"})
		publish(t, ref)
		second := download(t, a.client(""), ref)
		if string(second["\x00order"]) != string(first["\x00order"]) {
			t.Fatalf("re-uploaded archive %s, downloaded %s", second["\x00order"], first["\x00order"])
		}
		for _, name := range strings.Split(string(first["\x00order"]), "|") {
			if !bytes.Equal(first[name], second[name]) {
				t.Fatalf("entry %s changed on the way back", name)
			}
		}
		// A version holding one directory and nothing else keeps it: its
		// download is named for the content, not the directory.
		single := galleryRef(t, admin, "Gallery of one folder")
		only := uuid.NewString()
		_, err = commit(single, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: only, Name: "Extras"}}, put(single, "01", only, "single/01"), put(single, "02", only, "single/02"))
		must(t, err)
		awaitMediaReady(t, admin, single.Media())
		publish(t, single)
		folder := download(t, a.client(""), single)
		if string(folder["\x00order"]) != "Extras/01.png|Extras/02.png" {
			t.Fatalf("one-folder archive %s", folder["\x00order"])
		}
		expect(t, reupload(galleryRef(t, admin, "Gallery of one folder, uploaded again"), folder), []string{"Extras/01", "Extras/02"}, []string{"Extras"})
		// An editor's ZIP of a folder, named as the folder, is its contents;
		// uploaded into a directory, its folders go under it.
		inside := uuid.NewString()
		var wrapped bytes.Buffer
		zw := zip.NewWriter(&wrapped)
		for _, entry := range []string{"My Title/01 (2).png", "My Title/01.png", "My Title/Omake/01.png", "My Title/omake/02.png"} {
			w, err := zw.Create(entry)
			must(t, err)
			_, err = w.Write(page("upload/" + entry))
			must(t, err)
		}
		must(t, zw.Close())
		upload := galleryRef(t, admin, "Gallery uploaded as a folder")
		staged := uploadPlan(t, admin, upload.Media(), "import/My Title.zip", "application/zip", wrapped.Bytes())
		if !staged.Exists {
			if code, body := transfer(t, *staged.Put, wrapped.Bytes()); code != http.StatusOK {
				t.Fatalf("S3 PUT: %d %s", code, body)
			}
		}
		archive := media.Op{Op: media.OpPut, Path: staged.Path, Blob: staged.Blob, Dir: in(inside)}
		_, err = commit(upload, media.Op{Op: media.OpDirectory, Directory: &media.Directory{ID: inside, Name: "Uploads"}}, archive)
		must(t, err)
		expect(t, awaitMediaReady(t, admin, upload.Media()), []string{"Uploads/01", "Uploads/01 (2)", "Uploads/Omake/01", "Uploads/Omake/02"}, []string{"Uploads", "Uploads/Omake"})
	})

	t.Run("CK-J42-S10_a_zip_whose_folders_leave_it_or_nest_too_deep_is_refused", func(t *testing.T) {
		for name, refusal := range map[string][2]string{
			"traversal": {"../escaped.png", "leaves its archive"},
			"too deep":  {strings.Repeat("d/", media.MaxDirectoryDepth+1) + "01.png", "nests deeper than"},
		} {
			entry, reason := refusal[0], refusal[1]
			var body bytes.Buffer
			zw := zip.NewWriter(&body)
			for _, path := range []string{"01.png", entry} {
				w, err := zw.Create(path)
				must(t, err)
				_, err = w.Write(page("refused/" + name + "/" + path))
				must(t, err)
			}
			must(t, zw.Close())
			ref := galleryRef(t, admin, "Refused ZIP: "+name)
			_, err := admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "import/refused.zip", Type: "application/zip", Body: bytes.NewReader(body.Bytes())}})
			must(t, err)
			var status *media.MediaStatus
			waitForWithin(t, 45*time.Second, func() bool {
				read, err := admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Status: true})
				must(t, err)
				if read.Status != nil && read.Status.State == media.StateReady {
					t.Fatalf("%s: the ZIP was ingested", name)
				}
				status = read.Status
				return read.Status != nil && read.Status.FailureCount > 0
			})
			// The status carries the refusal's code; the ZIP's own record says why.
			if got := status.Failures; len(got) != 1 || got[0].Code != media.CodeInvalid || got[0].Message != "The uploaded file is invalid." {
				t.Fatalf("%s: status failures %+v, want one %s", name, got, media.CodeInvalid)
			}
			var failed *media.Failure
			for _, f := range editor(ref).Files {
				if f.Path == "import/refused.zip" {
					failed = f.Failed
				}
			}
			if failed == nil || !strings.Contains(failed.Message, reason) {
				t.Fatalf("%s: the ZIP failed with %+v, want: %s", name, failed, reason)
			}
			pages, dirs := tree(editor(ref))
			if len(pages) != 0 || len(dirs) != 0 {
				t.Fatalf("%s: a refused ZIP filed pages %q in %q", name, pages, dirs)
			}
		}
	})
}
