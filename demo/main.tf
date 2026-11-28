// Tiny demo stack for exercising the tf wrapper. Its resources are the
// builtin terraform_data, so nothing needs a cloud account or credentials.

terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}

// Only here so the review shows where a plan would land (the target line).
// No aws resource uses it, so terraform never configures it or signs in;
// `terraform init` still downloads it. demo.tape points it at the fake
// profile in aws-config.
provider "aws" {}

variable "flavor" {
  type    = string
  default = "vanilla"
}

resource "terraform_data" "alpha" {
  input = var.flavor
}

resource "terraform_data" "beta" {
  count = 3
  input = "${var.flavor}-${count.index}"
}

resource "terraform_data" "gamma" {
  input            = terraform_data.alpha.output
  triggers_replace = [var.flavor]
}

output "alpha_id" {
  value = terraform_data.alpha.id
}

output "flavor_used" {
  value = var.flavor
}
