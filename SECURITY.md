# Security

## Reporting a vulnerability

Please do not open a public issue. Use **Security → Report a vulnerability** on the [GitHub repository](https://github.com/quangpl/bsondeck-mongodb-web-gui/security) and include the version or commit, steps to reproduce and the impact.

Fixes are made on the default branch.

## Built-in protections

- Passwords are bcrypt hashes; session tokens are stored as SHA-256 hashes. Session cookies are `HttpOnly` and `SameSite=Lax`.
- State-changing requests are protected against cross-site request forgery by origin checks.
- Every response carries a strict Content Security Policy (`script-src 'self'`), `X-Frame-Options: DENY` and `nosniff`.
- Failed sign-ins are limited per username and client address (an IPv6 client is its /64). After 20 failures for one username from any addresses, each address gets one try per 5 minutes for it.
- Uploads over 1 MiB are handled one per user and three at a time, and one input may hold at most 2,000,000 values. Indented JSON over 1 MiB is shown and exported on one line.
- The Docker image is distroless and runs as a non-root user.

## Hardening checklist

- Serve BsonDeck behind HTTPS and set `BSONDECK_SECURE_COOKIES=true`. See [Deployment](docs/deployment.md#https).
- Behind a reverse proxy set `BSONDECK_TRUSTED_PROXY=true`; otherwise every client shares the proxy's address and one client's failed sign-ins can block everyone.
- Change a generated or shared admin password right away, and give users only the groups they need.
- Treat the data directory as a secret: it holds connection strings with credentials and an audit log with document contents.
- Give each connection a MongoDB account scoped to what it needs, not one all-powerful account.
- The command shell and views run with the connection account's privileges.
