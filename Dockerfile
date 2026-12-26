# zimsync on top of kiwix-tools, for kiwix-manage (it writes the kiwix-serve library). Keep
# the kiwix-tools version the same as the kiwix-serve image it feeds.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/zimsync .

FROM ghcr.io/kiwix/kiwix-tools:3.8.2
COPY --from=build /out/zimsync /usr/local/bin/zimsync
EXPOSE 8080
VOLUME ["/config", "/data"]
HEALTHCHECK --interval=1m --timeout=10s CMD ["zimsync", "health"]
ENTRYPOINT ["/usr/bin/dumb-init", "--", "/usr/local/bin/zimsync"]
CMD ["serve"]
