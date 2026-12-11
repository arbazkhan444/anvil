#!/usr/bin/env bash
# import_artex.sh — move an ARTEX installation to ANVIL.
#
#   scripts/import_artex.sh export  --compose-dir DIR [--out DIR] [--allow-missing-keys]
#   scripts/import_artex.sh restore --bundle DIR --compose-dir DIR [--force]
#
# export:  pg_dump the old stack (custom format) and copy data/ + keys/ into a
#          self-contained bundle with a manifest.
# restore: require a freshly initialised ANVIL stack (PostgreSQL started, panel
#          never started), copy keys/ and data/ in, and pg_restore the dump.
#
# The script never runs from inside a container and stops on the first failure.
set -euo pipefail

usage() {
	cat <<'EOF'
Usage:
  scripts/import_artex.sh export  --compose-dir DIR [--out DIR] [--allow-missing-keys]
  scripts/import_artex.sh restore --bundle DIR --compose-dir DIR [--force]

Modes:
  export    Dump the source stack's database and copy its data/ and keys/.
            --out DIR            Bundle directory (default: ./artex-bundle-<UTC>).
            --allow-missing-keys Continue without keys/ (only when the source used
                                 ARTEX_SECRET_KEY; without a key, encrypted
                                 secrets cannot be decrypted after restore).

  restore   Restore a bundle into a fresh ANVIL stack.
            --bundle DIR         Bundle written by the export mode.
            --force              Restore even if the target is not fresh, and
                                 overwrite an existing non-empty keys/.

The compose directory must contain docker-compose.yml (preferred) or
docker-compose.ghcr.yml. The PostgreSQL service must be named "postgres" and
running. Start only postgres in the target before restoring.

Exit status: 0 on success, non-zero on the first failure.
EOF
}

die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

warn() {
	printf 'warning: %s\n' "$*" >&2
}

step() {
	printf '\n==> %s\n' "$*"
}

refuse_container() {
	if [ -f /.dockerenv ] || [ -f /run/.containerenv ]; then
		die "refusing to run inside a container; run this from the Docker host"
	fi
}

MODE="${1:-}"
case "$MODE" in
export | restore) shift ;;
-h | --help | help) usage; exit 0 ;;
"") usage >&2; exit 2 ;;
*) usage >&2; die "unknown mode: $MODE" ;;
esac

COMPOSE_DIR=""
OUT_DIR=""
BUNDLE_DIR=""
FORCE=0
ALLOW_MISSING_KEYS=0

while [ $# -gt 0 ]; do
	case "$1" in
	--compose-dir)
		COMPOSE_DIR="${2:-}"
		[ -n "$COMPOSE_DIR" ] || die "--compose-dir needs a value"
		shift 2
		;;
	--compose-dir=*)
		COMPOSE_DIR="${1#*=}"
		shift
		;;
	--out)
		OUT_DIR="${2:-}"
		[ -n "$OUT_DIR" ] || die "--out needs a value"
		shift 2
		;;
	--out=*)
		OUT_DIR="${1#*=}"
		shift
		;;
	--bundle)
		BUNDLE_DIR="${2:-}"
		[ -n "$BUNDLE_DIR" ] || die "--bundle needs a value"
		shift 2
		;;
	--bundle=*)
		BUNDLE_DIR="${1#*=}"
		shift
		;;
	--force)
		FORCE=1
		shift
		;;
	--allow-missing-keys)
		ALLOW_MISSING_KEYS=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*) usage >&2; die "unknown option: $1" ;;
	esac
done

[ -n "$COMPOSE_DIR" ] || die "--compose-dir is required"
[ -d "$COMPOSE_DIR" ] || die "compose dir not found: $COMPOSE_DIR"
COMPOSE_DIR="$(cd "$COMPOSE_DIR" && pwd)"

if [ -f "$COMPOSE_DIR/docker-compose.yml" ]; then
	COMPOSE_FILE="$COMPOSE_DIR/docker-compose.yml"
elif [ -f "$COMPOSE_DIR/docker-compose.ghcr.yml" ]; then
	COMPOSE_FILE="$COMPOSE_DIR/docker-compose.ghcr.yml"
else
	die "no docker-compose.yml or docker-compose.ghcr.yml in $COMPOSE_DIR"
fi

if docker compose version >/dev/null 2>&1; then
	COMPOSE=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
	COMPOSE=(docker-compose)
else
	die "docker compose (plugin or docker-compose) is required"
fi

# compose <args...> runs inside the compose directory so relative bind mounts
# and .env resolve exactly as they do for the operator.
compose() {
	(cd "$COMPOSE_DIR" && "${COMPOSE[@]}" -f "$COMPOSE_FILE" "$@")
}

require_postgres() {
	local cid
	cid="$(compose ps -q postgres 2>/dev/null || true)"
	[ -n "$cid" ] || die "the postgres service is not running in $COMPOSE_DIR; start it with: docker compose -f $COMPOSE_FILE up -d postgres"
}

psql_value() {
	printf '%s\n' "$1" |
		compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -tA'
}

schema_version() {
	local exists
	exists="$(psql_value "SELECT CASE WHEN to_regclass('public.schema_migrations') IS NULL THEN '0' ELSE '1' END")" || return 1
	if [ "$exists" != "1" ]; then
		printf 'none'
		return 0
	fi
	local max
	max="$(psql_value "SELECT COALESCE(max(version), 0) FROM schema_migrations")" || return 1
	printf '%s' "$max"
}

dir_nonempty() {
	[ -d "$1" ] && [ -n "$(ls -A "$1" 2>/dev/null || true)" ]
}

print_restore_hint() {
	printf '\nNext steps:\n'
	printf '  cd %q\n' "$COMPOSE_DIR"
	printf '  # .env: set ANVIL_PRODUCT_MODE=code (default) and keep every ARTEX_* value\n'
	printf '  docker compose -f %s up -d\n' "$(basename "$COMPOSE_FILE")"
	printf '  curl -fsS http://127.0.0.1:8787/api/health\n'
	printf '  # log in with the existing admin password; check tasks, agents and skills\n'
	printf '  # POST /api/tasks with domain=pentest must return 403 in code mode\n'
}

refuse_container

# ---------------------------------------------------------------------------
# export
# ---------------------------------------------------------------------------
if [ "$MODE" = "export" ]; then
	if [ -z "$OUT_DIR" ]; then
		OUT_DIR="$PWD/artex-bundle-$(date -u +%Y%m%dT%H%M%SZ)"
	fi
	mkdir -p "$OUT_DIR"
	OUT_DIR="$(cd "$OUT_DIR" && pwd)"
	if [ -n "$(ls -A "$OUT_DIR" 2>/dev/null || true)" ]; then
		die "output directory is not empty: $OUT_DIR"
	fi

	require_postgres
	step "Checking PostgreSQL ($(basename "$COMPOSE_FILE")) in $COMPOSE_DIR"
	reachable="$(psql_value 'SELECT 1')" || die "cannot reach PostgreSQL through the postgres service"
	[ "$reachable" = "1" ] || die "unexpected PostgreSQL response: $reachable"

	step "Dumping the database to $OUT_DIR/artex.dump"
	tmp="$OUT_DIR/.artex.dump.tmp"
	trap 'rm -f "$tmp"' EXIT
	compose exec -T postgres sh -c \
		'exec pg_dump -Fc -U "$POSTGRES_USER" -d "$POSTGRES_DB"' >"$tmp"
	[ -s "$tmp" ] || die "pg_dump produced an empty file"
	mv "$tmp" "$OUT_DIR/artex.dump"

	if [ -d "$COMPOSE_DIR/data" ]; then
		step "Copying data/ (task workspaces, audit)"
		cp -a "$COMPOSE_DIR/data" "$OUT_DIR/data"
	else
		warn "no data/ directory in $COMPOSE_DIR; the bundle has no task workspaces"
	fi

	if dir_nonempty "$COMPOSE_DIR/keys"; then
		step "Copying keys/ (includes secret.key when present)"
		cp -a "$COMPOSE_DIR/keys" "$OUT_DIR/keys"
	elif [ "$ALLOW_MISSING_KEYS" = "1" ]; then
		warn "no keys/ content in $COMPOSE_DIR; continuing because --allow-missing-keys was given"
		warn "only safe when the source used ARTEX_SECRET_KEY; set the same value in the target .env"
	else
		die "no keys/ content in $COMPOSE_DIR: agent keys and other secrets are encrypted with keys/secret.key or ARTEX_SECRET_KEY. Pass --allow-missing-keys only if the source used ARTEX_SECRET_KEY"
	fi

	step "Writing manifest"
	version="$(schema_version 2>/dev/null || true)"
	[ -n "$version" ] || version="unknown"
	secret_source="missing"
	if [ -f "$COMPOSE_DIR/keys/secret.key" ]; then
		secret_source="keys/secret.key"
	elif compose ps -q artex >/dev/null 2>&1 &&
		compose exec -T artex sh -c 'test -n "${ARTEX_SECRET_KEY:-}"' >/dev/null 2>&1; then
		secret_source="ARTEX_SECRET_KEY (environment)"
	fi
	{
		printf 'format: anvil-artex-import-bundle/1\n'
		printf 'created: %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
		printf 'host: %s\n' "$(hostname 2>/dev/null || printf unknown)"
		printf 'compose_dir: %s\n' "$COMPOSE_DIR"
		printf 'compose_file: %s\n' "$(basename "$COMPOSE_FILE")"
		printf 'schema_version: %s\n' "$version"
		printf 'secret_source: %s\n' "$secret_source"
		printf 'images:\n'
		if images="$(compose config --images 2>/dev/null)"; then
			printf '%s\n' "$images" | sed 's/^/  /'
		else
			printf '  (unavailable: docker compose config --images failed)\n'
		fi
	} >"$OUT_DIR/manifest.txt"

	step "Bundle ready: $OUT_DIR"
	cat "$OUT_DIR/manifest.txt"
	printf '\nRestore it into a fresh ANVIL stack with:\n'
	printf '  %q restore --bundle %q --compose-dir /path/to/anvil\n' "$0" "$OUT_DIR"
	exit 0
fi

# ---------------------------------------------------------------------------
# restore
# ---------------------------------------------------------------------------
[ -n "$BUNDLE_DIR" ] || die "--bundle is required"
[ -d "$BUNDLE_DIR" ] || die "bundle dir not found: $BUNDLE_DIR"
BUNDLE_DIR="$(cd "$BUNDLE_DIR" && pwd)"
DUMP="$BUNDLE_DIR/artex.dump"
[ -s "$DUMP" ] || die "bundle has no non-empty artex.dump: $DUMP"

require_postgres
step "Checking the target database in $COMPOSE_DIR"
reachable="$(psql_value 'SELECT 1')" || die "cannot reach the target PostgreSQL through the postgres service"
[ "$reachable" = "1" ] || die "unexpected PostgreSQL response: $reachable"

running="$(compose ps -q artex 2>/dev/null || true)"
if [ -n "$running" ]; then
	die "the panel service is running; stop it before restore: docker compose -f $COMPOSE_FILE stop artex artex-runner"
fi

if [ "$FORCE" != "1" ]; then
	step "Checking the target stack is fresh"
	sm_exists="$(psql_value "SELECT CASE WHEN to_regclass('public.schema_migrations') IS NULL THEN '0' ELSE '1' END")" ||
		die "cannot inspect schema_migrations"
	if [ "$sm_exists" = "1" ]; then
		sm_rows="$(psql_value 'SELECT count(*) FROM schema_migrations')" ||
			die "cannot read schema_migrations"
		sm_max="$(psql_value 'SELECT COALESCE(max(version), 0) FROM schema_migrations')" ||
			die "cannot read schema_migrations"
		if [ "$sm_rows" != "0" ]; then
			die "target is not fresh: schema_migrations has $sm_rows row(s), max version $sm_max. It has been started, so it carries migrations beyond the base schema. Use a never-started ANVIL stack, or pass --force to restore over it"
		fi
	fi
	admin_password="$(psql_value "SELECT CASE WHEN to_regclass('public.settings') IS NULL THEN '' ELSE COALESCE((SELECT value FROM settings WHERE key = 'auth.password_hash'), '') END")" ||
		die "cannot inspect settings"
	if [ -n "$admin_password" ]; then
		die "target is not fresh: an admin password is set. Use a never-started ANVIL stack, or pass --force to restore over it"
	fi
fi

if dir_nonempty "$BUNDLE_DIR/keys"; then
	if dir_nonempty "$COMPOSE_DIR/keys" && [ "$FORCE" != "1" ]; then
		die "target keys/ is not empty; pass --force to replace it (keys/secret.key cannot be recreated)"
	fi
	if [ "$FORCE" = "1" ] && [ -e "$COMPOSE_DIR/keys" ]; then
		step "Replacing target keys/"
		rm -rf -- "$COMPOSE_DIR/keys"
	fi
	mkdir -p "$COMPOSE_DIR/keys"
	cp -a "$BUNDLE_DIR/keys/." "$COMPOSE_DIR/keys/"
	step "Copied keys/ into $COMPOSE_DIR/keys"
else
	warn "bundle has no keys/; set the source's ARTEX_SECRET_KEY in the target .env, or encrypted secrets stay undecryptable"
fi

if [ -d "$BUNDLE_DIR/data" ]; then
	if dir_nonempty "$COMPOSE_DIR/data"; then
		warn "target data/ is not empty; merging the bundle into it"
	fi
	mkdir -p "$COMPOSE_DIR/data"
	cp -a "$BUNDLE_DIR/data/." "$COMPOSE_DIR/data/"
	step "Copied data/ into $COMPOSE_DIR/data"
else
	warn "bundle has no data/; task workspaces were not exported"
fi

step "Restoring the database (pg_restore --clean --if-exists --no-owner --single-transaction)"
compose exec -T postgres sh -c \
	'exec pg_restore --clean --if-exists --no-owner --single-transaction -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
	<"$DUMP"

restored="$(schema_version 2>/dev/null || true)"
[ -n "$restored" ] || restored="unknown"
step "Restore complete; schema_migrations is now at version $restored"
print_restore_hint
