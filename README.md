# MongoView

A fast, self-hosted web GUI for MongoDB. Single Go binary, server-rendered UI, multiple connections managed in the browser, and permission groups that scope users to connections, databases and collections.

## Features

- **Multiple connections** — admins add, edit, test and delete MongoDB connections in the UI. Each connection carries an environment label (production, staging, development, local) shown as a colored badge everywhere, and a **Test connection** button reports the server version before you save.
- **Permission groups** — admins bundle grants (connection + database + optional collection + MongoDB role) into groups; users are simply assigned groups.
- **Databases, collections & views** — browse, create, rename and drop; database and collection stats at a glance.
- **Document CRUD** — table and JSON views, inline editing in MongoDB Extended JSON, insert, clone and delete.
- **Query bar** — filter, projection, sort, collation, skip and limit.
- **Explain plans** — inspect winning plans, index usage and execution stats.
- **Bulk operations** — update or delete every document matching a filter.
- **Aggregation pipeline builder** — compose stages from snippets, run and inspect results; save a pipeline as a view.
- **Schema analysis** — sample a collection to see field types, frequency and example values.
- **Index management** — create and drop indexes, including unique, hidden, TTL and partial indexes.
- **Validation rules** — edit `$jsonSchema` validators, validation level and action.
- **Import / export** — JSON, NDJSON and CSV.
- **Server status** — version, uptime, connections, memory and operation counters.
- **Current operations** — list running operations and kill them.
- **Command shell** — run database commands and see the raw result.
- **Dashboard layout** — collapsible sidebar, sticky header with a connection switcher, metric cards, light / dark theme, responsive from phone to widescreen.

## Quick start

Start MongoView plus an example MongoDB with Docker Compose:

```sh
MONGOVIEW_ADMIN_PASSWORD='choose-a-strong-password' docker compose up -d --build
```

1. Open <http://localhost:8080> and sign in as `admin` with the password you chose (defaults to `changeme123` if unset — change it right away from the account page).
2. Go to **Connections → Add connection**, enter a name and the URI `mongodb://mongo:27017` (the bundled example server), click **Test connection**, then save.
3. Pick the connection from the header switcher or the home page to start browsing.

MongoView starts with no MongoDB connection at all; every connection is added in the UI.

### Standalone container

```sh
docker build -t mongoview .
docker run -d --name mongoview -p 8080:8080 \
  -v mongoview-data:/data \
  -e MONGOVIEW_ADMIN_PASSWORD='choose-a-strong-password' \
  mongoview
```

Then add your connections (for example `mongodb://user:pass@db.example.com:27017/?authSource=admin`) under **Connections**.

If `MONGOVIEW_ADMIN_PASSWORD` is empty when the first admin is created, a random password is generated and printed once to the logs.

## Configuration

All configuration is through environment variables.

| Variable | Default | Description |
| --- | --- | --- |
| `MONGOVIEW_ADDR` | `:8080` | HTTP listen address. |
| `MONGOVIEW_DATA_DIR` | `data` (`/data` in Docker) | Directory holding the SQLite database `mongoview.db`. Created if missing. |
| `MONGOVIEW_ADMIN_USER` | `admin` | Username of the initial admin, created only when no users exist. |
| `MONGOVIEW_ADMIN_PASSWORD` | _(random)_ | Password of the initial admin. Empty → a random password is generated and logged once. |
| `MONGOVIEW_SESSION_TTL` | `24h` | Session lifetime (Go duration, e.g. `8h`, `30m`). |
| `MONGOVIEW_SECURE_COOKIES` | `false` | Mark session cookies `Secure`. Set to `true` when served over HTTPS. |
| `MONGO_URI` | _(none)_ | Optional. On first run, when no connections exist yet, creates a connection named `Default` (environment `local`) with this URI. Ignored afterwards. |

Health check: `GET /healthz` returns `200` when MongoView is running and its database is usable. It does not contact MongoDB.

## Users, groups & permissions

MongoView has its own user accounts, independent of MongoDB users.

- **Admin** — full access to every connection, database and collection, plus server status, current operations, the command shell, and management of connections, groups and users.
- **User** — sees only what their groups grant. Connections, databases and collections outside those grants are hidden.

Admins define **groups**. A group has a name, a description and a list of grants. Each grant is:

- **Connection** — one connection, or `*` for every connection.
- **Database** — a database name, or `*` for every database.
- **Collection** — optional; empty means the whole database.
- **Role** — one of MongoDB's built-in database roles:

| Role | Capabilities |
| --- | --- |
| `read` | Browse databases and collections, query documents, view stats and indexes, export. |
| `readWrite` | Everything in `read`, plus insert, update and delete documents, bulk operations, import, create/drop/rename collections, manage indexes. |
| `dbAdmin` | Schema-level administration without data access: list collections, stats, create/drop/rename collections, manage indexes, edit validation rules. Cannot read or write documents. |
| `dbOwner` | Everything in `readWrite` and `dbAdmin`, plus dropping the database. |

When creating or editing a user, the admin just ticks the groups the user belongs to. A user's effective access is the **union** of the grants of all their groups: a user in one group with `read` on `sales` and another with `readWrite` on `sales.orders` can edit only `orders`.

Deleting a group removes it from every user; deleting a connection removes its grants from every group.

MongoView enforces these permissions itself and talks to each MongoDB server with the credentials in that connection's URI. That account therefore needs privileges covering everything you intend to expose through it — for example `root`, or `readWriteAnyDatabase` + `dbAdminAnyDatabase` + `clusterMonitor`.

## Data storage

All application state — users, groups, sessions and connections — lives in a local SQLite database, `<MONGOVIEW_DATA_DIR>/mongoview.db`. No MongoDB database is used for MongoView's own data. The SQLite driver is pure Go, so the binary still builds without CGO.

- The database runs in WAL mode, so `mongoview.db-wal` and `mongoview.db-shm` sit next to it; keep all three files together. The database file is created with mode `0600`.
- Passwords are stored as bcrypt hashes. Session tokens are stored only as SHA-256 hashes; expired sessions are pruned automatically.
- **Connection strings, including any credentials in them, are stored in plaintext in the database.** Protect the volume or directory accordingly and restrict who can read it.
- Back up regularly; losing the database means recreating users, groups and connections. Either stop the container (or process) and copy the data directory / `mongoview-data` volume, or take a consistent online copy with `sqlite3 mongoview.db ".backup backup.db"`. Copying only `mongoview.db` while MongoView is running can miss recent writes held in the WAL file.

## Development

Requirements: Go 1.26+, and Node.js (only to rebuild the stylesheet).

The compiled stylesheet `internal/web/static/app.css` is committed and embedded into the binary, so `go build ./cmd/mongoview` works without Node. Rebuild it after changing templates or classes.

| Command | Description |
| --- | --- |
| `make css` | Build the Tailwind stylesheet. |
| `make css-watch` | Rebuild the stylesheet on change. |
| `make build` | Build CSS, then the binary at `bin/mongoview`. |
| `make run` | Run from source with the database in `./data` (override with `make run DATA_DIR=/path`). |
| `make test` | Run Go tests. |
| `make docker` | Build the `mongoview:latest` image. |
| `make up` / `make down` | Start / stop the Docker Compose stack. |
| `make clean` | Remove build output. |

## Security notes

- Serve MongoView behind HTTPS (reverse proxy or load balancer) and set `MONGOVIEW_SECURE_COOKIES=true`.
- Change the initial admin password immediately, and give users only the groups they need.
- Treat the data directory as a secret: it contains connection strings with credentials. The Docker image runs as a non-root user and keeps the file at `0600`.
- Prefer MongoDB accounts scoped to what each connection needs over a single all-powerful account, and label production connections so they stand out.
- State-changing requests are protected against cross-site request forgery via origin checks.
- A strict Content Security Policy (`script-src 'self'`), `X-Frame-Options: DENY` and `nosniff` headers are sent on every response.
- Session cookies are `HttpOnly` and `SameSite=Lax`.
