# Container image for the Opcode42 daemon (plan 13 §"Container image").
#
# GoReleaser supplies the static opcoded daemon and its pinned PTY helper. The
# distroless static-debian12:nonroot base ships no shell or package manager and
# runs as an unprivileged user.
#
# Usage (opcoded takes flags directly — there is no `serve` subcommand):
#   docker run -d -p 4096:4096 \
#     -e OPENCODE_SERVER_PASSWORD=secret \
#     ghcr.io/rotemmiz/opcode42:latest --host 0.0.0.0 --port 4096
FROM gcr.io/distroless/static-debian12:nonroot

ARG TARGETARCH

COPY opcoded /opcoded
COPY .release-assets/pty-helper/linux_${TARGETARCH}/opencode-pty /opencode-pty
COPY .release-assets/pty-helper/linux_${TARGETARCH}/opencode-pty-LICENSE /opencode-pty-LICENSE

# The daemon's only listening port (plan 01 default 4096).
EXPOSE 4096

ENTRYPOINT ["/opcoded"]
