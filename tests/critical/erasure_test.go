package critical_test

import (
	"context"
	"errors"
	"testing"

	ck "github.com/open-rails/contentkit"
)

func TestErasureRecoveryMode(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	t.Run("CK-J23-S05_recovery_engine_refuses_serving_jobs_and_host_client", func(t *testing.T) {
		recovery, err := ck.NewForErasureReplay(t.Context(), a.cfg, a.deps)
		must(t, err)
		defer func() { must(t, recovery.Close(context.Background())) }()
		if _, err = recovery.Routes(ck.Routes{Groups: recovery.RouteGroups()}); !errors.Is(err, ck.ErrErasureReplayRequired) {
			t.Fatalf("recovery routes: %v", err)
		}
		if err = recovery.Start(t.Context()); !errors.Is(err, ck.ErrErasureReplayRequired) {
			t.Fatalf("recovery Start: %v", err)
		}
		if _, err = recovery.Client().GetKinds(t.Context()); !errors.Is(err, ck.ErrErasureReplayRequired) {
			t.Fatalf("recovery host client: %v", err)
		}
		report, err := recovery.ReplayErasureFences(t.Context())
		must(t, err)
		if !report.Complete() {
			t.Fatalf("empty replay incomplete: %+v", report)
		}
		// Recovery is a permanent mode of this instance, even after replay.
		if _, err = recovery.Client().GetKinds(t.Context()); !errors.Is(err, ck.ErrErasureReplayRequired) {
			t.Fatalf("replayed instance became a serving host: %v", err)
		}
		_, err = a.client("").GetKinds(t.Context())
		must(t, err)
	})
}
