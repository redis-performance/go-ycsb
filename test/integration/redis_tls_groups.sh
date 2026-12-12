#!/usr/bin/env bash
set -euo pipefail
image=$(docker build -q -f test/integration/redis_tls_groups.Dockerfile .)
docker run --rm "$image"
