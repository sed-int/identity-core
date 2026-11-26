terraform {
  required_version = ">= 1.11, < 2.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region = var.region
  default_tags {
    tags = { Project = var.project, ManagedBy = "terraform" }
  }
}

variable "region" {
  type    = string
  default = "ap-northeast-2"
}

variable "project" {
  type    = string
  default = "identity-core"
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,24}$", var.project))
    error_message = "Use a lowercase project name of 3–25 letters, digits or hyphens."
  }
}

variable "github_repository" {
  description = "Exact OIDC repo segment: owner/repo or owner@ID/repo@ID; match your repository's subject format."
  type        = string
  default     = "sed-int/identity-core"
  validation {
    condition     = can(regex("^[A-Za-z0-9_.-]+(@[0-9]+)?/[A-Za-z0-9_.-]+(@[0-9]+)?$", var.github_repository))
    error_message = "Provide an exact OIDC owner/repository segment, optionally with numeric @IDs, without wildcards."
  }
}

variable "infrastructure_environment" {
  type    = string
  default = "infrastructure"
  validation {
    condition     = can(regex("^[A-Za-z0-9_-]+$", var.infrastructure_environment))
    error_message = "Provide one GitHub environment name; configure it to allow only main."
  }
}

variable "create_github_oidc_provider" {
  description = "Set false when this AWS account already trusts token.actions.githubusercontent.com."
  type        = bool
  default     = true
}

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

locals {
  bucket   = "${var.project}-tfstate-${data.aws_caller_identity.current.account_id}-${var.region}"
  oidc_arn = "arn:${data.aws_partition.current.partition}:iam::${data.aws_caller_identity.current.account_id}:oidc-provider/token.actions.githubusercontent.com"
}

resource "aws_s3_bucket" "state" {
  bucket = local.bucket
  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_s3_bucket_versioning" "state" {
  bucket = aws_s3_bucket.state.id
  versioning_configuration { status = "Enabled" }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "state" {
  bucket = aws_s3_bucket.state.id
  rule {
    apply_server_side_encryption_by_default { sse_algorithm = "AES256" }
  }
}

resource "aws_s3_bucket_public_access_block" "state" {
  bucket                  = aws_s3_bucket.state.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_policy" "state_tls" {
  bucket = aws_s3_bucket.state.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Deny", Principal = "*", Action = "s3:*"
      Resource  = [aws_s3_bucket.state.arn, "${aws_s3_bucket.state.arn}/*"]
      Condition = { Bool = { "aws:SecureTransport" = "false" } }
    }]
  })
}

resource "aws_iam_openid_connect_provider" "github" {
  count          = var.create_github_oidc_provider ? 1 : 0
  url            = "https://token.actions.githubusercontent.com"
  client_id_list = ["sts.amazonaws.com"]
}

resource "aws_iam_role" "infrastructure" {
  name = "${var.project}-github-infrastructure"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow", Action = "sts:AssumeRoleWithWebIdentity"
      Principal = { Federated = local.oidc_arn }
      Condition = { StringEquals = {
        "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
        "token.actions.githubusercontent.com:sub" = "repo:${var.github_repository}:environment:${var.infrastructure_environment}"
      } }
    }]
  })
  depends_on = [aws_iam_openid_connect_provider.github]
}

# Infrastructure changes require resource-creation privileges. Use this role
# only in a dedicated portfolio account and only for reviewed release code.
# Application releases use a separate, narrower role in infra/aws.
resource "aws_iam_role_policy" "infrastructure" {
  role = aws_iam_role.infrastructure.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect    = "Allow"
        Action    = ["ec2:*", "ecs:*", "ecr:*", "rds:*", "elasticache:*", "elasticloadbalancing:*", "logs:*", "cloudwatch:*", "secretsmanager:*", "ssm:*", "sqs:*", "acm:*"]
        Resource  = "*"
        Condition = { StringEquals = { "aws:RequestedRegion" = var.region } }
      },
      { Effect = "Allow", Action = ["cloudfront:*", "route53:Get*", "route53:List*", "route53:ChangeResourceRecordSets"], Resource = "*" },
      { Effect = "Allow", Action = ["s3:*"], Resource = ["arn:aws:s3:::${var.project}-*", "arn:aws:s3:::${var.project}-*/*"] },
      { Effect = "Allow", Action = ["iam:GetRole", "iam:CreateRole", "iam:DeleteRole", "iam:UpdateRole", "iam:UpdateAssumeRolePolicy", "iam:TagRole", "iam:UntagRole", "iam:ListRolePolicies", "iam:ListAttachedRolePolicies", "iam:GetRolePolicy", "iam:PutRolePolicy", "iam:DeleteRolePolicy", "iam:AttachRolePolicy", "iam:DetachRolePolicy", "iam:PassRole"], Resource = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/${var.project}-*" },
      { Effect = "Allow", Action = ["iam:GetOpenIDConnectProvider"], Resource = local.oidc_arn },
      { Effect = "Allow", Action = ["iam:ListInstanceProfilesForRole"], Resource = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/${var.project}-*" },
      { Effect = "Allow", Action = ["kms:DescribeKey"], Resource = "arn:aws:kms:${var.region}:${data.aws_caller_identity.current.account_id}:key/*" },
      { Effect = "Allow", Action = ["iam:CreateServiceLinkedRole"], Resource = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/aws-service-role/*", Condition = { StringEquals = { "iam:AWSServiceName" = ["ecs.amazonaws.com", "elasticloadbalancing.amazonaws.com", "rds.amazonaws.com", "elasticache.amazonaws.com"] } } }
    ]
  })
}

output "state_bucket" { value = aws_s3_bucket.state.id }
output "infrastructure_role_arn" { value = aws_iam_role.infrastructure.arn }
output "github_oidc_provider_arn" { value = local.oidc_arn }
