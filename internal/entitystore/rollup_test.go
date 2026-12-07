package entitystore

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	entities "github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/kinds"
)

func testEntityStore() *Store {
	return &Store{
		schema: "contentkit",
		qs:     `"contentkit"`,
		tenant: "t1",
		cfg: kinds.Config{
			Languages: []string{"en", "de"},
			Kinds: map[string]kinds.Kind{
				"article": {},
				"gallery": {Locked: &kinds.Locked{Show: []string{kinds.ShowCover}}},
			},
			EntityKinds: map[string]kinds.EntityKind{
				"tag": {Route: "tags"},
			},
		},
	}
}

func TestReadScopeBoundsKind(t *testing.T) {
	empty := readScope{}
	if empty.boundsKind("") || empty.boundsKind("gallery") {
		t.Fatalf("empty scope should not bound any kind")
	}

	articleOnly := readScope{
		domain: domainpolicy.Policies{
			"article": {Blocked: []string{"restricted"}},
		},
	}
	if !articleOnly.boundsKind("") || !articleOnly.boundsKind("article") || articleOnly.boundsKind("gallery") {
		t.Fatalf("article-only domain policy boundsKind mismatch")
	}

	withLoc := readScope{
		locations: locationpolicy.Block{ContentIDs: []string{"c1"}},
	}
	if !withLoc.boundsKind("") || !withLoc.boundsKind("gallery") {
		t.Fatalf("location block should bound every kind")
	}
}

func TestCompileUsesEntityRollups(t *testing.T) {
	s := testEntityStore()

	// Unbounded directory with ContentKind + SortCount hits content_entity_counts
	// INNER JOIN with exact index-matching order and content_entity_contents covers.
	curBytes, _ := json.Marshal(listCursor{Count: 42, ID: "e-10"})
	cur := base64.RawURLEncoding.EncodeToString(curBytes)
	q, err := s.compile(ListOptions{
		Kind:        "tag",
		ContentKind: "gallery",
		Language:    "en",
		Sort:        entities.SortCount,
		Cursor:      cur,
		Limit:       50,
	}, nil, readScope{}, false)
	if err != nil {
		t.Fatalf("compile unbounded: %v", err)
	}
	if !q.usesRollup || q.withTotal {
		t.Fatalf("unexpected flags: usesRollup=%v withTotal=%v", q.usesRollup, q.withTotal)
	}
	for _, want := range []string{
		`JOIN "contentkit".content_entity_counts cc`,
		`ORDER BY cc.content_count DESC, cc.entity_id`,
		`(cc.content_count < @cn OR (cc.content_count = @cn AND cc.entity_id > @cid))`,
		`FROM "contentkit".content_entity_contents cec`,
	} {
		if !strings.Contains(q.sql, want) {
			t.Fatalf("expected %q in SQL:\n%s", want, q.sql)
		}
	}
	if strings.Contains(q.sql, "content_facets") {
		t.Fatalf("unbounded rollup SQL should not touch content_facets:\n%s", q.sql)
	}

	// Unbounded directory without ContentKind uses LEFT JOIN content_entity_counts
	// so zero-count entities remain included.
	qAll, err := s.compile(ListOptions{
		Kind: "tag",
		Sort: entities.SortName,
		Page: 1,
	}, nil, readScope{}, false)
	if err != nil {
		t.Fatalf("compile unbounded all kinds: %v", err)
	}
	if !strings.Contains(qAll.sql, `LEFT JOIN "contentkit".content_entity_counts cc`) {
		t.Fatalf("expected LEFT JOIN content_entity_counts:\n%s", qAll.sql)
	}
	if qAll.args["rollup_kind"] != "" {
		t.Fatalf("expected empty rollup_kind, got %q", qAll.args["rollup_kind"])
	}

	// futureLive=true must fall back cleanly to live content_facets.
	qFuture, err := s.compile(ListOptions{
		Kind:        "tag",
		ContentKind: "gallery",
		Sort:        entities.SortCount,
		Page:        1,
	}, nil, readScope{}, true)
	if err != nil {
		t.Fatalf("compile futureLive: %v", err)
	}
	if qFuture.usesRollup || !qFuture.withTotal {
		t.Fatalf("expected fallback single-pass withTotal=true: usesRollup=%v withTotal=%v", qFuture.usesRollup, qFuture.withTotal)
	}
	if !strings.Contains(qFuture.sql, "WITH eligible AS MATERIALIZED") || !strings.Contains(qFuture.sql, "matched AS MATERIALIZED") {
		t.Fatalf("expected single-pass eligible+matched CTE on fallback numbered page:\n%s", qFuture.sql)
	}

	// Domain rule on "article" still lets "gallery" counts use content_entity_counts,
	// while covers fall back to content_facets under the domain boundary.
	articleScope := readScope{
		domain: domainpolicy.Policies{
			"article": {Blocked: []string{"restricted"}},
		},
	}
	qOtherKind, err := s.compile(ListOptions{
		Kind:        "tag",
		ContentKind: "gallery",
		Sort:        entities.SortCount,
	}, nil, articleScope, false)
	if err != nil {
		t.Fatalf("compile other kind under article scope: %v", err)
	}
	if !qOtherKind.usesRollup || !strings.Contains(qOtherKind.sql, `JOIN "contentkit".content_entity_counts cc`) {
		t.Fatalf("expected gallery counts to use rollup:\n%s", qOtherKind.sql)
	}
	if strings.Contains(qOtherKind.sql, `content_entity_contents`) {
		t.Fatalf("covers must fall back to content_facets under bounded scope:\n%s", qOtherKind.sql)
	}

	// namesOnly should never touch rollups.
	qNames, err := s.compile(ListOptions{
		Kind:      "tag",
		namesOnly: true,
	}, nil, readScope{}, false)
	if err != nil {
		t.Fatalf("compile namesOnly: %v", err)
	}
	if qNames.usesRollup {
		t.Fatalf("namesOnly must not set usesRollup")
	}
}
