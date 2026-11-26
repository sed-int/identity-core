# AWS Terraform deployment implementation plan

Status: ✅ implementation and local verification complete; live AWS deployment pending

## Accepted direction

Use Terraform and GitHub Actions for a small AWS portfolio deployment: ECS
Fargate, RDS MySQL, ElastiCache, ALB, S3/CloudFront, ECR, Secrets Manager and
CloudWatch. User subsequently selected SQS with Watermill for Go pub/sub;
Redis remains for OTP/refresh-token state. Default region is Seoul. One task per API, Single-AZ data services,
public task IPs with ALB-only ingress, private data subnets, and no NAT gateway.
This demonstrates managed AWS services, not highly available production service.
No AWS resources are created as part of local implementation.

Alternatives considered: Lightsail/Compose (cheap but does not meet the managed
service learning objective); EC2-hosted app/data services (more host operations);
CDK/CloudFormation (valid AWS-native alternative; user selected Terraform).

## Implementation

- [x] Terraform bootstrap: encrypted/versioned S3 state and tightly scoped GitHub
  OIDC trust. Separate infrastructure and application deployment permissions.
- [x] Terraform platform: two-AZ networking, private RDS/cache, ALB HTTPS,
  ECS/ECR, secrets, logs, frontend distribution and useful deployment outputs.
- [x] Runtime support: TLS database/Redis connections and secret configuration, stable
  injected signing key, container health checks, Watermill/SQS transport with
  application-level acknowledgments, retry and dead-letter queue.
- [x] Release automation: CI checks, manual infrastructure apply, immutable
  images, one-off migration task, ECS health wait, frontend publication and smoke
  checks. Terraform must not undo application releases.
- [x] Operations guide: bootstrap, deploy, rollback, restore, cost tradeoffs,
  console/CLI debugging exercises and known PoC authentication limitations.
- [x] Validation: Go tests, frontend build/tests, Terraform fmt/validate and
  mocked plan assertions, workflow lint and independent review.

## Interfaces and constraints

- `infra/bootstrap` owns the state bucket and the GitHub infrastructure role.
- `infra/aws` owns AWS resources, initial task definitions, and deployment role.
- Actions owns subsequent ECS task revisions and frontend assets. Deployments
  are serialized; database migrations must succeed before services are updated.
- Account ID, hosted zone, API hostname and repository are explicit inputs.
- Bootstrap secrets are stored outside Git; secret material in Terraform state
  requires strict state access. Signing PEM is populated outside Terraform.
- The current authentication provider is a mock; only synthetic demo users are
  supported. This work does not turn the IdP into production authentication.
- Do not merge or push without user review, per CLAUDE.md.

## Review focus

First deployment before images exist; database credentials crossing service
boundaries; state/plan artifacts exposing secrets; task replacement losing
signing keys or pending events; infrastructure apply reverting deployed images.

## Evidence / decisions

- Branch `chore/aws-terraform` created from `dev`; clean initial working tree.
- Baseline sandbox tests cannot bind local sockets; rerun outside sandbox.
- Terraform CLI downloaded to `/tmp` for local validation.
- Baseline Go tests pass outside the sandbox.
- Watermill transport implementation delegated independently; infrastructure
  remains here. Contract: EVENT_BACKEND=sqs, EVENT_TOPIC=queue name, AWS_REGION.
- Final full Go suite passed; targeted transport/worker race tests passed.
- Terraform validation and all five mocked plan/trust tests passed.
- Actionlint passed. Frontend four tests and production build passed.
- Release runner six tests and migration runner twelve tests passed.
- Migration image: four integration tests against TLS-required MySQL 8.4.11,
  plus repeat execution through the image's default entrypoint, passed.
- All three container images built locally; no AWS apply or live deployment run.
- Independent review findings fixed: managed CloudFront policy resolution;
  KMS DescribeKey and IAM role-deletion permissions; ALB network dependency;
  protected infrastructure OIDC environment and uncredentialed build jobs;
  immutable GitHub subject IDs; idempotent grants without a revoke window;
  verification of the primary release revision and positive requested capacity.
- Cost defaults preserve data on destruction. Disposable cleanup requires an
  explicit retention opt-out. Local Compose retains root access to old PEM
  volumes; AWS images use non-root users and injected keys.
- Remaining external validation: AWS account, OIDC/environment configuration,
  DNS zone/domain, signing secret, live plan, first deploy and recovery drills.
- Existing frontend dependency audit reports six findings; no unrelated package
  upgrades made. Mock SMS/OTP logging remains a documented production blocker.
