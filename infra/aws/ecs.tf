resource "aws_ecr_repository" "image" {
  for_each             = toset(["identity", "board", "migrate"])
  name                 = "${var.project}/${each.key}"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = !var.retain_data_on_destroy
  image_scanning_configuration { scan_on_push = true }
}
resource "aws_ecr_lifecycle_policy" "image" {
  for_each   = aws_ecr_repository.image
  repository = each.value.name
  policy = jsonencode({ rules = [{
    rulePriority = 1
    description  = "Remove only untagged build layers after 7 days; retain tagged rollback releases"
    selection    = { tagStatus = "untagged", countType = "sinceImagePushed", countUnit = "days", countNumber = 7 }
    action       = { type = "expire" }
  }] })
}
resource "aws_ecs_cluster" "main" { name = var.project }
resource "aws_cloudwatch_log_group" "app" {
  for_each          = toset(["identity", "board", "migrate"])
  name              = "/ecs/${var.project}/${each.key}"
  retention_in_days = 7
}

locals {
  ecs_trust = jsonencode({ Version = "2012-10-17", Statement = [{
    Effect    = "Allow", Principal = { Service = "ecs-tasks.amazonaws.com" }, Action = "sts:AssumeRole"
    Condition = { StringEquals = { "aws:SourceAccount" = data.aws_caller_identity.current.account_id } }
  }] })
}
resource "aws_iam_role" "execution" {
  for_each           = toset(["identity", "board", "migrate"])
  name               = "${var.project}-${each.key}-execution"
  assume_role_policy = local.ecs_trust
}
resource "aws_iam_role_policy_attachment" "execution" {
  for_each   = aws_iam_role.execution
  role       = each.value.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}
resource "aws_iam_role_policy" "secrets" {
  for_each = aws_iam_role.execution
  role     = each.value.id
  policy = jsonencode({ Version = "2012-10-17", Statement = [{
    Effect = "Allow", Action = ["secretsmanager:GetSecretValue"]
    Resource = each.key == "migrate" ? concat(
      [aws_db_instance.main.master_user_secret[0].secret_arn],
      [for secret in aws_secretsmanager_secret.database : secret.arn]
      ) : concat(
      [aws_secretsmanager_secret.database[each.key].arn],
      each.key == "identity" ? [aws_secretsmanager_secret.redis.arn, aws_secretsmanager_secret.signing.arn] : []
    )
  }] })
}
resource "aws_iam_role" "task" {
  for_each           = toset(["identity", "board", "migrate"])
  name               = "${var.project}-${each.key}-task"
  assume_role_policy = local.ecs_trust
}
resource "aws_iam_role_policy" "queue" {
  for_each = local.services
  role     = aws_iam_role.task[each.key].id
  policy = jsonencode({ Version = "2012-10-17", Statement = [{
    Effect = "Allow", Resource = aws_sqs_queue.events.arn
    Action = each.key == "identity" ? ["sqs:SendMessage", "sqs:GetQueueUrl", "sqs:GetQueueAttributes"] : ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:ChangeMessageVisibility", "sqs:GetQueueUrl", "sqs:GetQueueAttributes"]
  }] })
}

resource "aws_ecs_task_definition" "app" {
  for_each                 = local.services
  family                   = "${var.project}-${each.key}"
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = "256"
  memory                   = "512"
  execution_role_arn       = aws_iam_role.execution[each.key].arn
  task_role_arn            = aws_iam_role.task[each.key].arn
  container_definitions = jsonencode([{
    name         = each.key, image = "${aws_ecr_repository.image[each.key].repository_url}:bootstrap", essential = true
    portMappings = [{ containerPort = each.value.port, protocol = "tcp" }]
    stopTimeout  = 120
    environment = concat([
      { name = "AWS_REGION", value = var.region },
      { name = "EVENT_BACKEND", value = "sqs" },
      { name = "EVENT_TOPIC", value = aws_sqs_queue.events.name }
      ], each.key == "identity" ? [
      { name = "DEV_MODE", value = "false" },
      { name = "ISSUER", value = local.issuer }
      ] : [
      { name = "TOKEN_ISSUER", value = local.issuer },
      { name = "TOKEN_AUDIENCE", value = "board" },
      { name = "JWKS_URL", value = "${local.issuer}/oauth2/v1/jwks" }
    ])
    secrets = concat([
      { name = "MYSQL_DSN", valueFrom = "${aws_secretsmanager_secret.database[each.key].arn}:dsn::" }
      ], each.key == "identity" ? [
      { name = "REDIS_URL", valueFrom = aws_secretsmanager_secret.redis.arn },
      { name = "SIGNING_KEY_PEM", valueFrom = aws_secretsmanager_secret.signing.arn }
    ] : [])
    healthCheck = {
      command  = ["CMD-SHELL", "wget -q -O /dev/null http://127.0.0.1:${each.value.port}${each.value.health_path} || exit 1"]
      interval = 30, timeout = 5, retries = 3, startPeriod = 30
    }
    logConfiguration = { logDriver = "awslogs", options = {
      awslogs-group = aws_cloudwatch_log_group.app[each.key].name, awslogs-region = var.region, awslogs-stream-prefix = "app"
    } }
  }])
}
resource "aws_ecs_service" "app" {
  for_each                           = local.services
  name                               = each.key
  cluster                            = aws_ecs_cluster.main.id
  task_definition                    = aws_ecs_task_definition.app[each.key].arn
  launch_type                        = "FARGATE"
  platform_version                   = "1.4.0"
  desired_count                      = 0
  health_check_grace_period_seconds  = 60
  deployment_minimum_healthy_percent = 100
  deployment_maximum_percent         = 200
  deployment_circuit_breaker {
    enable   = true
    rollback = true
  }
  network_configuration {
    subnets          = aws_subnet.public[*].id
    security_groups  = [aws_security_group.tasks.id]
    assign_public_ip = true
  }
  load_balancer {
    target_group_arn = aws_lb_target_group.app[each.key].arn
    container_name   = each.key
    container_port   = each.value.port
  }
  # The release workflow owns running image revisions and task count. Initial
  # services stay at zero until images, key and database schemas are ready.
  lifecycle { ignore_changes = [task_definition, desired_count] }
  depends_on = [aws_lb_listener_rule.identity, aws_lb_listener_rule.board, aws_iam_role_policy.secrets, aws_iam_role_policy_attachment.execution]
}

resource "aws_ecs_task_definition" "migrate" {
  family                   = "${var.project}-migrate"
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = "256"
  memory                   = "512"
  execution_role_arn       = aws_iam_role.execution["migrate"].arn
  task_role_arn            = aws_iam_role.task["migrate"].arn
  container_definitions = jsonencode([{
    name        = "migrate", image = "${aws_ecr_repository.image["migrate"].repository_url}:bootstrap", essential = true
    environment = [{ name = "MYSQL_HOST", value = aws_db_instance.main.address }]
    secrets = concat([
      { name = "MYSQL_ADMIN_USER", valueFrom = "${aws_db_instance.main.master_user_secret[0].secret_arn}:username::" },
      { name = "MYSQL_ADMIN_PASSWORD", valueFrom = "${aws_db_instance.main.master_user_secret[0].secret_arn}:password::" }
      ], [for name, secret in aws_secretsmanager_secret.database : {
        name = "${upper(name)}_PASSWORD", valueFrom = "${secret.arn}:password::"
    }])
    logConfiguration = { logDriver = "awslogs", options = {
      awslogs-group = aws_cloudwatch_log_group.app["migrate"].name, awslogs-region = var.region, awslogs-stream-prefix = "migration"
    } }
  }])
}
