import unittest
from unittest.mock import patch

import aws_deploy


class DeploymentTests(unittest.TestCase):
    def test_render_preserves_configuration_and_uses_digest(self):
        original = {
            "family": "identity-core-identity", "revision": 3,
            "taskDefinitionArn": "old", "status": "ACTIVE",
            "containerDefinitions": [{"name": "identity", "image": "old",
                "environment": [{"name": "DEV_MODE", "value": "false"}],
                "secrets": [{"name": "SIGNING_KEY_PEM", "valueFrom": "secret-arn"}]}],
        }
        rendered = aws_deploy.render_task(original, "identity", "repo@sha256:abc")
        self.assertEqual(rendered["containerDefinitions"][0]["image"], "repo@sha256:abc")
        self.assertEqual(rendered["containerDefinitions"][0]["secrets"], original["containerDefinitions"][0]["secrets"])
        self.assertNotIn("revision", rendered)
        self.assertEqual(original["containerDefinitions"][0]["image"], "old")

    def test_stable_rollback_is_not_a_successful_release(self):
        service = {"taskDefinition": "old", "desiredCount": 1, "runningCount": 1,
                   "pendingCount": 0, "deployments": [{"status": "PRIMARY", "rolloutState": "COMPLETED"}]}
        with self.assertRaises(RuntimeError):
            aws_deploy.verify_release(service, "new")

    def test_missing_migration_exit_code_fails(self):
        for task in [{"containers": []}, {"containers": [{"name": "migrate"}]},
                     {"containers": [{"name": "migrate", "exitCode": 1}]}]:
            with self.subTest(task=task), self.assertRaises(RuntimeError):
                aws_deploy.verify_migration(task)

    def test_primary_revision_and_requested_capacity_must_be_running(self):
        for primary, desired, running in [("old", 1, 1), ("new", 0, 0)]:
            service = {"taskDefinition": "new", "desiredCount": desired, "runningCount": running,
                       "pendingCount": 0, "deployments": [{"status": "PRIMARY", "rolloutState": "COMPLETED", "taskDefinition": primary}]}
            with self.subTest(primary=primary, desired=desired), self.assertRaises(RuntimeError):
                aws_deploy.verify_release(service, "new")

    def test_completed_requested_release_passes(self):
        aws_deploy.verify_release({"taskDefinition": "new", "desiredCount": 1, "runningCount": 1,
            "pendingCount": 0, "deployments": [{"status": "PRIMARY", "rolloutState": "COMPLETED", "taskDefinition": "new"}]}, "new")

    def test_failed_migration_never_updates_services(self):
        manifest = {"cluster": "demo", "services": {"identity": "identity", "board": "board"}}
        with patch.object(aws_deploy, "run_migration", side_effect=RuntimeError("migration failed")), \
             patch.object(aws_deploy, "aws") as command:
            with self.assertRaises(RuntimeError):
                aws_deploy.release(manifest, {"migrate": "migration", "identity": "new", "board": "new"}, 1)
        command.assert_not_called()


if __name__ == "__main__":
    unittest.main()
