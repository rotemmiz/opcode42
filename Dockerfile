# Container image for the Opcode42 daemon (plan 13 §"Container image").
#
# GoReleaser supplies the daemon and release helpers. Bun uses glibc, and
# the stock Linux arm64 ripgrep also uses libgcc_s from the distroless cc base.
#
# See README.md for running the daemon with a persistent data volume.
ARG TARGETARCH
FROM gcr.io/distroless/base-nossl-debian13:nonroot AS runtime-amd64
FROM gcr.io/distroless/cc-debian13:nonroot AS runtime-arm64
FROM runtime-${TARGETARCH}

ARG TARGETARCH

COPY opcoded /opcoded
COPY .release-assets/pty-helper/linux_${TARGETARCH}/opencode-pty /opencode-pty
COPY .release-assets/pty-helper/linux_${TARGETARCH}/opencode-pty-LICENSE /opencode-pty-LICENSE
COPY .release-assets/v2-plugin-host/linux_${TARGETARCH}/bun /bun
COPY .release-assets/v2-plugin-host/Bun-LICENSE.md /Bun-LICENSE.md
COPY .release-assets/v2-plugin-host/worker/ /opcode42-plugin-host/
COPY .release-assets/ripgrep/linux_${TARGETARCH}/rg /rg
COPY .release-assets/ripgrep/licenses/ /ripgrep-licenses/

# The daemon's only listening port (plan 01 default 4096).
EXPOSE 4096

ENTRYPOINT ["/opcoded"]
