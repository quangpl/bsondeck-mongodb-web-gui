# syntax=docker/dockerfile:1

# The css and build stages run on the build machine's own platform and Go
# cross-compiles, so multi-arch images need no emulation.
FROM --platform=$BUILDPLATFORM node:22-alpine AS css
WORKDIR /src
COPY package*.json ./
RUN if [ -f package-lock.json ]; then npm ci; else npm install; fi
COPY web ./web
COPY internal/web/templates ./internal/web/templates
COPY internal/web/static ./internal/web/static
RUN npm run build:css

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
COPY --from=css /src/internal/web/static/app.css ./internal/web/static/app.css
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/bsondeck ./cmd/bsondeck
# distroless has no shell, so the data directory is prepared here and copied with nonroot ownership.
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/quangpl/bsondeck-mongodb-web-gui" \
    org.opencontainers.image.description="Self-hosted web GUI for MongoDB with per-user permissions and an audit log" \
    org.opencontainers.image.licenses="MIT"
COPY --from=build /out/bsondeck /bsondeck
COPY --from=build --chown=65532:65532 /out/data /data
ENV BSONDECK_ADDR=:8080 \
    BSONDECK_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/bsondeck"]
