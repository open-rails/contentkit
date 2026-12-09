package contentkit

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/contentkit/contentref"
)

// forgetPurgedTx removes purged works from everyone's reading state in
// PostgreSQL inside the catalog purge transaction.
func (e *Engine) forgetPurgedTx(ctx context.Context, tx pgx.Tx, refs []contentref.ContentRef) error {
	if len(refs) == 0 {
		return nil
	}
	var works []uuid.UUID
	for _, ref := range refs {
		if ref.TenantID != e.cfg.Scope.AppID.String() {
			return errors.New("contentkit: purge cleanup crossed catalog scope")
		}
		if id, err := uuid.Parse(ref.ContentID); err == nil && ref.Version() == "" {
			works = append(works, id)
		}
	}
	return e.reading.ForgetContentsTx(ctx, tx, works)
}
