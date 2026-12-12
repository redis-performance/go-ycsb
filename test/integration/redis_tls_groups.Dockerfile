FROM golang:1.25-trixie
RUN apt-get update && apt-get install -y --no-install-recommends libssl-dev openssl python3 \
    && rm -rf /var/lib/apt/lists/*
# This revision supports restricting TLS 1.3 to a single group.
ARG REDIS_REV=58954a2c900ad7456b1e65365e450a059faee9e4
RUN mkdir /tmp/redis && curl -fsSL "https://codeload.github.com/redis/redis/tar.gz/${REDIS_REV}" -o /tmp/redis.tgz \
    && tar xzf /tmp/redis.tgz --strip-components=1 -C /tmp/redis \
    && make -C /tmp/redis -j2 BUILD_TLS=yes MALLOC=libc OPT=-O2 redis-server redis-cli \
    && cp /tmp/redis/src/redis-server /tmp/redis/src/redis-cli /usr/local/bin/ \
    && rm -rf /tmp/redis /tmp/redis.tgz
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
CMD ["python3", "test/integration/redis_tls_groups.py"]
