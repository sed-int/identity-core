mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws" }
  }
}

run "restrict_github_trust_and_protect_state" {
  command = plan
  assert {
    condition     = jsondecode(aws_iam_role.infrastructure.assume_role_policy).Statement[0].Condition.StringEquals["token.actions.githubusercontent.com:sub"] == "repo:sed-int/identity-core:environment:infrastructure"
    error_message = "Infrastructure credentials must require the protected infrastructure environment, not the application's branch-only token."
  }
  assert {
    condition     = aws_s3_bucket_public_access_block.state.block_public_policy && aws_s3_bucket_public_access_block.state.restrict_public_buckets && aws_s3_bucket_versioning.state.versioning_configuration[0].status == "Enabled"
    error_message = "Terraform state must be private and versioned."
  }
}

run "reject_wildcard_repository" {
  command = plan
  variables { github_repository = "sed-int/*" }
  expect_failures = [var.github_repository]
}

run "immutable_repository_subject" {
  command = plan
  variables { github_repository = "sed-int@123/identity-core@456" }
  assert {
    condition     = jsondecode(aws_iam_role.infrastructure.assume_role_policy).Statement[0].Condition.StringEquals["token.actions.githubusercontent.com:sub"] == "repo:sed-int@123/identity-core@456:environment:infrastructure"
    error_message = "Immutable repository IDs must be preserved exactly in the trust policy."
  }
}
