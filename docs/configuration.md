# Configuration

All configuration is through environment variables.

| Variable | Default | Description |
| --- | --- | --- |
| `BSONDECK_ADDR` | `:8080` | HTTP listen address. |
| `BSONDECK_DATA_DIR` | `data` (`/data` in Docker) | Directory holding the SQLite database `bsondeck.db`. Created if missing. |
| `BSONDECK_ADMIN_USER` | `admin` | Username of the initial admin, created only when no users exist. |
| `BSONDECK_ADMIN_PASSWORD` | _(random)_ | Password of the initial admin. Empty → a random password is generated and logged once. |
| `BSONDECK_SESSION_TTL` | `24h` | Session lifetime (Go duration, e.g. `8h`, `30m`; at least `1m`). |
| `BSONDECK_SECURE_COOKIES` | `false` | Mark session cookies `Secure`. Set to `true` when served over HTTPS. |
| `BSONDECK_TRUSTED_PROXY` | `false` | Take the client address (sign-in limit and audit log) from the last `X-Forwarded-For` entry. Set to `true` only when every request comes through a reverse proxy that appends it. |
| `MONGO_URI` | _(none)_ | On first run, when no connections exist yet, creates a connection named `Default` with this URI. Ignored afterwards. |

The bundled `docker-compose.yml` sets `BSONDECK_ADMIN_USER`, passes `BSONDECK_ADMIN_PASSWORD` through from your shell, and sets `MONGO_URI` to the bundled MongoDB (`mongodb://mongo:27017`) unless your shell defines it; define it as empty to start with no connection. Add other variables under the `bsondeck` service's `environment`.

`BSONDECK_PORT` (default `8080`) is read by Compose only: it is the port published on `127.0.0.1`.

## Health check

`GET /healthz` returns `200` when BsonDeck is running and its database is usable. It does not contact MongoDB.

## MongoDB account

Without `MONGO_URI`, BsonDeck starts with no MongoDB connection; connections are added in the UI. It enforces [its own permissions](permissions.md) and talks to each server with the credentials in that connection's URI. That account therefore needs privileges covering everything you intend to expose through it, for example `root`, or `readWriteAnyDatabase` + `dbAdminAnyDatabase` + `clusterMonitor`.
