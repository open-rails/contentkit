package catalogstore

import (
	"context"
	"testing"

	catalog "github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/helpers/cache"
)

func TestStoreCloseReleasesTotalsCacheAndIsNilSafe(t *testing.T) {
	var nilStore *Store
	nilStore.Close()

	(&Store{}).Close()

	c, err := cache.New(totalsPolicy, func(context.Context, []totalsKey) (map[totalsKey]catalog.Total, error) {
		return map[totalsKey]catalog.Total{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{totals: c}
	s.Close()
	s.Close() // idempotent
}
