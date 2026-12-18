FROM ubuntu:24.04

ARG RUNNER_VERSION=2.339.0
ARG RUNNER_SHA256=f0838d46be1acab720e7d01fdb60ff7b3b5b6c763c3de9d045aadfcbbb4a1599

# GitHub runner libraries, Go build tools, and Swift's Ubuntu dependencies.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        build-essential ca-certificates curl git gnupg libcurl4-openssl-dev libedit2 \
        libicu74 libkrb5-3 liblttng-ust1t64 libncurses-dev libpython3-dev libsqlite3-0 \
        libssl3t64 libunwind8 libxml2-dev libz3-dev pkg-config python3 tzdata \
        unzip xz-utils zip zlib1g-dev zstd \
    && rm -rf /var/lib/apt/lists/*

RUN useradd --create-home --shell /bin/bash runner \
    && install -d -o runner -g runner /opt/runner /opt/hostedtoolcache

ENV RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    LANG=C.UTF-8
WORKDIR /opt/runner
USER runner

RUN curl --fail --silent --show-error --location --retry 3 \
        "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz" \
        --output runner.tar.gz \
    && printf '%s  runner.tar.gz\n' "$RUNNER_SHA256" | sha256sum --check \
    && tar -xzf runner.tar.gz \
    && rm runner.tar.gz
