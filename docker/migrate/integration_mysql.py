"""Integration tests: run only against a disposable MySQL 8.4 server.

Requires the same env as migrate.py and MIGRATIONS_ROOT pointing at copied SQL.
The tests deliberately modify migration state and create/drop test objects.
"""

import contextlib
import io
import os
from pathlib import Path
import ssl
import threading
import time
import unittest
from unittest.mock import patch

import pymysql
from pymysql.constants import CLIENT

import migrate


class MySQLIntegrationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        deadline = time.monotonic() + 60
        while True:
            try:
                cls().connect().close()
                break
            except pymysql.OperationalError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(1)

    def connect(self, user=None, password=None):
        return pymysql.connect(
            host=os.environ["MYSQL_HOST"],
            user=user or os.environ["MYSQL_ADMIN_USER"],
            password=password or os.environ["MYSQL_ADMIN_PASSWORD"],
            ssl=ssl.create_default_context(cafile=os.environ["MYSQL_SSL_CA"]),
            autocommit=True, client_flag=CLIENT.MULTI_STATEMENTS,
        )

    def test_bootstrap_repeat_permissions_and_password_escaping(self):
        password = "secret'\\;DROP DATABASE identity;--%"
        with patch.dict(os.environ, IDENTITY_PASSWORD=password):
            migrate.execute()
            migrate.execute()
        with self.connect() as connection, connection.cursor() as cursor:
            for schema, expected in (("identity", 5), ("board", 3)):
                cursor.execute(f"SELECT version, dirty FROM {schema}.schema_migrations")
                self.assertEqual(cursor.fetchall(), ((expected, 0),))
        with self.connect("identity_app", password) as connection, connection.cursor() as cursor:
            cursor.execute("INSERT INTO identity.users (status) VALUES ('PENDING')")
            identifier = cursor.lastrowid
            cursor.execute("SELECT status FROM identity.users WHERE id=%s", (identifier,))
            self.assertEqual(cursor.fetchone(), ("PENDING",))
            cursor.execute("UPDATE identity.users SET status='ACTIVE' WHERE id=%s", (identifier,))
            cursor.execute("DELETE FROM identity.users WHERE id=%s", (identifier,))
            for sql in ("SELECT * FROM board.posts", "CREATE TABLE identity.forbidden (id INT)",
                        "DROP TABLE identity.users", "GRANT SELECT ON identity.* TO 'board_app'@'%'"):
                with self.subTest(sql=sql), self.assertRaises(pymysql.MySQLError):
                    cursor.execute(sql)

    def test_failed_multistatement_ddl_remains_dirty_and_next_run_refuses(self):
        migrate.execute()
        items = migrate.load_migrations(Path(os.environ["MIGRATIONS_ROOT"]) / "identity")
        items.append((6, "CREATE TABLE partially_applied (id INT); INVALID SQL;"))
        with self.connect() as connection:
            try:
                with self.assertRaisesRegex(migrate.MigrationError, "remains dirty"):
                    migrate.migrate_schema(connection, "identity", items)
                with connection.cursor() as cursor:
                    cursor.execute("SELECT version, dirty FROM identity.schema_migrations")
                    self.assertEqual(cursor.fetchone(), (6, 1))
                    cursor.execute("SHOW TABLES IN identity LIKE 'partially_applied'")
                    self.assertIsNotNone(cursor.fetchone())
                with self.assertRaisesRegex(migrate.MigrationError, "dirty"):
                    migrate.migrate_schema(connection, "identity", items)
            finally:
                with connection.cursor() as cursor:
                    cursor.execute("DROP TABLE IF EXISTS identity.partially_applied")
                    cursor.execute("UPDATE identity.schema_migrations SET version=5, dirty=0")

    def test_lock_serializes_simultaneous_deployments(self):
        started = threading.Event()
        finished = threading.Event()
        failures = []

        def migrate_in_background():
            started.set()
            try:
                migrate.execute()
            except Exception as error:
                failures.append(error)
            finally:
                finished.set()

        with self.connect() as connection, connection.cursor() as cursor:
            cursor.execute("SELECT GET_LOCK(%s, 0)", (migrate.LOCK_NAME,))
            self.assertEqual(cursor.fetchone(), (1,))
            thread = threading.Thread(target=migrate_in_background)
            thread.start()
            self.assertTrue(started.wait(5))
            self.assertFalse(finished.wait(0.5))
            cursor.execute("SELECT RELEASE_LOCK(%s)", (migrate.LOCK_NAME,))
            thread.join(15)
            self.assertFalse(thread.is_alive())
            self.assertEqual(failures, [])

    def test_untrusted_server_certificate_fails_nonzero_without_secret(self):
        output = io.StringIO()
        with patch.dict(os.environ, MYSQL_SSL_CA="/app/certs/global-bundle.pem"), contextlib.redirect_stderr(output):
            self.assertEqual(migrate.main(), 1)
        self.assertNotIn(os.environ["MYSQL_ADMIN_PASSWORD"], output.getvalue())


if __name__ == "__main__":
    unittest.main()
