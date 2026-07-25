variable "region" {
  default = "ru-1"
}

variable "az_zone" {
  default = "ru-1b"
}

variable "volume_type" {
  default = "basic.ru-1b"
}

variable "subnet_cidr" {
  default = "10.10.0.0/24"
}

variable "openvpn_port" {
  type    = number
  default = 1194

  validation {
    condition     = var.openvpn_port >= 1 && var.openvpn_port <= 65535
    error_message = "openvpn_port must be between 1 and 65535."
  }
}

variable "bot_ssh_cidr" {
  type        = string
  description = "Public IPv4 address of the bot host in CIDR notation; must be a single /32."

  validation {
    condition = (
      can(cidrnetmask(var.bot_ssh_cidr)) &&
      can(regex("/32$", var.bot_ssh_cidr))
    )
    error_message = "bot_ssh_cidr must be a valid IPv4 /32, for example 203.0.113.10/32."
  }
}

variable "ssh_public_key_path" {
  type        = string
  description = "Public key installed on temporary VPN servers."
  default     = "~/.ssh/id_rsa.pub"
}

variable "selectel-account" {}

variable "project-id" {}

variable "openstack-user" {}

variable "openstack-pass" {
  sensitive = true
}

variable "selectel-api-token" {
  sensitive = true
}

variable "telegram-chat" {}
