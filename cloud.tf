resource "openstack_compute_keypair_v2" "key_tf" {
  name       = "key_tf-${var.telegram-chat}"
  region     = var.region
  public_key = file(pathexpand(var.ssh_public_key_path))
}

resource "openstack_networking_router_v2" "router_tf" {
  name                = "router_tf-${var.telegram-chat}"
  external_network_id = data.openstack_networking_network_v2.external_net.id
}

resource "openstack_networking_network_v2" "network_tf" {
  name = "network_tf-${var.telegram-chat}"
}

resource "openstack_networking_subnet_v2" "subnet_tf" {
  network_id = openstack_networking_network_v2.network_tf.id
  name       = "subnet_tf-${var.telegram-chat}"
  cidr       = var.subnet_cidr
}

resource "openstack_networking_router_interface_v2" "router_interface_tf" {
  router_id = openstack_networking_router_v2.router_tf.id
  subnet_id = openstack_networking_subnet_v2.subnet_tf.id
}

resource "openstack_networking_secgroup_v2" "vpn_tf" {
  name                 = "vpn_tf-${var.telegram-chat}"
  description          = "OpenVPN access for chat ${var.telegram-chat}"
  delete_default_rules = true
}

resource "openstack_networking_secgroup_rule_v2" "vpn_egress_ipv4_tf" {
  direction         = "egress"
  ethertype         = "IPv4"
  security_group_id = openstack_networking_secgroup_v2.vpn_tf.id
}

resource "openstack_networking_secgroup_rule_v2" "vpn_ingress_ipv4_tf" {
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "udp"
  port_range_min    = var.openvpn_port
  port_range_max    = var.openvpn_port
  remote_ip_prefix  = "0.0.0.0/0"
  security_group_id = openstack_networking_secgroup_v2.vpn_tf.id
}

resource "openstack_networking_secgroup_rule_v2" "ssh_ingress_ipv4_tf" {
  direction         = "ingress"
  ethertype         = "IPv4"
  protocol          = "tcp"
  port_range_min    = 22
  port_range_max    = 22
  remote_ip_prefix  = var.bot_ssh_cidr
  security_group_id = openstack_networking_secgroup_v2.vpn_tf.id
}

resource "random_string" "random_name_server" {
  length  = 16
  special = false
}

resource "openstack_compute_flavor_v2" "flavor_server" {
  name      = "server-${random_string.random_name_server.result}-${var.telegram-chat}"
  ram       = "512"
  vcpus     = "1"
  disk      = "0"
  is_public = "false"
}

resource "openstack_blockstorage_volume_v3" "volume_server" {
  name                 = "volume-for-server1-${var.telegram-chat}"
  size                 = "5"
  image_id             = data.openstack_images_image_v2.ubuntu_image.id
  volume_type          = var.volume_type
  availability_zone    = var.az_zone
  enable_online_resize = true
  lifecycle {
    ignore_changes = [image_id]
  }
}

resource "openstack_compute_instance_v2" "server_tf" {
  name              = "server_tf-${var.telegram-chat}"
  flavor_id         = openstack_compute_flavor_v2.flavor_server.id
  key_pair          = openstack_compute_keypair_v2.key_tf.id
  availability_zone = var.az_zone
  security_groups   = [openstack_networking_secgroup_v2.vpn_tf.name]
  network {
    uuid = openstack_networking_network_v2.network_tf.id
  }
  block_device {
    uuid             = openstack_blockstorage_volume_v3.volume_server.id
    source_type      = "volume"
    destination_type = "volume"
    boot_index       = 0
  }
  vendor_options {
    ignore_resize_confirmation = true
  }
  lifecycle {
    ignore_changes = [image_id]
  }
  depends_on = [
    openstack_networking_router_interface_v2.router_interface_tf,
    openstack_networking_secgroup_rule_v2.vpn_egress_ipv4_tf,
    openstack_networking_secgroup_rule_v2.vpn_ingress_ipv4_tf,
    openstack_networking_secgroup_rule_v2.ssh_ingress_ipv4_tf
  ]

  user_data = <<EOT
#cloud-config
users:
 - default
 - name: vpn-export
   gecos: VPN configuration export
   lock_passwd: true
   shell: /bin/bash
   ssh_authorized_keys:
    - ${jsonencode(format("restrict,command=\"cat /home/vpn-export/client.ovpn\" %s", trimspace(file(pathexpand(var.ssh_public_key_path)))))}
ssh_pwauth: false
write_files:
 - content: |
     nameserver 8.8.8.8
     nameserver 8.8.4.4
   path: /etc/resolvconf/resolv.conf.d/head
 - content: |
     d92c43687dad6f5da0b1a682b3ce16fd3d46a3b285ed9b1b81a093854502ea57  /openvpn-install.sh
   path: /openvpn-install.sha256
   permissions: '0600'
 - content: |
     #!/usr/bin/env bash
     set -Eeuo pipefail

     readonly endpoint="$1"
     readonly port="$2"

     curl --fail --show-error --silent --location --retry 5 \
       --output /openvpn-install.sh \
       "https://raw.githubusercontent.com/angristan/openvpn-install/25476a7143b9ed6ca1c39be0f30a47f664f8c953/openvpn-install.sh"
     sha256sum --check /openvpn-install.sha256
     chmod +x /openvpn-install.sh

     bash /openvpn-install.sh --no-log --no-color install \
       --endpoint "$endpoint" \
       --port "$port" \
       --protocol udp \
       --dns quad9 \
       --client client

     test -s /root/client.ovpn
     install -o vpn-export -g vpn-export -m 0600 \
       /root/client.ovpn /home/vpn-export/client.ovpn
   path: /usr/local/sbin/provision-openvpn
   permissions: '0700'
runcmd:
 - [bash, /usr/local/sbin/provision-openvpn, "${openstack_networking_floatingip_v2.fip_tf.address}", "${var.openvpn_port}"]
EOT
}

resource "openstack_networking_floatingip_v2" "fip_tf" {
  pool = "external-network"
}

resource "openstack_compute_floatingip_associate_v2" "fip_tf" {
  floating_ip = openstack_networking_floatingip_v2.fip_tf.address
  instance_id = openstack_compute_instance_v2.server_tf.id
}
