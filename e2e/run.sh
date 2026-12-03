#!/usr/bin/env bash
# hauntty end-to-end suite: build the binary, generate an estate, start it as
# containers, drive the real `hauntty` through real ssh from a client
# container, check the results against the estate's answer key, tear down.
#
#   e2e/run.sh          run the suite
#   e2e/run.sh down     remove a kept estate (E2E_KEEP=1) and the image
#
# Environment:
#   CONTAINER_ENGINE  podman | docker         (default: docker if installed, else podman)
#   E2E_NODES         number of nodes         (default 3; 3 or more covers every node flavor)
#   E2E_SEED          estate seed             (default 1)
#   E2E_KEEP=1        leave the estate up after the run, for debugging
#   E2E_ONLY          regexp: run only the matching cases (connect always runs)
#   E2E_WORKDIR       where build output, the answer key and logs go
#                     (default: a fresh temp dir, removed after a passing run)
#   E2E_SUBNET_PREFIX first three octets of the estate's /24 (default 192.0.2, RFC 5737)
#   E2E_TIMEOUT       driver deadline (default 15m)
#
# Nothing here reads or writes the invoking user's ~/.ssh, ~/.hauntty or
# /tmp/hauntty-*.sock: keys are generated inside a container, files reach the
# containers with `cp`, and every hauntty command runs in the client container.
# Every object created is named hauntty-e2e-*, and only those are removed.
set -euo pipefail

PREFIX="hauntty-e2e-"
IMAGE="${PREFIX}image"
NETWORK="${PREFIX}net"
CLIENT="${PREFIX}client"

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NODES="${E2E_NODES:-3}"
SEED="${E2E_SEED:-1}"
KEEP="${E2E_KEEP:-0}"
SUBNET_PREFIX="${E2E_SUBNET_PREFIX:-192.0.2}"
TIMEOUT="${E2E_TIMEOUT:-15m}"

say() { printf '== %s\n' "$*"; }
die() { printf 'e2e: %s\n' "$*" >&2; exit 2; }

ENGINE="${CONTAINER_ENGINE:-}"
if [ -z "$ENGINE" ]; then
  if command -v docker >/dev/null 2>&1; then ENGINE=docker; else ENGINE=podman; fi
fi
case "$ENGINE" in podman|docker) ;; *) die "CONTAINER_ENGINE must be podman or docker, not '$ENGINE'" ;; esac
command -v "$ENGINE" >/dev/null 2>&1 || die "$ENGINE is not installed"

# remove_estate deletes this suite's containers and network — matched by the
# prefix and re-checked name by name, so nothing else can be caught.
remove_estate() {
  local name
  for name in $("$ENGINE" ps -a --filter "name=${PREFIX}" --format '{{.Names}}'); do
    case "$name" in "${PREFIX}"*) "$ENGINE" rm -f -v "$name" >/dev/null 2>&1 || true ;; esac
  done
  for name in $("$ENGINE" network ls --filter "name=${PREFIX}" --format '{{.Name}}'); do
    case "$name" in "${PREFIX}"*) "$ENGINE" network rm "$name" >/dev/null 2>&1 || true ;; esac
  done
}

remove_image() {
  local ref
  for ref in $("$ENGINE" images --filter "reference=${PREFIX}*" --format '{{.Repository}}:{{.Tag}}'); do
    case "${ref#localhost/}" in "${PREFIX}"*) "$ENGINE" rmi "$ref" >/dev/null 2>&1 || true ;; esac
  done
}

if [ "${1:-}" = "down" ]; then
  remove_estate
  remove_image
  say "removed every ${PREFIX}* container, network and image"
  exit 0
fi
[ $# -eq 0 ] || die "unknown argument '$1' (the only one is: down)"

case "$NODES" in ''|*[!0-9]*) die "E2E_NODES must be a number" ;; esac
{ [ "$NODES" -ge 1 ] && [ "$NODES" -le 200 ]; } || die "E2E_NODES must be between 1 and 200"
case "$SEED" in ''|*[!0-9]*) die "E2E_SEED must be a non-negative integer" ;; esac
command -v go >/dev/null 2>&1 || die "go is required to build hauntty and the driver"

OWN_WORK=0
if [ -n "${E2E_WORKDIR:-}" ]; then
  case "$E2E_WORKDIR" in /*) WORK="$E2E_WORKDIR" ;; *) WORK="$PWD/$E2E_WORKDIR" ;; esac
  # A work directory inside the repository would put build output in the tree.
  case "$WORK/" in "$REPO"/*) die "E2E_WORKDIR must be outside the repository ($REPO)" ;; esac
  mkdir -p "$WORK"
else
  WORK="$(mktemp -d "${TMPDIR:-/tmp}/hauntty-e2e.XXXXXX")"
  OWN_WORK=1
fi
WORK="$(cd "$WORK" && pwd)"
case "$WORK/" in "$REPO"/*) die "the work directory must be outside the repository ($REPO)" ;; esac
rm -rf "${WORK:?}/bin" "${WORK:?}/estate" "${WORK:?}/keys" "${WORK:?}/logs"
mkdir -p "$WORK/bin/new" "$WORK/bin/old" "$WORK/estate" "$WORK/keys" "$WORK/logs"

START=$(date +%s)
STATUS=1
STAGE="setup"

collect_logs() {
  local name
  while IFS=$'\t' read -r name _ _; do
    [ -n "$name" ] || continue
    "$ENGINE" cp "${PREFIX}${name}:/home/ops/.hauntty/hauntty.log" "$WORK/logs/${name}-hauntty.log" >/dev/null 2>&1 || true
    "$ENGINE" logs "${PREFIX}${name}" >"$WORK/logs/${name}-container.log" 2>&1 || true
  done <"$WORK/estate/nodes.tsv"
  "$ENGINE" logs "$CLIENT" >"$WORK/logs/client-container.log" 2>&1 || true
}

finish() {
  local code=$?
  trap - EXIT INT TERM
  [ "$STAGE" = "done" ] || { STATUS=1; printf 'e2e: stopped during: %s (exit %d)\n' "$STAGE" "$code" >&2; }
  [ -f "$WORK/estate/nodes.tsv" ] && collect_logs
  rm -rf "${WORK:?}/keys"
  if [ "$KEEP" = "1" ]; then
    say "E2E_KEEP=1: the estate is still up"
    echo "   shell in the client:  $ENGINE exec -it -u ops -w /work -e HOME=/home/ops $CLIENT bash"
    echo "   (hauntty is on PATH there; nodes are node01… as in /work/estate.json)"
    echo "   remove it with:       e2e/run.sh down"
  else
    remove_estate
    remove_image
  fi
  local took=$(( $(date +%s) - START ))
  if [ "$STATUS" -eq 0 ]; then
    say "e2e PASSED in ${took}s (seed $SEED, $NODES nodes, $ENGINE)"
    if [ "$OWN_WORK" = "1" ] && [ "$KEEP" != "1" ]; then rm -rf "$WORK"; else echo "   logs: $WORK"; fi
  else
    say "e2e FAILED in ${took}s (seed $SEED, $NODES nodes, $ENGINE)"
    if [ -f "$WORK/logs/driver.log" ]; then
      echo "   driver log:   $WORK/logs/driver.log"
      echo "   daemon logs:  $WORK/logs/<node>-hauntty.log"
      echo "   answer key:   $WORK/estate/estate.json"
    fi
  fi
  exit "$STATUS"
}
trap finish EXIT
trap 'exit 130' INT TERM

STAGE="removing a previous estate"
remove_estate

STAGE="building the image"
say "image: $IMAGE ($ENGINE)"
"$ENGINE" build -q -t "$IMAGE" -f "$REPO/e2e/image/Containerfile" "$REPO/e2e/image" >/dev/null

case "$("$ENGINE" run --rm --entrypoint uname "$IMAGE" -m)" in
  x86_64) GOARCH=amd64 ;;
  aarch64|arm64) GOARCH=arm64 ;;
  *) die "unsupported container architecture" ;;
esac

STAGE="building hauntty"
say "build: hauntty linux/$GOARCH (new + old stamp), the estate, the driver"
cd "$REPO"
# The Makefile's stamping, for the build under test...
VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
[ "$VERSION" != "dev" ] || VERSION="v0.0.0-e2e" # two unstamped builds cannot be told apart
build() { # <out> <version> <commit> <date>
  CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build -trimpath \
    -ldflags "-s -w -X main.version=$2 -X main.commit=$3 -X main.buildDate=$4 -X main.buildStamp=hauntty|build|$2|$3|$4|end" -o "$1" .
}
build "$WORK/bin/new/hauntty" "$VERSION" "$COMMIT" "$DATE"
# ...and the same source stamped as an older release, for the version-skew cases.
build "$WORK/bin/old/hauntty" "v0.0.1" "e2e0000" "2001-01-01T00:00:00Z"
CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go test -c -trimpath -tags e2e -o "$WORK/bin/e2e.test" ./e2e
go run -trimpath -tags e2e ./e2e/estategen -seed "$SEED" -nodes "$NODES" -subnet-prefix "$SUBNET_PREFIX" -out "$WORK/estate"

STAGE="generating keys"
# One client key and one host key per run, made inside a container.
"$ENGINE" run --rm --entrypoint /bin/sh "$IMAGE" -c '
  cd /tmp &&
  ssh-keygen -q -t ed25519 -N "" -C hauntty-e2e-client -f id_ed25519 &&
  ssh-keygen -q -t ed25519 -N "" -C hauntty-e2e-host -f ssh_host_ed25519_key &&
  tar -cf - id_ed25519 id_ed25519.pub ssh_host_ed25519_key ssh_host_ed25519_key.pub' | tar -xf - -C "$WORK/keys"
HOSTKEY="$(cut -d' ' -f1,2 "$WORK/keys/ssh_host_ed25519_key.pub")"

STAGE="starting the estate"
say "estate: seed $SEED, $NODES nodes on ${SUBNET_PREFIX}.0/24 (network $NETWORK)"
"$ENGINE" network create --internal --subnet "${SUBNET_PREFIX}.0/24" "$NETWORK" >/dev/null

: >"$WORK/estate/client/known_hosts"
while IFS=$'\t' read -r name addr caps; do
  ctr="${PREFIX}${name}"
  dir="$WORK/estate/nodes/$name"
  cp "$WORK/keys/ssh_host_ed25519_key" "$WORK/keys/ssh_host_ed25519_key.pub" "$dir/"
  cp "$WORK/keys/id_ed25519.pub" "$dir/authorized_keys"
  printf '%s,%s %s\n' "$name" "$addr" "$HOSTKEY" >>"$WORK/estate/client/known_hosts"
  capargs=()
  [ "$caps" = "-" ] || capargs=(--cap-add "$caps")
  # A cgroup namespace of its own: every process of the node then reads its
  # cgroup as "/", whatever the engine's cgroup version and default, which
  # is what makes the key's origin of every listener certain (estate.go,
  # ListenerOrigin).
  "$ENGINE" create --name "$ctr" --hostname "$name" --network "$NETWORK" --ip "$addr" \
    --cgroupns=private ${capargs[@]+"${capargs[@]}"} "$IMAGE" node >/dev/null
  "$ENGINE" cp "$dir/." "$ctr:/e2e/"
  "$ENGINE" start "$ctr" >/dev/null
done <"$WORK/estate/nodes.tsv"

cp "$WORK/keys/id_ed25519" "$WORK/estate/client/"
"$ENGINE" create --name "$CLIENT" --hostname client --network "$NETWORK" --ip "${SUBNET_PREFIX}.10" "$IMAGE" client >/dev/null
"$ENGINE" cp "$WORK/estate/client/." "$CLIENT:/e2e/"
"$ENGINE" start "$CLIENT" >/dev/null

wait_ready() { # <container>
  local _
  for _ in $(seq 1 150); do
    "$ENGINE" exec "$1" test -f /run/e2e-ready 2>/dev/null && return 0
    [ "$("$ENGINE" inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ] || break
    sleep 0.2
  done
  echo "e2e: $1 did not become ready:" >&2
  "$ENGINE" logs "$1" >&2 || true
  return 1
}
while IFS=$'\t' read -r name _ _; do wait_ready "${PREFIX}${name}"; done <"$WORK/estate/nodes.tsv"
wait_ready "$CLIENT"

# The binaries, the driver and the key go into the client. Two directories,
# so each hauntty finds only itself beside it.
"$ENGINE" exec "$CLIENT" mkdir -p /opt/hauntty
"$ENGINE" cp "$WORK/bin/new" "$CLIENT:/opt/hauntty/new"
"$ENGINE" cp "$WORK/bin/old" "$CLIENT:/opt/hauntty/old"
"$ENGINE" cp "$WORK/bin/e2e.test" "$CLIENT:/opt/hauntty/e2e.test"
"$ENGINE" cp "$WORK/estate/estate.json" "$CLIENT:/work/estate.json"
"$ENGINE" exec "$CLIENT" sh -c 'chmod 0755 /opt/hauntty/new/hauntty /opt/hauntty/old/hauntty /opt/hauntty/e2e.test && ln -sf /opt/hauntty/new/hauntty /usr/local/bin/hauntty && chown ops:ops /work/estate.json'

STAGE="running the driver"
say "driver: log in $WORK/logs/driver.log"
set +e
"$ENGINE" exec -u ops -w /work \
  -e HOME=/home/ops -e USER=ops \
  -e E2E_ESTATE=/work/estate.json -e E2E_RESULTS=/work/results.json \
  -e E2E_ENGINE="$ENGINE" -e E2E_ONLY="${E2E_ONLY:-}" \
  -e E2E_HAUNTTY=/opt/hauntty/new/hauntty -e E2E_HAUNTTY_OLD=/opt/hauntty/old/hauntty \
  "$CLIENT" /opt/hauntty/e2e.test -test.v -test.timeout "$TIMEOUT" -test.run '^TestE2E$' \
  >"$WORK/logs/driver.log" 2>&1
DRIVER=$?
set -e
"$ENGINE" cp "$CLIENT:/work/results.json" "$WORK/logs/results.json" >/dev/null 2>&1 || true

# Every failed assertion, then the summary; the full transcript stays in the log.
grep -E '^(FAIL|XPASS) |^ {11}- ' "$WORK/logs/driver.log" || true
sed -n '/^==== hauntty e2e summary/,/^---- [0-9]* cases/p' "$WORK/logs/driver.log"

if [ "$DRIVER" -eq 0 ] && grep -q '^---- [0-9]* cases: .* — OK$' "$WORK/logs/driver.log"; then
  STATUS=0
elif [ "$DRIVER" -ne 0 ] && ! grep -q '^---- [0-9]* cases' "$WORK/logs/driver.log"; then
  echo "e2e: the driver exited $DRIVER without a summary; last lines of its log:" >&2
  tail -n 30 "$WORK/logs/driver.log" >&2
fi
STAGE="done"
