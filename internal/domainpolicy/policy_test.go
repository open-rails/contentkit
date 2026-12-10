package domainpolicy

import (
	"strings"
	"testing"
)

func TestPoliciesSQLOmitsNoopClauses(t *testing.T) {
	sql, args := Policies{
		"gallery": {Required: []string{}, Blocked: []string{}},
		"blog":    {},
	}.SQL("f", "cv_domain")
	if sql != "true" {
		t.Fatalf("expected noop policies SQL to simplify to true, got %q", sql)
	}
	if len(args) != 0 {
		t.Fatalf("expected empty args for noop policies, got %v", args)
	}

	sql, args = Policies{
		"gallery": {Blocked: []string{"ent-1"}},
		"blog":    {},
	}.SQL("f", "cv_domain")
	if strings.Contains(sql, "@>") {
		t.Fatalf("did not expect empty Required containment clause in %q", sql)
	}
	if !strings.Contains(sql, "NOT (f.entity_ids && @cv_domain_0_blocked::text[])") {
		t.Fatalf("expected blocked overlap check in %q", sql)
	}
	if _, ok := args["cv_domain_0_required"]; ok {
		t.Fatalf("did not expect unused required arg in %v", args)
	}
}
