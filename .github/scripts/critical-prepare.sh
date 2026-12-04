#!/usr/bin/env bash
# Readies one critical shard in the worker's build image: compiles its test
# binary (and the worker binaries when its tests need them) while PgBouncer,
# MinIO, ClickHouse, the shipped SDK and the browser harness come up.
# Needs SHARD, SUITE, JOB_CONTAINER and NETWORK.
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
  # The daemon cannot bind-mount this container's paths; copy the config in.
  docker create --name critical-clickhouse --network "$NETWORK" \
    -e CLICKHOUSE_USER=contentkit -e CLICKHOUSE_PASSWORD=contentkit -e CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1 \
    clickhouse/clickhouse-server@sha256:0152dd511befe6a2c2ef53e930726179669b08116da78500b37c51c96ff5ee77 # 25.8
  docker cp .github/clickhouse/keeper.xml critical-clickhouse:/etc/clickhouse-server/config.d/keeper.xml
  docker cp .github/clickhouse/tls.xml critical-clickhouse:/etc/clickhouse-server/config.d/tls.xml
  docker cp "$CONTENTKIT_CRITICAL_CH_TLS_DIR" critical-clickhouse:/etc/clickhouse-server/tls
  docker start critical-clickhouse
  for _ in $(seq 1 90); do
    if (exec 3<>/dev/tcp/127.0.0.1/6440) 2>/dev/null &&
      curl -fsS http://localhost:9000/minio/health/ready >/dev/null &&
      docker exec critical-clickhouse clickhouse-client --user contentkit --password contentkit -q "SELECT count() FROM system.zookeeper WHERE path = '/'"; then return 0; fi
    sleep 1
  done
  cat /tmp/pgbouncer/pgbouncer.log
  docker logs critical-minio
  docker logs critical-clickhouse
  return 1
}

# The signal store's test TLS certificate, before the stores start.
dir="$RUNNER_TEMP/clickhouse-tls"
mkdir -p "$dir"
(
  cd "$dir"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=contentkit critical CA" -keyout ca.key -out ca.crt
  openssl req -newkey rsa:2048 -nodes -subj "/CN=critical-clickhouse" -keyout server.key -out server.csr
  printf 'subjectAltName=DNS:critical-clickhouse\n' > san.ext
  openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -extfile san.ext -out server.crt
  chmod 644 server.key
) > "$logs/tls.log" 2>&1
export CONTENTKIT_CRITICAL_CH_TLS_DIR="$dir"
printf 'CONTENTKIT_CRITICAL_CH_TLS_DIR=%s\nCONTENTKIT_CRITICAL_CH_CA_FILE=%s\n' "$dir" "$dir/ca.crt" >> "$GITHUB_ENV"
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
