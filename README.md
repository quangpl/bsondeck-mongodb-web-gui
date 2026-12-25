<div align="center">

<img src="docs/images/banner.svg" alt="BsonDeck: the MongoDB web GUI your whole team can open" width="900">

# BsonDeck: web GUI for MongoDB

**Browse, query and edit MongoDB from any browser, without handing out the database password.**

Self-hosted with Docker. Every person gets their own account, access goes down to a single collection, and an audit log records who did what.

[![CI](https://github.com/quangpl/bsondeck-mongodb-web-gui/actions/workflows/ci.yml/badge.svg)](https://github.com/quangpl/bsondeck-mongodb-web-gui/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/quangpl/bsondeck-mongodb-web-gui?color=3fbf8a)](https://github.com/quangpl/bsondeck-mongodb-web-gui/releases/latest)
![Docker: amd64 and arm64](https://img.shields.io/badge/Docker-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white)
![Go 1.26](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**[Try it](#try-it-in-a-minute)** · [Screenshots](#screenshots) · [Features](#features) · [Compare](#bsondeck-vs-mongodb-compass-and-mongo-express) · [FAQ](#faq) · [Docs](#documentation) · [Website](https://quangpl.github.io/bsondeck-mongodb-web-gui/)

<img src="docs/images/demo.gif" alt="BsonDeck demo: browsing, querying, aggregating, data model, performance and audit logs in a web browser" width="900">

[Full-resolution video (MP4)](docs/demo.mp4)

</div>

## Try it in a minute

You need Docker with Compose. This starts BsonDeck next to an example MongoDB that already holds sample data:

```sh
git clone https://github.com/quangpl/bsondeck-mongodb-web-gui.git
cd bsondeck-mongodb-web-gui
docker compose up -d
docker compose logs bsondeck   # shows the generated admin password
```

Open <http://localhost:8080>, sign in as `admin` and open the `Default` connection.

Things to try:

1. Open `shop` → `orders` and filter with `{"status": "paid"}`.
2. In **Aggregations**, insert a `$group` stage and click **Preview stages**.
3. Open the data model of `shop` to see the references between its collections.
4. Create a group with the `read` role on one collection, add a user to it, and sign in as that user in a private window.
5. Open **Logs** to see who signed in and what was changed.

To choose the password yourself, set `BSONDECK_ADMIN_PASSWORD` before the first `up`. To use another port, set `BSONDECK_PORT`. Compose publishes the port on `127.0.0.1` only. `docker compose down -v` removes the trial and all of its data.

### Use your own MongoDB

```sh
docker run -d --name bsondeck -p 127.0.0.1:8080:8080 \
  -v bsondeck-data:/data \
  ghcr.io/quangpl/bsondeck-mongodb-web-gui
docker logs bsondeck   # shows the generated admin password
```

Then go to **Connections → Add connection**, paste a URI such as `mongodb://user:pass@db.example.com:27017/?authSource=admin`, click **Test connection** and save.

Without Docker, download a binary for Linux, macOS or Windows from [Releases](https://github.com/quangpl/bsondeck-mongodb-web-gui/releases), or build it with Go 1.26.12 or newer: `go build -o bin/bsondeck ./cmd/bsondeck`.

## Why BsonDeck

| | |
| --- | --- |
| 🔐 **No shared password** | Connection strings stay on the server. People sign in with their own account and see only what their groups grant. |
| 🧾 **Know what changed** | Sign-ins, refused access and every change, export and shell command are logged, with before and after values. |
| 📦 **Small to run** | One binary in a distroless image. Its own state is one SQLite file; nothing is written to your MongoDB for it. |
| 🌍 **Nothing to install on laptops** | Server-rendered UI for any modern browser, from phone to widescreen, light or dark. |

## Screenshots

| | |
| :---: | :---: |
| [![Documents with a filter](docs/images/documents.png)](docs/images/documents.png)<br>Query and edit documents | [![Aggregation stage preview](docs/images/aggregation.png)](docs/images/aggregation.png)<br>Aggregation builder with stage preview |
| [![Data model diagram](docs/images/data-model.png)](docs/images/data-model.png)<br>Data model diagram | [![Schema analysis](docs/images/schema.png)](docs/images/schema.png)<br>Schema analysis |
| [![Group permissions](docs/images/permissions.png)](docs/images/permissions.png)<br>Group permissions | [![Audit logs](docs/images/audit-logs.png)](docs/images/audit-logs.png)<br>Audit logs |
| [![Live performance charts](docs/images/performance.png)](docs/images/performance.png)<br>Live performance | [![Dashboard in dark theme](docs/images/dashboard-dark.png)](docs/images/dashboard-dark.png)<br>Dark theme |

## Features

**Explore and edit**

- Browse, create, rename and drop databases, collections and views, with their stats.
- Table and JSON views; edit in MongoDB Extended JSON, insert, clone and delete documents.
- Query bar with filter, projection, sort, collation, skip, limit and max time, plus history and favorites.
- Bulk update and delete for every document matching a filter.
- Import JSON, NDJSON and CSV; export to the same formats.

**Analyze**

- Aggregation builder with stage snippets, per-stage preview, saved pipelines and views.
- Explain plans with the stage tree, index usage and execution stats.
- Schema analysis: field types, frequency and examples; copy as JSON Schema or generate validation rules.
- Data model: an entity diagram with inferred references, exportable as SVG, PNG or Mermaid.
- Turn a query or pipeline into MongoDB Shell, Node.js, Python, Java, C# or Go code.

**Operate**

- Indexes, including unique, hidden, TTL and partial indexes.
- `$jsonSchema` validation rules, level and action.
- Live performance charts, server status, current operations with kill, and a command shell (admin).

**Control access**

- Multiple connections, added and tested in the UI.
- Permission groups that grant `read`, `readWrite`, `dbAdmin` or `dbOwner` on a connection, database or collection.
- Audit logs with filters and a per-user activity page.

The [user guide](docs/user-guide.md) walks through each of these.

## BsonDeck vs MongoDB Compass and mongo-express

| | BsonDeck | [mongo-express](https://github.com/mongo-express/mongo-express) | [MongoDB Compass](https://www.mongodb.com/products/tools/compass) |
| --- | --- | --- | --- |
| Runs as | Web server you host | Web server you host | Desktop app on each computer |
| Connections are added | In the browser | In environment variables or a config file | In the app |
| Sign-in | An account per person | A shared web login, or OpenID Connect | Each person's MongoDB credentials |
| Access per database and collection | Groups managed in the UI | Database allow and deny lists | MongoDB's own roles |
| Audit log in the tool | Yes | Not listed in its README | No |

Choose mongo-express if you need OpenID Connect sign-in or GridFS; BsonDeck has neither. Choose Compass if you work alone and want MongoDB's official desktop client. Comparison based on each project's documentation, December 2026.

## FAQ

### Is there a web version of MongoDB Compass?

MongoDB ships Compass as a desktop app. Atlas has a browser-based Data Explorer for Atlas clusters. For a MongoDB server you host yourself, use a third-party web GUI such as BsonDeck, which you run next to the database and open in a browser.

### Does it work with MongoDB Atlas?

BsonDeck accepts `mongodb://` and `mongodb+srv://` connection strings, the latter being what Atlas provides. Add the IP address of the BsonDeck server to your Atlas network access list.

### My MongoDB runs on the same machine. What address do I use?

Inside the container, `localhost` is the container itself. With Docker Desktop use `host.docker.internal`. On Linux, add `--add-host=host.docker.internal:host-gateway` to `docker run`; a MongoDB that listens only on `127.0.0.1` also needs `--network host` instead of `-p`, plus `-e BSONDECK_ADDR=127.0.0.1:8080` to keep the UI off the network, and then `localhost` works.

### Can I give teammates read-only access to MongoDB?

Yes. Put them in a group with the `read` role on a connection, database or single collection. See [Users, groups and permissions](docs/permissions.md).

## Documentation

| Guide | Contents |
| --- | --- |
| [User guide](docs/user-guide.md) | Every screen, with screenshots and keyboard shortcuts |
| [Configuration](docs/configuration.md) | Environment variables and health check |
| [Users, groups and permissions](docs/permissions.md) | Access model, roles and audit logs |
| [Deployment](docs/deployment.md) | HTTPS reverse proxy, backups, upgrades |
| [Security](SECURITY.md) | Built-in protections, hardening and reporting |
| [Contributing](CONTRIBUTING.md) | Development setup and project layout |
| [Changelog](CHANGELOG.md) | What changed in each release |

## Security

> [!IMPORTANT]
> BsonDeck holds your connection strings, **stored in plaintext** in its data directory. Serve it over HTTPS, protect that directory, and read [SECURITY.md](SECURITY.md) before exposing it beyond your machine.

## Contributing

Found a bug or missing something? [Open an issue](https://github.com/quangpl/bsondeck-mongodb-web-gui/issues/new/choose). Pull requests are welcome, see [CONTRIBUTING.md](CONTRIBUTING.md).

If BsonDeck is useful to you, a ⭐ helps other people find it.

## License

[MIT](LICENSE)

---

MongoDB, Compass and Atlas are trademarks of MongoDB, Inc. BsonDeck is an independent project and is not affiliated with or endorsed by MongoDB, Inc.
