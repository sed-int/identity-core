resource "random_id" "deployment" { byte_length = 4 }
resource "random_password" "app" {
  for_each = local.services
  length   = 32
  special  = false
}
resource "random_password" "cache" {
  length  = 32
  special = false
}

resource "aws_db_subnet_group" "main" {
  name       = var.project
  subnet_ids = aws_subnet.data[*].id
}
resource "aws_db_parameter_group" "mysql" {
  name   = "${var.project}-mysql84"
  family = "mysql8.4"
  parameter {
    name  = "require_secure_transport"
    value = "1"
  }
}
resource "aws_db_instance" "main" {
  identifier                      = var.project
  engine                          = "mysql"
  engine_version                  = "8.4"
  instance_class                  = var.db_instance_class
  allocated_storage               = 20
  max_allocated_storage           = 30
  storage_type                    = "gp3"
  storage_encrypted               = true
  username                        = "dbadmin"
  manage_master_user_password     = true
  db_subnet_group_name            = aws_db_subnet_group.main.name
  parameter_group_name            = aws_db_parameter_group.mysql.name
  vpc_security_group_ids          = [aws_security_group.database.id]
  publicly_accessible             = false
  multi_az                        = var.db_multi_az
  backup_retention_period         = 7
  auto_minor_version_upgrade      = true
  deletion_protection             = var.deletion_protection
  skip_final_snapshot             = !var.retain_data_on_destroy
  final_snapshot_identifier       = "${var.project}-final-${random_id.deployment.hex}"
  enabled_cloudwatch_logs_exports = ["error", "slowquery"]
}

resource "aws_elasticache_subnet_group" "main" {
  name       = var.project
  subnet_ids = aws_subnet.data[*].id
}
resource "aws_elasticache_parameter_group" "state" {
  name   = "${var.project}-state"
  family = "valkey7"
  # Redis holds authentication state, not just disposable cache entries.
  parameter {
    name  = "maxmemory-policy"
    value = "noeviction"
  }
}
resource "aws_elasticache_replication_group" "main" {
  replication_group_id       = var.project
  description                = "OTP and refresh-token state"
  engine                     = "valkey"
  engine_version             = "7.2"
  node_type                  = var.cache_node_type
  num_cache_clusters         = 1 + var.cache_replicas
  automatic_failover_enabled = var.cache_replicas > 0
  multi_az_enabled           = var.cache_replicas > 0
  subnet_group_name          = aws_elasticache_subnet_group.main.name
  security_group_ids         = [aws_security_group.cache.id]
  parameter_group_name       = aws_elasticache_parameter_group.state.name
  at_rest_encryption_enabled = true
  transit_encryption_enabled = true
  auth_token                 = random_password.cache.result
  snapshot_retention_limit   = 1
}

resource "aws_sqs_queue" "dead_letter" {
  name                      = "${var.project}-board-events-dlq"
  message_retention_seconds = 1209600
  sqs_managed_sse_enabled   = true
}
resource "aws_sqs_queue" "events" {
  name                       = "${var.project}-board-events"
  visibility_timeout_seconds = 60
  receive_wait_time_seconds  = 20
  message_retention_seconds  = 345600
  sqs_managed_sse_enabled    = true
  redrive_policy             = jsonencode({ deadLetterTargetArn = aws_sqs_queue.dead_letter.arn, maxReceiveCount = 5 })
}
resource "aws_sqs_queue_redrive_allow_policy" "dead_letter" {
  queue_url            = aws_sqs_queue.dead_letter.url
  redrive_allow_policy = jsonencode({ redrivePermission = "byQueue", sourceQueueArns = [aws_sqs_queue.events.arn] })
}

resource "aws_secretsmanager_secret" "database" {
  for_each                = local.services
  name                    = "${var.project}/${each.key}/database"
  recovery_window_in_days = var.retain_data_on_destroy ? 7 : 0
}
resource "aws_secretsmanager_secret_version" "database" {
  for_each  = local.services
  secret_id = aws_secretsmanager_secret.database[each.key].id
  secret_string = jsonencode({
    username = "${each.key}_app"
    password = random_password.app[each.key].result
    dsn      = "${each.key}_app:${random_password.app[each.key].result}@tcp(${aws_db_instance.main.address}:3306)/${each.key}?parseTime=true&tls=true"
  })
}
resource "aws_secretsmanager_secret" "redis" {
  name                    = "${var.project}/redis"
  recovery_window_in_days = var.retain_data_on_destroy ? 7 : 0
}
resource "aws_secretsmanager_secret_version" "redis" {
  secret_id     = aws_secretsmanager_secret.redis.id
  secret_string = "rediss://default:${random_password.cache.result}@${aws_elasticache_replication_group.main.primary_endpoint_address}:6379/0"
}
# Populate the key out-of-band before the first application deployment. It must
# never be generated independently by each ephemeral ECS task.
resource "aws_secretsmanager_secret" "signing" {
  name                    = "${var.project}/identity/signing-key"
  recovery_window_in_days = var.retain_data_on_destroy ? 7 : 0
}
