variable "region" {
  type    = string
  default = "ap-northeast-2"
}
variable "project" {
  type    = string
  default = "identity-core"
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,19}$", var.project))
    error_message = "Use a lowercase project name of 3–20 letters, digits or hyphens."
  }
}
variable "github_repository" {
  description = "Exact OIDC repo segment: owner/repo or owner@ID/repo@ID; use the same value as bootstrap."
  type        = string
  default     = "sed-int/identity-core"
  validation {
    condition     = can(regex("^[A-Za-z0-9_.-]+(@[0-9]+)?/[A-Za-z0-9_.-]+(@[0-9]+)?$", var.github_repository))
    error_message = "Provide an exact OIDC owner/repository segment, optionally with numeric @IDs."
  }
}
variable "release_branch" {
  type    = string
  default = "main"
  validation {
    condition     = length(var.release_branch) > 0 && !strcontains(var.release_branch, "*") && !strcontains(var.release_branch, "?")
    error_message = "Provide one exact release branch."
  }
}
variable "api_domain" {
  description = "API hostname in your existing public Route 53 hosted zone (e.g. api.example.com)."
  type        = string
  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9.-]+\\.[a-z]{2,}$", var.api_domain))
    error_message = "Provide a DNS hostname, without protocol or path."
  }
}
variable "hosted_zone_id" {
  description = "Existing public Route 53 hosted zone containing api_domain."
  type        = string
}
variable "db_instance_class" {
  type    = string
  default = "db.t4g.micro"
}
variable "cache_node_type" {
  type    = string
  default = "cache.t4g.micro"
}
variable "db_multi_az" {
  description = "Enable for a production failover exercise; increases cost."
  type        = bool
  default     = false
}
variable "cache_replicas" {
  type    = number
  default = 0
  validation {
    condition     = contains([0, 1], var.cache_replicas)
    error_message = "This deployment supports zero or one cache replica."
  }
}
variable "deletion_protection" {
  type    = bool
  default = true
}
variable "retain_data_on_destroy" {
  description = "Keep a final DB snapshot and require manual bucket/repository cleanup. Set false only for disposable synthetic demo data."
  type        = bool
  default     = true
}
