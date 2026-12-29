#!/usr/bin/env bash
# Runs test/kube against a real Kubernetes (k3s) and a real Postgres, in throwaway containers. It
# never uses this machine's own kubeconfig, so it cannot reach another cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
k3s=rancher/k3s:v1.36.4-k3s1@sha256:edad48e12bf81c3a09ac1c05c0c0ffaaa22145980b989d6fae84543a76b83657
postgres=postgres:18.7@sha256:6ffe8a1f493d046f17c6ba72238347d9b9c63bf90d1dd385ecee394942eaf8bc
tmp="$(mktemp -d)"
node="kruzer-kube-check-$$"
db="$node-db"
image="kruzer-stub:$$"
cleanup() {
  docker rm -fv "$node" "$db" >/dev/null 2>&1 || true
  docker rmi "$image" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

free_port() { python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'; }
api_port="$(free_port)"   # fixed, not chosen by Docker: the test restarts the container
results_port="$(free_port)"

docker run -d --name "$db" -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1::5432 "$postgres" >/dev/null
docker run -d --name "$node" --hostname "$node" --privileged --tmpfs /run --add-host host.docker.internal:host-gateway \
  -p "127.0.0.1:$api_port:6443" "$k3s" server --node-name "$node" --tls-san 127.0.0.1 \
  --disable traefik,metrics-server,servicelb,local-storage,coredns --disable-network-policy >/dev/null

mkdir "$tmp/image"
CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$tmp/image/stub" ./test/kube/stub
printf 'FROM scratch\nCOPY stub /stub\nUSER 65532:65532\nENTRYPOINT ["/stub"]\n' >"$tmp/image/Dockerfile"
docker build -q -t "$image" "$tmp/image" >/dev/null

kube() { docker exec -i "$node" kubectl "$@"; }   # its own, of its own version
wait_for() { # <what> <command...>
  local what="$1"; shift
  for _ in $(seq 120); do if "$@" >/dev/null 2>&1; then return 0; fi; sleep 0.5; done
  echo "kube-check: $what is not ready" >&2; docker logs "$node" 2>&1 | tail -20 >&2; return 1
}
wait_for "the API" kube get --raw /readyz
wait_for "the node" kube wait --for=condition=Ready "node/$node" --timeout=1s
docker save "$image" | docker exec -i "$node" ctr -n k8s.io images import - >/dev/null
wait_for "Postgres" docker exec "$db" pg_isready -q -h 127.0.0.1 -U postgres
kube config set-context --current --namespace=agent-runs >/dev/null
kube apply -f - <test/kube/platform.yaml >/dev/null

admin="$tmp/admin.yaml"
runtime="$tmp/runtime.yaml"
kubeconfig() { kube config view --raw | sed "s#127.0.0.1:6443#127.0.0.1:$api_port#"; }
kubeconfig >"$admin"
token="$(kube create token kruzer-agent-runtime -n kruzer-agent-runtime --duration=1h)"
kube config set-credentials runtime --token="$token" >/dev/null
kube config set-context --current --user=runtime >/dev/null
kubeconfig >"$runtime"

# How a pod reaches the test, which runs on this machine. On a Mac, Docker brings it to the
# loopback; on Linux, it is an address of this machine.
host="$(docker exec "$node" sh -c "grep host.docker.internal /etc/hosts | cut -f1 | head -1")"
listen="$host"
[ "$(uname)" = Darwin ] && listen=127.0.0.1

out="$tmp/out"
KUBE_CHECK_ADMIN_KUBECONFIG="$admin" KUBE_CHECK_RUNTIME_KUBECONFIG="$runtime" KUBE_CHECK_IMAGE="$image" \
KUBE_CHECK_NODE="$node" KUBE_CHECK_RESULTS_ADDR="$host:$results_port" KUBE_CHECK_LISTEN="$listen:$results_port" \
KUBE_CHECK_DATABASE_URL="postgres://postgres@127.0.0.1:$(docker port "$db" 5432/tcp | sed 's/.*://')/postgres?sslmode=disable" \
  go test -race -count=1 -timeout 10m -v ./test/kube >"$out" 2>&1 || { cat "$out"; exit 1; }
cat "$out"
if grep -E '^--- SKIP' "$out" >/dev/null; then echo "kube-check: the test was skipped" >&2; exit 1; fi
