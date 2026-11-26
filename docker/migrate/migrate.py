"""One-off RDS bootstrap and forward migrations. Never prints driver errors/secrets."""

import os
from pathlib import Path
import re
import ssl
import sys


LOCK_NAME = "identity-core:bootstrap-and-migrate"
SERVICES = ("identity", "board")


class MigrationError(Exception):
    """Only messages constructed from non-secret, controlled values belong here."""


def load_migrations(directory):
    migrations = {}
    for path in directory.glob("*.up.sql"):
        match = re.fullmatch(r"([0-9]+)_.+\.up\.sql", path.name)
        if not match:
            raise MigrationError("Invalid migration filename")
        version = int(match[1])
        if version < 1 or version > 9223372036854775807 or version in migrations:
            raise MigrationError("Invalid or duplicate migration version")
        sql = path.read_text(encoding="utf-8")
        if not sql.strip():
            raise MigrationError("Empty migration file")
        migrations[version] = sql
    if not migrations:
        raise MigrationError("No migrations found")
    return sorted(migrations.items())


def bootstrap_accounts(connection, environment):
    with connection.cursor() as cursor:
        for schema in SERVICES:
            # Identifiers come exclusively from SERVICES, never from configuration.
            password = environment[f"{schema.upper()}_PASSWORD"]
            account = f"{schema}_app"
            cursor.execute(
                "CREATE USER IF NOT EXISTS %s@%s IDENTIFIED BY %s REQUIRE SSL",
                (account, "%", password),
            )
            cursor.execute(
                "ALTER USER %s@%s IDENTIFIED BY %s REQUIRE SSL",
                (account, "%", password),
            )
            # Reapply grants idempotently. Revoking a live account first would
            # interrupt the old application if this task died before GRANT.
            cursor.execute(
                f"GRANT SELECT, INSERT, UPDATE, DELETE ON `{schema}`.* TO %s@%s",
                (account, "%"),
            )


def migrate_schema(connection, schema, migrations):
    if schema not in SERVICES:
        raise MigrationError("Unknown schema")
    connection.select_db(schema)
    with connection.cursor() as cursor:
        cursor.execute(
            "CREATE TABLE IF NOT EXISTS schema_migrations "
            "(version BIGINT NOT NULL PRIMARY KEY, dirty BOOLEAN NOT NULL) ENGINE=InnoDB"
        )
        cursor.execute("SELECT version, dirty FROM schema_migrations")
        rows = cursor.fetchall()
        if len(rows) > 1:
            raise MigrationError(f"{schema}: invalid migration state")
        current, dirty = rows[0] if rows else (-1, False)
        if dirty:
            raise MigrationError(f"{schema}: dirty migration {current}; manual investigation required")
        if current != -1 and current not in {version for version, _ in migrations}:
            raise MigrationError(f"{schema}: database version {current} absent from this image")
        for version, sql in migrations:
            if version <= current:
                continue
            # MySQL DDL commits implicitly. Persist dirty BEFORE submitting any DDL.
            connection.begin()
            try:
                cursor.execute("DELETE FROM schema_migrations")
                cursor.execute(
                    "INSERT INTO schema_migrations (version, dirty) VALUES (%s, %s)",
                    (version, True),
                )
                connection.commit()
            except Exception:
                connection.rollback()
                raise
            print(f"{schema}: applying migration {version}", flush=True)
            try:
                cursor.execute(sql)
                # Errors in subsequent statements arrive while consuming results.
                while cursor.nextset():
                    pass
            except Exception as error:
                raise MigrationError(f"{schema}: migration {version} failed; database remains dirty") from error
            cursor.execute("UPDATE schema_migrations SET dirty = FALSE WHERE version = %s", (version,))
        print(f"{schema}: migrations current", flush=True)


def run(connection, environment, migrations):
    with connection.cursor() as cursor:
        cursor.execute("SELECT GET_LOCK(%s, %s)", (LOCK_NAME, 60))
        row = cursor.fetchone()
        if not row or row[0] != 1:
            raise MigrationError("Could not acquire migration lock")
    try:
        with connection.cursor() as cursor:
            for schema in SERVICES:
                cursor.execute(f"CREATE DATABASE IF NOT EXISTS `{schema}` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci")
        for schema in SERVICES:
            migrate_schema(connection, schema, migrations[schema])
        bootstrap_accounts(connection, environment)
    finally:
        with connection.cursor() as cursor:
            cursor.execute("SELECT RELEASE_LOCK(%s)", (LOCK_NAME,))


def execute():
    import pymysql
    from pymysql.constants import CLIENT

    for key in ("MYSQL_HOST", "MYSQL_ADMIN_USER", "MYSQL_ADMIN_PASSWORD", "IDENTITY_PASSWORD", "BOARD_PASSWORD"):
        if not os.environ.get(key):
            raise MigrationError(f"Missing required environment variable: {key}")
    root = Path(os.environ.get("MIGRATIONS_ROOT", "/app/migrations"))
    migrations = {schema: load_migrations(root / schema) for schema in SERVICES}
    context = ssl.create_default_context(cafile=os.environ.get("MYSQL_SSL_CA", "/app/certs/global-bundle.pem"))
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    connection = pymysql.connect(
        host=os.environ["MYSQL_HOST"],
        port=int(os.environ.get("MYSQL_PORT", "3306")),
        user=os.environ["MYSQL_ADMIN_USER"],
        password=os.environ["MYSQL_ADMIN_PASSWORD"],
        charset="utf8mb4",
        ssl=context,
        autocommit=True,
        client_flag=CLIENT.MULTI_STATEMENTS,
        connect_timeout=15,
        read_timeout=900,
        write_timeout=60,
        local_infile=False,
    )
    try:
        with connection.cursor() as cursor:
            cursor.execute("SHOW SESSION STATUS LIKE 'Ssl_cipher'")
            row = cursor.fetchone()
            if not row or not row[1]:
                raise MigrationError("Database connection must use verified TLS")
        run(connection, os.environ, migrations)
    finally:
        connection.close()


def main():
    try:
        execute()
    except MigrationError as error:
        print(f"Migration failed: {error}", file=sys.stderr)
        return 1
    except Exception as error:
        # Driver exceptions can contain SQL text or credentials. Log only type/code.
        code = error.args[0] if error.args and isinstance(error.args[0], int) else "unavailable"
        print(f"Migration failed ({type(error).__name__}; code={code})", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
