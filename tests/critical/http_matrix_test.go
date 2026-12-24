package critical_test

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
)

// The route data is the approved plan's current inventory, not discovered
// from the same running router whose missing authentication this detects.
// Every row below sends an actual request and reports its own refusal result.
// Open operations deliberately have no credential gate and are not counted
// as authentication coverage. Positive/error/functionality cases stay separate.
func TestHTTPAuthenticationMatrix(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a)
	item := publishedArticle(t, a, "HTTP authentication target")
	user, revoked := w.person(t, 0)
	claims := tokenClaims(t, revoked)
	identity := authtest.Identity(t, w.tenant[0], revoked)
	must(t, w.tenant[0].Sessions().Revoke(t.Context(), identity, user.ID, claims.SessionID))
	_, member := w.person(t, 0)
	_, err := a.client(member).GetContents(t.Context(), ck.GetContentsQuery{})
	must(t, err)
	signed := func(change func(map[string]any)) string {
		token, err := w.resign(t.Context(), member, change)
		must(t, err)
		return token
	}
	expired := signed(func(claims map[string]any) {
		claims["iat"] = time.Now().Add(-time.Hour).Unix()
		claims["exp"] = time.Now().Add(-2 * time.Minute).Unix()
	})
	wrongIssuer := signed(func(claims map[string]any) { claims["iss"] = "https://wrong-issuer.critical.invalid" })
	appKey, err := w.tenant[0].APIKeys().Create(t.Context(), iam.SystemIdentity(), w.apps[1].group, iam.NewAPIKey{Name: "matrix sibling app", Role: w.writer})
	must(t, err)
	_, err = w.apps[1].client(appKey.Secret).GetContents(t.Context(), ck.GetContentsQuery{})
	must(t, err)

	file, err := os.Open("http_matrix.tsv")
	must(t, err)
	defer file.Close()
	reader := csv.NewReader(file)
	reader.Comma = '\t'
	rows, err := reader.ReadAll()
	must(t, err)
	if len(rows) < 2 {
		t.Fatal("required HTTP operation inventory is empty")
	}
	// One check refuses every bad credential, so each route proves only that
	// it is behind that check and in its tier. The other ways a credential
	// goes bad run on each tier's first GET route.
	full := map[string]string{"public": "", "user": "", "person": "", "editor": "", "staff": ""}
	for _, row := range rows[1:] {
		if id, method, auth := row[0], row[1], row[3]; auth != "open" && full[auth] == "" {
			full[auth] = ""
			if method == "GET" {
				full[auth] = id
			}
		}
	}
	for auth, id := range full {
		if id == "" {
			t.Fatalf("access tier %q has no GET route to refuse every credential on", auth)
		}
	}
	parameter := regexp.MustCompile(`\{([^}]+)\}`)
	for _, row := range rows[1:] {
		id, method, path, auth := row[0], row[1], row[2], row[3]
		if auth == "open" {
			continue
		}
		// A version's routes and a content kind's media name the version alone.
		byVersion := strings.HasPrefix(path, "/v1/versions/") || strings.HasPrefix(path, "/v1/media/{kind}/{id}")
		path = parameter.ReplaceAllStringFunc(path, func(slot string) string {
			switch slot {
			case "{kind}":
				return "gallery"
			case "{id}":
				if byVersion {
					return item.Versions[0].ID
				}
				return item.ID
			case "{language}":
				return "en"
			case "{key}":
				return "popular_week"
			case "{path...}":
				return "reader/master.m3u8"
			default:
				return item.ID
			}
		})
		t.Run(id+"_"+method+"_"+row[2], func(t *testing.T) {
			probe := func(t *testing.T, method, bearer string, status int, code string) {
				t.Helper()
				request, err := http.NewRequestWithContext(t.Context(), method, a.server.URL+"/content"+path, strings.NewReader("{}"))
				must(t, err)
				request.Header.Set("Content-Type", "application/json")
				presentToken(t, w.auth, request, bearer)
				response, err := http.DefaultClient.Do(request)
				must(t, err)
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				must(t, err)
				if response.StatusCode != status {
					t.Fatalf("%s %s returned %d, want %d; body=%s", method, row[2], response.StatusCode, status, body)
				}
				// The challenge names the scheme the credential came in (RFC 6750
				// §3, RFC 9449 §7.1): a refused DPoP-bound session token is
				// invalid_token under DPoP; none, or a Bearer one, is Bearer.
				if challenge := response.Header.Get("WWW-Authenticate"); status == 401 {
					if scheme, _, _ := strings.Cut(request.Header.Get("Authorization"), " "); scheme == "DPoP" {
						if !strings.HasPrefix(challenge, "DPoP ") || !strings.Contains(challenge, `error="invalid_token"`) {
							t.Fatalf("DPoP credential refusal omitted its DPoP invalid_token challenge: %v", response.Header)
						}
					} else if !strings.HasPrefix(challenge, "Bearer") {
						t.Fatalf("credential refusal omitted challenge: %v", response.Header)
					}
				}
				if method != "HEAD" {
					var result struct {
						Code string `json:"code"`
					}
					must(t, json.Unmarshal(body, &result))
					if result.Code != code {
						t.Fatalf("%s %s returned code %q, want %q", method, row[2], result.Code, code)
					}
				}
				if strings.Contains(string(body), "Published body: HTTP authentication target") {
					t.Fatal("credential refusal disclosed protected target body")
				}
			}
			t.Run("malformed_credential", func(t *testing.T) { probe(t, method, "not-a-credential", 401, "unauthorized") })
			t.Run("foreign_app_key", func(t *testing.T) { probe(t, method, appKey.Secret, 403, "forbidden") })
			if auth != "public" {
				t.Run("anonymous_protected_operation", func(t *testing.T) { probe(t, method, "", 401, "unauthorized") })
			}

			if full[auth] == id {
				t.Run("revoked_session", func(t *testing.T) { probe(t, method, revoked, 401, "unauthorized") })
				t.Run("expired_credential", func(t *testing.T) { probe(t, method, expired, 401, "unauthorized") })
				t.Run("wrong_issuer", func(t *testing.T) { probe(t, method, wrongIssuer, 401, "unauthorized") })
				t.Run("inherited_HEAD_credential_gate", func(t *testing.T) { probe(t, "HEAD", "not-a-credential", 401, "unauthorized") })
			}
			if auth == "staff" {
				t.Run("member_without_named_permission", func(t *testing.T) { probe(t, method, member, 403, "forbidden") })
			}
		})
	}
}
