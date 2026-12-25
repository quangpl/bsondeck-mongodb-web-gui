# User guide

What you can see and do depends on your [groups](permissions.md). The administrator sees everything.

- [First sign-in](#first-sign-in)
- [Documents](#documents)
- [Aggregations](#aggregations)
- [Schema and data model](#schema-and-data-model)
- [Indexes and validation](#indexes-and-validation)
- [Import and export](#import-and-export)
- [Administration](#administration)
- [Keyboard shortcuts](#keyboard-shortcuts)

## First sign-in

The administrator adds MongoDB connections under **Connections**. **Test connection** reports the server version before you save. Everyone else signs in and finds the connections shared with them on the home page. Change your password under **Account**.

Switch connections from the header. The sidebar lists the databases and collections of the current one. The theme button cycles between light, dark and system.

![Dashboard in dark theme](images/dashboard-dark.png)

## Documents

Open a collection to query it. **Filter** takes JSON with quoted keys; Extended JSON and helpers such as `ObjectId("…")` and `ISODate("…")` work. **Options** holds projection, sort, collation, skip, limit and max time.

![Documents tab](images/documents.png)

- Switch between **Table** and **JSON** views.
- Open a document to edit, clone or delete it, or use **Insert document**.
- **Explain** shows the stage tree, index usage and execution stats.
- **Save query** keeps a favorite; recent queries are under **History & favorites**.
- **Export to language** produces MongoDB Shell, Node.js, Python, Java, C# or Go code.
- **Bulk update/delete** changes every document matching a filter. Review the filter before you confirm.

## Aggregations

Write the pipeline as a JSON array, or insert stages from the snippet buttons. **Preview stages** shows the documents after each stage; `$out` and `$merge` are never run in a preview. You can save the pipeline or export it as code. The administrator can also save it as a view and edit a view's pipeline.

![Aggregation stage preview](images/aggregation.png)

## Schema and data model

**Schema** samples a collection and shows each field path with its presence, types and example values. **Copy JSON Schema** gives you the result to reuse.

![Schema analysis](images/schema.png)

**Data model**, opened from a database page, draws its collections and the references between them. Drag boxes, zoom, and export as SVG, PNG or Mermaid. It is inferred from a sample, so treat it as a guide. Users see only the collections they can read.

![Data model diagram](images/data-model.png)

## Indexes and validation

**Indexes** creates, hides and drops indexes, including unique, TTL and partial ones. **Validation** edits the `$jsonSchema` validator, validation level and action.

## Import and export

**Import / Export** reads JSON, NDJSON and CSV, and writes the same three formats. An export honors filter, projection, sort, collation and limit. CSV flattens nested fields into dotted column names.

## Administration

These pages are for the administrator only.

**Groups and users** — see [Users, groups and permissions](permissions.md).

![Group permissions](images/permissions.png)

**Logs** — filter by user, action, connection, date or text, and open an entry to compare before and after.

![Audit logs](images/audit-logs.png)

**Performance** — live operations, connections, memory, network and slow operations for the current connection.

![Performance charts](images/performance.png)

**Server status, current operations and shell** — view server counters, kill running operations, and run database command documents such as `{"count": "orders"}`. Shell commands run with the privileges of the account in the connection string.

## Keyboard shortcuts

| Keys | Action |
| --- | --- |
| `/` or `Ctrl`/`⌘` + `K` | Focus the search or filter field |
| `Ctrl`/`⌘` + `J` | Switch connection |
| `Ctrl`/`⌘` + `Enter` | Run the pipeline or command in the editor |
