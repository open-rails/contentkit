package contentkit

import (
	"strings"
	"testing"
)

func TestSchemasRefuseSharedQueues(t *testing.T) {
	scope := &Scope{TenantID: NewTenantID(), AppID: NewAppID()}
	got, err := Config{Scope: scope, Database: DatabaseConfig{Schema: "site"}, Media: &MediaConfig{}}.Schemas()
	if err != nil {
		t.Fatal(err)
	}
	if got != (Schemas{Catalog: "site", River: "site_river", Accounts: "contentkit_accounts", MediaWorker: "site_media_worker"}) {
		t.Fatalf("defaults: %+v", got)
	}
	if _, err := (Config{Scope: scope, Database: DatabaseConfig{Schema: "site"}, Accounts: &AccountsConfig{Schema: "site"}}).Schemas(); err != nil {
		t.Fatalf("catalog and account tables may share a schema: %v", err)
	}
	for name, c := range map[string]Config{
		"river in the catalog":        {Database: DatabaseConfig{Schema: "site", RiverSchema: "site"}},
		"accounts in river":           {Database: DatabaseConfig{Schema: "site"}, Accounts: &AccountsConfig{Schema: "site_river"}},
		"media worker is river":       {Database: DatabaseConfig{Schema: "site"}, Media: &MediaConfig{WorkerSchema: "site_river"}},
		"media worker in accounts":    {Database: DatabaseConfig{Schema: "site"}, Accounts: &AccountsConfig{Schema: "shared"}, Media: &MediaConfig{WorkerSchema: "shared"}},
		"media worker in the catalog": {Database: DatabaseConfig{Schema: "site"}, Media: &MediaConfig{WorkerSchema: "site"}},
	} {
		c.Scope = scope
		if _, err := c.Schemas(); err == nil || !strings.Contains(err.Error(), "both schema") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
