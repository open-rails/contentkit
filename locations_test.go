package contentkit

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/locationpolicy"
)

func TestLocationRequestReaderBoundary(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	geo, err := locationpolicy.Open("", log)
	if err != nil {
		t.Fatal(err)
	}
	defer geo.Close()
	pool, err := pgxpool.New(t.Context(), "postgres://localhost/unused")
	if err != nil {
		t.Fatal(err)
	}
	// A closed pool makes an attempted policy read fail without a database.
	pool.Close()
	e := &Engine{cfg: Config{Scope: &Scope{}}, geo: geo, pool: pool, log: log}
	modules := map[httpapi.Module]http.Handler{}
	for _, m := range httpapi.Modules {
		modules[m] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}
	h := e.dispatch("", modules, nil)
	for _, path := range []string{
		"/v1/manage", "/v1/manage/article", "/v1/manage/article/count",
		"/v1/versions?ids=version", "/v1/events", "/v1/comments/admin",
		"/v1/moderation/held", "/v1/moderation/location-rules",
		"/v1/manage/search-suggestions", "/v1/manage/entities", "/v1/manage/channels",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusNoContent {
				t.Fatalf("staff route read location policy: status %d, %s", w.Code, w.Body.String())
			}
		})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/contents/item", nil))
	if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("reader refusal: status %d, headers %v", w.Code, w.Header())
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != httpapi.CodeInternal || body.Error != httpapi.Message(httpapi.CodeInternal) {
		t.Fatalf("reader refusal body: %+v", body)
	}

	// Non-GET/HEAD reader/user interaction and discovery writes must also consult
	// location policy so whole-site geo/IP blocks cannot be bypassed via mutations.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/contents/item/comments"},
		{http.MethodPatch, "/v1/comments/cid"},
		{http.MethodDelete, "/v1/comments/cid"},
		{http.MethodPost, "/v1/comments/cid/like"},
		{http.MethodPost, "/v1/contents/item/favorite"},
		{http.MethodDelete, "/v1/contents/item/favorite"},
		{http.MethodPost, "/v1/contents/item/like"},
		{http.MethodDelete, "/v1/contents/item/reaction"},
		{http.MethodPost, "/v1/activity"},
		{http.MethodPut, "/v1/contents/item/hidden"},
		{http.MethodDelete, "/v1/contents/item/hidden"},
		{http.MethodPatch, "/v1/me/content-filters"},
		{http.MethodDelete, "/v1/me/history"},
		{http.MethodDelete, "/v1/me/searches"},
		{http.MethodPost, "/v1/codes/aliases"},
	} {
		t.Run("blocked_write_"+tc.method+"_"+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("%s %s bypassed location policy check: status %d", tc.method, tc.path, w.Code)
			}
		})
	}

	// Staff, editor, catalog authoring, and moderation routes stay reachable from a blocked IP.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/contents"},
		{http.MethodPatch, "/v1/contents/item"},
		{http.MethodPost, "/v1/contents/item/publish"},
		{http.MethodPost, "/v1/comments/cid/hold"},
		{http.MethodPost, "/v1/comments/cid/release"},
		{http.MethodGet, "/v1/channels/ch/held-comments"},
		{http.MethodPost, "/v1/moderation/location-rules"},
		{http.MethodPut, "/v1/rankings/popular_week"},
	} {
		t.Run("exempt_admin_"+tc.method+"_"+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != http.StatusNoContent {
				t.Fatalf("%s %s unexpectedly read location policy: status %d", tc.method, tc.path, w.Code)
			}
		})
	}
}
