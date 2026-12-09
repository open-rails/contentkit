package localworker

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestConfigValidation(t *testing.T) {
	t.Run("minimal valid config gets defaults", func(t *testing.T) {
		w, err := New(Config{
			Image: "docker.io/openrails/contentkit-media-worker:v0.159.0",
		})
		if err != nil {
			t.Fatalf("New() unexpected error: %v", err)
		}
		if w.cfg.DockerBinary != DefaultDockerBinary {
			t.Fatalf("DockerBinary = %q, want %q", w.cfg.DockerBinary, DefaultDockerBinary)
		}
		if w.cfg.DockerContext != DefaultDockerContext {
			t.Fatalf("DockerContext = %q, want %q", w.cfg.DockerContext, DefaultDockerContext)
		}
		if w.cfg.ContainerPrefix != DefaultContainerPrefix {
			t.Fatalf("ContainerPrefix = %q, want %q", w.cfg.ContainerPrefix, DefaultContainerPrefix)
		}
		if w.cfg.LabelPrefix != DefaultLabelPrefix {
			t.Fatalf("LabelPrefix = %q, want %q", w.cfg.LabelPrefix, DefaultLabelPrefix)
		}
		if w.cfg.Network != DefaultNetwork {
			t.Fatalf("Network = %q, want %q", w.cfg.Network, DefaultNetwork)
		}
		if w.cfg.CPUs != DefaultCPUs {
			t.Fatalf("CPUs = %q, want %q", w.cfg.CPUs, DefaultCPUs)
		}
		if w.cfg.StopGrace != DefaultStopGrace {
			t.Fatalf("StopGrace = %v, want %v", w.cfg.StopGrace, DefaultStopGrace)
		}
		if w.cfg.ShutdownBudget != DefaultShutdownBudget {
			t.Fatalf("ShutdownBudget = %v, want %v", w.cfg.ShutdownBudget, DefaultShutdownBudget)
		}
	})

	cases := []struct {
		name      string
		cfg       Config
		wantSub   string
		forbidSub string
	}{
		{
			name:    "missing image",
			cfg:     Config{},
			wantSub: "Image is required",
		},
		{
			name:    "image with whitespace",
			cfg:     Config{Image: "img:latest --privileged"},
			wantSub: "Image is required",
		},
		{
			name:    "invalid container prefix",
			cfg:     Config{Image: "img:v1", ContainerPrefix: "Bad Prefix!"},
			wantSub: "ContainerPrefix",
		},
		{
			name:    "invalid container name",
			cfg:     Config{Image: "img:v1", ContainerName: "-bad-leading-dash"},
			wantSub: "ContainerName",
		},
		{
			name:    "invalid label prefix",
			cfg:     Config{Image: "img:v1", LabelPrefix: "BAD/LABEL"},
			wantSub: "LabelPrefix",
		},
		{
			name:    "invalid cpus zero",
			cfg:     Config{Image: "img:v1", CPUs: "0"},
			wantSub: "CPUs",
		},
		{
			name:    "invalid cpus text",
			cfg:     Config{Image: "img:v1", CPUs: "fast"},
			wantSub: "CPUs",
		},
		{
			name:    "negative stop grace",
			cfg:     Config{Image: "img:v1", StopGrace: -time.Second},
			wantSub: "StopGrace",
		},
		{
			name:    "negative shutdown budget",
			cfg:     Config{Image: "img:v1", ShutdownBudget: -time.Second},
			wantSub: "ShutdownBudget",
		},
		{
			name:    "invalid kinds json",
			cfg:     Config{Image: "img:v1", KindsJSON: []byte("{not-json")},
			wantSub: "KindsJSON",
		},
		{
			name:      "invalid database URL hides credentials",
			cfg:       Config{Image: "img:v1", DatabaseURL: "mysql://admin:supersecret@localhost:3306/db"},
			wantSub:   "DatabaseURL",
			forbidSub: "supersecret",
		},
		{
			name:    "invalid storage endpoint scheme",
			cfg:     Config{Image: "img:v1", StorageEndpoint: "ftp://storage.local:9000"},
			wantSub: "StorageEndpoint",
		},
		{
			name:    "invalid env key",
			cfg:     Config{Image: "img:v1", Env: map[string]string{"BAD=KEY": "val"}},
			wantSub: "invalid environment variable name",
		},
		{
			name:      "env newline rejected without leaking secret value",
			cfg:       Config{Image: "img:v1", Env: map[string]string{"MEDIA_S3_SECRET_ACCESS_KEY": "top-secret\nINJECTED=1"}},
			wantSub:   "MEDIA_S3_SECRET_ACCESS_KEY",
			forbidSub: "top-secret",
		},
		{
			name:      "env NUL rejected without leaking secret value",
			cfg:       Config{Image: "img:v1", Env: map[string]string{"DATABASE_URL": "postgres://u:mysecretpw@localhost/db\x00"}},
			wantSub:   "DATABASE_URL",
			forbidSub: "mysecretpw",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(err.Error(), tc.forbidSub) {
				t.Fatalf("Validate() error %q leaked sensitive substring %q", err.Error(), tc.forbidSub)
			}
		})
	}
}

func TestBuildRunArgsAndSafeEnvHandling(t *testing.T) {
	w, err := New(Config{
		DockerContext:   "localctx",
		Image:           "docker.io/openrails/contentkit-media-worker:v0.159.0",
		ContainerPrefix: "app-media",
		LabelPrefix:     "dev.example.media-worker",
		Network:         "bridge",
		CPUs:            "2",
		User:            "1000:1000",
		DatabaseURL:     "postgres://user:secretpass@127.0.0.1:5432/app?sslmode=disable",
		StorageEndpoint: "http://127.0.0.1:9000",
		Env: map[string]string{
			"MEDIA_S3_SECRET_ACCESS_KEY": "very-secret-key",
			"MEDIA_WORKER_THREADS":       "2",
		},
		KindsJSON: []byte(`{"kinds":[]}`),
	})
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}

	env := w.Env()
	if env["DATABASE_URL"] != "postgres://user:secretpass@127.0.0.1:5432/app?sslmode=disable" {
		t.Fatalf("DATABASE_URL = %q", env["DATABASE_URL"])
	}
	if env["MEDIA_S3_ENDPOINT"] != "http://127.0.0.1:9000" {
		t.Fatalf("MEDIA_S3_ENDPOINT = %q", env["MEDIA_S3_ENDPOINT"])
	}
	if env["MEDIA_WORKER_THREADS"] != "2" {
		t.Fatalf("MEDIA_WORKER_THREADS override failed: got %q", env["MEDIA_WORKER_THREADS"])
	}
	if env["MEDIA_WORKER_CODECS"] != "h264" {
		t.Fatalf("default MEDIA_WORKER_CODECS missing: got %q", env["MEDIA_WORKER_CODECS"])
	}

	envFileBody := FormatEnvFile(env)
	lines := strings.Split(strings.TrimSuffix(envFileBody, "\n"), "\n")
	if !slices.IsSorted(lines) {
		t.Fatalf("FormatEnvFile() lines are not sorted:\n%s", envFileBody)
	}

	args := w.BuildRunArgs("sha256:0123456789abcdef", "app-media-123-deadbeef", "deadbeef0123456789abcdef01234567", "/tmp/run/worker.env", "/tmp/run/kinds.json")
	joined := strings.Join(args, " ")

	// Verify secrets never appear on the Docker CLI command line.
	for _, secret := range []string{"secretpass", "very-secret-key"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("BuildRunArgs() leaked secret %q onto command line: %v", secret, args)
		}
	}

	want := []string{
		"--context", "localctx",
		"run",
		"--rm",
		"--pull=never",
		"--name", "app-media-123-deadbeef",
		"--label", "dev.example.media-worker.owner=deadbeef0123456789abcdef01234567",
		"--label", "dev.example.media-worker.managed=true",
		"--network", "bridge",
		"--cpus", "2",
		"--user", "1000:1000",
		"--env-file", "/tmp/run/worker.env",
		"--mount", "type=bind,src=/tmp/run/kinds.json,dst=/etc/media-kinds.json,readonly",
		"--env", "MEDIA_KINDS_FILE=/etc/media-kinds.json",
		"sha256:0123456789abcdef",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("BuildRunArgs() =\n  %#v\nwant:\n  %#v", args, want)
	}

	argsNoKinds := w.BuildRunArgs("sha256:abc", "app-media-123-deadbeef", "owner", "/tmp/worker.env", "")
	if slices.Contains(argsNoKinds, "--mount") || slices.Contains(argsNoKinds, "MEDIA_KINDS_FILE=/etc/media-kinds.json") {
		t.Fatalf("BuildRunArgs() without kindsFile should omit mount/env: %v", argsNoKinds)
	}
}

func TestResolveImageFromBuildInfo(t *testing.T) {
	t.Run("official release version", func(t *testing.T) {
		bi := &debug.BuildInfo{
			Deps: []*debug.Module{
				{Path: ContentKitModulePath, Version: "v0.159.0"},
			},
		}
		got, err := ResolveImageFromBuildInfo(bi, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := DefaultImageRepository + ":v0.159.0"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("official RC version", func(t *testing.T) {
		bi := &debug.BuildInfo{
			Deps: []*debug.Module{
				{Path: ContentKitModulePath, Version: "v0.159.0-rc.2"},
			},
		}
		got, err := ResolveImageFromBuildInfo(bi, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != DefaultImageRepository+":v0.159.0-rc.2" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("devel falls back to go.mod require block", func(t *testing.T) {
		dir := t.TempDir()
		goMod := filepath.Join(dir, "go.mod")
		content := "module example.com/host\n\ngo 1.27\n\nrequire (\n\tgithub.com/open-rails/contentkit v0.158.3 // comment\n)\n"
		if err := os.WriteFile(goMod, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		bi := &debug.BuildInfo{
			Deps: []*debug.Module{
				{Path: ContentKitModulePath, Version: "(devel)"},
			},
		}
		got, err := ResolveImageFromBuildInfo(bi, goMod)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != DefaultImageRepository+":v0.158.3" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("rejects replaced module", func(t *testing.T) {
		bi := &debug.BuildInfo{
			Deps: []*debug.Module{
				{
					Path:    ContentKitModulePath,
					Version: "v0.159.0",
					Replace: &debug.Module{Path: "../contentkit"},
				},
			},
		}
		if _, err := ResolveImageFromBuildInfo(bi, ""); err == nil {
			t.Fatal("expected error for replaced module")
		}
	})

	t.Run("rejects pseudo-version", func(t *testing.T) {
		bi := &debug.BuildInfo{
			Deps: []*debug.Module{
				{Path: ContentKitModulePath, Version: "v0.0.0-20261209000000-abcdef123456"},
			},
		}
		if _, err := ResolveImageFromBuildInfo(bi, ""); err == nil {
			t.Fatal("expected error for pseudo-version")
		}
	})
}

func TestOrphanedContainerDetection(t *testing.T) {
	w, err := New(Config{
		Image:           "docker.io/openrails/contentkit-media-worker:v0.159.0",
		ContainerPrefix: "site-dev-media",
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	owner := "0123456789abcdef0123456789abcdef"
	name := "site-dev-media-4242-01234567"

	pid, orphan := orphanedContainer(w.nameRE, name, owner, func(int) bool { return false })
	if !orphan || pid != 4242 {
		t.Fatalf("expected orphan pid 4242, got pid=%d orphan=%v", pid, orphan)
	}

	if _, orphan := orphanedContainer(w.nameRE, name, owner, func(int) bool { return true }); orphan {
		t.Fatal("live owner process must not be flagged as orphan")
	}

	if _, orphan := orphanedContainer(w.nameRE, name, "ffffffff89abcdef0123456789abcdef", func(int) bool { return false }); orphan {
		t.Fatal("mismatched owner prefix must not be flagged as orphan")
	}

	if _, orphan := orphanedContainer(w.nameRE, "other-dev-media-4242-01234567", owner, func(int) bool { return false }); orphan {
		t.Fatal("mismatched container prefix must not be flagged as orphan")
	}
}

func TestWorkerStopBeforeStartIsNoop(t *testing.T) {
	w, err := New(Config{
		Image: "docker.io/openrails/contentkit-media-worker:v0.159.0",
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if err := w.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() before Start() returned error: %v", err)
	}
	if err := w.Wait(); err != nil {
		t.Fatalf("Wait() before Start() returned error: %v", err)
	}
}
