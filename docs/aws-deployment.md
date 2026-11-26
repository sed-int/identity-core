# AWS deployment and operating guide

This is a production-style **portfolio deployment**, not a production-ready
identity provider. Terraform provisions infrastructure; GitHub Actions builds and
releases the application. Local Compose retains Redis Streams; AWS uses **SQS
through Watermill**. No AWS resources are created by tests or Terraform validation.
Compose explicitly retains root access for Identity's existing local PEM volume;
the AWS image runs as a non-root user with the signing key injected from a secret.
An authenticated `terraform apply` creates billable resources. A live plan and
first deployment must still be verified in the target account.

## Architecture

```mermaid
flowchart TD
  Browser --> CF[CloudFront]
  CF --> S3[Private S3 frontend]
  CF --> ALB[HTTPS ALB]
  ALB --> Identity[ECS Fargate: Identity]
  ALB --> Board[ECS Fargate: Board]
  Identity --> RDS[(RDS: identity schema)]
  Board --> BDB[(Same RDS: board schema)]
  Identity --> Redis[(ElastiCache: authentication state)]
  Identity --> Outbox[Transactional outbox relay]
  Outbox --> SQS[SQS board events]
  SQS --> Board
  SQS --> DLQ[Dead-letter queue]
```

- APIs retain their REST-to-gRPC gateways. ALB routes HTTP ports; gRPC ports are
  not exposed. Amazon API Gateway is not needed for this deployment.
- ALB spans two public subnets. Fargate tasks use public subnets/IPs for outbound
  AWS API access, avoiding NAT cost. Task ingress accepts only the ALB security
  group. RDS/Redis occupy isolated data subnets without an internet route.
- Each application has a schema-scoped DB user. RDS and Redis connections use
  TLS. Redis contains OTP/refresh state and uses `noeviction`; disposable cache
  entries should eventually have separate capacity and eviction policy.
- SQS is standard/at-least-once. Board Acks only after its idempotent DB upsert;
  failures Nack. Handler timeout: 10 seconds; visibility: 60 seconds; source
  retention: four days; five failed deliveries lead to a 14-day DLQ.
- Board workers compete on one queue. Additional independent subscribers need
  separate queues, commonly fed by SNS.
- Defaults are Single-AZ RDS and one Redis node. ECS services initially have zero
  tasks; a successful release starts one per API. These defaults are not HA.

## Before the first apply

Use a dedicated portfolio AWS account, AWS CLI authenticated through SSO or
equivalent, Terraform 1.11+, and a domain in an existing public Route 53 zone.
GitHub releases use `main`; that branch must contain the reviewed changes.

Create a GitHub environment named **`infrastructure`**, restrict deployment
branches to **`main`**, and require approval where available. Do this before
enabling Actions. An automatically created unrestricted environment is not the
same boundary. Infrastructure uses an environment-scoped OIDC role; application
deployment uses a narrower branch-scoped role.

Check your repository's OIDC subject format. New repositories created after
July 15, 2026, and repositories renamed/transferred after that date, use immutable
numeric IDs. The Terraform `github_repository` input means the exact **OIDC repo
segment**: either `owner/repo` or `owner@OWNER_ID/repo@REPO_ID`. Both Terraform roots
must use the same value. Obtain the immutable segment with:

```bash
gh api repos/sed-int/identity-core --jq '"\(.owner.login)@\(.owner.id)/\(.name)@\(.id)"'
```

Check repository OIDC settings before selecting the legacy/immutable format.
Custom subject templates need corresponding trust-policy changes.
[GitHub OIDC reference](https://docs.github.com/en/actions/reference/security/oidc#immutable-subject-claims).

## Bootstrap and provision

1. Run `aws sts get-caller-identity` and check the intended account.
2. Create an ignored `infra/bootstrap/terraform.tfvars` with the actual
   `github_repository` segment and region. If GitHub's OIDC provider already
   exists in this account, set `create_github_oidc_provider = false`.
3. Bootstrap:

   ```bash
   terraform -chdir=infra/bootstrap init
   terraform -chdir=infra/bootstrap plan -out=bootstrap.tfplan
   terraform -chdir=infra/bootstrap apply bootstrap.tfplan
   ```

   Back up bootstrap's local state securely. Its private, encrypted, versioned
   S3 bucket is protected from Terraform destruction. The infrastructure role has
   broad service-creation permissions for this dedicated account; it is not a
   shared enterprise platform policy.

4. Copy `infra/aws/terraform.tfvars.example` to `infra/aws/terraform.tfvars` and
   replace the hostname, hosted-zone ID and OIDC repository segment.
5. Use the bootstrap bucket output to initialize application state:

   ```bash
   terraform -chdir=infra/aws init \
     -backend-config="bucket=YOUR_STATE_BUCKET" \
     -backend-config="region=ap-northeast-2"
   terraform -chdir=infra/aws plan -out=platform.tfplan
   terraform -chdir=infra/aws apply platform.tfplan
   ```

   S3 native locking serializes state operations. State and saved plans contain
   credentials: never commit them or upload them as Actions artifacts.

6. Generate one RSA key with `openssl genrsa -out /secure/local/signing.pem 2048`.
   Populate the secret named by the platform's `signing_key_secret_arn` output:

   ```bash
   aws secretsmanager put-secret-value --secret-id YOUR_SIGNING_SECRET_ARN \
     --secret-string file:///secure/local/signing.pem
   ```

   Remove the local copy securely when no longer needed. Do not regenerate on
   every release. Missing/malformed injected keys fail startup. Task replacement
   preserves signing identity; future key rotation needs overlapping public keys.

## GitHub Actions configuration

Set these **non-secret repository variables**:

| Variable | Value |
|---|---|
| `AWS_REGION` | `ap-northeast-2` |
| `AWS_INFRA_ROLE_ARN` | Bootstrap `infrastructure_role_arn` output |
| `AWS_DEPLOY_ROLE_ARN` | Platform `deployment_role_arn` output |
| `TF_STATE_BUCKET` | Bootstrap `state_bucket` output |
| `DEPLOYMENT_PARAMETER` | Platform `deployment_parameter` output |
| `TF_VARS_JSON` | JSON object with the same non-secret platform inputs as local tfvars |

Keep local/Actions inputs consistent. If changing `release_branch`, also update
workflow branch filters/guards and environment restrictions. OIDC supplies
temporary credentials; no static AWS access keys are required.

- **CI:** Go tests, frontend tests/build, Python tests, Terraform validation and
  mocked plan tests. PR builds receive no AWS credentials.
- **Infrastructure:** manually run `plan`, inspect it, then select `apply` for a
  reviewed revision. Apply generates a fresh saved plan and applies it in the
  same job; the protected environment controls execution. No automated destroy.
- **Deploy:** push reviewed changes to `main` or manually dispatch there. Images
  and frontend build in jobs without AWS credentials. The release job publishes
  commit-tagged immutable images, resolves digests, runs a migration task and
  requires exit zero before rolling API services. It verifies the requested
  revisions/count, publishes frontend assets, then smoke-tests public routing.
  Infrastructure and releases share a concurrency group.

Terraform owns baseline task configuration; Actions changes the image for each
release. Terraform ignores service revision/count drift so infrastructure applies
do not revert a release. Runtime configuration changes reach running tasks in the
next application release.

## Verification and recovery exercises

| Exercise | Evidence to collect |
|---|---|
| Deploy a commit | ECR digest, ECS task revision, healthy ALB targets |
| Replace Identity task | Earlier token still verifies; signing `kid` unchanged |
| Break a health check in a controlled release | Pipeline fails; previous revision restored |
| Fail a disposable DB migration | No service update; migration state remains dirty |
| Deliver `user.created` twice | One correct Board author record |
| Send a malformed event | Retries, DLQ entry, CloudWatch alarm |
| Restore an RDS backup to a new instance | Restored rows and measured recovery time |

The release artifact records previous/requested revisions. Roll back APIs by
updating services to their recorded previous definitions and waiting for stable
health. Application rollback does **not** undo schema migrations: use additive,
backward-compatible changes. Dirty state needs investigation and manual repair,
never automatic force. See [migration details](../docker/migrate/README.md).

Frontend releases live under `s3://BUCKET/releases/COMMIT/`. Restore assets/index
from the desired release to the bucket root, applying workflow cache headers,
then invalidate `/` and `/index.html`. Old hashed assets remain for loaded pages.

The DLQ alarm is visible in CloudWatch; notification actions are not configured.
Fix the cause before redriving. RDS restore creates a new instance: plan endpoint
and secret updates and reconcile the restored instance with Terraform. A snapshot
alone does not prove restoration works.

## Skills to demonstrate, including the console

Fargate manages compute hosts, **not** your VPC. You still configure subnets,
routes, public IPs, security groups, IAM roles, CPU/memory and health checks.
You do not need to memorize console creation forms. Be comfortable inspecting:

| Area | Explain and investigate |
|---|---|
| Networking | DNS → CloudFront → ALB → task; private data access; ingress vs outbound |
| ECS | Service/task definition/task; desired count; rollout events; stopped-task reasons; image/secret failures |
| ALB | Listeners, target groups, health checks, 502/503, connection draining |
| IAM | GitHub role vs execution role vs application role; task-scoped SQS access |
| RDS | Migrations, schema users, TLS, backups, restore tests and recovery objectives |
| Messaging | Outbox dual-write problem, duplicates, Ack/Nack, visibility, DLQ, replay |
| Operations | Logs, alarms, rollback, Terraform drift, resource inventory and billing |

Useful read-only commands: `aws ecs describe-services`, `aws ecs describe-tasks`,
`aws elbv2 describe-target-health`, and
`aws logs tail /ecs/identity-core/identity --since 10m`. Use names from outputs or
the identifiers-only SSM manifest. Reconcile emergency console changes into code.

## Cost comparison and teardown

Planning ranges for Seoul, 730 hours/month, low traffic, before tax/credits:

| Workload | Managed option | Dedicated small EC2 alternative |
|---|---:|---:|
| MySQL | Single-AZ RDS micro + 20 GB: $20–30 | Micro + disk: $10–20 |
| Redis/Valkey | ElastiCache micro: $12–20 | Micro + disk: $9–15 |
| Two Go APIs | Fargate, 2 × 0.25 vCPU/0.5 GB: $20–28 | Shared small 2 GB host + disk: $18–25 |

These are estimates, not equivalent guarantees or an AWS quote. EC2 figures
exclude backups, public IPs, CPU-credit overruns and transfer. You manage patches,
upgrades, persistence and recovery. Ordinary ECS on EC2 adds no ECS control-plane
charge; EC2 still bills while containers are idle. This differs from Fargate and
ECS Managed Instances. Sharing app/database/Redis on one larger EC2 can save more,
but couples failures and resource usage.

Allow roughly **$90–130/month** for the small managed stack including ALB, IPs and
light ancillary usage. SQS is inexpensive at demo volume. Domains, GitHub Actions
minutes/artifacts and real SMS are additional. Private task subnets with NAT add
a standing charge. Obtain a regional AWS Pricing Calculator estimate before apply.

Short runs still have minimums: Linux Fargate one minute; RDS ten minutes;
node-based ElastiCache/ALB round partial hours up. ECS desired count zero stops
task compute, not the rest of the stack. Stopped RDS bills storage and restarts
after seven days.

For **disposable synthetic data only**, set `deletion_protection = false` and
`retain_data_on_destroy = false`, review/apply these changes, then:

```bash
terraform -chdir=infra/aws plan -destroy -out=destroy.tfplan
terraform -chdir=infra/aws apply destroy.tfplan
```

This deliberately permits deleting frontend versions, ECR images, DB data
without a final snapshot, and secrets without recovery. Default retention instead
requires deliberate handling of nonempty buckets/repositories, keeps a final DB
snapshot, and schedules secrets for deletion with a recovery window that can
prevent immediate recreation under the same name.

Wait for teardown to finish. Bootstrap's state bucket and your external
domain/hosted zone remain. Check retained snapshots, objects, logs, IPs and Billing.
Billing reports are delayed; budget alerts notify, rather than cap spending.
Avoid long-term purchase commitments for short experiments.

Sources: [Fargate](https://aws.amazon.com/fargate/pricing/),
[RDS](https://aws.amazon.com/rds/mysql/pricing/),
[RDS stopping](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_StopInstance.html),
[ElastiCache](https://aws.amazon.com/elasticache/pricing/),
[EC2](https://aws.amazon.com/ec2/pricing/on-demand/),
[ECS](https://aws.amazon.com/ecs/pricing/),
[EBS](https://aws.amazon.com/ebs/pricing/),
[ALB](https://aws.amazon.com/elasticloadbalancing/pricing/),
[VPC/IPs](https://aws.amazon.com/vpc/pricing/).

## Limits before real users

SMS delivery is still mocked and logs OTPs. Terraform disables debug-code
responses but does not replace that provider. Use synthetic users only. Real
production needs actual delivery, removal of OTP/PII logging, an authentication
review, measured capacity, availability targets, alerts and tested recovery.
Public deployment smoke tests cover routing/read endpoints, not real-user login.
Existing frontend dependency audit findings also need review before production.

Local validation does not prove account permissions, regional engine/instance
availability, DNS ownership or a successful live deployment.
