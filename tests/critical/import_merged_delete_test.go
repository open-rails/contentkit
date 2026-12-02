package critical_test

import (
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
)

// A source deleting an entity merged away deletes nothing: the delete names
// that record, never its survivor.
func TestImportDeleteOfMergedEntity(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["collection"] = kinds.EntityKind{Route: "collections"}
	})
	a := w.apps[0]
	admin, ctx := a.engine.Client(), t.Context()
	const source = "merged-deletes"
	initial, err := admin.PostImport(ctx, importer.Batch{Source: source, Entities: []importer.EntityRecord{
		{ExternalID: "a", Kind: "collection", Slug: "legacy-a", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Legacy A"}}},
		{ExternalID: "b", Kind: "collection", Slug: "survivor-b", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Survivor B"}}},
	}})
	must(t, err)
	if len(initial.Failed) != 0 || initial.Written[importer.SectionEntities] != 2 {
		t.Fatalf("initial import: %+v", initial)
	}
	from, into := initial.IDs[importer.RecordEntity]["a"], initial.IDs[importer.RecordEntity]["b"]
	_, err = admin.PostEntityMerge(ctx, from, entities.MergeInput{Into: entities.EntityID(into)})
	must(t, err)
	state := func(id string) (entities.State, entities.EntityID) {
		t.Helper()
		var s, merged string
		must(t, w.pool.QueryRow(ctx, `SELECT state, coalesce(merged_into, '') FROM `+pgx.Identifier{w.schema, "content_entities"}.Sanitize()+
			` WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), id).Scan(&s, &merged))
		return entities.State(s), entities.EntityID(merged)
	}
	t.Run("CK-J27-S22_delete_of_a_merged_entity_keeps_its_survivor", func(t *testing.T) {
		deletes := importer.Batch{Source: source, Deletes: []importer.DeleteRecord{{Entity: importer.RecordEntity, ExternalID: "a"}}}
		for range 2 {
			res, err := admin.PostImport(ctx, deletes)
			must(t, err)
			if len(res.Failed) != 0 || len(res.Unmapped) != 0 || res.Written[importer.SectionDeletes] != 0 || !reflect.DeepEqual(res.Merged, map[string]int{importer.SectionDeletes: 1}) {
				t.Fatalf("delete of a merged entity: %+v", res)
			}
			if s, _ := state(into); s != entities.StateActive {
				t.Fatalf("delete of the merged entity deleted its survivor: %s", s)
			}
			if s, merged := state(from); s != entities.StateMerged || merged != entities.EntityID(into) {
				t.Fatalf("delete changed the merged entity: %s into %s", s, merged)
			}
		}
		// The survivor's own delete still deletes it.
		res, err := admin.PostImport(ctx, importer.Batch{Source: source, Deletes: []importer.DeleteRecord{{Entity: importer.RecordEntity, ExternalID: "b"}}})
		must(t, err)
		if len(res.Failed) != 0 || res.Written[importer.SectionDeletes] != 1 || len(res.Merged) != 0 {
			t.Fatalf("delete of the survivor: %+v", res)
		}
		if s, _ := state(into); s != entities.StateDeleted {
			t.Fatalf("survivor's own delete left it %s", s)
		}
	})
}
