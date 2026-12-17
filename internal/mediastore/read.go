package mediastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/resolve"
	media "github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/contentkit/media/token"
)

// ReaderOptions configure a Reader.
type ReaderOptions struct {
	Manifests *Manifests // its Registry's BaseURL and Hooks.Resolver are required
	Delivery  media.Delivery
	// Progress adds live encode progress to pending uploads in editor
	// reads; optional.
	Progress ProgressSource
	// Queue renders the editor views an editor read finds missing; optional.
	Queue ProcessQueue
	// MaxLimit caps ReadOptions.Limit (default 200); DefaultLimit is used
	// when Limit is 0 (default 50).
	MaxLimit, DefaultLimit int
	// IndexCacheBytes bounds the track index blobs kept for playlists;
	// default 16 MiB.
	IndexCacheBytes int64
	// Issuance limits the items each viewer is given access to per hour
	// (default 120 per account, 600 per anonymous IP).
	Issuance Issuance
	Now      func() time.Time
}

// Reader answers reads and playlists after one trusted resolution per item.
// Whole-item grants use a folder token.
type Reader struct {
	o       ReaderOptions
	reg     *Registry
	ring    token.Ring
	bucket  string // item tokens are bound to it
	base    string
	indexes *indexCache
	issue   *issuance
}

var (
	// ErrNotVisible hides an item the viewer may not see, or that does not exist.
	ErrNotVisible = errors.New("media: not found")
)

var (
	// ErrResolve wraps a resolver failure; it always denies.
	ErrResolve = errors.New("media: resolve failed")
)

var (
	// ErrInvalidRequest is a malformed read request.
	ErrInvalidRequest = errors.New("media: invalid request")
)

var (
	// ErrNotAllowed is a file the viewer may not have.
	ErrNotAllowed = errors.New("media: not allowed")
)

var (
	// ErrEditorReadUnsupported refuses unserved editor media when a custom
	// store cannot issue a browser-reachable, exact-key editor capability.
	ErrEditorReadUnsupported = errors.New("media: store does not support authorized editor reads")
)

func NewReader(o ReaderOptions) (*Reader, error) {
	if o.Manifests == nil {
		return nil, errors.New("media: Reader needs Manifests")
	}
	reg := o.Manifests.Registry()
	if reg.cfg.BaseURL == "" || reg.hooks.Resolver == nil {
		return nil, errors.New("media: Reader needs the registry's BaseURL and Hooks.Resolver")
	}
	d := &o.Delivery
	if d.Mode != media.DeliverCookie && d.Mode != media.DeliverURL {
		return nil, fmt.Errorf("media: unknown delivery mode %q", d.Mode)
	}
	if d.Mode == media.DeliverCookie && d.CookieDomain == "" {
		return nil, errors.New("media: cookie delivery needs Delivery.CookieDomain")
	}
	if err := d.Keys.Validate(); err != nil {
		return nil, err
	}
	bucket := o.Manifests.store.Bucket()
	if !layout.ValidSegment(bucket) {
		return nil, fmt.Errorf("media: invalid bucket name %q", bucket)
	}
	ring := d.Keys
	if d.TTL <= 0 {
		d.TTL = time.Hour
	}
	if d.Window <= 0 {
		d.Window = token.DefaultWindow
	}
	if d.Window%time.Second != 0 {
		return nil, errors.New("media: Delivery.Window must be a whole number of seconds")
	}
	if o.MaxLimit <= 0 {
		o.MaxLimit = 200
	}
	if o.DefaultLimit <= 0 {
		o.DefaultLimit = 50
	}
	if o.IndexCacheBytes <= 0 {
		o.IndexCacheBytes = 16 << 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Reader{o: o, reg: reg, ring: ring, bucket: bucket, base: strings.TrimRight(reg.cfg.BaseURL, "/"),
		indexes: newIndexCache(o.IndexCacheBytes), issue: newIssuance(o.Issuance, o.Now, slog.Default())}, nil
}

// readMode classifies how a Grant authorizes files: ordinary viewer delivery,
// explicit editor management read, or derivative-only restricted inspection.
type readMode uint8

const (
	readViewer readMode = iota
	readEditor
	readInspection
)

// Grant is one viewer's resolved access to one item: reads and playlists
// sign every URL through it.
type Grant struct {
	Item       Item
	Resolution resolve.Resolution
	Manifest   *Manifest
	Expires    time.Time
	item       string // whole-item token only
	actor      access.Actor
	mode       readMode
	ctx        context.Context
	r          *Reader
}

// Grant resolves ref for actor exactly once and loads its manifest. A
// resolver error denies (ErrResolve); an invisible item is ErrNotVisible. A
// visible item without a manifest has no files. A viewer with access who
// has opened too many items this hour (ReaderOptions.Issuance) gets a
// LimitError (ErrRateLimited) instead of a media grant; an anonymous
// actor with access must carry Actor.IP (ErrNoViewerKey).
func (r *Reader) Grant(ctx context.Context, ref contentref.ContentRef, actor access.Actor) (*Grant, error) {
	item, err := r.reg.Item(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotVisible, err)
	}
	res, err := resolve.One(ctx, r.reg.hooks.Resolver, ref, actor)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrResolve, err)
	}
	return r.grantWithManifest(ctx, item, ref, actor, res, nil)
}

// GrantResolved builds a Grant from an already-resolved visibility verdict and
// optional manifest, avoiding a redundant resolver round-trip or manifest fetch.
func (r *Reader) GrantResolved(ctx context.Context, ref contentref.ContentRef, actor access.Actor, res resolve.Resolution, man *Manifest) (*Grant, error) {
	item, err := r.reg.Item(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotVisible, err)
	}
	return r.grantWithManifest(ctx, item, ref, actor, res, man)
}

func (r *Reader) grantWithManifest(ctx context.Context, item Item, ref contentref.ContentRef, actor access.Actor, res resolve.Resolution, man *Manifest) (*Grant, error) {
	if !res.Visible {
		return nil, ErrNotVisible
	}
	scope := token.ItemScope(r.bucket, item.Prefix())
	mode := readViewer
	if resolve.EditorRead(ctx) {
		if res.Editor {
			mode = readEditor
		} else if res.ReadRestricted {
			mode = readInspection
		}
	}
	if res.Full() || res.Editor || res.ReadRestricted {
		if err := r.issue.allow(ctx, actor, res.Editor, scope); err != nil {
			return nil, err
		}
	}
	if man == nil {
		// Readers list what the manifest has released into served areas;
		// unreleased files stay in internal/, which no grant opens.
		var err error
		man, _, err = r.o.Manifests.Get(ctx, ref)
		if errors.Is(err, ErrNotFound) {
			man = &Manifest{V: media.ManifestVersion}
		} else if err != nil {
			return nil, err
		}
	}
	g := &Grant{Item: item, Resolution: res, Manifest: man, actor: actor, mode: mode, ctx: ctx, r: r,
		Expires: token.Expiry(r.o.Now(), r.o.Delivery.TTL, r.o.Delivery.Window)}
	if mode != readViewer {
		if limit := r.o.Now().Add(5 * time.Minute); limit.Before(g.Expires) {
			g.Expires = limit
		}
		g.Expires = g.Expires.Truncate(time.Second)
	}
	if mode == readInspection {
		// Inspection issues only exact, short-lived derivative previews. It
		// never becomes an editor grant or a reusable private-folder cookie.
		return g, nil
	}
	if res.Full() || res.Editor || res.ReadRestricted {
		g.item = r.ring.Sign(scope, g.Expires)
	}
	return g, nil
}

// Full reports whole-item private access.
func (g *Grant) Full() bool { return g.item != "" }

// Editor reports an editor's grant.
func (g *Grant) Editor() bool { return g.Resolution.Editor }

// Allowed reports whether a read gives this viewer f's URL: with access,
// every listed file with a blob. Uploads are listed only as declared audio
// assets; HostOnly presets, unattached files and frames not grabbed yet never.
func (g *Grant) Allowed(f media.File) bool {
	if f.Blob == "" || f.Gone {
		return false
	}
	area, _, ok := layout.SplitBlobRef(f.Blob)
	if !ok {
		return false
	}
	switch g.mode {
	case readEditor:
		return true
	case readInspection:
		return g.inspectionFile(f)
	}
	if area != layout.AreaPublic && area != layout.AreaPrivate {
		return false
	}
	if area == layout.AreaPublic {
		return g.listed(f)
	}
	return g.Full() && g.listed(f)
}

func (g *Grant) inspectionFile(f media.File) bool {
	if f.Gone || f.Blob == "" || f.Fail() != nil {
		return false
	}
	if !layout.ValidBlobRef(f.Blob) {
		return false
	}
	if f.IsUpload() {
		// Only explicitly declared reader assets may pass through. Other
		// originals, archives and editor-only source views remain unavailable.
		return !f.Unattached && f.Admission == nil && f.Type != "application/zip" && f.Type != "application/x-zip-compressed" && !strings.EqualFold(path.Ext(f.Path), ".zip") &&
			g.Item.Kind().AudioUpload(f)
	}
	if g.Item.Kind().private(f.Preset) == nil || !g.Item.Kind().ReaderOutput(g.Manifest, f) {
		return false
	}
	source, exists := g.Manifest.Get(f.From)
	return exists && source.IsUpload() && !source.Unattached && !source.Gone && source.Fail() == nil && !slices.Contains(source.Pending, f.Preset)
}

// Cookie is the item cookie for a viewer with access in cookie mode, else nil.
func (g *Grant) Cookie() *http.Cookie {
	if g.item == "" || !g.cookie() {
		return nil
	}
	return &http.Cookie{
		Name: media.CookieName, Value: g.item,
		Domain: g.r.o.Delivery.CookieDomain, Path: layout.URLPrefix + g.Item.PrivatePrefix(),
		Expires: g.Expires, MaxAge: max(1, int(g.Expires.Sub(g.r.o.Now()).Seconds())),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}

// URL is f's URL (dl: served as a download under its name).
func (g *Grant) URL(f media.File, dl bool) (string, error) {
	if !g.Allowed(f) {
		return "", ErrNotAllowed
	}
	return g.allowedURL(f, dl)
}

func (g *Grant) allowedURL(f media.File, dl bool) (string, error) {
	if g.mode == readInspection {
		key, err := g.Item.Blob(f.Blob)
		if err != nil {
			return "", err
		}
		return g.previewObjectURL(key)
	}
	return g.url(f.Blob, f.Download, dl, g.cookie())
}

// editorSourceURL is used only by explicit editor reads. Retained uploads
// remain inspectable.
// Unserved originals/internal objects use a separate short-lived exact-key
// storage capability; reader gateway tokens never open those areas.
func (g *Grant) editorSourceURL(f media.File) (string, error) {
	if g.mode != readEditor || !f.IsUpload() || f.Gone {
		return "", ErrNotAllowed
	}
	if f.Blob != "" {
		return g.editorURL(f.Blob)
	}
	key, err := g.Item.Staged(f.Staged)
	if err != nil {
		return "", ErrNotAllowed
	}
	return g.editorObjectURL(key)
}

// editorURL never falls back to the gateway or the worker's internal S3 URL.
// The initial grant must have verified current editor authority explicitly.
func (g *Grant) editorURL(blob string) (string, error) {
	if g.mode != readEditor {
		return "", ErrNotAllowed
	}
	key, err := g.Item.Blob(blob)
	if err != nil {
		return "", err
	}
	return g.editorObjectURL(key)
}

func (g *Grant) editorObjectURL(key string) (string, error) {
	if g.mode != readEditor {
		return "", ErrNotAllowed
	}
	return g.previewObjectURL(key)
}

// previewObjectURL is reached only after an editor source check or the
// derivative-only inspection predicate. The store never decides authority.
func (g *Grant) previewObjectURL(key string) (string, error) {
	if g.mode == readViewer {
		return "", ErrNotAllowed
	}
	store, ok := g.r.o.Manifests.store.(EditorReadStore)
	if !ok {
		return "", ErrEditorReadUnsupported
	}
	ttl := min(5*time.Minute, g.Expires.Sub(g.r.o.Now()))
	if ttl <= 0 {
		return "", ErrNotAllowed
	}
	request, err := store.PresignEditorGet(g.ctx, key, ttl)
	if err != nil {
		return "", err
	}
	return request.URL, nil
}

// cookie reports cookie delivery. An application has no browser to hold the
// cookie (a site forwarding its people's reads), and a browser on a host
// outside Delivery.CookieDomain cannot store or send the cookie: in either
// case URLs carry the signed token instead.
func (g *Grant) cookie() bool {
	if g.r.o.Delivery.Mode != media.DeliverCookie || g.actor.Kind == auth.SubjectApplication {
		return false
	}
	return hostMatchesCookieDomain(gate.Domain(g.ctx), g.r.o.Delivery.CookieDomain)
}

// hostMatchesCookieDomain reports whether reqHost can set and send a cookie
// scoped to cookieDomain (RFC 6265 domain-match). An empty reqHost (in-process
// call without an HTTP request) returns true so cookie mode stays enabled.
func hostMatchesCookieDomain(reqHost, cookieDomain string) bool {
	host := normalizeCookieHost(reqHost)
	if host == "" {
		return true
	}
	domain := normalizeCookieHost(cookieDomain)
	if domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func normalizeCookieHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if split, _, err := net.SplitHostPort(h); err == nil {
		h = split
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimPrefix(h, ".")
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

// url is plain under the item cookie, or carries the item token. A download
// adds dl, its name, unsigned: the token already opens the file and the
// gateway only accepts a name of the file's type.
func (g *Grant) url(blob, download string, dl, cookie bool) (string, error) {
	area, _, valid := layout.SplitBlobRef(blob)
	if !valid {
		return "", ErrNotAllowed
	}
	if area != layout.AreaPublic && area != layout.AreaPrivate {
		if g.mode == readEditor {
			return g.editorURL(blob)
		}
		return "", ErrNotAllowed
	}
	key, err := g.Item.Blob(blob)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	if area == layout.AreaPublic {
		// Public delivery is unsigned, including for a locked viewer.
	} else if g.item == "" {
		return "", ErrNotAllowed
	} else if !cookie {
		q.Set("t", g.item)
	}
	if dl && download != "" {
		q.Set("dl", download)
	}
	u := g.r.base + layout.URLPrefix + key
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u, nil
}

// SignTicket signs a host route's own scope until exp with the delivery key:
// a short-lived ticket. Its scope must hold a ':', which no item or download
// scope does, so a ticket opens no media.
func (r *Reader) SignTicket(scope string, exp time.Time) string {
	if !strings.Contains(scope, ":") {
		panic("media: a ticket scope needs a ':'")
	}
	return r.ring.Sign(scope, exp)
}

// VerifyTicket checks a SignTicket ticket for scope now.
func (r *Reader) VerifyTicket(ticket, scope string) error {
	if !strings.Contains(scope, ":") {
		return token.ErrInvalid
	}
	return r.ring.VerifyScope(ticket, scope, r.o.Now())
}

// EditorView returns the upload's recorded view when its source/spec still
// matches. Only editor reads list it; presign, put and copy cannot adopt it.
func (r *Registry) EditorView(f media.File) string {
	if f.Editor == nil || f.Editor.FP != r.EditorFingerprint(f) {
		return ""
	}
	return f.Editor.Blob
}

// EditorFingerprint identifies the unedited source and current editor spec.
func (r *Registry) EditorFingerprint(f media.File) string {
	spec, _ := json.Marshal(r.cfg.Editor)
	return editorView(f, spec)
}

func editorView(f media.File, spec []byte) string {
	if !f.IsUpload() || f.Blob == "" || f.Gone || !isImageType(f.Type) {
		return ""
	}
	sum := sha256.Sum256([]byte(f.Blob + "|" + string(spec)))
	return hex.EncodeToString(sum[:])
}

// editorViews are the names of m's editor views.
func (r *Registry) editorViews(m *Manifest) map[string]bool {
	out := map[string]bool{}
	for _, f := range m.Files {
		if f.Editor != nil {
			out[f.Editor.Blob] = true
		}
	}
	return out
}

// NamedURLs are, for a viewer the item opens to, the URLs of the named
// uploads' (Upload.Named) first private images, by name: how an opened
// content's body shows images that have no public files. Names without one,
// and every name for a viewer the item does not open to, are absent. The URLs
// carry the item token as ?t= in either delivery mode.
func (r *Reader) NamedURLs(ctx context.Context, ref contentref.ContentRef, actor access.Actor, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	g, err := r.Grant(ctx, ref, actor)
	if errors.Is(err, ErrNotVisible) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return namedURLsForGrant(g, names)
}

// NamedURLsForResolution is NamedURLs for callers that already resolved ref's
// visibility and access, avoiding a duplicate resolve.One round-trip.
func (r *Reader) NamedURLsForResolution(ctx context.Context, ref contentref.ContentRef, actor access.Actor, res resolve.Resolution, names []string) (map[string]string, error) {
	if len(names) == 0 || !res.Visible {
		return map[string]string{}, nil
	}
	g, err := r.GrantResolved(ctx, ref, actor, res, nil)
	if errors.Is(err, ErrNotVisible) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return namedURLsForGrant(g, names)
}

func namedURLsForGrant(g *Grant, names []string) (map[string]string, error) {
	out := map[string]string{}
	k := g.Item.Kind()
	for _, f := range g.Manifest.Files {
		if f.IsUpload() || !g.Allowed(f) {
			continue
		}
		p := k.private(f.Preset)
		src, ok := g.Manifest.Get(f.From)
		if p == nil || p.Image == nil || p.HostOnly || !ok || !src.IsUpload() {
			continue
		}
		name := k.NameOf(src.Path)
		if _, done := out[name]; done || !slices.Contains(names, name) {
			continue
		}
		var err error
		if out[name], err = g.url(f.Blob, "", false, false); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Read resolves ref once and answers the read API.
func (r *Reader) Read(ctx context.Context, ref contentref.ContentRef, actor access.Actor, o media.ReadOptions) (*media.ReadResult, error) {
	res, _, err := r.read(ctx, ref, actor, o)
	return res, err
}

// ReadIssued is Read for a route that hands req's viewer the URLs, logged
// as the read route logs them.
func (r *Reader) ReadIssued(req *http.Request, log *slog.Logger, ref contentref.ContentRef, actor access.Actor, o media.ReadOptions) (*media.ReadResult, error) {
	res, g, err := r.read(req.Context(), ref, actor, o)
	if err == nil && g != nil {
		g.logIssued(req, log)
	}
	return res, err
}

// ReadIssuedResolved is ReadIssued when the caller has already resolved ref
// and loaded its manifest.
func (r *Reader) ReadIssuedResolved(req *http.Request, log *slog.Logger, ref contentref.ContentRef, actor access.Actor, resolved resolve.Resolution, man *Manifest, o media.ReadOptions) (*media.ReadResult, error) {
	ctx := req.Context()
	if o.Editor {
		ctx = resolve.WithEditorRead(ctx)
	}
	g, err := r.GrantResolved(ctx, ref, actor, resolved, man)
	if err != nil {
		return nil, err
	}
	res, g, err := r.readWithGrant(ctx, ref, actor, o, g)
	if err == nil && g != nil {
		g.logIssued(req, log)
	}
	return res, err
}

func (r *Reader) read(ctx context.Context, ref contentref.ContentRef, actor access.Actor, o media.ReadOptions) (*media.ReadResult, *Grant, error) {
	return r.readWithGrant(ctx, ref, actor, o, nil)
}

func (r *Reader) readWithGrant(ctx context.Context, ref contentref.ContentRef, actor access.Actor, o media.ReadOptions, preGranted *Grant) (*media.ReadResult, *Grant, error) {
	if o.Offset < 0 || o.Limit < 0 {
		return nil, nil, fmt.Errorf("%w: negative offset or limit", ErrInvalidRequest)
	}
	if o.Status {
		status, err := r.Status(ctx, ref, actor)
		if err != nil {
			return nil, nil, err
		}
		return &media.ReadResult{Access: media.AccessNone, State: status.State, Status: status, Files: []media.FileInfo{}}, nil, nil
	}
	var paths map[string]bool
	if len(o.Paths) > 0 {
		if len(o.Paths) > 64 || o.Offset != 0 || o.Limit != 0 {
			return nil, nil, fmt.Errorf("%w: at most 64 paths, without offset or limit", ErrInvalidRequest)
		}
		paths = make(map[string]bool, len(o.Paths))
		for _, p := range o.Paths {
			if p == "" {
				return nil, nil, fmt.Errorf("%w: empty path", ErrInvalidRequest)
			}
			paths[p] = true
		}
		o.Limit = len(paths)
	} else {
		if o.Limit == 0 {
			o.Limit = r.o.DefaultLimit
		}
		o.Limit = min(o.Limit, r.o.MaxLimit)
	}
	if o.Editor {
		ctx = resolve.WithEditorRead(ctx)
	}
	g := preGranted
	var err error
	if g == nil {
		g, err = r.Grant(ctx, ref, actor)
		if err != nil {
			return nil, nil, err
		}
	}
	editor := o.Editor && g.mode == readEditor
	out := &media.ReadResult{Access: media.AccessNone, Inspection: editor || g.mode == readInspection, Offset: o.Offset, Limit: o.Limit, Expires: g.Expires.Unix(), Files: []media.FileInfo{}, Cookie: g.Cookie()}
	if g.Full() {
		out.Access, out.Meta = media.AccessFull, g.Manifest.Meta
	} else if g.mode == readInspection {
		out.Access = media.AccessPartial
	}
	k := g.Item.Kind()
	if editor && k.Versions {
		out.Public, err = g.editorPublicImages()
		if err != nil {
			return nil, nil, err
		}
	} else {
		out.Public = r.reg.PublicImages(g.Item, g.Manifest)
	}
	if editor {
		out.State, out.Uploads, out.Directories = k.Readiness(g.Manifest).State, k.UploadRules(), g.Manifest.Directories
		if (out.State == media.StateReady || out.State == media.StateMissing) && slices.ContainsFunc(g.Manifest.Files, func(f media.File) bool { return !f.Unattached && statusArchivePending(k, f) }) {
			out.State = media.StateProcessing
		}
	}
	views := &editorViews{g: g}
	for _, f := range g.Manifest.Files {
		if !strings.HasPrefix(f.Path, o.Prefix) || !f.IsUpload() && k.public(f.Preset) != nil {
			continue // public preset outputs are the read's Public
		}
		allowed := g.Allowed(f)
		// A viewer is listed only what it opens: without access nothing, so
		// no path, size or count tells what the item holds.
		if !editor && !allowed {
			out.Locked = out.Locked || f.Blob != "" && g.listed(f)
			continue
		}
		n := out.Total
		out.Total++
		// Viewers get what a file is, never editor fields: an edit, a frame's
		// source blob, meta, pending work or failures.
		fi := media.FileInfo{Path: f.Path, Type: f.Type, Size: f.Size, W: f.W, H: f.H, Dur: f.Dur, Download: f.Download}
		switch {
		case f.IsUpload() && editor:
			fi = uploadInfo(f, k)
		case editor:
			fi.From = f.From
		}
		sign := paths[f.Path] || paths == nil && n >= o.Offset && n < o.Offset+o.Limit
		if sign {
			switch {
			case editor && f.IsUpload() && (f.Blob != "" || f.Staged != "") && !f.Gone:
				fi.URL, err = g.editorSourceURL(f)
			case editor && !strings.HasPrefix(f.Type, "image/") && allowed:
				fi.URL, err = g.url(f.Blob, cmpOr(f.Download, path.Base(f.Path)), true, g.cookie())
			case allowed:
				fi.URL, err = g.allowedURL(f, o.Download)
			}
			if err != nil {
				return nil, nil, err
			}
		}
		if editor && f.IsUpload() && sign {
			if fi.EditorURL, err = views.url(ctx, f); err != nil {
				return nil, nil, err
			}
		}
		if f.Track != nil && (f.Track.Kind == media.TrackVideo || f.Track.Kind == media.TrackAudio) && allowed {
			if dir := path.Dir(f.Path) + "/"; len(out.HLS) == 0 || out.HLS[len(out.HLS)-1] != dir {
				out.HLS = append(out.HLS, dir)
			}
		}
		out.Files = append(out.Files, fi)
	}
	if views.missing && r.o.Queue != nil {
		_ = r.o.Queue.Enqueue(ctx, ProcessJob{Ref: ref, Editor: true}) // best effort: the next read asks again
	}
	if editor {
		progress := r.statusProgress(ctx, ref, g.Manifest)
		out.Status = statusOf(k, g.Manifest, progress)
		r.addProgress(out.Files, progress)
	}
	return out, g, nil
}

// listed reports a file a viewer with access is listed: derived files and
// served uploads (attached only). An editor read
// lists every file.
func (g *Grant) listed(f media.File) bool {
	if area, _, ok := layout.SplitBlobRef(f.Blob); !ok || area != layout.AreaPublic && area != layout.AreaPrivate {
		return false
	}
	if f.IsUpload() {
		if f.Type == "application/zip" {
			return false
		}
		return !f.Unattached && g.Item.Kind().AudioUpload(f) && f.Blob != "" && !f.Gone
	}
	if !g.Item.Kind().ReaderOutput(g.Manifest, f) {
		return false
	}
	src, ok := g.Manifest.Get(f.From)
	return !ok || !src.IsUpload() || !src.Unattached
}

// editorViews checks only the upload's recorded editor-view allocation.
type editorViews struct {
	g       *Grant
	missing bool
}

func (e *editorViews) url(ctx context.Context, f media.File) (string, error) {
	name := e.g.r.reg.EditorView(f)
	if e.g.r.reg.EditorFingerprint(f) == "" || f.Fail() != nil {
		return "", nil
	}
	if name == "" {
		e.missing = true
		return "", nil
	}
	key, err := e.g.Item.Blob(name)
	if err != nil {
		return "", err
	}
	if _, err = e.g.r.o.Manifests.store.Head(ctx, key); errors.Is(err, ErrNotFound) {
		e.missing = true
		return "", nil
	} else if err != nil {
		return "", err
	}
	return e.g.editorURL(name)
}

// editorPublicImages are a version's public images as editors see them:
// those not yet in public/ through exact editor URLs.
func (g *Grant) editorPublicImages() ([]media.PublicImage, error) {
	var images []media.PublicImage
	k := g.Item.Kind()
	for _, file := range g.Manifest.Files {
		if !file.IsUpload() {
			continue
		}
		for _, p := range k.PublicFor(file.Path) {
			outs := k.PublicOutputs(g.Manifest, file, p)
			if len(outs) == 0 {
				continue
			}
			image := media.PublicImage{From: file.Path, Preset: p.Name}
			for _, o := range outs {
				address, err := g.url(o.Blob, "", false, g.cookie())
				if err != nil {
					return nil, err
				}
				image.Renditions = append(image.Renditions, media.PublicRendition{URL: address, W: o.W, H: o.H})
			}
			images = append(images, image)
		}
	}
	return images, nil
}

// addProgress fills pending upload progress from the same checkpoint used by status.
func (r *Reader) addProgress(files []media.FileInfo, st media.EncodeStatus) {
	for i := range files {
		f := &files[i]
		if !f.Upload || len(f.Pending) == 0 || !isVideoType(f.Type) {
			continue
		}
		if p, ok := st.Files[f.Path]; ok {
			f.Progress = &p
		} else if st.Queued != nil {
			q := *st.Queued
			f.Progress = &q
		}
	}
}
