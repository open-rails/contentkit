package critical_test

import (
	"bytes"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
	"time"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
)

func TestMediaHLSAuthorization(t *testing.T) {
	t.Run("CK-J13-S07_HLS_children_and_segment_capabilities_remain_content_scoped", func(t *testing.T) {
		f := newTinyHLSFixture(t, true)
		readSegment := func(address string, want int) []byte {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
			must(t, err)
			req.Header.Set("Range", "bytes=0-31")
			response, err := http.DefaultClient.Do(req)
			must(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			must(t, err)
			if response.StatusCode != want {
				t.Fatalf("segment response %d want%d: %s", response.StatusCode, want, body)
			}
			if want == 206 && (len(body) != 32 || !bytes.Contains(body, []byte("ftyp"))) {
				t.Fatalf("HLS initialization bytes are not real MP4: %q", body)
			}
			if want == 404 && response.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("private refusal was cacheable: %v", response.Header)
			}
			return body
		}
		readSegment(f.SegmentURL, 206)
		// The unversioned API serves non-content media kinds. It is not a
		// parent/default-edition alias for content kinds that require versions.
		site := f.addSiteClip(t)
		for _, playlist := range []string{f.MasterPath, f.ChildPath} {
			read, err := f.app.engine.Client().GetMediaHls(t.Context(), site.Kind, site.ID, playlist, ck.GetMediaHlsQuery{})
			must(t, err)
			if read.Status != 200 || !bytes.HasPrefix(read.Body, []byte("#EXTM3U")) {
				t.Fatalf("unversioned HLS contract failed: %+v", read)
			}
			_, err = f.app.client("").GetMediaHls(t.Context(), site.Kind, site.ID, playlist, ck.GetMediaHlsQuery{})
			requireError(t, err, 404, "not_found")
		}
		_, err := f.app.engine.Client().GetMediaHls(t.Context(), f.Ref.Kind, f.Ref.ID, f.MasterPath, ck.GetMediaHlsQuery{})
		requireError(t, err, 404, "not_found")
		firstURL, err := url.Parse(f.SegmentURL)
		must(t, err)
		unsigned := *firstURL
		unsigned.RawQuery = ""
		readSegment(unsigned.String(), 404)
		other := f.addClip(t, "Another real HLS item")
		child, err := f.Reader.GetMediaHls(t.Context(), other.Kind, other.Version, f.ChildPath, ck.GetMediaHlsQuery{})
		must(t, err)
		otherURL, err := url.Parse(playlistURIForTest(t, child.Body))
		must(t, err)
		readSegment(otherURL.String(), 206)
		otherURL.RawQuery = firstURL.RawQuery
		readSegment(otherURL.String(), 404)
		// A version is its own item: its parent's id reaches no playlist.
		_, err = f.Reader.GetMediaHls(t.Context(), other.Kind, other.ID, f.ChildPath, ck.GetMediaHlsQuery{})
		requireError(t, err, 404, "not_found")
		_, err = f.app.engine.Client().PostContentUnpublish(t.Context(), f.Ref.ID)
		must(t, err)
		for _, playlist := range []string{f.MasterPath, f.ChildPath} {
			_, err = f.app.client("").GetMediaHls(t.Context(), f.Ref.Kind, f.Ref.Version, playlist, ck.GetMediaHlsQuery{})
			requireError(t, err, 404, "not_found")
		}
		// The old item token remains cryptographically valid, but durable
		// withdrawal must remove the object it used to authorize at origin.
		deadline := time.Now().Add(45 * time.Second)
		for {
			response, err := http.Get(f.SegmentURL)
			must(t, err)
			response.Body.Close()
			if response.StatusCode == http.StatusNotFound {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("withdrawal left the old HLS origin readable: %d", response.StatusCode)
			}
			time.Sleep(50 * time.Millisecond)
		}
		// The other item's positive control stays readable after this item's
		// completed withdrawal. It does not share the withdrawn item's scope.
		_, err = f.Reader.GetMediaHls(t.Context(), other.Kind, other.Version, f.ChildPath, ck.GetMediaHlsQuery{})
		must(t, err)
		// Location rules cover HLS playlists as they do media reads, editor flag
		// or not. A public clip, so that only the rule can refuse a visitor.
		t.Run("CK-J07-S66_editor_flag_does_not_lift_location_rules_on_HLS", func(t *testing.T) {
			f.private = false
			f.setReader()
			ref := f.addClip(t, "Location-ruled clip")
			admin := f.app.engine.Client()
			blocked := f.app.engine.VisitorClient(netip.MustParseAddr("203.0.113.45"), "")
			uncovered := f.app.engine.VisitorClient(netip.MustParseAddr("203.0.114.45"), "")
			rule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}}, Target: "content", ContentIDs: []string{ref.ID}, Domains: []string{"main"}, Enabled: true})
			must(t, err)
			for _, editor := range []bool{false, true} {
				_, err := blocked.GetMediaHls(t.Context(), ref.Kind, ref.Version, f.MasterPath, ck.GetMediaHlsQuery{Editor: editor})
				requireError(t, err, 404, "not_found")
			}
			master, err := uncovered.GetMediaHls(t.Context(), ref.Kind, ref.Version, f.MasterPath, ck.GetMediaHlsQuery{Editor: true})
			must(t, err)
			if master.Status != 200 || len(master.Body) == 0 {
				t.Fatalf("uncovered visitor lost the published playlist: %d", master.Status)
			}
			must(t, admin.DeleteModerationLocationRule(t.Context(), rule.ID))
		})
	})
}
