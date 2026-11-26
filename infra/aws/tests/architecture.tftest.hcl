mock_provider "aws" {
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_availability_zones" {
    defaults = { names = ["ap-northeast-2a", "ap-northeast-2c"] }
  }
}
mock_provider "random" {}

variables {
  api_domain     = "api.example.com"
  hosted_zone_id = "Z123456789"
}

run "private_data_and_safe_first_deployment" {
  command = plan
  assert {
    condition     = !aws_db_instance.main.publicly_accessible && aws_db_instance.main.storage_encrypted && aws_db_instance.main.backup_retention_period >= 7
    error_message = "Database must remain private, encrypted and backed up."
  }
  assert {
    condition     = aws_elasticache_replication_group.main.transit_encryption_enabled && aws_elasticache_replication_group.main.at_rest_encryption_enabled
    error_message = "Authentication state must be encrypted in transit and at rest."
  }
  assert {
    condition     = aws_sqs_queue.events.visibility_timeout_seconds >= 60 && aws_sqs_queue.dead_letter.message_retention_seconds > aws_sqs_queue.events.message_retention_seconds
    error_message = "Queue visibility must cover processing; DLQ retention must exceed source retention."
  }
  assert {
    condition     = alltrue([for service in aws_ecs_service.app : service.desired_count == 0 && service.deployment_circuit_breaker[0].rollback])
    error_message = "Do not start services before migration/secrets/images; enable failed-release rollback."
  }
  assert {
    condition     = length(aws_route_table.data.route) == 0 && length(aws_subnet.data) == 2
    error_message = "Data subnets must span two AZs without an internet route."
  }
  assert {
    condition     = aws_s3_bucket_public_access_block.frontend.block_public_policy && aws_s3_bucket_public_access_block.frontend.restrict_public_buckets
    error_message = "Frontend objects must be served through CloudFront, not a public bucket."
  }
}

run "optional_data_failover" {
  command = plan
  variables {
    db_multi_az    = true
    cache_replicas = 1
  }
  assert {
    condition     = aws_db_instance.main.multi_az && aws_elasticache_replication_group.main.multi_az_enabled && aws_elasticache_replication_group.main.automatic_failover_enabled
    error_message = "The failover profile must provision both database and cache redundancy."
  }
}
