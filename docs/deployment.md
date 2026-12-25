# Deployment

See [Quick start](../README.md#quick-start) to run BsonDeck, and [Configuration](configuration.md) for the variables.

## Docker Compose

`docker compose up -d` starts BsonDeck and a MongoDB to try it with. The image is `ghcr.io/quangpl/bsondeck-mongodb-web-gui`; if it cannot be pulled, Compose builds it from the checkout. BsonDeck listens on `127.0.0.1:8080`; set `BSONDECK_PORT` to use another host port.

The bundled MongoDB is for evaluation: it has no authentication, is reachable only inside the Compose network, and is filled with fictional `shop` and `analytics` databases the first time its volume is empty. An existing `mongo-data` volume is left as it is.

To use your own server, start only BsonDeck. `MONGO_URI` is read on first run only; afterwards, edit connections in the UI.

```sh
MONGO_URI='mongodb://user:password@db.example.com:27017' docker compose up -d bsondeck
```

## HTTPS

BsonDeck serves plain HTTP. Put a TLS reverse proxy in front of it for any access from another machine, and set:

```sh
BSONDECK_SECURE_COOKIES=true
BSONDECK_TRUSTED_PROXY=true
```

The proxy must preserve the `Host` header (state-changing requests are origin-checked) and append the client address to `X-Forwarded-For`. Do not set `BSONDECK_TRUSTED_PROXY` if clients can also reach BsonDeck directly: they could forge their address.

A [Caddy](https://caddyserver.com) site block does both by default:

```caddyfile
bsondeck.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

With nginx:

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    client_max_body_size 64m;   # match BsonDeck's upload limit
    proxy_read_timeout 15m;     # long imports
}
```

## Data storage

All application state (users, groups, sessions, connections, saved queries and the audit log) lives in one SQLite database, `<BSONDECK_DATA_DIR>/bsondeck.db`. No MongoDB database is used for BsonDeck's own data. The SQLite driver is pure Go, so the binary builds without CGO.

- The database runs in WAL mode, so `bsondeck.db-wal` and `bsondeck.db-shm` sit next to it; keep all three together. The database file is created with mode `0600`.
- Passwords are stored as bcrypt hashes. Session tokens are stored only as SHA-256 hashes; expired sessions are pruned automatically.
- **Connection strings, including any credentials in them, are stored in plaintext.** Restrict who can read the volume or directory.

## Backups

Losing the database means recreating users, groups and connections. Either stop BsonDeck and copy the data directory (or the `bsondeck-data` volume), or take a consistent online copy:

```sh
sqlite3 bsondeck.db ".backup backup.db"
```

Copying only `bsondeck.db` while BsonDeck is running can miss recent writes held in the WAL file.

## Upgrading

Back up, then fetch the new image:

```sh
git pull
docker compose pull
docker compose up -d
```

To build from source instead, run `git pull` and then `docker compose up -d --build`.

The data volume is kept, and database migrations run at startup.

## Admin password

There is one admin and no second account that can reset its password. Keep it somewhere safe. `BSONDECK_ADMIN_PASSWORD` is only read when the first account is created, so changing it later has no effect.
