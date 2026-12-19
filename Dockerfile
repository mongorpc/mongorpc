# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/mongorpc ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/mongorpc /usr/local/bin/mongorpc
# Listen on all interfaces inside the container (the binary defaults to localhost).
ENV SERVER_ADDRESS=0.0.0.0:50051 \
    METRICS_ADDRESS=:9090
EXPOSE 50051 9090
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/mongorpc"]
