FROM golang:1.26.10-bookworm AS build
ENV CGO_ENABLED=0
RUN GOBIN=/out go install github.com/kopia/kopia@v0.23.1

FROM kopia/kopia:0.23.1
# Preserve the official layout, embedded UI and upstream licensing.
# Rebuild the same release with the patched Go certificate verifier.
COPY --from=build /out/kopia /bin/kopia
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends ca-certificates bash jq openssl util-linux && rm -rf /var/lib/apt/lists/*
RUN mkdir -p /data /bootstrap && chown 10001:10001 /bootstrap && chmod 0750 /bootstrap
ENV HOME=/data
COPY docker/kopia-entrypoint.sh /usr/local/bin/kopia-entrypoint
COPY LICENSE NOTICE /usr/local/share/licenses/crawlbox-wrapper/
ENTRYPOINT ["/usr/local/bin/kopia-entrypoint"]
CMD ["server"]
