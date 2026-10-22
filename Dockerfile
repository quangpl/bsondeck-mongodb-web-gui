# syntax=docker/dockerfile:1

FROM node:22-alpine AS css
WORKDIR /src
COPY package*.json ./
RUN if [ -f package-lock.json ]; then npm ci; else npm install; fi
COPY web ./web
COPY internal/web/templates ./internal/web/templates
COPY internal/web/static ./internal/web/static
RUN npm run build:css

FROM golang:1.26-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
COPY --from=css /src/internal/web/static/app.css ./internal/web/static/app.css
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/mongoview ./cmd/mongoview
# distroless has no shell, so the data directory is prepared here and copied with nonroot ownership.
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/mongoview /mongoview
COPY --from=build --chown=65532:65532 /out/data /data
ENV MONGOVIEW_ADDR=:8080 \
    MONGOVIEW_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/mongoview"]
