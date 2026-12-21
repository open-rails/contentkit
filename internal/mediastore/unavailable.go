package mediastore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	media "github.com/open-rails/contentkit/media"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// UnavailableSnooze is how long a job waits after the store was unreachable.
var UnavailableSnooze = 30 * time.Second

// MaxOutageSnoozes caps the snoozes of one job (a day at UnavailableSnooze);
// past it, outage errors spend attempts again.
var MaxOutageSnoozes = 2880

// unavailableCheck bounds the fresh bucket check that confirms an outage.
const unavailableCheck = 5 * time.Second

// ErrTruncatedRead marks a source read that ended before its advertised size.
var ErrTruncatedRead = errors.New("truncated source read")

// SnoozeUnavailable keeps storage failures from spending attempts within the
// outage budget. A truncated read is evidence on its own; other availability
// errors require a fresh, bounded store check. Successful checkpoint yields
// do not consume this budget.
func SnoozeUnavailable(ctx context.Context, store media.Store, job *rivertype.JobRow, err error) error {
	truncated := errors.Is(err, ErrTruncatedRead)
	if !truncated && (store == nil || !errors.Is(err, media.ErrUnavailable)) {
		return err
	}
	if ctx.Err() != nil || outageSnoozes(job) >= MaxOutageSnoozes {
		return err
	}
	if !truncated {
		checkCtx, cancel := context.WithTimeout(ctx, unavailableCheck)
		defer cancel()
		if store.Check(checkCtx) == nil {
			return err
		}
	}
	if setErr := river.MetadataSet(ctx, "contentkit_outage_snoozes", outageSnoozes(job)+1); setErr != nil {
		return errors.Join(err, setErr)
	}
	return river.JobSnooze(UnavailableSnooze)
}

func outageSnoozes(job *rivertype.JobRow) int {
	var meta struct {
		Snoozes int `json:"contentkit_outage_snoozes"`
	}
	if job != nil {
		_ = json.Unmarshal(job.Metadata, &meta)
	}
	return meta.Snoozes
}
