resource "aws_ssm_parameter" "deployment" {
  name = "/${var.project}/deployment"
  type = "String"
  # Contains identifiers only. The deployment role never needs Terraform state
  # (which contains database credentials).
  value = jsonencode({
    region           = var.region
    cluster          = aws_ecs_cluster.main.name
    services         = { for name, service in aws_ecs_service.app : name => service.name }
    task_definitions = merge({ for name, task in aws_ecs_task_definition.app : name => task.arn }, { migrate = aws_ecs_task_definition.migrate.arn })
    repositories     = { for name, repo in aws_ecr_repository.image : name => repo.repository_url }
    subnets          = aws_subnet.public[*].id
    security_groups  = [aws_security_group.tasks.id]
    frontend_bucket  = aws_s3_bucket.frontend.id
    distribution_id  = aws_cloudfront_distribution.frontend.id
    frontend_url     = "https://${aws_cloudfront_distribution.frontend.domain_name}"
    api_url          = local.issuer
  })
}

resource "aws_iam_role" "deployment" {
  name = "${var.project}-github-deployment"
  assume_role_policy = jsonencode({ Version = "2012-10-17", Statement = [{
    Effect    = "Allow", Action = "sts:AssumeRoleWithWebIdentity"
    Principal = { Federated = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:oidc-provider/token.actions.githubusercontent.com" }
    Condition = { StringEquals = {
      "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
      "token.actions.githubusercontent.com:sub" = "repo:${var.github_repository}:ref:refs/heads/${var.release_branch}"
    } }
  }] })
}
resource "aws_iam_role_policy" "deployment" {
  role = aws_iam_role.deployment.id
  policy = jsonencode({ Version = "2012-10-17", Statement = [
    { Effect = "Allow", Action = ["ssm:GetParameter"], Resource = aws_ssm_parameter.deployment.arn },
    { Effect = "Allow", Action = ["ecr:GetAuthorizationToken", "ecs:RegisterTaskDefinition", "ecs:DescribeTaskDefinition"], Resource = "*" },
    { Effect = "Allow", Action = ["ecr:DescribeImages", "ecr:BatchGetImage", "ecr:BatchCheckLayerAvailability", "ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload", "ecr:PutImage"], Resource = [for repo in aws_ecr_repository.image : repo.arn] },
    { Effect = "Allow", Action = ["ecs:DescribeServices", "ecs:UpdateService"], Resource = [for service in aws_ecs_service.app : service.id] },
    { Effect = "Allow", Action = ["ecs:RunTask"], Resource = "arn:aws:ecs:${var.region}:${data.aws_caller_identity.current.account_id}:task-definition/${var.project}-migrate:*", Condition = { ArnEquals = { "ecs:cluster" = aws_ecs_cluster.main.arn } } },
    { Effect = "Allow", Action = ["ecs:DescribeTasks", "ecs:StopTask"], Resource = "arn:aws:ecs:${var.region}:${data.aws_caller_identity.current.account_id}:task/${aws_ecs_cluster.main.name}/*" },
    { Effect = "Allow", Action = ["iam:PassRole"], Resource = concat([for role in aws_iam_role.execution : role.arn], [for role in aws_iam_role.task : role.arn]), Condition = { StringEquals = { "iam:PassedToService" = "ecs-tasks.amazonaws.com" } } },
    { Effect = "Allow", Action = ["s3:ListBucket"], Resource = aws_s3_bucket.frontend.arn },
    { Effect = "Allow", Action = ["s3:GetObject", "s3:PutObject"], Resource = "${aws_s3_bucket.frontend.arn}/*" },
    { Effect = "Allow", Action = ["cloudfront:CreateInvalidation", "cloudfront:GetInvalidation"], Resource = aws_cloudfront_distribution.frontend.arn }
  ] })
}

resource "aws_cloudwatch_metric_alarm" "dead_letter" {
  alarm_name          = "${var.project}-dead-letter-messages"
  namespace           = "AWS/SQS"
  metric_name         = "ApproximateNumberOfMessagesVisible"
  dimensions          = { QueueName = aws_sqs_queue.dead_letter.name }
  comparison_operator = "GreaterThanThreshold"
  threshold           = 0
  evaluation_periods  = 1
  period              = 60
  statistic           = "Maximum"
  treat_missing_data  = "notBreaching"
}

output "deployment_role_arn" { value = aws_iam_role.deployment.arn }
output "deployment_parameter" { value = aws_ssm_parameter.deployment.name }
output "signing_key_secret_arn" { value = aws_secretsmanager_secret.signing.arn }
output "frontend_url" { value = "https://${aws_cloudfront_distribution.frontend.domain_name}" }
output "api_url" { value = local.issuer }
output "dead_letter_queue_url" { value = aws_sqs_queue.dead_letter.url }
