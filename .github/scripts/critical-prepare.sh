#!/usr/bin/env bash
# Readies one critical shard in the worker's build image: compiles its test
# binary (and the worker binaries when its tests need them) while PgBouncer,
# MinIO, the shipped SDK and the browser harness come up.
# Needs SHARD, SUITE and JOB_CONTAINER.
set -euo pipefail
logs="$RUNNER_TEMP/prepare"
mkdir -p "$logs"
declare -A pids
# A part's log ends with its seconds; under errexit a failing part stops there.
timed() { local start=$SECONDS; "$@"; echo "($((SECONDS - start))s)"; }

# The compile has the runner's four cores; the tests run with GOMAXPROCS=2.
GOMAXPROCS=4 timed python3 tests/critical/run.py --build --race --suite "$SUITE" --shard "$SHARD" > "$logs/compile.log" 2>&1 &
pids[compile]=$!

stores() {
  # 6440: the Debian package may have started its own instance on 6432.
  mkdir -p /tmp/pgbouncer && chmod 777 /tmp/pgbouncer
  install -m 644 .github/pgbouncer/pgbouncer.ini .github/pgbouncer/userlist.txt /tmp/pgbouncer/
  pgbouncer -d -u nobody /tmp/pgbouncer/pgbouncer.ini
  docker run -d --name critical-minio --network "container:$JOB_CONTAINER" \
    -e MINIO_ROOT_USER=contentkit -e MINIO_ROOT_PASSWORD=contentkit-secret \
    cgr.dev/chainguard/minio@sha256:bd014394a80898e68c149f2311fdf8d5a2c2f3bb2c33b9327ae6d02b4b065ae1 server /data
  for _ in $(seq 1 90); do
    if (exec 3<>/dev/tcp/127.0.0.1/6440) 2>/dev/null &&
      curl -fsS http://localhost:9000/minio/health/ready >/dev/null; then return 0; fi
    sleep 1
  done
  cat /tmp/pgbouncer/pgbouncer.log
  docker logs critical-minio
  return 1
}

timed stores > "$logs/stores.log" 2>&1 &
pids[stores]=$!

# The shipped SDK the browser and TypeScript cases load, their two harnesses
# (separate outDirs) and the browser.
browser() (
  cd sdk/ui
  pnpm install --frozen-lockfile --ignore-scripts --prefer-offline
  pnpm build
  pnpm exec vite build --config ../../tests/critical/browser/vite.config.mjs &
  vite=$!
  RAYON_NUM_THREADS=1 pnpm exec vite build --config ../../tests/critical/browser/media-sse-upload.config.mjs &
  sse=$!
  pnpm exec playwright install --with-deps chromium
  wait "$vite" && wait "$sse"
)
timed browser > "$logs/browser.log" 2>&1 &
pids[browser]=$!

status=0
for name in compile stores browser; do
  if wait "${pids[$name]}"; then
    echo "::group::$name (ok)"
  else
    echo "::group::$name (FAILED)"
    status=1
  fi
  cat "$logs/$name.log"
  echo "::endgroup::"
done
exit "$status"
