#!/usr/bin/env python3
"""Release immutable ECS images after a successful one-off migration task.

Uses the AWS CLI's OIDC credentials. Input is the identifiers-only SSM manifest,
never Terraform state. Database schema rollback is deliberately not automated.
"""
import argparse
import copy
import json
import pathlib
import re
import subprocess
import tempfile


def aws(*args):
    result = subprocess.run(
        ["aws", *args, "--output", "json", "--no-cli-pager"],
        capture_output=True, text=True, timeout=900,
    )
    if result.returncode:
        raise RuntimeError(f"AWS {' '.join(args[:2])} failed: {result.stderr.strip()}")
    return json.loads(result.stdout) if result.stdout.strip() else {}


def render_task(original, container_name, image):
    allowed = {
        "family", "taskRoleArn", "executionRoleArn", "networkMode", "containerDefinitions",
        "volumes", "placementConstraints", "requiresCompatibilities", "cpu", "memory",
        "pidMode", "ipcMode", "proxyConfiguration", "inferenceAccelerators",
        "ephemeralStorage", "runtimePlatform", "enableFaultInjection",
    }
    rendered = copy.deepcopy({k: v for k, v in original.items() if k in allowed})
    containers = [c for c in rendered["containerDefinitions"] if c["name"] == container_name]
    if len(containers) != 1:
        raise RuntimeError(f"Expected exactly one {container_name} container")
    containers[0]["image"] = image
    return rendered


def verify_migration(task):
    containers = task.get("containers", [])
    if len(containers) != 1 or containers[0].get("exitCode") != 0:
        raise RuntimeError(f"Migration did not complete successfully: {task.get('stoppedReason', 'missing/failed container exit code')}")


def verify_release(service, expected_task, expected_count=1):
    primary = [d for d in service.get("deployments", []) if d.get("status") == "PRIMARY"]
    if (service.get("taskDefinition") != expected_task or len(primary) != 1
            or primary[0].get("rolloutState") != "COMPLETED"
            or primary[0].get("taskDefinition") != expected_task
            or expected_count < 1 or service.get("desiredCount") != expected_count
            or service.get("runningCount", 0) < expected_count
            or service.get("pendingCount", 0) != 0):
        raise RuntimeError("Service is not running the requested release (it may have rolled back)")


def run_migration(manifest, task_definition):
    network = {"awsvpcConfiguration": {
        "subnets": manifest["subnets"], "securityGroups": manifest["security_groups"],
        "assignPublicIp": "ENABLED",
    }}
    response = aws("ecs", "run-task", "--cluster", manifest["cluster"],
                   "--launch-type", "FARGATE", "--platform-version", "1.4.0",
                   "--task-definition", task_definition,
                   "--network-configuration", json.dumps(network))
    if response.get("failures") or len(response.get("tasks", [])) != 1:
        raise RuntimeError(f"Migration could not start: {response.get('failures', [])}")
    task = response["tasks"][0]["taskArn"]
    try:
        aws("ecs", "wait", "tasks-stopped", "--cluster", manifest["cluster"], "--tasks", task)
    except Exception:
        aws("ecs", "stop-task", "--cluster", manifest["cluster"], "--task", task,
            "--reason", "Migration did not finish within deployment wait")
        raise
    stopped = aws("ecs", "describe-tasks", "--cluster", manifest["cluster"], "--tasks", task)
    if stopped.get("failures") or len(stopped.get("tasks", [])) != 1:
        raise RuntimeError("Could not read migration completion status")
    verify_migration(stopped["tasks"][0])


def release(manifest, task_definitions, desired_count):
    # A failed migration MUST prevent every application service update.
    run_migration(manifest, task_definitions["migrate"])
    names = list(manifest["services"].values())
    before = aws("ecs", "describe-services", "--cluster", manifest["cluster"], "--services", *names)
    if before.get("failures") or len(before.get("services", [])) != len(names):
        raise RuntimeError("Could not capture previous service revisions for rollback")
    previous = {s["serviceName"]: {"taskDefinition": s["taskDefinition"], "desiredCount": s["desiredCount"]}
                for s in before["services"]}
    pathlib.Path("deployment-result.json").write_text(json.dumps({"previous": previous, "requested": task_definitions}, indent=2))
    try:
        for app, service in manifest["services"].items():
            aws("ecs", "update-service", "--cluster", manifest["cluster"], "--service", service,
                "--task-definition", task_definitions[app], "--desired-count", str(desired_count))
        aws("ecs", "wait", "services-stable", "--cluster", manifest["cluster"], "--services", *names)
        after = aws("ecs", "describe-services", "--cluster", manifest["cluster"], "--services", *names)
        if after.get("failures") or len(after.get("services", [])) != len(names):
            raise RuntimeError("Could not verify deployed services")
        by_name = {s["serviceName"]: s for s in after["services"]}
        for app, name in manifest["services"].items():
            verify_release(by_name[name], task_definitions[app], desired_count)
    except Exception:
        for name, old in previous.items():
            try:
                aws("ecs", "update-service", "--cluster", manifest["cluster"], "--service", name,
                    "--task-definition", old["taskDefinition"], "--desired-count", str(old["desiredCount"]))
            except Exception as rollback_error:
                print(f"Manual rollback needed for {name}: {rollback_error}")
        raise


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--manifest", required=True)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--count", type=int, choices=[1, 2], default=1)
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9a-f]{40}", args.tag):
        parser.error("--tag must be a full Git commit SHA")
    manifest = json.loads(pathlib.Path(args.manifest).read_text())
    revisions = {}
    with tempfile.TemporaryDirectory(prefix="identity-release-") as directory:
        for app, repository in manifest["repositories"].items():
            repository_name = repository.split("/", 1)[1]
            details = aws("ecr", "describe-images", "--repository-name", repository_name,
                          "--image-ids", f"imageTag={args.tag}")
            image = f"{repository}@{details['imageDetails'][0]['imageDigest']}"
            template = aws("ecs", "describe-task-definition", "--task-definition", manifest["task_definitions"][app])["taskDefinition"]
            definition = pathlib.Path(directory) / f"{app}.json"
            definition.write_text(json.dumps(render_task(template, app, image)))
            definition.chmod(0o600)
            revisions[app] = aws("ecs", "register-task-definition", "--cli-input-json", f"file://{definition}")["taskDefinition"]["taskDefinitionArn"]
    release(manifest, revisions, args.count)
    print("Both ECS services are running the requested image digests.")


if __name__ == "__main__":
    main()
