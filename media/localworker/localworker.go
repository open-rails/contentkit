// Package localworker supervises a local Docker ContentKit media worker
// container for development and integration testing without linking any media
// codecs or cgo into the host binary.
package localworker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// ContentKitModulePath is the Go module path inspected when resolving the
	// matching official media-worker image tag.
	ContentKitModulePath = "github.com/open-rails/contentkit"
	// DefaultImageRepository is the official stock ContentKit media-worker image repository.
	DefaultImageRepository = "docker.io/openrails/contentkit-media-worker"

	// DefaultDockerBinary is the default Docker CLI executable name.
	DefaultDockerBinary = "docker"
	// DefaultDockerContext is the default Docker CLI context name.
	DefaultDockerContext = "default"
	// DefaultContainerPrefix is the default prefix for generated supervisor container names.
	DefaultContainerPrefix = "contentkit-dev-media"
	// DefaultLabelPrefix is the default Docker label namespace for supervisor ownership tracking.
	DefaultLabelPrefix = "dev.openrails.contentkit.media-worker"
	// DefaultOwnerCommand is the default argv token matched in /proc/<pid>/cmdline when
	// verifying whether an orphan container's supervisor PID is still live.
	DefaultOwnerCommand = "run-media-worker"
	// DefaultNetwork is the default Docker network mode for local development.
	DefaultNetwork = "host"
	// DefaultCPUs is the default Docker --cpus limit for local development.
	DefaultCPUs = "1"
	// DefaultRuntimeDir is the default directory for private per-run env and kinds files.
	DefaultRuntimeDir = ".runtime"

	// DefaultStopGrace is the default graceful stop timeout passed to `docker stop`.
	DefaultStopGrace = 20 * time.Second
	// DefaultShutdownBudget is the default overall deadline covering container stop and cleanup.
	DefaultShutdownBudget = 30 * time.Second

	containerKindsPath = "/etc/media-kinds.json"
)

var (
	// ErrAlreadyStarted is returned when Start is called while a worker is already running.
	ErrAlreadyStarted = errors.New("localworker: media worker is already started")

	officialReleaseRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)
	dockerImageIDRE   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	containerPrefixRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	containerNameRE   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	labelPrefixRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	envKeyRE          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// DefaultEnv returns the default local-development worker tuning environment.
func DefaultEnv() map[string]string {
	return map[string]string{
		"MEDIA_WORKER_THREADS":            "1",
		"MEDIA_WORKER_CONCURRENCY":        "1",
		"MEDIA_WORKER_INGEST_CONCURRENCY": "1",
		"MEDIA_WORKER_CODECS":             "h264",
		"MEDIA_WORKER_ENCODER":            "cpu",
		"MEDIA_WORKER_TMP":                "/tmp",
		"MEDIA_METRICS_ADDR":              "127.0.0.1:0",
		"MEDIA_WORKER_SHUTDOWN_GRACE":     "2s",
	}
}

// Config configures a local Docker media-worker supervisor.
type Config struct {
	// DockerBinary is the Docker CLI executable; empty defaults to "docker".
	DockerBinary string
	// DockerContext is the Docker CLI context; empty defaults to "default".
	DockerContext string
	// Image is the stock media-worker image tag or sha256 image ID. Required.
	Image string
	// ContainerName optionally pins the Docker container name. When empty, a
	// unique name of the form "<ContainerPrefix>-<pid>-<owner[:8]>" is generated.
	ContainerName string
	// ContainerPrefix is the name prefix for generated supervisor containers
	// and orphan sweeps; empty defaults to DefaultContainerPrefix.
	ContainerPrefix string
	// LabelPrefix namespaces the ownership labels ("<LabelPrefix>.owner" and
	// "<LabelPrefix>.managed"); empty defaults to DefaultLabelPrefix.
	LabelPrefix string
	// OwnerCommand is the command-line token verified in /proc/<pid>/cmdline
	// when checking whether an orphan container's owner PID is still running;
	// empty defaults to DefaultOwnerCommand.
	OwnerCommand string
	// Network is the Docker --network value; empty defaults to "host".
	Network string
	// CPUs is the Docker --cpus limit; empty defaults to "1".
	CPUs string
	// User is the Docker --user value ("uid:gid"); empty defaults to the
	// current process UID:GID.
	User string
	// RuntimeDir is the parent directory for private per-run env and kinds
	// files; empty defaults to ".runtime".
	RuntimeDir string
	// DatabaseURL optionally sets DATABASE_URL in the worker env file.
	DatabaseURL string
	// StorageEndpoint optionally sets MEDIA_S3_ENDPOINT in the worker env file.
	StorageEndpoint string
	// Env provides environment variables written to the private 0600 env file,
	// merged on top of DefaultEnv().
	Env map[string]string
	// KindsJSON optionally provides the serialized media registry JSON
	// (contentkit.Config.MediaRegistry()) mounted read-only at
	// /etc/media-kinds.json with MEDIA_KINDS_FILE set automatically.
	KindsJSON []byte
	// StopGrace is the grace period passed to `docker stop --time`; zero
	// defaults to DefaultStopGrace (20s).
	StopGrace time.Duration
	// ShutdownBudget caps the overall shutdown and cleanup duration; zero
	// defaults to DefaultShutdownBudget (30s).
	ShutdownBudget time.Duration
	// Stdout and Stderr receive container output; nil defaults to io.Discard.
	Stdout io.Writer
	Stderr io.Writer
	// Logger receives supervisor lifecycle logs; nil defaults to slog.Default().
	Logger *slog.Logger
}

// ResolveImage resolves the stock ContentKit media-worker image matching the
// running binary's ContentKit dependency version. When built via a local
// go.work workspace (version "(devel)"), goModPath is consulted for the pinned
// release version.
func ResolveImage(goModPath string) (string, error) {
	build, ok := debug.ReadBuildInfo()
	if !ok {
		return "", errors.New("localworker: binary has no Go module build information")
	}
	return ResolveImageFromBuildInfo(build, goModPath)
}

// ResolveImageFromBuildInfo resolves the stock ContentKit media-worker image
// from an explicit *debug.BuildInfo value.
func ResolveImageFromBuildInfo(build *debug.BuildInfo, goModPath string) (string, error) {
	if build == nil {
		return "", errors.New("localworker: build information is required")
	}
	for _, dep := range build.Deps {
		if dep.Path != ContentKitModulePath {
			continue
		}
		version := dep.Version
		if version == "(devel)" && dep.Replace == nil && goModPath != "" {
			version = requiredModuleVersion(goModPath, dep.Path)
		}
		if dep.Replace != nil || !officialReleaseRE.MatchString(version) {
			return "", errors.New("localworker: media worker requires an official, unreplaced ContentKit release")
		}
		return DefaultImageRepository + ":" + version, nil
	}
	return "", errors.New("localworker: binary has no ContentKit module version")
}

// Validate checks Config without starting Docker or writing any files.
func (c Config) Validate() error {
	_, err := c.normalize()
	return err
}

func (c Config) normalize() (Config, error) {
	out := c
	if out.DockerBinary == "" {
		out.DockerBinary = DefaultDockerBinary
	}
	if strings.ContainsAny(out.DockerBinary, "\r\n\x00") {
		return Config{}, errors.New("localworker: DockerBinary must not contain line breaks or NUL")
	}
	if out.DockerContext == "" {
		out.DockerContext = DefaultDockerContext
	}
	if hasControlOrSpace(out.DockerContext) {
		return Config{}, errors.New("localworker: DockerContext must not contain whitespace or control characters")
	}
	out.Image = strings.TrimSpace(out.Image)
	if out.Image == "" || hasControlOrSpace(out.Image) {
		return Config{}, errors.New("localworker: Image is required and must not contain whitespace or control characters")
	}
	if out.ContainerPrefix == "" {
		out.ContainerPrefix = DefaultContainerPrefix
	}
	if !containerPrefixRE.MatchString(out.ContainerPrefix) {
		return Config{}, fmt.Errorf("localworker: ContainerPrefix %q must match %s", out.ContainerPrefix, containerPrefixRE.String())
	}
	if out.ContainerName != "" && !containerNameRE.MatchString(out.ContainerName) {
		return Config{}, fmt.Errorf("localworker: ContainerName %q must match %s", out.ContainerName, containerNameRE.String())
	}
	if out.LabelPrefix == "" {
		out.LabelPrefix = DefaultLabelPrefix
	}
	if !labelPrefixRE.MatchString(out.LabelPrefix) {
		return Config{}, fmt.Errorf("localworker: LabelPrefix %q must match %s", out.LabelPrefix, labelPrefixRE.String())
	}
	if out.OwnerCommand == "" {
		out.OwnerCommand = DefaultOwnerCommand
	}
	if strings.ContainsAny(out.OwnerCommand, "\r\n\x00") {
		return Config{}, errors.New("localworker: OwnerCommand must not contain line breaks or NUL")
	}
	if out.Network == "" {
		out.Network = DefaultNetwork
	}
	if hasControlOrSpace(out.Network) {
		return Config{}, errors.New("localworker: Network must not contain whitespace or control characters")
	}
	if out.CPUs == "" {
		out.CPUs = DefaultCPUs
	}
	cpus, err := strconv.ParseFloat(out.CPUs, 64)
	if err != nil || cpus <= 0 {
		return Config{}, fmt.Errorf("localworker: CPUs %q must be a positive number", out.CPUs)
	}
	if out.User == "" {
		out.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	}
	if hasControlOrSpace(out.User) {
		return Config{}, errors.New("localworker: User must not contain whitespace or control characters")
	}
	if out.RuntimeDir == "" {
		out.RuntimeDir = DefaultRuntimeDir
	}
	if strings.ContainsAny(out.RuntimeDir, "\r\n\x00") {
		return Config{}, errors.New("localworker: RuntimeDir must not contain line breaks or NUL")
	}
	if out.StopGrace < 0 {
		return Config{}, errors.New("localworker: StopGrace must not be negative")
	}
	if out.StopGrace == 0 {
		out.StopGrace = DefaultStopGrace
	}
	if out.ShutdownBudget < 0 {
		return Config{}, errors.New("localworker: ShutdownBudget must not be negative")
	}
	if out.ShutdownBudget == 0 {
		out.ShutdownBudget = DefaultShutdownBudget
	}
	if out.DatabaseURL != "" {
		if err := validateDatabaseURL(out.DatabaseURL); err != nil {
			return Config{}, err
		}
	}
	if out.StorageEndpoint != "" {
		if err := validateStorageEndpoint(out.StorageEndpoint); err != nil {
			return Config{}, err
		}
	}
	if len(out.KindsJSON) > 0 && !json.Valid(out.KindsJSON) {
		return Config{}, errors.New("localworker: KindsJSON must be valid JSON")
	}

	mergedEnv := DefaultEnv()
	for k, v := range out.Env {
		mergedEnv[k] = v
	}
	if out.DatabaseURL != "" {
		mergedEnv["DATABASE_URL"] = out.DatabaseURL
	}
	if out.StorageEndpoint != "" {
		mergedEnv["MEDIA_S3_ENDPOINT"] = out.StorageEndpoint
	}
	if err := validateEnv(mergedEnv); err != nil {
		return Config{}, err
	}
	out.Env = mergedEnv
	if len(c.KindsJSON) > 0 {
		out.KindsJSON = slices.Clone(c.KindsJSON)
	}
	if out.Stdout == nil {
		out.Stdout = io.Discard
	}
	if out.Stderr == nil {
		out.Stderr = io.Discard
	}
	if out.Logger == nil {
		out.Logger = slog.Default()
	}
	return out, nil
}

// Worker supervises one local Docker ContentKit media worker container.
type Worker struct {
	cfg     Config
	nameRE  *regexp.Regexp
	mu      sync.Mutex
	active  *runState
}

type runState struct {
	name       string
	owner      string
	runtimeDir string
	cmd        *exec.Cmd
	exited     chan struct{}
	waitErr    error
	stopOnce   sync.Once
	stopErr    error
}

// New validates cfg and returns a ready local media-worker supervisor.
func New(cfg Config) (*Worker, error) {
	norm, err := cfg.normalize()
	if err != nil {
		return nil, err
	}
	nameRE := regexp.MustCompile(`^` + regexp.QuoteMeta(norm.ContainerPrefix) + `-([0-9]+)-([0-9a-f]{8})$`)
	return &Worker{
		cfg:    norm,
		nameRE: nameRE,
	}, nil
}

// Env returns a defensive copy of the resolved environment written to the
// worker's private env file.
func (w *Worker) Env() map[string]string {
	return maps.Clone(w.cfg.Env)
}

// ContainerName returns the currently running container name, or the
// configured static ContainerName if not started.
func (w *Worker) ContainerName() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active != nil {
		return w.active.name
	}
	return w.cfg.ContainerName
}

// CachedImageID returns the local Docker image ID (sha256:...) if the
// configured image is already cached locally.
func (w *Worker) CachedImageID(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errors.New("localworker: context is required")
	}
	out, err := exec.CommandContext(ctx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "image", "inspect", "--format", "{{.Id}}", w.cfg.Image).Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !dockerImageIDRE.MatchString(id) {
		return "", fmt.Errorf("localworker: matching media worker image %s is not cached locally", w.cfg.Image)
	}
	return id, nil
}

// Pull ensures the configured media-worker image is cached locally and returns
// its Docker image ID.
func (w *Worker) Pull(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errors.New("localworker: context is required")
	}
	if id, err := w.CachedImageID(ctx); err == nil {
		return id, nil
	}
	cmd := exec.CommandContext(ctx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "pull", w.cfg.Image)
	cmd.Stdout, cmd.Stderr = w.cfg.Stdout, w.cfg.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("localworker: pull media worker image: %w", err)
	}
	return w.CachedImageID(ctx)
}

// BuildRunArgs constructs the Docker CLI argument list for running the media
// worker container. Secrets are never placed on the command line; they live
// solely in envFile.
func (w *Worker) BuildRunArgs(image, containerName, owner, envFile, kindsFile string) []string {
	args := []string{
		"--context", w.cfg.DockerContext,
		"run",
		"--rm",
		"--pull=never",
		"--name", containerName,
		"--label", w.ownerLabel() + "=" + owner,
		"--label", w.managedLabel() + "=true",
		"--network", w.cfg.Network,
		"--cpus", w.cfg.CPUs,
		"--user", w.cfg.User,
		"--env-file", envFile,
	}
	if kindsFile != "" {
		args = append(args,
			"--mount", "type=bind,src="+kindsFile+",dst="+containerKindsPath+",readonly",
			"--env", "MEDIA_KINDS_FILE="+containerKindsPath,
		)
	}
	args = append(args, image)
	return args
}

// Start sweeps orphaned containers, writes the private runtime files, and
// launches the Docker media-worker container. Call Stop or Wait to manage its
// lifecycle.
func (w *Worker) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("localworker: context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	w.mu.Lock()
	if w.active != nil {
		w.mu.Unlock()
		return ErrAlreadyStarted
	}
	w.mu.Unlock()

	imageRef := w.cfg.Image
	if !dockerImageIDRE.MatchString(imageRef) {
		id, err := w.CachedImageID(ctx)
		if err != nil {
			return err
		}
		imageRef = id
	}

	w.sweepOrphaned(ctx)

	if err := os.MkdirAll(w.cfg.RuntimeDir, 0o700); err != nil {
		return fmt.Errorf("localworker: create runtime directory: %w", err)
	}
	dir, err := os.MkdirTemp(w.cfg.RuntimeDir, "media-worker-")
	if err != nil {
		return fmt.Errorf("localworker: create temp runtime directory: %w", err)
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(dir)
		}
	}()
	dir, err = filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("localworker: resolve runtime directory: %w", err)
	}

	envFile := filepath.Join(dir, "worker.env")
	if err := os.WriteFile(envFile, []byte(FormatEnvFile(w.cfg.Env)), 0o600); err != nil {
		return fmt.Errorf("localworker: write env file: %w", err)
	}

	var kindsFile string
	if len(w.cfg.KindsJSON) > 0 {
		kindsFile = filepath.Join(dir, "kinds.json")
		if err := os.WriteFile(kindsFile, w.cfg.KindsJSON, 0o600); err != nil {
			return fmt.Errorf("localworker: write kinds file: %w", err)
		}
	}

	ownerBytes := make([]byte, 16)
	if _, err := rand.Read(ownerBytes); err != nil {
		return fmt.Errorf("localworker: generate owner token: %w", err)
	}
	owner := hex.EncodeToString(ownerBytes)
	name := w.cfg.ContainerName
	if name == "" {
		name = fmt.Sprintf("%s-%d-%s", w.cfg.ContainerPrefix, os.Getpid(), owner[:8])
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	args := w.BuildRunArgs(imageRef, name, owner, envFile, kindsFile)
	cmd := exec.Command(w.cfg.DockerBinary, args...)
	cmd.Stdout, cmd.Stderr = w.cfg.Stdout, w.cfg.Stderr
	// Keep Docker's create/attach client in its own process group so parent
	// SIGINT/SIGTERM does not kill it before ownership-checked shutdown finishes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	w.mu.Lock()
	if w.active != nil {
		w.mu.Unlock()
		return ErrAlreadyStarted
	}
	if err := cmd.Start(); err != nil {
		w.mu.Unlock()
		return fmt.Errorf("localworker: start media worker: %w", err)
	}
	state := &runState{
		name:       name,
		owner:      owner,
		runtimeDir: dir,
		cmd:        cmd,
		exited:     make(chan struct{}),
	}
	w.active = state
	cleanupDir = false
	w.mu.Unlock()

	go func() {
		state.waitErr = cmd.Wait()
		close(state.exited)
	}()

	return nil
}

// Stop gracefully stops the owned media-worker container and removes its
// private runtime files. It is safe to call multiple times.
func (w *Worker) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	state := w.active
	w.mu.Unlock()
	if state == nil {
		return nil
	}
	return w.stopState(ctx, state)
}

// Wait blocks until the started media worker exits and cleans up its private
// runtime files.
func (w *Worker) Wait() error {
	w.mu.Lock()
	state := w.active
	w.mu.Unlock()
	if state == nil {
		return nil
	}
	<-state.exited
	stopCtx, cancel := context.WithTimeout(context.Background(), w.cfg.ShutdownBudget)
	defer cancel()
	stopErr := w.stopState(stopCtx, state)
	return errors.Join(state.waitErr, stopErr)
}

// Run starts the local media worker and supervises it until ctx is canceled
// or the container exits unexpectedly.
func (w *Worker) Run(ctx context.Context) error {
	if ctx == nil {
		return errors.New("localworker: context is required")
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := w.Start(ctx); err != nil {
		return err
	}
	w.mu.Lock()
	state := w.active
	w.mu.Unlock()
	if state == nil {
		return nil
	}

	shutdownCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), w.cfg.ShutdownBudget)
	}

	select {
	case <-state.exited:
		stopCtx, cancel := shutdownCtx()
		defer cancel()
		stopErr := w.stopState(stopCtx, state)
		if ctx.Err() != nil {
			return stopErr
		}
		return errors.Join(fmt.Errorf("localworker: media worker exited unexpectedly: %v", state.waitErr), stopErr)
	case <-ctx.Done():
		stopCtx, cancel := shutdownCtx()
		defer cancel()
		return w.stopState(stopCtx, state)
	}
}

func (w *Worker) stopState(ctx context.Context, state *runState) error {
	state.stopOnce.Do(func() {
		stopCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := stopCtx.Deadline(); !hasDeadline {
			stopCtx, cancel = context.WithTimeout(stopCtx, w.cfg.ShutdownBudget)
			defer cancel()
		}

		removeRuntime := true
		defer func() {
			if removeRuntime {
				_ = os.RemoveAll(state.runtimeDir)
			}
			w.mu.Lock()
			if w.active == state {
				w.active = nil
			}
			w.mu.Unlock()
		}()

		var stopErr error
		for {
			found, err := w.stopOwned(stopCtx, state.name, state.owner)
			if err != nil {
				removeRuntime = false
				if state.cmd.Process != nil {
					_ = state.cmd.Process.Kill()
				}
				<-state.exited
				stopErr = err
				break
			}
			if found {
				select {
				case <-state.exited:
				case <-time.After(5 * time.Second):
					if state.cmd.Process != nil {
						_ = state.cmd.Process.Kill()
					}
					<-state.exited
					stopErr = errors.New("localworker: Docker client did not exit after graceful stop")
				}
				break
			}
			select {
			case <-state.exited:
				// The create/attach call settled without a visible container; perform
				// one final ownership check after that boundary.
				if _, finalErr := w.stopOwned(stopCtx, state.name, state.owner); finalErr != nil {
					removeRuntime = false
					stopErr = finalErr
				}
				state.stopErr = stopErr
				return
			case <-time.After(50 * time.Millisecond):
			case <-stopCtx.Done():
				removeRuntime = false
				if state.cmd.Process != nil {
					_ = state.cmd.Process.Kill()
				}
				<-state.exited
				stopErr = errors.New("localworker: startup did not settle before shutdown; inspect the owned container before removing its private runtime files")
				state.stopErr = stopErr
				return
			}
		}

		state.stopErr = stopErr
	})
	return state.stopErr
}

func (w *Worker) ownerLabel() string {
	return w.cfg.LabelPrefix + ".owner"
}

func (w *Worker) managedLabel() string {
	return w.cfg.LabelPrefix + ".managed"
}

func (w *Worker) stopGraceSeconds() int {
	secs := int(w.cfg.StopGrace / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

func (w *Worker) stopOwned(ctx context.Context, name, owner string) (bool, error) {
	cmd := exec.CommandContext(ctx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "container", "inspect", "--format", "{{json .Config.Labels}}", name)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if isNoSuchContainer(string(out)) {
			return false, nil
		}
		return false, errors.New("localworker: could not inspect owned media worker for shutdown")
	}
	var labels map[string]string
	if json.Unmarshal(out, &labels) != nil || labels[w.ownerLabel()] != owner || labels[w.managedLabel()] != "true" {
		return true, errors.New("localworker: refusing to stop a media worker with unrecognized ownership")
	}
	out, err = exec.CommandContext(ctx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "stop", "--time", strconv.Itoa(w.stopGraceSeconds()), name).CombinedOutput()
	if err != nil && !isNoSuchContainer(string(out)) {
		return true, errors.New("localworker: could not stop the owned media worker gracefully")
	}
	return true, nil
}

func (w *Worker) sweepOrphaned(ctx context.Context) {
	sweepCtx, cancel := context.WithTimeout(ctx, w.cfg.ShutdownBudget)
	defer cancel()
	out, err := exec.CommandContext(sweepCtx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "ps", "--all",
		"--filter", "label="+w.managedLabel()+"=true",
		"--format", `{{.Names}}	{{.Label "`+w.ownerLabel()+`"}}`).Output()
	if err != nil {
		w.cfg.Logger.WarnContext(ctx, "localworker: could not list leftover media workers; skipping orphan sweep")
		return
	}
	for line := range strings.Lines(string(out)) {
		name, owner, _ := strings.Cut(strings.TrimSpace(line), "\t")
		pid, orphan := orphanedContainer(w.nameRE, name, owner, func(pid int) bool {
			return ownerProcessAlive(pid, w.cfg.OwnerCommand)
		})
		if !orphan {
			continue
		}
		_, _ = exec.CommandContext(sweepCtx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "stop", "--time", "10", name).CombinedOutput()
		_, _ = exec.CommandContext(sweepCtx, w.cfg.DockerBinary, "--context", w.cfg.DockerContext, "rm", "--force", name).CombinedOutput()
		w.cfg.Logger.InfoContext(ctx, "localworker: removed leftover media worker", "container", name, "owner_pid", pid)
	}
}

func orphanedContainer(nameRE *regexp.Regexp, name, owner string, alive func(pid int) bool) (int, bool) {
	m := nameRE.FindStringSubmatch(name)
	if m == nil || len(owner) != 32 || !strings.HasPrefix(owner, m[2]) {
		return 0, false
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, !alive(pid)
}

// ownerProcessAlive checks whether pid is running a matching supervisor
// process. Unconfirmable states (no /proc, mid-exec, permission denied) count
// as alive so orphan sweeps never stop a live owner's container.
func ownerProcessAlive(pid int, ownerCommand string) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil || len(cmdline) == 0 {
		return true
	}
	return slices.Contains(strings.Split(string(cmdline), "\x00"), ownerCommand)
}

// FormatEnvFile formats environment variables deterministically in sorted key
// order for Docker's --env-file.
func FormatEnvFile(env map[string]string) string {
	var body strings.Builder
	for _, key := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(&body, "%s=%s\n", key, env[key])
	}
	return body.String()
}

func validateEnv(env map[string]string) error {
	for key, value := range env {
		if !envKeyRE.MatchString(key) {
			return fmt.Errorf("localworker: invalid environment variable name %q", key)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			// Never include secret env values in error messages.
			return fmt.Errorf("localworker: environment variable %s must not contain line breaks or NUL", key)
		}
	}
	return nil
}

func validateDatabaseURL(raw string) error {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("localworker: DatabaseURL must not contain line breaks or NUL")
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
			// Never echo credentials from a database URL.
			return errors.New("localworker: DatabaseURL must be a valid postgres:// or postgresql:// URL")
		}
	}
	return nil
}

func validateStorageEndpoint(raw string) error {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return errors.New("localworker: StorageEndpoint must not contain line breaks or NUL")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("localworker: StorageEndpoint must be a valid http:// or https:// URL")
	}
	return nil
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isNoSuchContainer(out string) bool {
	return strings.Contains(out, "No such container") || strings.Contains(out, "No such object")
}

// requiredModuleVersion parses a go.mod file with pure stdlib to extract the
// required version for modulePath.
func requiredModuleVersion(goModPath, modulePath string) string {
	f, err := os.Open(goModPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	inRequireBlock := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inRequireBlock {
			if line == ")" {
				inRequireBlock = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && strings.Trim(fields[0], `"`) == modulePath {
				return fields[1]
			}
			continue
		}
		if strings.HasPrefix(line, "require") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if rest == "(" {
				inRequireBlock = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 2 && strings.Trim(fields[0], `"`) == modulePath {
				return fields[1]
			}
		}
	}
	return ""
}
