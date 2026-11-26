terraform {
  required_version = ">= 1.11, < 2.0"
  backend "s3" {
    key          = "identity-core/demo.tfstate"
    encrypt      = true
    use_lockfile = true
  }
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
  }
}

provider "aws" {
  region = var.region
  default_tags {
    tags = { Project = var.project, Environment = "demo", ManagedBy = "terraform" }
  }
}

data "aws_caller_identity" "current" {}
data "aws_availability_zones" "available" { state = "available" }

locals {
  services = {
    identity = { port = 8090, health_path = "/.well-known/openid-configuration" }
    board    = { port = 8091, health_path = "/board/v1/posts" }
  }
  issuer = "https://${var.api_domain}"
}
