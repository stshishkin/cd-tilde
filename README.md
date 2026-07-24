# cd-tilde

One-shot VPN.

The Telegram bot creates a temporary OpenVPN server in Selectel and destroys it
after the configured timeout. The VM uploads its generated `client.ovpn` to a
short-lived HTTPS endpoint on the bot; only the bot talks to the Telegram API.
The OpenVPN installer is pinned to a reviewed commit and verified by SHA-256
before it is run.
Terraform creates an explicit security group that allows inbound UDP on the
OpenVPN port (1194 by default) and outbound IPv4 traffic.

## Requirements

- A Selectel account and Cloud Platform project.
- Terraform and Go 1.18 or newer.
- A public domain pointing to the bot host.
- A TLS certificate for that domain. Use the full certificate chain.
- An SSH public key at `~/.ssh/id_rsa.pub`.

## Configure Terraform

Create `terraform.tfvars` in the repository root:

```terraform
selectel-account   = "012345"
project-id         = "0123456789abcdef0123456789abcdef"
openstack-user     = "user"
openstack-pass     = "pA55w0rd"
selectel-api-token = "AbCdEfGhIjKlMnOpQrStUvWxYz012345"
```

The Telegram token is deliberately not passed to Terraform or to the VM.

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
```

`BOT_DOMAIN:BOT_PORT` must be reachable both from Telegram and from the created
VMs. The bot exposes the Telegram webhook and the authenticated VPN upload
endpoint on the same HTTPS listener.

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

## Upload endpoint

For each `/on` request the bot generates a random job ID and a separate
one-time 256-bit bearer token. The token expires after 15 minutes. The endpoint:

- accepts only `POST multipart/form-data`;
- limits the `.ovpn` file to 256 KiB;
- sends the file only to the chat associated with the job;
- allows a failed delivery to be retried;
- treats retries after successful delivery as success without sending twice.

The temporary relay token still appears in the VM's cloud-init metadata and in
Terraform state, but it cannot access Telegram and becomes useless when the job
finishes or expires.

If the bot restarts while a VM exists, it refuses a new `/on` for that chat and
`/off` recovers the cleanup from `<chat-id>.tfstate`. A successful destroy
removes both the state and its backup. The original countdown deadline is not
persisted across a bot restart, so `/off` is still required after such a
restart.

## Tests

```bash
cd bot
go test -race ./...
```
