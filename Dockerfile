# The image has the three programs: kumigraph (the default), relay and record.
# Go compiles for the other architectures itself: nothing is emulated.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X github.com/livetocode/kumigraph/server.Version=$VERSION" -o /out/ ./cmd/... && mkdir /data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/ /
COPY --from=build --chown=65532:65532 /data /data
COPY LICENSE NOTICE* /
USER 65532:65532
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["/kumigraph"]
CMD ["-addr", ":8080"]
