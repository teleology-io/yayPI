# CLI Reference

## Global flag

All commands accept:

```
--config, -c <path>   Path to yaypi.yaml (default: yaypi.yaml)
```

## Commands

### `yaypi init <name>`

Scaffold a new yayPi project.

```bash
yaypi init my-api
```

Creates:

```
my-api/
├── yaypi.yaml
├── entities/
├── endpoints/
└── policies/
    └── model.conf
```

Then prints next steps:

```
Project "my-api" created. Next steps:
  cd my-api
  export DATABASE_URL=postgres://localhost/my-api
  yaypi run
```

---

### `yaypi validate`

Validate all configuration files. Loads config, expands includes, checks cross-references, and warns about sensitive plain-text values. Exits 0 on success, non-zero on error.

```bash
yaypi validate
yaypi validate --config path/to/yaypi.yaml
```

**Success:**
```
INF configuration is valid
```

**With warning:**
```
WRN auth.secret contains a plain-text value; use ${ENV_VAR} instead
INF configuration is valid
```

**With error:**
```
ERR entity "Author" referenced in endpoint but not defined  file=endpoints/posts.yaml
1 validation error(s)
```

**What it checks:**
- All entity names referenced in endpoints exist
- All entity names referenced in relations exist
- No circular entity references
- `references.entity` targets exist
- Sensitive fields are not plain-text values (warning only)

---

### `yaypi run`

Start the API server. Blocks until interrupted.

```bash
yaypi run
yaypi run --config path/to/yaypi.yaml
```

**Startup output:**
```
INF server starting addr=:8080 base_url=/api/v1
```

**Graceful shutdown** (on SIGINT or SIGTERM):
```
INF shutting down signal=interrupt
```

The server waits up to `server.shutdown_timeout` for in-flight requests to complete before exiting.

**Plugins:** When you need plugins, use yaypi as a library in your own `main.go` instead of this command. See [Plugins](plugins.md) for details.

---

### `yaypi seed`

Apply seed files. Seeds are not applied by `yaypi run`; run this after `yaypi migrate up` (in a deploy step or CI). In `User` seeds, a `password` value is bcrypt-hashed into `password_hash`.

```bash
yaypi seed
yaypi seed --upsert
yaypi seed --upsert --dry-run
yaypi seed --config path/to/yaypi.yaml
```

| Flag | Default | Description |
|---|---|---|
| `--upsert` | `false` | Update rows whose `key_field` value already exists instead of skipping them |
| `--dry-run` | `false` | Apply everything inside the transaction, print the counts, then roll back. The database is left unchanged |

By default seeds are **insert-only and idempotent**: a row is inserted only if no row with the matching `key_field` value exists, and existing rows are never changed. Running this multiple times is safe.

With `--upsert`, existing rows are **updated** from the seed file: every column the seed row lists (except `key_field`) is overwritten, columns the row doesn't list are left as they are, and `updated_at` is set to now on entities with `timestamps: true`. New rows are inserted as usual. Use it when the seed files are the source of truth for the data, for example content that is edited in YAML and pushed to the database.

**One transaction per run.** Every seed entry for a database is applied inside one transaction, committed only after all entries succeed. If any row fails, the whole run is rolled back and nothing is written. Each database is atomic on its own: a run that seeds entities on several databases commits them one after another, so if a later commit fails, the databases committed before it keep their changes.

With `--dry-run`, the run does all the same work and prints the same counts, then rolls back. Use it to preview an `--upsert` before applying it.

**Output** — one line per seed entry, then a summary:
```
INF seed applied entity=Role inserted=1 skipped=2
INF seed complete
```

With `--upsert`, `updated` replaces `skipped` (every existing row that matched is counted, changed or not):
```
INF seed applied entity=Role inserted=1 updated=2
INF seed complete
```

With `--dry-run`, each line also has `dry_run=true` and the run ends with:
```
INF dry run: all seed changes rolled back
```

Per-entry `seed applied` lines are written before the commit. If a later entry fails, the run ends with `ERR seed failed; all changes rolled back`, and none of the earlier "applied" entries were kept.

Seed files must be included via the `include:` globs in `yaypi.yaml`:

```yaml
include:
  - seeds/**/*.yaml
```

See [Concepts — Seed data](concepts.md#seed-data) for the full file format reference.

---

### `yaypi migrate generate`

Generate migration files by diffing entity definitions against the live database.

```bash
yaypi migrate generate
yaypi migrate generate --name add_user_bio
```

**Flags:**

| Flag | Default | Description |
|---|---|---|
| `--name` | `migration` | Name embedded in the migration filename |

**Output:**
```
INF migration files generated up=migrations/20240315120000_add_user_bio.up.sql down=migrations/20240315120000_add_user_bio.down.sql
```

Each configured database is diffed separately. Files for the default database go to `migrations/` next to `yaypi.yaml`, and files for any other database go to `migrations/<name>/`. If the schema is already up to date (no diff), no files are generated and the command exits cleanly.

---

### `yaypi migrate up`

Apply pending migrations in chronological order.

```bash
yaypi migrate up
yaypi migrate up --steps 1
```

**Flags:**

| Flag | Default | Description |
|---|---|---|
| `--steps` | `0` (all) | Number of pending migrations to apply per database |
| `--allow-drift` | `false` | Apply even if an already-applied file's checksum changed |

Runs for every database, holding a database lock so concurrent runs wait their turn. Each migration and its bookkeeping row commit in one transaction. If an applied migration file was edited since it ran, the command refuses to continue unless you pass `--allow-drift`.

**Output:**
```
INF migrations applied
```

---

### `yaypi migrate down`

Roll back applied migrations.

```bash
yaypi migrate down --steps 1
```

**Flags:**

| Flag | Required | Description |
|---|---|---|
| `--steps` | yes | Number of migrations to roll back |
| `--database` | no | Database to roll back (default: the default database) |

`--steps` is required to prevent accidental rollbacks.

---

### `yaypi migrate status`

Show the status of all migrations.

```bash
yaypi migrate status
```

**Output:**
```
database primary (migrations):
  APPLIED  20240315120000_create_users.up.sql
  APPLIED  20240315120001_create_posts.up.sql
  PENDING  20240315120002_add_user_bio.up.sql
```

---

### `yaypi migrate verify`

Verify that all applied migration files match their recorded SHA-256 checksums. Detects tampering or accidental edits.

```bash
yaypi migrate verify
```

**Success:**
```
INF all migration checksums verified
```

**Failure:**
```
ERR checksum mismatch for migration "20240315120000_create_users"
```

### `yaypi apikey generate`

Create an API key for a DB-backed key table (`auth.api_keys.entity`). Prints the key, which you give to the client, and its SHA-256 digest, which you store in the key column. Only the digest is ever stored.

```bash
yaypi apikey generate
key:    yk_Qm9…   (give this to the client; it is not stored)
digest: 4be1…     (store this in the key column)
```

---

## CI/CD recommended pipeline

```yaml
# Example GitHub Actions step
- name: Migrate and verify
  run: |
    yaypi validate
    yaypi migrate generate --name ci_$(date +%Y%m%d)
    yaypi migrate up
    yaypi migrate verify
    yaypi seed
```

In production, always run `verify` after deploying to confirm migration files have not been modified.

## `yaypi spec`

Commands for generating OpenAPI specs. Requires at least one `spec:` entry in `yaypi.yaml`. See [OpenAPI](openapi.md) for configuration details.

### `yaypi spec generate`

Generate an OpenAPI 3.1 JSON spec to a file.

```bash
yaypi spec generate --name api
yaypi spec generate --name api --output docs/openapi.json
yaypi spec generate --name sdk --output sdk-spec.json --config path/to/yaypi.yaml
```

| Flag | Default | Description |
|---|---|---|
| `--name` | required | Name of the spec to generate (must match a `spec[].name` in `yaypi.yaml`) |
| `--output` | `openapi.json` | Output file path |
| `--walm` | off | Also write `walm.profile.yaml` next to the spec, for walm (see [OpenAPI](openapi.md#walm)) |
| `--config` | `yaypi.yaml` | Path to `yaypi.yaml` |

The generated file is valid OpenAPI 3.1 JSON that can be used with tools like Swagger UI, Redoc, or OpenAPI Generator.
