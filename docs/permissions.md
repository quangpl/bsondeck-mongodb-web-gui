# Users, groups and permissions

BsonDeck has its own user accounts, independent of MongoDB users.

- **Admin** — exactly one account, the one created on first run. Full access to every connection, database and collection, plus server status, performance, current operations, the command shell, logs, and management of connections, groups and users. It cannot be deleted or disabled.
- **User** — sees only what their groups grant. Connections, databases and collections outside those grants are hidden.

## Groups

A group has a name and a list of grants. In each grant an empty field (or `*`) means all:

- **Connection** — one connection, or all connections.
- **Database** — a database name, or all databases. "All databases" does not include `admin`, `local` or `config`; name them to grant them. `system.*` collections need a grant that names the collection.
- **Collection** — empty means the whole database.
- **Role** — all roles, or one of:

| Role | Capabilities |
| --- | --- |
| `read` | Browse databases and collections, query documents, view stats and indexes, export. |
| `readWrite` | Everything in `read`, plus insert, update and delete documents, bulk operations, import, create/drop/rename collections, manage indexes. |
| `dbAdmin` | Schema-level administration without data access: list collections, stats, create/drop/rename collections, manage indexes, edit validation rules. Cannot read or write documents. |
| `dbOwner` | Everything in `readWrite` and `dbAdmin`, plus dropping the database. |

Only the admin creates views and edits their pipelines, whatever the role: MongoDB runs a view with the connection's account, so it would keep showing its source after a grant is removed. Users query and drop views like collections.

## Effective access

When creating or editing a user, the admin ticks the groups the user belongs to. A user's access is the **union** of the grants of all their groups: a user in one group with `read` on `sales` and another with `readWrite` on `sales.orders` can edit only `orders`.

Deleting a group removes it from every user; deleting a connection removes its grants from every group.

When a connection fails, only the admin sees the driver's error text (and it is written to the server log); other users are told to ask the admin.

## Audit logs

**Logs** (admin) lists sign-ins, failed sign-ins, refused access and every change, export, shell command and killed operation. Filter by user, action, connection, date and text; open an entry to compare before and after. Each user also has an activity page. Entries cannot be edited or deleted from the application, and passwords and connection-string credentials are masked. The log keeps document contents and grows without limit; protect and monitor the data directory.
