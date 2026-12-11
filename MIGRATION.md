# Migrating ARTEX → ANVIL

ANVIL is an ARTEX fork: it keeps the ARTEX database schema and migrations, adds
later migrations on top, and keeps every `ARTEX_*` environment variable. There
are two ways to move an existing installation:

| Path | Keeps the old stack intact | Downtime | Use when |
| --- | --- | --- | --- |
| [A. In-place upgrade](#path-a-in-place-upgrade-same-database) | No (same DB, same host) | Short | You want one installation, upgraded in place. |
| [B. Parallel import](#path-b-parallel-import-old-stack-kept) | Yes (old data untouched) | None for the old stack | You want to test ANVIL before switching over. |

Before either path, back up **PostgreSQL, `./data` and `./keys` together**.
`keys/secret.key` (or `ARTEX_SECRET_KEY` when you set one instead) encrypts
secrets at rest, including agent credentials. A database restored without the
matching key starts, but those secrets can no longer be decrypted.

## Product mode and image names

- `ANVIL_PRODUCT_MODE` defaults to `code`: pentest surfaces are hidden and
  refused. Set `ANVIL_PRODUCT_MODE=pentest` only if you need the upstream
  pentest feature set.
- Images come from the fork: `ghcr.io/arbazkhan444/anvil` (panel),
  `anvil-runner`, `anvil-worker`, `anvil-worker-code` and
  `anvil-egress-proxy` (sandbox). The GHCR compose file defaults to tag `0.7.1`;
  pin a release with `ANVIL_IMAGE_TAG` (`ARTEX_IMAGE_TAG` is still read as a
  fallback for existing `.env` files).
- Runtime configuration did not change: every `ARTEX_*` variable, `./data` and
  `./keys` keep their meaning and their paths.

The commands below use `docker-compose.ghcr.yml`. With a source checkout and
`docker-compose.yml`, drop the `-f` flag (or keep it) and use `docker compose
build` instead of `pull`.

---

## Path A: in-place upgrade (same database)

Your existing database and volumes stay; the new image applies its extra
migrations at startup.

### 1. Stop the application (leave PostgreSQL data intact)

```bash
cd /path/to/artex
docker compose -f docker-compose.ghcr.yml stop artex artex-runner
```

Do **not** run `down -v`: that deletes the `pgdata` volume.

### 2. Back up the database, `data/` and `keys/`

Start PostgreSQL only (it is already there, this just makes sure it runs), take
a consistent custom-format dump, then archive the bind mounts:

```bash
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "backups/$STAMP"
docker compose -f docker-compose.ghcr.yml up -d postgres
docker compose -f docker-compose.ghcr.yml exec -T postgres \
  sh -c 'pg_dump -Fc -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  > "backups/$STAMP/artex.dump"
tar -czf "backups/$STAMP/data-keys.tgz" data keys
```

- `backups/$STAMP/artex.dump` is the rollback point for the database.
- `backups/$STAMP/data-keys.tgz` holds task workspaces and `keys/`. Keep it:
  `keys/secret.key` cannot be regenerated.

### 3. Pull the ANVIL image

```bash
# GHCR image
docker compose -f docker-compose.ghcr.yml --profile build-only pull
# or, from a source checkout
git pull && docker compose build
```

The `--profile build-only` pull also fetches the worker, worker-code and
egress-proxy images the runner starts per task.

### 4. Point the stack at ANVIL

In `.env`:

```ini
ANVIL_IMAGE_TAG=0.7.1          # or the release you are moving to
ANVIL_PRODUCT_MODE=code        # default; pentest requires "pentest"
```

Keep every `ARTEX_*` value (database parts, `ARTEX_RUNNER_TOKEN`,
`ARTEX_SECRET_KEY`, budgets, …) exactly as it was.

### 5. Start and verify

```bash
docker compose -f docker-compose.ghcr.yml up -d
curl -fsS http://127.0.0.1:8787/api/health               # public health probe
docker compose -f docker-compose.ghcr.yml logs artex     # startup and migration log
```

Verify the migrations were applied — the newest version should be the latest
file in `db/migrations` (currently `0035`):

```bash
docker compose -f docker-compose.ghcr.yml exec -T postgres \
  sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc \
    "select max(version) from schema_migrations"'
```

Verify your data survived:

```bash
docker compose -f docker-compose.ghcr.yml exec -T postgres \
  sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tAc \
    "select (select count(*) from tasks) as tasks,
            (select count(*) from agents) as agents"'
```

Log in with your existing admin password and check the console: tasks, agents,
custom skills and settings should be listed. Built-in skills ship inside the
image (`/app/skills`); custom skills live under the bind mounts and were covered
by the `data/keys` backup.

### 6. Confirm the product pack refuses pentest work

```bash
BASE=http://127.0.0.1:8787
TOKEN=$(curl -fsS -X POST "$BASE/api/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"username":"ARTEX","password":"<your admin password>"}' | jq -r .token)

# Lightweight mode check: expect {"mode":"code"}
curl -fsS "$BASE/api/product"

# Pentest creation must be refused: expect 403
curl -sS -o /dev/null -w '%{http_code}\n' -X POST "$BASE/api/tasks" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"mode-check","description":"mode check","goal":"mode check","domain":"pentest"}'

# Code creation must still work: expect 201
curl -sS -o /dev/null -w '%{http_code}\n' -X POST "$BASE/api/tasks" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"mode-check-code","description":"mode check","goal":"mode check","domain":"code"}'
```

Delete the `mode-check-code` task in the console afterwards if you do not want
it.

### Rollback

Use the `$STAMP` value from step 2 (re-export it if you are in a new shell).
The database now records migrations the old binary does not know. ANVIL/ARTEX
refuse to start against a schema newer than the binary (fail closed), so a
rollback restores the backup as well as the image tag:

```bash
docker compose -f docker-compose.ghcr.yml stop artex artex-runner
docker compose -f docker-compose.ghcr.yml exec -T postgres \
  sh -c 'pg_restore --clean --if-exists --no-owner --single-transaction -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  < "backups/$STAMP/artex.dump"
tar -xzf "backups/$STAMP/data-keys.tgz"   # only needed if data/keys changed
ANVIL_IMAGE_TAG=<previous-tag> docker compose -f docker-compose.ghcr.yml up -d
```

`pg_restore --clean` drops and recreates the dumped objects; run it with the
panel stopped.

---

## Path B: parallel import (old stack kept)

This builds a second, fresh ANVIL stack from the old database and bind mounts.
The old installation keeps its data; switching over is a DNS/port change, not a
data change. `scripts/import_artex.sh` does the mechanical steps.

### 1. Export the old installation

```bash
./scripts/import_artex.sh export \
  --compose-dir /srv/artex \
  --out /srv/anvil-bundle
```

The bundle contains `artex.dump` (custom-format `pg_dump`), copies of `data/`
and `keys/`, and `manifest.txt` (creation time, image refs, schema version).
If `keys/` is missing the export fails unless you pass
`--allow-missing-keys`; only do that when the old stack used `ARTEX_SECRET_KEY`
and you will set the same value in the new `.env`.

### 2. Create the fresh ANVIL stack

```bash
mkdir -p /srv/anvil && cd /srv/anvil
cp /srv/artex/docker-compose.ghcr.yml .
cp /srv/artex/.env .env        # same ARTEX_* secrets, new ANVIL_IMAGE_TAG
# edit .env: POSTGRES_PASSWORD, ARTEX_RUNNER_TOKEN, ANVIL_PRODUCT_MODE=code
docker compose -f docker-compose.ghcr.yml up -d postgres
```

Start **only** `postgres`: the panel must not run yet, because the restore
target must be empty (the script refuses a started stack unless `--force`).

### 3. Restore into the new stack

```bash
./scripts/import_artex.sh restore \
  --bundle /srv/anvil-bundle \
  --compose-dir /srv/anvil
```

The script checks the target is fresh (no `schema_migrations` rows, no admin
password), copies `keys/` and `data/` (it refuses to overwrite an existing
non-empty `keys/` without `--force`), and runs
`pg_restore --clean --if-exists --no-owner --single-transaction` into the new
PostgreSQL. It stops on the first failure (the restore transaction rolls back)
and prints the remaining commands.

### 4. Start and verify

```bash
docker compose -f docker-compose.ghcr.yml up -d
curl -fsS http://127.0.0.1:8787/api/health
```

Then repeat Path A, steps 5 and 6: check `max(version)` from
`schema_migrations`, log in with the old admin password, confirm tasks/agents/
skills, and verify `POST /api/tasks` with `domain=pentest` returns 403 while
`domain=code` works.

Both stacks map port 8787 on the host. Either stop the old stack before
starting the new one, or remap the new host port with a small override file
(e.g. `ports: ["127.0.0.1:8797:8787"]`) while you compare them.

### Important: the key travels with the database

Agent keys and other secrets are encrypted with `keys/secret.key` or, when set,
`ARTEX_SECRET_KEY`. The dump alone is not enough:

- If the old stack used `keys/secret.key`, the bundle's `keys/` must be
  restored (the script does this).
- If the old stack used `ARTEX_SECRET_KEY`, set the **same** value in the new
  `.env`; `keys/` will not contain `secret.key`.
- Restoring the database without either key leaves the encrypted values
  undecryptable. There is no recovery for them.

---

## Compatibility notes

- **Environment:** all `ARTEX_*` names are unchanged (`ARTEX_PG_*`,
  `ARTEX_JWT_KEY_DIR`, `ARTEX_SECRET_KEY`, `ARTEX_RUNNER_TOKEN`,
  `ARTEX_SANDBOX`, budgets, …). New settings are additive:
  `ANVIL_PRODUCT_MODE`, `ANVIL_REPO_ROOTS`, `ANVIL_CLONE_ROOT`,
  `ANVIL_CLONE_HOSTS`.
- **Product pack:** `ANVIL_PRODUCT_MODE` defaults to `code`; an unknown value
  falls back to `code`. `pentest` must be set explicitly.
- **Storage:** `./data` (task workspaces, audit) and `./keys` (JWT + secret key)
  keep their in-container paths (`/app/data`, `/app/keys`).
- **Schema:** ANVIL keeps every ARTEX table and migration and adds later ones.
  Pending migrations apply automatically on startup; the app refuses to run
  against a `schema_migrations` version it does not ship or with a checksum
  mismatch.
- **Database roles:** `pg_dump`/`pg_restore` move schema and data, not roles or
  passwords. The new stack's PostgreSQL creates its own role from
  `POSTGRES_USER`/`POSTGRES_PASSWORD`; `--no-owner` makes the restored objects
  belong to it. Keep `ARTEX_PG_*` consistent with the target stack.
- **Images:** switch any upstream `baarai/artex*` image reference (panel and
  sandbox) to the fork's `arbaz-wft/anvil*` repositories.
  Sandbox tasks need `anvil-worker`, `anvil-worker-code`, `anvil-runner` and
  `anvil-egress-proxy` from the same tag; a plain `pull` skips the per-task
  images unless you include `--profile build-only`.
