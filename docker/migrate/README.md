# AWS migration task

Build from the repository root:

```sh
docker build -f docker/migrate/Dockerfile -t identity-core-migrate:local .
```

The image runs `python /app/migrate.py` as UID/GID 65532. Inject these environment
variables using ECS secrets for password values:

| Variable | Value |
| --- | --- |
| `MYSQL_HOST` | RDS endpoint hostname, matching its TLS certificate |
| `MYSQL_ADMIN_USER` | RDS master username |
| `MYSQL_ADMIN_PASSWORD` | RDS managed master secret password |
| `IDENTITY_PASSWORD` | `identity_app` password |
| `BOARD_PASSWORD` | `board_app` password |

Optional overrides: `MYSQL_PORT` (3306), `MYSQL_SSL_CA`
(`/app/certs/global-bundle.pem`), `MIGRATIONS_ROOT` (`/app/migrations`).
The image downloads the AWS RDS global CA bundle at build time. Certificate and
hostname verification are enabled; migrations require an encrypted connection.
No AWS SDK, runtime internet access, or command-line credentials are required.

The task serializes bootstrap and migrations with the MySQL advisory lock
`identity-core:bootstrap-and-migrate` (60-second acquisition timeout). It creates
`identity` and `board` if absent, applies each service's versioned `.up.sql`
files numerically, then reconciles the two app users' passwords and direct grants.
Each app user requires TLS and is granted SELECT, INSERT, UPDATE, and DELETE on
its own schema. These are dedicated managed accounts; do not assign additional
grants or roles. Grants are reapplied idempotently without revoking live access
first; investigate and remove unexpected privilege drift separately.

The `schema_migrations` table uses golang-migrate's `version BIGINT PRIMARY KEY`
and `dirty BOOLEAN` layout. A dirty state is committed before executing each SQL
file; all result sets must finish successfully before clearing it. Interrupted or
failed migrations remain dirty and fail subsequent deployments. Missing current
versions and malformed migration files also fail. An empty table means no applied
migrations. Gaps between numeric versions are supported; duplicate versions are not.

Failures return exit code 1, with driver error text suppressed to avoid exposing
secrets. Inspect the last logged schema/version and database state to diagnose
failures. There is no automatic force, repair, down migration, checksum validation,
or rollback. MySQL DDL and the two databases cannot be updated atomically; use
backward-compatible migrations and investigate partial application before manually
repairing migration state. Migration SQL must be trusted repository content and
must not manage transactions or migration state. MySQL client directives such as
`DELIMITER` are unsupported. Do not run other migration tools concurrently: their
advisory lock names differ, although their version tables are compatible.

Run unit tests without installing dependencies:

```sh
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s docker/migrate -p 'test_*.py'
```

`integration_mysql.py` exercises fresh/repeated migration, password escaping,
actual CRUD/DDL/cross-schema permissions, partial DDL failure, lock serialization,
and TLS rejection against a **disposable** TLS-enabled MySQL 8.4 database. It uses
the same environment variables and requires the pinned Python dependency. Mount
this directory into the migration image and override its entrypoint with Python
to run the test file. Use a test CA through `MYSQL_SSL_CA`; the TLS rejection test
expects the test server certificate to be untrusted by the RDS CA bundle. These
tests intentionally change migration state and must never target a live database.
