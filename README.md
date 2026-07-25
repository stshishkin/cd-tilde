# cd-tilde

One-shot VPN.

The Telegram bot creates a temporary OpenVPN server in Selectel and destroys it
after the configured timeout. After Terraform finishes, the bot retrieves the
generated `client.ovpn` from the VM over SSH and sends it to Telegram. The VM
never connects to the bot or to the Telegram API. The OpenVPN installer is
pinned to a reviewed commit and verified by SHA-256 before it is run.
Terraform creates an explicit security group that allows inbound UDP on the
OpenVPN port (1194 by default), inbound SSH only from the bot host, and outbound
IPv4 traffic.

## Requirements

- A Selectel account and Cloud Platform project.
- Terraform and Go 1.18 or newer.
- A public domain pointing to the bot host.
- A TLS certificate for that domain. Use the full certificate chain.
- An SSH public key at `~/.ssh/id_rsa.pub`.
- The matching private key and an OpenSSH client on the bot host.
- A stable public IPv4 address for the bot host.

## Configure Terraform

Create `terraform.tfvars` in the repository root:

```terraform
selectel-account   = "012345"
project-id         = "0123456789abcdef0123456789abcdef"
openstack-user     = "user"
openstack-pass     = "pA55w0rd"
selectel-api-token = "AbCdEfGhIjKlMnOpQrStUvWxYz012345"
bot_ssh_cidr       = "203.0.113.10/32"
ssh_public_key_path = "~/.ssh/id_rsa.pub"
```

`bot_ssh_cidr` must contain the public IPv4 address used by the bot host for
outbound SSH connections. Only that single `/32` is allowed to connect to port
22 on temporary VPN servers. `ssh_public_key_path` must match the private key
selected by `BOT_SSH_KEY`. The Telegram token and SSH private key are not passed
to Terraform or to the VM.

Initialize the providers:

```bash
terraform init
```

## Configure the bot

Place the TLS certificate and key in `bot/`, then set:

```bash
export BOT_PORT=8443
export BOT_DOMAIN=example.com
export BOT_APITOKEN=123456789:AbCdEfGhIjKlMnOpQrStUvWxYz012345678
export BOT_KEY=privkey.pem
export BOT_CERT=fullchain.pem
export BOT_OWNER=012345678
export BOT_SSH_KEY="$HOME/.ssh/id_rsa"
```

`BOT_DOMAIN:BOT_PORT` only needs to be reachable from Telegram. `BOT_SSH_KEY`
is optional and defaults to `~/.ssh/id_rsa`.

Create `bot/config.json`. Each key is an allowed Telegram chat ID and each value
is the VPN lifetime in seconds. A negative value uses the default of 600
seconds.

```json
{
  "234567890": 3600,
  "345678901": -1
}
```

Run the bot from its directory:

```bash
cd bot
go run .
```

## SSH pull

Cloud-init creates a locked `vpn-export` user authorized with
`~/.ssh/id_rsa.pub`. After OpenVPN installation, it copies `client.ovpn` to that
user with mode `0600`. The authorized key is restricted to a forced `cat`
command with port, agent, X11, and PTY forwarding disabled. Once
`terraform apply` has associated the floating IP, the bot polls the file over
SSH and limits the retrieved data to 256 KiB.

Each chat uses a separate generated `known_hosts` file. OpenSSH accepts the host
key on the first successful connection and requires the same key for subsequent
attempts. The file is removed together with the Terraform state after the VM is
destroyed.

If the bot restarts while a VM exists, it refuses a new `/on` for that chat and
`/off` recovers the cleanup from `<chat-id>.tfstate`. A successful destroy
removes the state, its backup, and the generated SSH `known_hosts` file. The
original countdown deadline is not persisted across a bot restart, so `/off` is
still required after such a restart.

## Tests

```bash
cd bot
go test -race ./...
```
