# Concepts

Understanding how yayPi works will help you configure it correctly and debug problems quickly.

## The YAML-to-API pipeline

yayPi is a **runtime interpreter**, not a code generator. When you run `yaypi run`, it reads your YAML files, builds an in-memory representation of your API, and starts an HTTP server — no Go source files are generated or compiled.

**Startup sequence:**

1. Load and parse `yaypi.yaml`
2. Expand env var interpolations (`${VAR:-default}`)
3. Glob-expand `include:` patterns and load entity/endpoint/auth/job/seed/email/webhook/policy files
4. Validate cross-references (entity names, field names, etc.)
5. Build the **schema registry** (resolved entity definitions)
6. Connect to the database(s)
7. Optionally auto-migrate (dev only)
8. Load the Casbin policy engine from `roles.yaml` + `model.conf`
9. Initialize plugins; auto-register email and webhook hooks
10. Build the chi router (one route per CRUD operation)
11. Start cron scheduler
12. Listen for HTTP requests

## The `kind` system

Every YAML file (other than `yaypi.yaml` itself) must declare a `kind`. The loader uses this to know how to parse and register the file:

| `kind` | Purpose |
|---|---|
| `entity` | Defines a data model and its database table |
| `endpoints` | Defines REST routes for one or more entities |
| `auth` | Defines register, login, me, OAuth2, and refresh routes |
| `jobs` | Defines background cron jobs |
| `seed` | Defines idempotent seed rows, applied with `yaypi seed` |
| `email` | Defines email notifications triggered by lifecycle events |
| `webhooks` | HTTP webhooks: outbound on lifecycle events, or inbound receivers (`mode: inbound`) that write entities |
| `policy` | Defines RBAC roles and permissions |

Files are discovered via the `include:` globs in `yaypi.yaml`.

## Env var interpolation

yayPi supports `${VAR:-default}` syntax anywhere in `yaypi.yaml` and any included file. Interpolation happens at load time, before parsing.

```yaml
databases:
  - name: primary
    dsn: ${DATABASE_URL:-postgres://localhost/myapp}

auth:
  secret: ${JWT_SECRET}   # required, no default — fails if unset
```

- `${VAR}` — required; startup fails if `VAR` is unset
- `${VAR:-default}` — optional; uses `default` if `VAR` is unset

## How a request is processed

Every request goes through this pipeline:

```
Request
  → RealIP (extracts real client IP behind proxies)
  → RequestID (generates/propagates X-Request-Id)
  → Logger (structured zerolog entry)
  → Recover (catches panics, returns 500)
  → RateLimit (token bucket — global or per-endpoint)        ← 429 on excess
  → APIKeyAuth (X-API-Key header check, if configured)       ← 401 on bad key
  → RequireAuth (JWT verification — per route)               ← 401 on failure
  → RBAC (Casbin enforcement — per route)                    ← 403 on failure
  → RBAC: auth.roles check                                   ← 403 if role not in list
  → RBAC: auth.conditions check                              ← 403 if any condition fails
  → Handler (list / get / create / update / delete)
      → validateFields() (field validation rules)            ← 422 on failure
      → immutable field stripping (update only)
      → write_roles: strip restricted fields from body       ← silent drop
      → row_access: resolve SQL WHERE fragment
      → Query Builder (parameterized SQL + row filter)
      → Database
      → read_roles: strip restricted fields from response
      → plugin.Dispatcher (after hooks — email, webhook, custom)
  → Response
```

## Auth: four layers

yayPi enforces four independent security mechanisms:

### API keys (optional)

If `auth.api_keys` is configured, `APIKeyAuth` middleware runs first. It checks the `X-API-Key` header (or a query param). A valid key sets the request Subject with the key's associated role. If a key is present but invalid, the request is rejected with 401.

When both API key and JWT auth are configured, **either one is sufficient** — if the API key succeeds, JWT is skipped. This lets services use API keys while users use JWTs.

### Layer 1 — JWT (`RequireAuth`)

Verifies the token is cryptographically valid, not expired, and uses the configured algorithm. Extracts `sub`, `role`, and `email` from claims and attaches them to the request context as the *subject*. Skipped if API key already set the Subject.

Returns **401** if the token is absent (when `require: true`), invalid, or expired.

### Layer 2 — Casbin RBAC + roles + conditions

Three checks happen in sequence in the RBAC middleware:

1. **Casbin** — `Enforce(role, EntityName, action)` against `roles.yaml` permissions. Returns 403 if not allowed.
2. **`auth.roles`** — if set, the subject's role must be in the list. Returns 403 if not.
3. **`auth.conditions`** — if set, all CEL-lite expressions against the subject must be true. Returns 403 if any fails.

An endpoint with `auth.require: false` skips all three checks entirely (public access).

### Layer 3 — ABAC in the handler

After the middleware, three more checks run inside the handler itself:

4. **`access.write_roles`** — restricted fields are silently stripped from the request body before any DB write (no error).
5. **`row_access`** — a SQL `WHERE` fragment is resolved from the rules and injected into the query. No match → 403/404.
6. **`access.read_roles`** — restricted fields are stripped from the response JSON before it is sent.

See [Authorization](authorization.md) for the full reference.

## Field validation

Fields can declare validation rules under `validate:`. Validation runs on both create and update, before any database write.

```yaml
- name: email
  type: string
  validate:
    required: true
    format: email         # email | url | uuid | slug
    message: "must be a valid email address"

- name: price
  type: decimal
  validate:
    min: 0.01
    max: 99999.99
```

Every provided field is also type-checked against its declared type. Validation errors return **400** in the standard error envelope, with a field-keyed map:
```json
{ "error": "validation failed", "code": "validation_failed", "request_id": "…", "errors": { "email": "email must be a valid email address" } }
```

## Immutable fields

Fields marked `immutable: true` are silently stripped from `PATCH` (update) payloads. They can be set on `POST` (create) but never changed afterward:

```yaml
- name: order_number
  type: string
  immutable: true
```

## Rate limiting

A token bucket limiter can be applied globally or per-endpoint:

```yaml
# yaypi.yaml — global
server:
  rate_limit:
    requests_per_minute: 120
    burst: 30
    key_by: ip      # ip (default) | user (JWT sub)

# endpoints — per-endpoint (overrides global for this route)
- path: /auth/register
  rate_limit:
    requests_per_minute: 5
    burst: 2
```

Excess requests receive **429 Too Many Requests**.

## Pagination

Two pagination styles are available on `list` endpoints:

**Cursor pagination** (default) — HMAC-signed opaque cursors. Best for live data feeds. Clients use `next_cursor` to fetch the next page:
```json
{ "data": [...], "meta": { "count": 20, "next_cursor": "eyJ..." } }
```

**Offset pagination** — traditional page/offset. Supports optional total count:
```json
{ "data": [...], "meta": { "count": 20, "limit": 20, "offset": 0, "page": 1, "total": 312 } }
```

Configure with `pagination.style: cursor` or `pagination.style: offset`.

## Bulk create

When `create.bulk: true`, a `POST` endpoint accepts a JSON array instead of a single object. Two error modes are available:

- `abort` (default) — stop on the first error, return 400. All-or-nothing.
- `partial` — continue past errors, return 207 Multi-Status with per-item results.

## Email and webhook hooks

Email and webhook triggers are configured in YAML with no Go code. Both go through a **transactional outbox**: the message is stored in the same database transaction as the change that triggered it, then delivered by a background worker with retries. A message is never lost when a receiver is down or the process restarts, and never sent for a change that rolled back.

**Email** (`kind: email`) — HTML email over SMTP, configured by the `smtp:` block in `yaypi.yaml` (with `SMTP_*` env-var fallbacks) and retried per `smtp.retry`. Templates use `{{record.FIELD}}`; values are HTML-escaped.

**Webhooks** (`kind: webhooks`) — HTTP requests with JSON-safe payload templates, optional HMAC signatures, and SSRF protection that checks the resolved address at connect time. See [Plugins](plugins.md#built-in-webhook-hooks-kind-webhooks).

## Seed data

Seed files (`kind: seed`) define rows that should exist in the database. They are applied with `yaypi seed` (never by `yaypi run` or server start) and are **idempotent** — if a row with the given `key_field` value already exists, it is skipped. Pass `--upsert` to update existing rows instead (see [Insert-only vs upsert](#insert-only-vs-upsert)).

### File format

```yaml
version: "1"
kind: seed

seeds:
  - entity: Role          # entity name (must be defined in an entity file)
    key_field: name       # field used to detect existing rows; if a row with this value exists, skip it
    data:
      - name: admin
      - name: editor
      - name: member
```

Multiple entities can be seeded in a single file or split across many files. Files are applied in the order they are returned by the glob pattern.

### Environment variable substitution

Values in `data` support `${ENV_VAR}` substitution:

```yaml
kind: seed
seeds:
  - entity: User
    key_field: email
    data:
      - email: "${ADMIN_EMAIL}"
        password: "${ADMIN_PASSWORD}"   # User seeds only: bcrypt-hashed into password_hash
        role: admin
```

### Running seeds

Seeds are applied by the CLI (typically as a deploy step after `migrate up`):

```bash
yaypi seed            # insert missing rows, leave existing ones alone
yaypi seed --upsert   # insert missing rows and update existing ones
```

### Insert-only vs upsert

| | `yaypi seed` | `yaypi seed --upsert` |
|---|---|---|
| Row's `key_field` value not in the table | inserted | inserted |
| Row's `key_field` value already in the table | skipped, unchanged | updated |
| Columns the seed row doesn't list | — | left as they are |
| `updated_at` (entities with `timestamps: true`) | — | set to now, unless the row sets it |
| Rows in the table but not in any seed file | left alone | left alone (never deleted) |

Things to know:

- **`key_field` can be any column**, including the primary key. If seed rows carry their own ids, `key_field: id` matches on them. The field doesn't need `natural_key` on the entity; that setting is for the upsert *endpoint* and `Store.Upsert`, not for seeds.
- **Pick a unique `key_field`.** If it isn't unique (a `title`, say), insert-only seeding skips a new row whenever any existing row shares its value, and `--upsert` overwrites every row with that value.
- **Seeds write SQL directly.** Hooks, entity `rules`, field validation and audit logging don't run, the same as insert-only seeding. Run your own validation over the files first if the data matters.
- **One transaction per database.** A failing row rolls back the whole run, not just its entry. `--dry-run` runs everything and rolls back, so you can preview the counts first. A run that spans several databases is atomic per database only: if a later database's commit fails, earlier ones stay committed.
- **`User` seeds** hash `password` again on every `--upsert` run, so the stored hash changes even when the password doesn't.

The command is idempotent — running it multiple times is safe.

## Token refresh

When `refresh.enabled: true` in an auth file, register/login/OAuth issue a long-lived refresh token alongside a short-lived JWT. Refresh tokens are stored hashed in the database and rotated on every `POST /auth/refresh`; replaying a used one revokes that whole session. `POST /auth/logout` and `/auth/logout-all` revoke sessions. See [Auth Endpoints](auth-endpoints.md#tokens).

Storage options: `cookie` (HttpOnly, sent automatically by browsers) or `body` (JSON — better for native apps).

## Soft delete

Entities with `soft_delete: true` get a `deleted_at timestamptz` column. When a record is soft-deleted, `deleted_at` is set to the current timestamp. yayPi automatically appends `WHERE deleted_at IS NULL` to every `SELECT`, `UPDATE`, and soft-`DELETE` query, so soft-deleted records are invisible to all API operations.

Entities without `soft_delete` are hard-deleted with a real `DELETE FROM` statement.

## Migration engine

The migration engine is **diff-based**: it reads the database catalog to discover what currently exists in each database, then compares that to your entity definitions and generates only the DDL statements needed to close the gap.

What it auto-detects:
- New tables (generates `CREATE TABLE`)
- New columns (generates `ALTER TABLE … ADD COLUMN`)
- New indexes (generates `CREATE INDEX CONCURRENTLY`)

What it does NOT do:
- Drop tables or columns (warns only — to prevent accidental data loss)
- Rename tables or columns (must be done manually)

See [Migrations](migrations.md) for the full workflow.
