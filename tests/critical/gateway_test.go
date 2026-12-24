package critical_test

import (
	"bytes"
	"crypto/sha256"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/media/gateway"
	"github.com/open-rails/contentkit/media/layout"
	"github.com/open-rails/contentkit/media/token"
)

// Gateway fixtures are real objects and public signing APIs. Each refused
// target exists, so a 404 cannot pass merely because a fixture was absent.
func TestGatewayCapabilities(t *testing.T) {
	m := newMediaStorage(t, ck.Scope{TenantID: ck.NewTenantID(), AppID: ck.NewAppID()})
	ring, err := token.NewRing(m.key, nil)
	must(t, err)
	folder := layout.Prefix("gallery", uuid.NewString())
	data := []byte("exact private bytes: 0123456789")
	// Every stored name is a hash; the gateway serves by area, not content.
	name := func() string { sum := sha256.Sum256([]byte(uuid.NewString())); return layout.Hash(sum[:]) }
	first := folder + "private/" + name()
	second := folder + "private/" + name()
	unreleased := folder + "internal/" + name()
	public := folder + "public/" + name()
	seed := func(t *testing.T, key string) {
		t.Helper()
		_, err := m.management.PutObject(t.Context(), &awss3.PutObjectInput{Bucket: &m.bucket, Key: &key, Body: bytes.NewReader(data), ContentType: aws.String("application/octet-stream")})
		must(t, err)
	}
	for _, key := range []string{first, second, unreleased, public, folder + layout.ManifestName, folder + "tmp/u-" + uuid.NewString()} {
		seed(t, key)
	}
	grant := func(key string) string {
		return ring.Sign(privateFileScope(m.bucket, key), time.Now().Add(time.Minute))
	}
	itemToken := func(folder string) string {
		return ring.Sign(token.ItemScope(m.bucket, folder), time.Now().Add(time.Minute))
	}
	request := func(t *testing.T, base, method, key, tok, host string, headers map[string]string) (*http.Response, []byte) {
		t.Helper()
		address := base + "/v1/" + key
		if tok != "" {
			address += "?t=" + url.QueryEscape(tok)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, address, nil)
		must(t, err)
		if host != "" {
			req.Host = host
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		must(t, err)
		return res, body
	}
	deny := func(t *testing.T, key, tok, host string) {
		t.Helper()
		res, body := request(t, m.gateway.URL, "GET", key, tok, host, nil)
		if res.StatusCode != 404 || res.Header.Get("Cache-Control") != "no-store" || bytes.Contains(body, data) {
			t.Fatalf("denial leaked or cached: status=%d headers=%v body=%q", res.StatusCode, res.Header, body)
		}
	}
	control := func(t *testing.T, key, tok string) {
		t.Helper()
		res, body := request(t, m.gateway.URL, "GET", key, tok, "", nil)
		if res.StatusCode != 200 || !bytes.Equal(body, data) {
			t.Fatalf("positive object control: status=%d body=%q", res.StatusCode, body)
		}
	}
	t.Run("CK-J13-S01_item_token_does_not_open_another_item", func(t *testing.T) {
		// There are no per-file tokens: an item's token opens its private/
		// files and nothing of another item.
		control(t, first, grant(first))
		control(t, second, grant(first))
		other := layout.Prefix("gallery", uuid.NewString()) + "private/" + name()
		seed(t, other)
		control(t, other, grant(other))
		deny(t, other, grant(first), "")
		nested := folder + "extra/private/" + name()
		seed(t, nested)
		deny(t, nested, grant(first), "")
	})
	t.Run("CK-J13-S02_item_token_cannot_open_internal_area", func(t *testing.T) {
		item := itemToken(folder)
		control(t, first, item)
		deny(t, unreleased, item, "")
		deny(t, unreleased, ring.Sign(m.bucket+"/"+unreleased, time.Now().Add(time.Minute)), "")
	})
	t.Run("CK-J09-S40_a_cookie_reaches_only_its_items_private_area", func(t *testing.T) {
		get := func(key, cookie string) (*http.Response, []byte) {
			t.Helper()
			var headers map[string]string
			if cookie != "" {
				headers = map[string]string{"Cookie": token.CookieName + "=" + cookie}
			}
			return request(t, m.gateway.URL, "GET", key, "", "", headers)
		}
		cookie := itemToken(folder)
		if res, body := get(first, cookie); res.StatusCode != 200 || !bytes.Equal(body, data) {
			t.Fatalf("an item's cookie did not open its private file: %d %q", res.StatusCode, body)
		}
		otherFolder := layout.Prefix("gallery", uuid.NewString())
		other, staged := otherFolder+"private/"+name(), folder+"tmp/u-"+uuid.NewString()
		seed(t, other)
		seed(t, staged)
		control(t, other, itemToken(otherFolder))
		// Another item's private file, and this item's unreleased files,
		// staged uploads and manifest, stay closed with or without the cookie.
		for _, key := range []string{other, unreleased, staged, folder + layout.ManifestName} {
			for _, c := range []string{"", cookie} {
				if res, body := get(key, c); res.StatusCode != 404 || bytes.Contains(body, data) {
					t.Fatalf("GET %s (cookie %t): %d, want 404", key, c != "", res.StatusCode)
				}
			}
		}
	})
	t.Run("CK-J13-S03_expiry_and_key_rotation", func(t *testing.T) {
		control(t, first, grant(first))
		deny(t, first, ring.Sign(privateFileScope(m.bucket, first), time.Now().Truncate(time.Second)), "")
		newKey := token.Key{ID: "rotated", Secret: bytes.Repeat([]byte{41}, 32)}
		for _, overlap := range []bool{true, false} {
			t.Run(map[bool]string{true: "overlap", false: "removed"}[overlap], func(t *testing.T) {
				var previous *token.Key
				if overlap {
					previous = &m.key
				}
				rotated, err := token.NewRing(newKey, previous)
				must(t, err)
				cfg := m.gatewayConfig
				cfg.Ring = rotated
				handler, err := gateway.New(cfg)
				must(t, err)
				server := httptest.NewServer(handler)
				defer server.Close()
				res, body := request(t, server.URL, "GET", first, grant(first), "", nil)
				want := 404
				if overlap {
					want = 200
				}
				if res.StatusCode != want {
					t.Fatalf("old key: %d want %d", res.StatusCode, want)
				}
				if overlap && !bytes.Equal(body, data) {
					t.Fatal("overlap changed bytes")
				}
				if !overlap && (bytes.Contains(body, data) || res.Header.Get("Cache-Control") != "no-store") {
					t.Fatal("removed rotation key leaked or cached private bytes")
				}
				res, body = request(t, server.URL, "GET", first, rotated.Sign(privateFileScope(m.bucket, first), time.Now().Add(time.Minute)), "", nil)
				if res.StatusCode != 200 || !bytes.Equal(body, data) {
					t.Fatal("current rotation key failed")
				}
			})
		}
	})
	t.Run("CK-J13-S04_host_bucket_and_encoded_traversal_refuse_existing_objects", func(t *testing.T) {
		control(t, first, grant(first))
		deny(t, first, grant(first), "other.invalid")
		// The bucket is the boundary: the same item's token for another
		// app's bucket, through a gateway holding one key, opens nothing.
		deny(t, first, ring.Sign(token.ItemScope("another-app-media", folder), time.Now().Add(time.Minute)), "")
		deny(t, first, ring.Sign(strings.TrimSuffix(folder, "/"), time.Now().Add(time.Minute)), "")
		// A key under a tenant/app prefix is outside the layout.
		prefixed := "tenant/" + uuid.NewString() + "/app/" + uuid.NewString() + "/" + first
		seed(t, prefixed)
		deny(t, prefixed, grant(first), "")
		// Account media is served only from the bucket the Route names for it.
		account := layout.AccountPrefix("user", uuid.NewString()) + "public/" + name()
		seed(t, account)
		deny(t, account, "", "")
		cfg := m.gatewayConfig
		cfg.Routes = slices.Clone(cfg.Routes)
		cfg.Routes[0].Accounts = m.bucket
		handler, err := gateway.New(cfg)
		must(t, err)
		accounts := httptest.NewServer(handler)
		defer accounts.Close()
		if res, body := request(t, accounts.URL, "GET", account, "", "", nil); res.StatusCode != 200 || !bytes.Equal(body, data) {
			t.Fatalf("routed account media: %d", res.StatusCode)
		}
		if _, err := gateway.New(gateway.Config{Endpoint: cfg.Endpoint, AccessKeyID: "k", SecretAccessKey: "s", Ring: ring,
			Routes: []gateway.Route{cfg.Routes[0], cfg.Routes[0]}}); err == nil {
			t.Fatal("a host routed twice was accepted")
		}
		for _, key := range []string{strings.Replace(first, "private/", "private/%2e%2e/private/", 1), strings.Replace(first, "private/", "private%2f", 1), strings.Replace(first, "private/", "%70rivate/", 1)} {
			deny(t, key, grant(first), "")
		}
	})
	t.Run("CK-J13-S05_reserved_and_erasure_fenced_objects_refuse", func(t *testing.T) {
		control(t, first, grant(first))
		for _, key := range []string{folder + layout.ManifestName, folder + "tmp/u-" + uuid.NewString(), folder + "internal/" + name(), folder + "public/" + layout.FenceName} {
			seed(t, key)
			deny(t, key, itemToken(folder), "")
		}
		// The last seeded object is the durable erasure fence. Old signed
		// URLs and public renditions must now fail even while bytes remain.
		deny(t, first, grant(first), "")
		deny(t, public, "", "")
		_, err := m.management.DeleteObject(t.Context(), &awss3.DeleteObjectInput{Bucket: &m.bucket, Key: aws.String(folder + "public/" + layout.FenceName)})
		must(t, err)
		control(t, first, grant(first))
	})
	t.Run("CK-J13-S06_get_head_range_and_conditional_preserve_bytes", func(t *testing.T) {
		tok := grant(first)
		res, body := request(t, m.gateway.URL, "GET", first, tok, "", nil)
		if res.StatusCode != 200 || !bytes.Equal(body, data) || res.Header.Get("ETag") == "" {
			t.Fatal("GET bytes or ETag missing")
		}
		etag := res.Header.Get("ETag")
		res, body = request(t, m.gateway.URL, "HEAD", first, tok, "", nil)
		if res.StatusCode != 200 || len(body) != 0 || res.ContentLength != int64(len(data)) {
			t.Fatalf("HEAD: %d %d %d", res.StatusCode, len(body), res.ContentLength)
		}
		res, body = request(t, m.gateway.URL, "GET", first, tok, "", map[string]string{"Range": "bytes=2-8"})
		if res.StatusCode != 206 || !bytes.Equal(body, data[2:9]) || res.Header.Get("Content-Range") == "" {
			t.Fatalf("range: %d %q", res.StatusCode, body)
		}
		res, body = request(t, m.gateway.URL, "GET", first, tok, "", map[string]string{"If-None-Match": etag})
		if res.StatusCode != 304 || len(body) != 0 {
			t.Fatalf("conditional: %d %q", res.StatusCode, body)
		}
		res, _ = request(t, m.gateway.URL, "HEAD", first, "", "", nil)
		if res.StatusCode != 404 {
			t.Fatalf("unauthorized HEAD: %d", res.StatusCode)
		}
		for _, headers := range []map[string]string{{"Range": "bytes=2-8"}, {"If-None-Match": etag}} {
			res, body = request(t, m.gateway.URL, "GET", first, "", "", headers)
			if res.StatusCode != 404 || bytes.Contains(body, data[2:9]) || res.Header.Get("Cache-Control") != "no-store" {
				t.Fatal("range or conditional request bypassed private authorization")
			}
		}
	})
	t.Run("CK-J13-S08_cors_cache_and_download_headers", func(t *testing.T) {
		address := m.gateway.URL + "/v1/" + first + "?t=" + url.QueryEscape(grant(first)) + "&dl=" + url.QueryEscape("report \"quoted\".txt")
		downloaded, err := http.Get(address)
		must(t, err)
		_, err = io.Copy(io.Discard, downloaded.Body)
		downloaded.Body.Close()
		must(t, err)
		if downloaded.StatusCode != 200 || downloaded.Header.Get("Content-Disposition") != "attachment" || downloaded.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("download policy: %d %v", downloaded.StatusCode, downloaded.Header)
		}
		pngBytes := imageBytes(t)
		pngSum := sha256.Sum256(pngBytes)
		pngKey := folder + "private/" + layout.Hash(pngSum[:])
		_, err = m.management.PutObject(t.Context(), &awss3.PutObjectInput{Bucket: &m.bucket, Key: &pngKey, Body: bytes.NewReader(pngBytes), ContentType: aws.String("image/png")})
		must(t, err)
		address = m.gateway.URL + "/v1/" + pngKey + "?t=" + url.QueryEscape(grant(pngKey)) + "&dl=report.png"
		downloaded, err = http.Get(address)
		must(t, err)
		got, err := io.ReadAll(downloaded.Body)
		downloaded.Body.Close()
		must(t, err)
		disposition, parameters, err := mime.ParseMediaType(downloaded.Header.Get("Content-Disposition"))
		must(t, err)
		if downloaded.StatusCode != 200 || disposition != "attachment" || parameters["filename"] != "report.png" || !bytes.Equal(got, pngBytes) {
			t.Fatalf("typed download did not preserve allowed filename and bytes: %d %v", downloaded.StatusCode, downloaded.Header)
		}
		res, _ := request(t, m.gateway.URL, "GET", first, grant(first), "", map[string]string{"Origin": "https://critical.invalid"})
		if res.Header.Get("Access-Control-Allow-Origin") != "https://critical.invalid" || res.Header.Get("Access-Control-Allow-Credentials") != "true" || !strings.HasPrefix(res.Header.Get("Cache-Control"), "private,") {
			t.Fatalf("private policy: %v", res.Header)
		}
		res, _ = request(t, m.gateway.URL, "GET", first, grant(first), "", map[string]string{"Origin": "https://evil.invalid"})
		if res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("private CORS response authorized a foreign origin")
		}
		res, _ = request(t, m.gateway.URL, "GET", public, "", "", map[string]string{"Origin": "https://evil.invalid"})
		if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "" || !strings.HasPrefix(res.Header.Get("Cache-Control"), "public,") {
			t.Fatalf("public policy: %v", res.Header)
		}
		const (
			immutablePublic  = "public, max-age=31536000, immutable"
			immutablePrivate = "private, max-age=31536000, immutable"
		)
		for _, c := range []struct {
			name, method, key, tok string
			headers                map[string]string
			status                 int
			want                   string
		}{
			{"public", "GET", public, "", nil, 200, immutablePublic},
			{"public HEAD", "HEAD", public, "", nil, 200, immutablePublic},
			{"public range", "GET", public, "", map[string]string{"Range": "bytes=0-3"}, 206, immutablePublic},
			{"private", "GET", first, grant(first), nil, 200, immutablePrivate},
			{"private range", "GET", first, grant(first), map[string]string{"Range": "bytes=0-3"}, 206, immutablePrivate},
			{"unsatisfiable range", "GET", public, "", map[string]string{"Range": "bytes=999999-"}, 416, "no-store"},
			{"private denial", "GET", first, "", nil, 404, "no-store"},
		} {
			res, _ := request(t, m.gateway.URL, c.method, c.key, c.tok, "", c.headers)
			if res.StatusCode != c.status || res.Header.Get("Cache-Control") != c.want {
				t.Fatalf("%s: status=%d Cache-Control=%q, want %d %q", c.name, res.StatusCode, res.Header.Get("Cache-Control"), c.status, c.want)
			}
			// A CDN that ignores "private" must still not store a tokened answer.
			cdn := ""
			if strings.HasPrefix(c.want, "private,") {
				cdn = "no-store"
			}
			if res.Header.Get("CDN-Cache-Control") != cdn || res.Header.Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("%s: CDN-Cache-Control=%q Referrer-Policy=%q, want %q and no-referrer", c.name, res.Header.Get("CDN-Cache-Control"), res.Header.Get("Referrer-Policy"), cdn)
			}
		}
		fresh, _ := request(t, m.gateway.URL, "GET", public, "", "", nil)
		notModified, _ := request(t, m.gateway.URL, "GET", public, "", "", map[string]string{"If-None-Match": fresh.Header.Get("ETag")})
		if notModified.StatusCode != 304 || notModified.Header.Get("Cache-Control") != immutablePublic {
			t.Fatalf("revalidation: status=%d Cache-Control=%q", notModified.StatusCode, notModified.Header.Get("Cache-Control"))
		}
		res, _ = request(t, m.gateway.URL, "OPTIONS", first, "", "", map[string]string{"Origin": "https://critical.invalid", "Access-Control-Request-Method": "GET"})
		if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "https://critical.invalid" {
			t.Fatalf("preflight: %d %v", res.StatusCode, res.Header)
		}
	})
}
