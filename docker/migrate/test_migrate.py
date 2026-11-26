import contextlib
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import MagicMock, patch


RUNNER = Path(__file__).with_name("migrate.py")
spec = importlib.util.spec_from_file_location("runner", RUNNER)
runner = importlib.util.module_from_spec(spec) if RUNNER.exists() else None
if runner:
    spec.loader.exec_module(runner)


class MigrationTests(unittest.TestCase):
    def test_failed_grant_does_not_revoke_live_application_access(self):
        privileges = {"available": True}
        def execute(sql, parameters=None):
            if sql.startswith("REVOKE"):
                privileges["available"] = False
            if sql.startswith("GRANT"):
                raise RuntimeError("connection lost before granting")
        self.cursor.execute.side_effect = execute
        with self.assertRaises(RuntimeError):
            runner.bootstrap_accounts(self.conn, {"IDENTITY_PASSWORD": "same-password", "BOARD_PASSWORD": "same-password"})
        self.assertTrue(privileges["available"], "failed migration interrupted the running application's grants")

    def setUp(self):
        self.assertIsNotNone(runner, "Migration runner is not implemented")
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.conn = MagicMock()
        self.cursor = self.conn.cursor.return_value.__enter__.return_value
        self.cursor.fetchall.return_value = []
        self.cursor.fetchone.return_value = (1,)
        self.cursor.nextset.return_value = None

    def migrations(self, *names):
        for name in names:
            (self.root / name).write_text("CREATE TABLE example (id INT);", encoding="utf-8")
        return runner.load_migrations(self.root)

    def queries(self):
        return [call.args[0] for call in self.cursor.execute.call_args_list]

    def test_orders_by_numeric_version(self):
        items = self.migrations("10_tenth.up.sql", "2_second.up.sql")
        self.assertEqual([item[0] for item in items], [2, 10])

    def test_rejects_duplicate_malformed_empty_and_overflow_versions(self):
        for names in [("01_one.up.sql", "1_duplicate.up.sql"),
                      ("bad.up.sql",), (), ("9223372036854775808_big.up.sql",)]:
            with self.subTest(names=names):
                for path in self.root.iterdir():
                    path.unlink()
                with self.assertRaises(runner.MigrationError):
                    self.migrations(*names)

    def test_dirty_database_refuses_ddl(self):
        items = self.migrations("1_first.up.sql")
        self.cursor.fetchall.return_value = [(1, 1)]
        with self.assertRaisesRegex(runner.MigrationError, "dirty"):
            runner.migrate_schema(self.conn, "identity", items)
        self.assertNotIn(items[0][1], self.queries())

    def test_newer_or_missing_history_and_multiple_rows_fail_closed(self):
        items = self.migrations("1_first.up.sql", "3_third.up.sql")
        for state in [[(4, 0)], [(2, 0)], [(1, 0), (3, 0)]]:
            with self.subTest(state=state):
                self.cursor.fetchall.return_value = state
                with self.assertRaises(runner.MigrationError):
                    runner.migrate_schema(self.conn, "identity", items)

    def test_repeat_deploy_skips_existing_migration(self):
        items = self.migrations("1_first.up.sql")
        self.cursor.fetchall.return_value = [(1, 0)]
        runner.migrate_schema(self.conn, "identity", items)
        self.assertNotIn(items[0][1], self.queries())

    def test_dirty_state_is_committed_before_ddl_and_cleaned_after_all_results(self):
        items = self.migrations("1_first.up.sql")
        events = []
        self.cursor.execute.side_effect = lambda sql, *args: events.append((sql, args))
        self.conn.commit.side_effect = lambda: events.append(("COMMIT", ()))
        self.cursor.nextset.side_effect = lambda: events.append(("DRAIN", ())) or None
        runner.migrate_schema(self.conn, "identity", items)
        ddl = next(i for i, event in enumerate(events) if event[0] == items[0][1])
        self.assertEqual(events[ddl - 1][0], "COMMIT")
        self.assertEqual(events[ddl - 2][1], ((1, True),))
        clean = next(i for i, event in enumerate(events) if event[0].startswith("UPDATE"))
        self.assertLess(ddl, clean)
        self.assertEqual(events[clean - 1][0], "DRAIN")

    def test_error_in_later_statement_preserves_dirty_state(self):
        items = self.migrations("1_first.up.sql")
        self.cursor.nextset.side_effect = RuntimeError("later statement failed")
        with self.assertRaisesRegex(runner.MigrationError, "identity.*1"):
            runner.migrate_schema(self.conn, "identity", items)
        self.assertFalse(any(sql.startswith("UPDATE") for sql in self.queries()))

    def test_passwords_are_bound_values_and_grants_are_schema_scoped(self):
        password = "quote'backslash\\semicolon;percent%"
        runner.bootstrap_accounts(self.conn, {"IDENTITY_PASSWORD": password, "BOARD_PASSWORD": password})
        for call in self.cursor.execute.call_args_list:
            self.assertNotIn(password, call.args[0])
            if "IDENTIFIED BY" in call.args[0]:
                self.assertIn(password, call.args[1])
        grants = [sql for sql in self.queries() if sql.startswith("GRANT")]
        self.assertEqual(len(grants), 2)
        self.assertTrue(all("SELECT, INSERT, UPDATE, DELETE" in sql for sql in grants))
        self.assertTrue(any("`identity`.*" in sql for sql in grants))
        self.assertTrue(any("`board`.*" in sql for sql in grants))

    def test_lock_contention_prevents_bootstrap(self):
        self.cursor.fetchone.return_value = (0,)
        with patch.object(runner, "bootstrap_accounts") as bootstrap:
            with self.assertRaisesRegex(runner.MigrationError, "lock"):
                runner.run(self.conn, {}, {})
        bootstrap.assert_not_called()

    def test_lock_is_released_even_when_migration_fails(self):
        with patch.object(runner, "bootstrap_accounts"), patch.object(
            runner, "migrate_schema", side_effect=runner.MigrationError("dirty")
        ):
            with self.assertRaises(runner.MigrationError):
                runner.run(self.conn, {}, {"identity": [], "board": []})
        self.assertTrue(any("RELEASE_LOCK" in sql for sql in self.queries()))

    def test_main_failure_is_nonzero_and_never_logs_driver_error_or_password(self):
        error = RuntimeError("password TOP_SECRET contains bad SQL")
        output = io.StringIO()
        with patch.object(runner, "execute", side_effect=error), contextlib.redirect_stderr(output):
            code = runner.main()
        self.assertEqual(code, 1)
        self.assertNotIn("TOP_SECRET", output.getvalue())


if __name__ == "__main__":
    unittest.main()
