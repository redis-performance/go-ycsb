#!/usr/bin/env bash
#
# Shared helpers for the redis integration tests: disposable single Redis and
# Redis Cluster containers, under names unique to the run. Sourced, not run.
#
# Callers call redis_require_tools first, set REDIS_IMAGE, call
# redis_start_single and/or redis_start_cluster, and redis_cleanup on exit.

REDIS_CONTAINERS=()
REDIS_CLUSTER_NETWORK=
REDIS_CLUSTER_BUS_ARGS=

# redis_require_tools: docker, and python3 (free_ports, the callers' own
# checks). Without them a local run skips; in CI ($CI set) it fails, so that a
# runner without them can't pass a job that tested nothing.
redis_require_tools() {
  local missing=
  if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
    missing="docker"
  elif ! command -v python3 >/dev/null 2>&1; then
    missing="python3"
  fi
  [ -z "$missing" ] && return 0
  if [ -n "${CI:-}" ]; then
    echo "FAIL: $missing is not available (CI is set: this job must run the test)" >&2
    exit 1
  fi
  echo "SKIP: $missing is not available"
  exit 0
}

redis_cleanup() {
  if [ ${#REDIS_CONTAINERS[@]} -gt 0 ]; then
    docker rm -f "${REDIS_CONTAINERS[@]}" >/dev/null 2>&1 || true
  fi
  if [ -n "$REDIS_CLUSTER_NETWORK" ]; then
    docker network rm "$REDIS_CLUSTER_NETWORK" >/dev/null 2>&1 || true
  fi
}

# wait_for <what> <command...>: retries the command for up to 60 s.
wait_for() {
  local what=$1
  shift
  for _ in $(seq 1 60); do
    if "$@" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "FAIL: $what not ready" >&2
  return 1
}

# redis_start_single <name>: starts a single Redis; sets SINGLE_PORT, its port
# on the host (it listens on 6379 in the container).
redis_start_single() {
  local name=$1
  echo "==> starting $REDIS_IMAGE (single, $name)"
  docker run -d --rm --name "$name" -p "127.0.0.1::6379" "$REDIS_IMAGE" >/dev/null
  REDIS_CONTAINERS+=("$name")
  SINGLE_PORT=$(docker port "$name" 6379/tcp | head -n 1 | sed 's/.*://')
  wait_for "single redis" docker exec "$name" redis-cli ping
  # The same image supplies the cluster nodes. Older releases do not recognize this option.
  if docker exec "$name" redis-cli --raw CONFIG GET cluster-bus-port-protected-mode | grep -qx cluster-bus-port-protected-mode; then
    REDIS_CLUSTER_BUS_ARGS="--cluster-bus-port-protected-mode no"
  fi
}

# free_ports <n>: n free TCP ports on 127.0.0.1 (needs python3).
free_ports() {
  python3 -c 'import socket, sys
ss = [socket.socket() for _ in range(int(sys.argv[1]))]
for s in ss:
    s.bind(("127.0.0.1", 0))
print(" ".join(str(s.getsockname()[1]) for s in ss))' "$1"
}

# redis_start_cluster <name> <masters> <replicas per master>: starts a Redis
# Cluster in one container; sets CLUSTER_PORTS and CLUSTER_ADDR (";"-joined,
# for redis.addr).
#
# The nodes announce 127.0.0.1 and the host ports they are published on,
# which are also the ports they listen on in the container: then the nodes
# reach each other, and the client on the host reaches every node, at the
# address the cluster gives for it. Their bus ports stay in the container.
redis_start_cluster() {
  local name=$1 masters=$2 replicas=$3
  local n=$((masters * (replicas + 1))) started=0
  # The plaintext bus is private to the fixture. Publish only client ports on loopback.
  docker network create "$name-net" >/dev/null
  REDIS_CLUSTER_NETWORK="$name-net"
  for _ in 1 2 3; do
    CLUSTER_PORTS=$(free_ports "$n")
    local publish=()
    for p in $CLUSTER_PORTS; do publish+=(-p "127.0.0.1:$p:$p"); done
    echo "==> starting $REDIS_IMAGE (cluster $name, nodes on $CLUSTER_PORTS)"
    # shellcheck disable=SC2016 # expanded by the container's sh
    if docker run -d --rm --name "$name" --network "$REDIS_CLUSTER_NETWORK" -e BUS_ARGS="$REDIS_CLUSTER_BUS_ARGS" "${publish[@]}" -e PORTS="$CLUSTER_PORTS" "$REDIS_IMAGE" sh -c '
        # the image loads its bundled modules only for its own redis-server
        json=/usr/local/lib/redis/modules/rejson.so
        load=; [ -f $json ] && load="--loadmodule $json"
        i=0
        for p in $PORTS; do
          i=$((i + 1))
          mkdir -p /data/$p
          redis-server --port $p $BUS_ARGS --cluster-enabled yes --cluster-port $((20000 + i)) \
            --cluster-config-file nodes.conf --cluster-announce-ip 127.0.0.1 \
            --protected-mode no --save "" --appendonly no --dir /data/$p --daemonize yes $load
        done
        exec sleep infinity' >/dev/null; then
      started=1
      break
    fi
    docker rm -f "$name" >/dev/null 2>&1 || true
  done
  if [ "$started" != 1 ]; then
    echo "FAIL: could not start the cluster container" >&2
    return 1
  fi
  REDIS_CONTAINERS+=("$name")
  local nodes=()
  for p in $CLUSTER_PORTS; do
    wait_for "cluster node $p" docker exec "$name" redis-cli -p "$p" ping
    nodes+=("127.0.0.1:$p")
  done
  docker exec "$name" redis-cli --cluster create "${nodes[@]}" --cluster-replicas "$replicas" --cluster-yes >/dev/null
  for p in $CLUSTER_PORTS; do
    wait_for "cluster state on $p" sh -c "docker exec '$name' redis-cli -p '$p' cluster info | grep -q 'cluster_state:ok'"
  done
  CLUSTER_ADDR=$(IFS=';'; echo "${nodes[*]}")
}

# redis_cli <container> <port> <args...>
redis_cli() {
  local name=$1 port=$2
  shift 2
  docker exec "$name" redis-cli -p "$port" "$@" | tr -d '\r'
}
