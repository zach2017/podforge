# Terraform (1.6 or newer) or OpenTofu, and the Helm provider.
#
# Version 3 of the provider changed how nested settings are written
# (kubernetes = { ... }, set = [ ... ]); this configuration uses that form,
# so it does not work with the 2.x provider.
terraform {
  required_version = ">= 1.6.0"

  required_providers {
    helm = {
      source  = "hashicorp/helm"
      version = ">= 3.0.0, < 4.0.0"
    }
  }
}
