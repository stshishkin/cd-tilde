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

variable "relay_upload_url" {
  type    = string
  default = ""
}

variable "relay_token" {
  type      = string
  default   = ""
  sensitive = true
}
