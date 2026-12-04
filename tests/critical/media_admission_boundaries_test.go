package critical_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media"
	"github.com/open-rails/contentkit/media/gateway"
	"github.com/open-rails/contentkit/media/token"
	"github.com/open-rails/contentkit/media/versions"
	"github.com/redis/go-redis/v9"
)

func TestMediaAdmissionBoundaries(t *testing.T) {
	t.Run("CK-J09-S04_entity_cover_admits_64_MiB_and_refuses_more", func(t *testing.T) {
		m := newResilientMedia(t)
		_, credential, entity := ownedChannel(t, m.world, m.app, "Cover size boundary")
		client := m.app.client(credential)
		request := media.PresignBody{Ref: media.RefBody{Kind: "channel", ID: string(entity.ID)}, Path: "cover/large.png", Type: "image/png", Size: 64 << 20, SHA256: strings.Repeat("ab", 32)}
		plan, err := client.PostMediaUploadPresign(t.Context(), request)
		must(t, err)
		if plan.Put == nil || plan.Multipart != nil {
			t.Fatal("64 MiB entity cover was not admitted as a single PUT")
		}
		request.Size++
		_, err = client.PostMediaUploadPresign(t.Context(), request)
		requireError(t, err, 413, "too_large")
	})
	t.Run("CK-J10-S04_expired_issuer_ticket_cannot_read_complete_abort_or_presign_parts", func(t *testing.T) {
		m := newResilientMedia(t)
		client := m.app.engine.Client()
		ref := galleryRef(t, client, "Expiring multipart capability")
		plan, err := client.PostMediaUploadPresign(t.Context(), media.PresignBody{Ref: ref.Media(), Path: "attachments/expiry.txt", Type: "text/plain", Size: media.MaxSinglePut + 1, SHA256: strings.Repeat("ab", 32)})
		must(t, err)
		if plan.Multipart == nil {
			t.Fatal("large source was not allocated as multipart")
		}
		original := media.TicketBody{Ticket: plan.Multipart.Ticket}
		_, err = client.PostMediaUploadPartsList(t.Context(), original)
		must(t, err)
		// This is a legitimate issuer-owned expired credential for the real
		// stored upload, not a malformed signature or an absent object. The
		// normal engine lifetime is24h, so never sleep that long in CI.
		payload, _, ok := strings.Cut(original.Ticket, ".")
		if !ok {
			t.Fatal("issuer ticket has no signed payload")
		}
		data, err := base64.RawURLEncoding.DecodeString(payload)
		must(t, err)
		var claims map[string]json.RawMessage
		must(t, json.Unmarshal(data, &claims))
		expires := time.Now().Truncate(time.Second)
		claims["e"], err = json.Marshal(expires.Unix())
		must(t, err)
		data, err = json.Marshal(claims)
		must(t, err)
		payload = base64.RawURLEncoding.EncodeToString(data)
		ring, err := token.NewRing(m.storage.key, nil)
		must(t, err)
		expired := media.TicketBody{Ticket: payload + "." + ring.Sign("upload|"+payload, expires)}
		_, err = client.PostMediaUploadPartsList(t.Context(), expired)
		requireError(t, err, 400, "invalid_request")
		_, err = client.PostMediaUploadParts(t.Context(), media.PartsBody{Ticket: expired.Ticket, Parts: []media.PartBody{{Number: 1, Size: media.MinPartSize, SHA256: strings.Repeat("cd", 32)}}})
		requireError(t, err, 400, "invalid_request")
		_, err = client.PostMediaUploadComplete(t.Context(), expired)
		requireError(t, err, 400, "invalid_request")
		err = client.PostMediaUploadAbort(t.Context(), expired)
		requireError(t, err, 400, "invalid_request")
		listed, err := client.PostMediaUploadPartsList(t.Context(), original)
		must(t, err)
		if len(listed.Parts) != 0 {
			t.Fatal("expired credential changed the multipart upload")
		}
		read, err := client.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(read.Files) != 0 {
			t.Fatal("expired ticket published bytes")
		}
		must(t, client.PostMediaUploadAbort(t.Context(), original))
		_, err = client.PostMediaUploadPartsList(t.Context(), original)
		requireError(t, err, 404, "not_found")
	})
	t.Run("CK-J09-S03_two_apps_share_storage_without_sharing_upload_allocations", func(t *testing.T) {
		m := newResilientMedia(t)
		b := m.apps[1]
		b.server.Close()
		must(t, b.engine.Close(t.Context()))
		workerSchema, hostSchema := m.schema+"_other_worker", m.schema+"_other_river"
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			for _, schema := range []string{workerSchema, hostSchema} {
				_, err := m.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
				if err != nil {
					t.Errorf("drop second app queue: %v", err)
				}
			}
		})
		gw := m.storage.gatewayConfig
		gw.Routes = []gateway.Route{{Host: "127.0.0.1", Bucket: m.storage.bucket}}
		handler, err := gateway.New(gw)
		must(t, err)
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		config := *m.app.cfg.Media
		config.BaseURL = server.URL
		config.WorkerSchema = workerSchema
		b.cfg.Media = &config
		b.cfg.Database.RiverSchema = hostSchema
		b.cfg.Database.SkipMigrations = false
		b.deps.Store = m.app.deps.Store // the same physical bucket and S3 connection
		must(t, ck.MigratePostgres(t.Context(), m.pool, b.cfg))
		b.cfg.Database.SkipMigrations = true
		b.engine, err = ck.New(t.Context(), b.cfg, b.deps)
		must(t, err)
		b.server = mountEngine(t, b.engine)
		must(t, b.engine.StartJobs(t.Context()))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			b.server.Close()
			if err := b.engine.Close(ctx); err != nil {
				t.Errorf("close second app: %v", err)
			}
		})
		user, credential := m.person(t, 0)
		for _, app := range []*application{m.app, b} {
			authtest.GrantRole(t, m.tenant[0], app.group, iam.UserSubject(user.ID), m.writer)
		}
		first, second := m.app.client(credential), b.client(credential)
		firstRef, secondRef := galleryRef(t, first, "App A media"), galleryRef(t, second, "App B media")
		aUpload := stageFile(t, first, firstRef.Media(), "pages/a.png", imageBytes(t))
		bUpload := stageFile(t, second, secondRef.Media(), "pages/b.png", imageBytes(t))
		_, err = first.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: firstRef.Media(), OperationID: uuid.NewString(), Ops: []media.Op{aUpload}})
		must(t, err)
		_, err = second.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: secondRef.Media(), OperationID: uuid.NewString(), Ops: []media.Op{bUpload}})
		must(t, err)
		_, err = second.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: firstRef.Media(), OperationID: uuid.NewString(), Ops: []media.Op{aUpload}})
		requireError(t, err, 403, "forbidden")
		stolen := aUpload
		stolen.Path = "pages/stolen.png"
		_, err = second.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: secondRef.Media(), OperationID: uuid.NewString(), Ops: []media.Op{stolen}})
		requireError(t, err, 409, "not_uploaded")
		_, err = second.GetMedia(t.Context(), firstRef.Kind, firstRef.Version, ck.GetMediaQuery{Editor: true})
		requireError(t, err, 404, "not_found")
		for _, control := range []struct {
			client *ck.Client
			ref    versionRef
			path   string
		}{{first, firstRef, aUpload.Path}, {second, secondRef, bUpload.Path}} {
			read, err := control.client.GetMedia(t.Context(), control.ref.Kind, control.ref.Version, ck.GetMediaQuery{Editor: true})
			must(t, err)
			requireMediaPaths(t, read, control.path)
		}
	})
	t.Run("CK-J03-S11_content_staff_skip_the_commit_limit", func(t *testing.T) {
		w := newWorld(t)
		a := w.apps[0]
		attachMedia(t, w, a, func(c *ck.Config) {
			c.Media.CommitLimit = ck.RateLimitConfig{PerSecond: 0.001, Burst: 1}
		})
		commitTwice := func(role iam.Role) error {
			user, token := w.person(t, 0)
			authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(user.ID), role)
			client := a.client(token)
			ref := galleryRef(t, client, "Commit limit")
			for i, name := range []string{"pages/one.png", "pages/two.png"} {
				op := stageFile(t, client, ref.Media(), name, imageBytes(t))
				if _, err := client.PostMediaUploadCommit(t.Context(), media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{op}}); err != nil {
					if i == 0 {
						t.Fatalf("first commit: %v", err)
					}
					return err
				}
			}
			return nil
		}
		must(t, commitTwice(w.writer))
		requireError(t, commitTwice(w.contributor), 429, "rate_limited")
	})
	t.Run("CK-J03-S10_media_read_limit_is_per_viewer", func(t *testing.T) {
		w := newWorld(t)
		a := w.apps[0]
		b := w.apps[1]
		// Without Redis, each engine's limit is in-process, so the cross-app check cannot catch a shared counter.
		if addr := os.Getenv("CONTENTKIT_CRITICAL_REDIS"); addr != "" {
			rdb := redis.NewClient(&redis.Options{Addr: addr})
			t.Cleanup(func() { _ = rdb.Close() })
			a.deps.Redis = rdb
			b.deps.Redis = rdb
		}
		attachMedia(t, w, a, func(c *ck.Config) {
			c.Media.ReadLimit = ck.RateLimitConfig{PerSecond: 1, Burst: 2}
			c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
			c.Media.Downloads = versions.Downloads{Anonymous: []versions.Quota{{Limit: 1, Per: 24 * time.Hour}}}
		})
		admin := a.engine.Client()
		ref := galleryRef(t, admin, "Per-viewer read limit")
		_, err := admin.IngestMedia(t.Context(), nil, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
		must(t, err)
		awaitMediaReady(t, admin, ref.Media())
		_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, admin, ref.ID, ref.Version)

		workerSchema := w.schema + "_other_worker"
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := w.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{workerSchema}.Sanitize()+" CASCADE")
			must(t, err)
		})
		attachMedia(t, w, b, func(c *ck.Config) {
			c.Media.ReadLimit = ck.RateLimitConfig{PerSecond: 1, Burst: 2}
			c.Media.WorkerSchema = workerSchema
			c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
			c.Media.Downloads = versions.Downloads{Anonymous: []versions.Quota{{Limit: 1, Per: 24 * time.Hour}}}
		})
		otherAdmin := b.engine.Client()
		otherRef := galleryRef(t, otherAdmin, "Per-viewer read limit on app B")
		_, err = otherAdmin.IngestMedia(t.Context(), nil, otherRef.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/one.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
		must(t, err)
		awaitMediaReady(t, otherAdmin, otherRef.Media())
		_, err = otherAdmin.PostContentPublish(t.Context(), otherRef.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, b, otherAdmin, otherRef.ID, otherRef.Version)

		_, firstToken := w.person(t, 0)
		_, secondToken := w.person(t, 0)
		first, second := a.client(firstToken), a.client(secondToken)
		// Issue the burst without sleeps or retries that could replenish its allowance.
		for range 2 {
			read, err := first.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
			must(t, err)
			requireMediaPaths(t, read, "reader/one.webp")
		}
		_, err = first.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
		requireError(t, err, 429, "rate_limited")
		var limited *ck.Error
		if !errors.As(err, &limited) || limited.RetryAfter < time.Second {
			t.Fatalf("rate-limited read omitted a positive Retry-After: %v", err)
		}
		read, err := b.client(firstToken).GetMedia(t.Context(), otherRef.Kind, otherRef.Version, ck.GetMediaQuery{})
		must(t, err)
		requireMediaPaths(t, read, "reader/one.webp")
		read, err = second.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
		must(t, err)
		requireMediaPaths(t, read, "reader/one.webp")

		// The apps keep separate download quotas for the same anonymous viewer.
		anonymous := a.client("")
		versionDownloads{t: t, app: a}.grant(anonymous, ref.Version)
		versionDownloads{t: t, app: b}.grant(b.client(""), otherRef.Version)
		_, err = anonymous.GetVersionDownload(t.Context(), ref.Version)
		requireError(t, err, 429, "rate_limited")
	})
}
