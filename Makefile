FDB_CHECK := $(shell command -v fdbcli 2> /dev/null)
ROCKSDB_CHECK := $(shell echo "int main() { return 0; }" | gcc -lrocksdb -x c++ -o /dev/null - 2>/dev/null; echo $$?)
SQLITE_CHECK := $(shell echo "int main() { return 0; }" | gcc -lsqlite3 -x c++ -o /dev/null - 2>/dev/null; echo $$?)

TAGS =

ifdef FDB_CHECK
	TAGS += foundationdb
endif

ifneq ($(shell go env GOOS), $(shell go env GOHOSTOS))
	CROSS_COMPILE := 1
endif
ifneq ($(shell go env GOARCH), $(shell go env GOHOSTARCH))
	CROSS_COMPILE := 1
endif

ifndef CROSS_COMPILE

ifeq ($(SQLITE_CHECK), 0)
	TAGS += libsqlite3
endif

ifeq ($(ROCKSDB_CHECK), 0)
	TAGS += rocksdb
	CGO_CXXFLAGS := "${CGO_CXXFLAGS} -std=c++11"
	CGO_FLAGS += CGO_CXXFLAGS=$(CGO_CXXFLAGS)
endif

endif

default: build

VERSION ?= $(shell git describe --tags --always --dirty --exclude 'latest-*')
VERSION_LDFLAGS = -X github.com/pingcap/go-ycsb/pkg/measurement.Version=$(VERSION)

build: export GO111MODULE=on
build:
ifeq ($(TAGS),)
	$(CGO_FLAGS) go build -ldflags "$(VERSION_LDFLAGS)" -o bin/go-ycsb cmd/go-ycsb/*
else
	$(CGO_FLAGS) go build -tags "$(TAGS)" -ldflags "$(VERSION_LDFLAGS)" -o bin/go-ycsb cmd/go-ycsb/*
endif

check:
	golint -set_exit_status db/... cmd/... pkg/...

# Runs the feature-store workload's load+run phases against dockerized Redis
# and MongoDB, failing on any op error or unexpected op count. Same target
# locally and in CI (see .github/workflows/integration.yml).
test-integration-feature-store:
	./test/integration/feature_store.sh

# Runs a short feature-store load and run against a dockerized single Redis
# and a 3-master Redis Cluster with the redis adapter's defaults: INSERT must
# equal DBSIZE after the load, the run must report no errors, and no COMMAND
# or CLIENT MAINT_NOTIFICATIONS may reach the nodes. Same target locally and
# in CI.
.PHONY: test-integration-redis test-integration-redis-tls-groups
test-integration-redis:
	./test/integration/redis.sh
	$(MAKE) test-integration-redis-tls-groups

test-integration-redis-tls-groups:
	./test/integration/redis_tls_groups.sh

# Runs go-ycsb against a dockerized Redis and stops it with SIGINT, twice back
# to back and via timeout -s INT, checking every run ends with its final summary.
test-integration-stop-signal:
	./test/integration/stop_signal.sh

# Runs a 1s-interval run against a dockerized Redis, stopped with SIGINT, and
# checks measurement.interval_output_file: one line per operation per interval,
# counts adding up to the final summary, the last partial interval included.
test-integration-interval-output:
	./test/integration/interval_output.sh

# Loads the feature-store workload into a dockerized single Redis and a
# 6-node Redis Cluster with batch.size 1, 7 and 100, checking DBSIZE, the key
# set and every value against batch.size=1. Same target locally and in CI.
test-integration-redis-batch:
	./test/integration/redis_batch.sh

# Unit tests of batched loads and runs: the redis adapter's pipelined
# BatchInsert (commands and cluster routing against fake nodes, per-record
# errors) and the client/workload/measurement side (key ranges, retries,
# per-record counting, warm-up).
test-batch:
	go test -race ./db/redis/ ./pkg/client/ ./pkg/workload/ ./pkg/ycsb/ ./pkg/measurement/

# Runs db/cassandra/db.go's TLS support against a dockerized, TLS-enabled
# ScyllaDB node, asserting both that a connection using the correct CA
# succeeds AND that one using an unrelated CA is rejected - the second
# assertion is what catches a TLS config that encrypts but never actually
# verifies the server. Same target locally and in CI.
test-integration-cassandra-tls:
	./test/integration/cassandra_tls.sh

# Runs db/aerospike/db.go's TLS support against a dockerized Aerospike
# Community Edition node behind a TLS-terminating proxy (Community Edition
# has no native TLS support of its own - it's Enterprise-only), asserting
# on connection outcome: the correct CA connects, an unrelated CA is
# rejected, and skip.verify explicitly bypasses that rejection. Same target
# locally and in CI.
test-integration-aerospike-tls:
	./test/integration/aerospike_tls.sh

# Runs db/couchbase/db.go's core and feature-store load+run phases, plus a
# Scan smoke test and an auto_create_collection=false negative check, against
# a dockerized Couchbase Community Edition node. Same target locally and in
# CI. The adapter's TLS path (couchbases://, for Capella) has no CE
# equivalent to test in CI - Community Edition has no native TLS - and was
# instead verified by hand against a live Capella cluster; see the PR
# description that introduced this adapter for that verification.
test-integration-couchbase:
	./test/integration/couchbase.sh

# Unit tests for db/couchbase specifically (not `go test ./...` - this repo
# doesn't run that in CI repo-wide, see CONTRIBUTING.md - but these guard
# real, previously-shipped bugs found by adversarial review: a silent
# plaintext-TLS downgrade, a subdocument-path field-name injection, and
# Update's branch-selection logic) so they run alongside the Docker
# integration test on every push/PR instead of only if a contributor
# remembers to run them locally.
test-couchbase:
	go test ./db/couchbase/...

# Runs db/cosmosdb/db.go's core and feature-store load+run phases, a Scan
# smoke test (cross-partition query, given this adapter's
# partition-key-per-record design), a field-preservation regression check,
# and an auto_create_container=false negative check, against a dockerized
# Azure Cosmos DB (vNext) Linux emulator. Same target locally and in CI.
test-integration-cosmosdb:
	./test/integration/cosmosdb.sh

# Runs db/cosmosdb/db.go's TLS support (cosmosdb.insecure_skip_verify)
# against a dockerized Cosmos DB (vNext) Linux emulator behind a TLS-
# terminating proxy (the emulator itself serves plain HTTP - see
# test/integration/cosmosdb_tls.sh's header comment), asserting on
# connection outcome in both directions: rejected by default against an
# untrusted cert, accepted with insecure_skip_verify=true. Same target
# locally and in CI.
test-integration-cosmosdb-tls:
	./test/integration/cosmosdb_tls.sh

# Unit tests for db/cosmosdb specifically - see test-couchbase's comment for
# why this isn't just `go test ./...`.
test-cosmosdb:
	go test ./db/cosmosdb/...
