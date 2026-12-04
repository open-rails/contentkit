package critical_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/contentkit/media/versions"
)

type transferDownloadPolicy struct{ denied atomic.Bool }

func (p *transferDownloadPolicy) Decide(context.Context, versions.DownloadRequest) (versions.DownloadDecision, error) {
	return versions.DownloadDecision{Allowed: !p.denied.Load(), Reason: "download_disabled"}, nil
}
func (*transferDownloadPolicy) Mark(_ context.Context, _ access.Actor, _ string, _ int, b []byte) ([]byte, string, error) {
	return b, ".png", nil
}

func TestPublishedSingleFileDownload(t *testing.T) {
	// A player's download streams its master, the original under the
	// identity recipe, read in internal/ where it was placed: a release
	// never copies or moves it. It is named {title}{ext}, has its length,
	// ETag and ranges, and is never stored twice.
	f := newTinyHLSConfiguredFixture(t, false, nil)
	policy := &transferDownloadPolicy{}
	a := f.app
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.deps.Downloads = policy
	var err error
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	must(t, a.engine.StartJobs(t.Context()))
	reader := a.client("")
	var grant versions.FileDownload
	waitForWithin(t, 45*time.Second, func() bool {
		reply, err := reader.GetVersionDownload(t.Context(), f.Ref.Version)
		must(t, err)
		if reply.Status == http.StatusAccepted {
			return false
		}
		must(t, reply.Decode(&grant))
		return grant.URL != ""
	})
	if !strings.HasPrefix(grant.URL, "archive?") || !strings.Contains(grant.URL, "file=true") || !strings.HasSuffix(grant.Name, ".mp4") || grant.Size != int64(len(f.Source)) {
		t.Fatalf("an original download is a ticketed transfer named {title}{ext}: %+v", grant)
	}
	base := a.server.URL + "/content/v1/versions/" + f.Ref.Version + "/"
	get := func(rangeHeader string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+grant.URL, nil)
		must(t, err)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		response, err := http.DefaultClient.Do(req)
		must(t, err)
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		must(t, err)
		return response, body
	}
	response, body := get("")
	disposition, params, err := mime.ParseMediaType(response.Header.Get("Content-Disposition"))
	must(t, err)
	if response.StatusCode != 200 || disposition != "attachment" || params["filename"] != grant.Name || !bytes.Equal(body, f.Source) ||
		response.Header.Get("Content-Length") != strconv.Itoa(len(f.Source)) || response.Header.Get("ETag") == "" {
		t.Fatalf("original download: HTTP%d %v length %d grant %+v", response.StatusCode, response.Header, len(body), grant)
	}
	partial, slice := get("bytes=10-99")
	if partial.StatusCode != http.StatusPartialContent || !bytes.Equal(slice, f.Source[10:100]) {
		t.Fatalf("original download range: HTTP%d with %d bytes", partial.StatusCode, len(slice))
	}
	config, err := a.cfg.MediaKinds()
	must(t, err)
	reg, err := mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	ref, err := reg.Ref(f.Ref.Kind, f.Ref.Version)
	must(t, err)
	manifest, _, err := mustManifests(t, f.storage.store, reg).Get(t.Context(), ref)
	must(t, err)
	file, found := manifest.Get("source.mp4")
	if !found || layout.BlobArea(file.Blob) != layout.AreaInternal || file.Master == nil || file.Master.Blob != file.Blob {
		t.Fatalf("the released original moved, or is not its own master: %+v", file)
	}
	item, err := reg.Item(ref)
	must(t, err)
	_, hash, _ := layout.SplitBlobRef(file.Blob)
	for obj, err := range f.storage.store.List(t.Context(), item.Prefix()) {
		must(t, err)
		if strings.HasSuffix(obj.Key, "/"+hash) && obj.Key != item.Prefix()+file.Blob {
			t.Fatalf("the original is stored twice: %s", obj.Key)
		}
	}
	policy.denied.Store(true)
	_, err = reader.GetVersionDownload(t.Context(), f.Ref.Version)
	requireError(t, err, 403, "download_unavailable")
	if refused, _ := get(""); refused.StatusCode == http.StatusOK {
		t.Fatal("a granted transfer outlived the policy's refusal")
	}
	policy.denied.Store(false)
	// Withdrawal closes the transfer: the version is no longer released.
	_, err = a.engine.Client().PostContentUnpublish(t.Context(), f.Ref.ID)
	must(t, err)
	waitForWithin(t, 45*time.Second, func() bool {
		response, _ := get("")
		return response.StatusCode != http.StatusOK
	})
}

// A gallery whose page source cannot be read must refuse the download up
// front, before a link is issued or the viewer's daily download is spent.
func TestZIPDownloadRefusesUnreadablePagesBeforeCharging(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	storage := attachMedia(t, w, a, func(c *ck.Config) {
		kind := &c.Media.Config.Kinds[0]
		kind.Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
		kind.Private = append(kind.Private,
			media.Private{Name: "archive-pages", From: "pages/{name}", To: "download-pages/{name}{ext}", Image: &media.Image{Format: media.ImageFormatSource}})
		c.Media.Downloads = versions.Downloads{Anonymous: []versions.Quota{{Limit: 1, Per: 24 * time.Hour}}}
	})
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Unreadable gallery")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
	must(t, err)
	awaitMediaReady(t, admin, ref.Media())
	_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)

	config, err := a.cfg.MediaKinds()
	must(t, err)
	registry, err := mediastore.NewRegistry(config, mediastore.Hooks{})
	must(t, err)
	target, err := registry.Ref(ref.Kind, ref.Version)
	must(t, err)
	item, err := registry.Item(target)
	must(t, err)
	reader := a.client("")
	waitFor(t, func() bool {
		body, _, err := storage.store.Get(t.Context(), item.ManifestKey(), media.GetOptions{})
		must(t, err)
		stored, err := io.ReadAll(body)
		body.Close()
		must(t, err)
		manifest, err := mediastore.DecodeManifest(stored)
		must(t, err)
		page, ok := manifest.Get("download-pages/one.png")
		return ok && page.Blob != ""
	})
	// Point the archive's page at an area the layout does not accept.
	body, _, err := storage.store.Get(t.Context(), item.ManifestKey(), media.GetOptions{})
	must(t, err)
	stored, err := io.ReadAll(body)
	body.Close()
	must(t, err)
	manifest, err := mediastore.DecodeManifest(stored)
	must(t, err)
	for i, f := range manifest.Files {
		if f.Path == "download-pages/one.png" {
			_, name, _ := layout.SplitBlobRef(f.Blob)
			manifest.Files[i].Blob = "future/" + name
		}
	}
	rewritten, err := json.Marshal(manifest)
	must(t, err)
	_, err = storage.store.Put(t.Context(), item.ManifestKey(), bytes.NewReader(rewritten), int64(len(rewritten)), media.PutOptions{ContentType: "application/json"})
	must(t, err)
	// Reads trust the item cache's revision: drop its row, as a rebuild
	// would find it, so the next read fetches the rewritten manifest.
	_, err = w.pool.Exec(t.Context(), `DELETE FROM `+pgx.Identifier{w.schema, "content_media_items"}.Sanitize()+` WHERE content_id=$1`, ref.Version)
	must(t, err)

	// Twice under a one-download quota: a charged refusal would make the second 429.
	for range 2 {
		_, err = reader.GetVersionDownload(t.Context(), ref.Version)
		requireError(t, err, http.StatusConflict, "no_download")
	}
}

// billingOff fails every read, as a host whose billing is down or switched off does.
type billingOff struct{ reads atomic.Int32 }

func (b *billingOff) Held(context.Context, string, access.Query) (access.Answer, error) {
	b.reads.Add(1)
	return access.Answer{}, errors.New("billing is off")
}

// With Doujins' tiers, quotas and download policy, a billing outage decides a
// member's download as for a viewer holding no unclaimed tier: a free gallery
// downloads and transfers on the user quota, a paid one stays refused,
// and a paid gallery's page costs one billing read.
func TestMemberReadsWhileBillingIsDown(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Content.Tiers, c.Content.TokenClaims = []string{"premium"}, []string{"premium"} })
	a := w.apps[0]
	off := &billingOff{}
	a.deps.Billing, a.deps.Downloads = off, &transferDownloadPolicy{}
	attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
		c.Media.Downloads = versions.Downloads{
			Anonymous: []versions.Quota{{Limit: 2, Per: 24 * time.Hour}},
			User:      []versions.Quota{{Limit: 10, Per: 24 * time.Hour}},
			Tiers:     []versions.TierQuota{{Tier: "premium", Quotas: []versions.Quota{{Limit: 200, Per: 24 * time.Hour}}}},
		}
	})
	admin := a.engine.Client()
	publish := func(title string, rule access.Rule) (content, version string) {
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "gallery", Access: &rule, Versions: []catalog.VersionInput{{Languages: []string{"en"}, Access: &rule, Text: map[string]catalog.VersionText{"en": {Title: title}}}}})
		must(t, err)
		ref := versionRef{Kind: "gallery", ID: item.ID, Version: item.Versions[0].ID}
		_, err = admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(chapterImage(t, 41))}})
		must(t, err)
		awaitMediaReady(t, admin, ref.Media())
		_, err = admin.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, item.ID, ref.Version)
		return item.ID, ref.Version
	}
	freeContent, freeVersion := publish("Free while billing is down", access.Rule{Level: access.Public})
	paidContent, paidVersion := publish("Paid while billing is down", access.Rule{Level: access.TierLevel, Tiers: []string{"premium"}})
	_, token := w.person(t, 0)
	member := a.client(token)
	d := versionDownloads{t: t, app: a, content: freeContent}
	d.open(freeVersion, d.grant(member, freeVersion))
	_, err := member.GetVersionDownload(t.Context(), paidVersion)
	requireError(t, err, http.StatusForbidden, "forbidden")
	if off.reads.Load() == 0 {
		t.Fatal("the member's downloads never asked billing")
	}
	off.reads.Store(0)
	locked, err := member.GetContent(t.Context(), paidContent, ck.GetContentQuery{})
	must(t, err)
	if locked.Decision.Allowed || !locked.Decision.Unknown {
		t.Fatalf("a paid page must stay locked with an unknown decision during the outage: %+v", locked.Decision)
	}
	if n := off.reads.Load(); n != 1 {
		t.Fatalf("a paid page asked billing %d times during the outage, want once", n)
	}
}

// Download tickets are signed with the delivery ring's current key and verify
// under its previous one: a ticket from before a rotation still transfers,
// and stops once the previous key is dropped.
func TestDeliveryRotationKeepsTickets(t *testing.T) {
	// A gallery's pages ZIP is a ticketed transfer, as a video's original is.
	g := newReleasedGallery(t, nil, chapterImage(t, 21))
	g.publish(t)
	g.awaitReleased(t)
	a := g.app
	ref := g.ref
	restart := func(t *testing.T, signing, previous string) {
		t.Helper()
		a.server.Close()
		must(t, a.engine.Close(t.Context()))
		a.cfg.Media.Delivery.SigningKey, a.cfg.Media.Delivery.PreviousKey = signing, previous
		a.deps.Downloads = &transferDownloadPolicy{}
		var err error
		a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
		must(t, err)
		a.server = mountEngine(t, a.engine)
		must(t, a.engine.StartJobs(t.Context()))
	}
	ticket := func(t *testing.T) string {
		t.Helper()
		var grant versions.FileDownload
		waitForWithin(t, 45*time.Second, func() bool {
			reply, err := a.client("").GetVersionDownload(t.Context(), ref.Version)
			must(t, err)
			if reply.Status == http.StatusAccepted {
				return false
			}
			must(t, reply.Decode(&grant))
			return grant.URL != ""
		})
		if !strings.HasPrefix(grant.URL, "archive?") {
			t.Fatalf("download is not a ticketed transfer: %s", grant.URL)
		}
		return grant.URL
	}
	transfer := func(t *testing.T, ticket string) int {
		t.Helper()
		response, err := http.Get(a.server.URL + "/content/v1/versions/" + ref.Version + "/" + ticket)
		must(t, err)
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		must(t, err)
		return response.StatusCode
	}
	original := g.storage.signing
	restart(t, original, "")
	old := ticket(t)
	if code := transfer(t, old); code != http.StatusOK {
		t.Fatalf("fresh ticket transferred HTTP%d", code)
	}
	secret := make([]byte, 32)
	_, err := rand.Read(secret)
	must(t, err)
	rotated := "rotated:" + base64.StdEncoding.EncodeToString(secret)
	restart(t, rotated, original)
	if code := transfer(t, old); code != http.StatusOK {
		t.Fatalf("ticket signed before the rotation transferred HTTP%d under its previous key", code)
	}
	fresh := ticket(t)
	if code := transfer(t, fresh); code != http.StatusOK {
		t.Fatalf("ticket after the rotation transferred HTTP%d", code)
	}
	restart(t, rotated, "")
	if code := transfer(t, old); code != http.StatusNotFound {
		t.Fatalf("ticket of a dropped key transferred HTTP%d", code)
	}
	if code := transfer(t, fresh); code != http.StatusOK {
		t.Fatalf("current-key ticket transferred HTTP%d", code)
	}
}

// sendBufferListener keeps each accepted connection's socket send buffer
// small, so a slow reader holds the server's writes instead of the kernel.
type sendBufferListener struct{ net.Listener }

func (l sendBufferListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4096)
	}
	return c, err
}

func TestDownloadOutlivesHostWriteTimeout(t *testing.T) {
	// Hosts run their API servers with a WriteTimeout. A download a slow
	// client reads for longer than that still completes byte for byte.
	const writeTimeout = 2 * time.Second
	f := newTinyHLSConfiguredFixture(t, false, nil)
	a := f.app
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.deps.Downloads = &transferDownloadPolicy{}
	var err error
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	routes, err := a.engine.Routes(ck.Routes{Prefix: "/content", Groups: a.engine.RouteGroups()})
	must(t, err)
	mux := http.NewServeMux()
	for _, route := range routes {
		mux.Handle(route.Path, route.Handler)
	}
	host := httptest.NewUnstartedServer(withSessionProofs(t, mux))
	host.Config.WriteTimeout = writeTimeout
	host.Listener = sendBufferListener{host.Listener}
	host.Start()
	t.Cleanup(host.Close)
	a.server = host
	must(t, a.engine.StartJobs(t.Context()))
	if len(f.Source) < 32<<10 {
		t.Fatalf("a %d-byte source fits in the socket buffers; the download would never wait on the reader", len(f.Source))
	}
	t.Run("CK-J13-S11_a_slow_download_outlives_the_host_servers_WriteTimeout", func(t *testing.T) {
		var grant versions.FileDownload
		waitForWithin(t, 45*time.Second, func() bool {
			reply, err := a.client("").GetVersionDownload(t.Context(), f.Ref.Version)
			must(t, err)
			if reply.Status == http.StatusAccepted {
				return false
			}
			must(t, reply.Decode(&grant))
			return grant.URL != ""
		})
		// A small receive buffer, read a KiB at a time over about 2.5 write timeouts.
		dialer := &net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
			var set error
			if err := c.Control(func(fd uintptr) { set = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) }); err != nil {
				return err
			}
			return set
		}}
		slow := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext, DisableCompression: true}}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+"/content/v1/versions/"+f.Ref.Version+"/"+grant.URL, nil)
		must(t, err)
		response, err := slow.Do(req)
		must(t, err)
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("download: HTTP%d", response.StatusCode)
		}
		pause := 5 * writeTimeout / 2 / time.Duration(len(f.Source)/1024+1)
		start := time.Now()
		var got bytes.Buffer
		chunk := make([]byte, 1024)
		for {
			n, err := response.Body.Read(chunk)
			got.Write(chunk[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("download cut after %d of %d bytes and %v: %v", got.Len(), len(f.Source), time.Since(start), err)
			}
			time.Sleep(pause)
		}
		if elapsed := time.Since(start); elapsed <= writeTimeout || !bytes.Equal(got.Bytes(), f.Source) {
			t.Fatalf("download: %d of %d bytes in %v (write timeout %v)", got.Len(), len(f.Source), elapsed, writeTimeout)
		}
	})
}
