# Contributing

Issues and pull requests are welcome. For security problems follow [SECURITY.md](SECURITY.md) instead.

## Setup

You need Go 1.26.12+, a MongoDB server to click against, and Node.js only if you change styles.

```sh
docker run -d --name bsondeck-dev -p 127.0.0.1:27017:27017 mongo:8
BSONDECK_ADMIN_PASSWORD='dev-password' MONGO_URI='mongodb://localhost:27017' make run
```

Open <http://localhost:8080> and sign in as `admin`. State is kept in `./data`. For sample data, load `docker/seed.js` into that server once: `docker exec -i bsondeck-dev mongosh --quiet < docker/seed.js`.

## Make targets

| Command | Description |
| --- | --- |
| `make run` | Run from source with the database in `./data` (override with `DATA_DIR=/path`). |
| `make test` | Run Go tests. They need no MongoDB server. |
| `make css` | Build the Tailwind stylesheet. |
| `make css-watch` | Rebuild the stylesheet on change. |
| `make build` | Build CSS, then the binary at `bin/bsondeck`. |
| `make docker` | Build the `bsondeck:latest` image. |
| `make up` / `make down` | Start / stop the Docker Compose stack. |
| `make clean` | Remove build output. |

## Layout

| Path | Contents |
| --- | --- |
| `cmd/bsondeck` | Entry point. |
| `internal/config` | Environment variables. |
| `internal/auth` | SQLite store: users, groups, permissions, sessions, audit log. |
| `internal/explorer` | Everything that talks to MongoDB. |
| `internal/web` | HTTP handlers, templates and static assets (embedded in the binary). |
| `docker` | Sample data for the MongoDB bundled in Docker Compose. |
| `web/tailwind` | Stylesheet source. |
| `site` | Public landing and comparison pages, published by the `pages` workflow. |

## Pull requests

- Keep each pull request to one change.
- Run `gofmt`, `go vet ./...` and `make test`.
- After changing templates or classes, run `make css` and commit `internal/web/static/app.css`.
- Scripts must stay in `internal/web/static`: the Content Security Policy blocks inline JavaScript.
- Check permissions on the server for every new route, and record changes in the audit log.
- Update the docs, and the screenshots when the UI changes noticeably.
