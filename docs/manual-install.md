# Manual install

Use this page when you already run GARM, or want to run it somewhere else
than in a container on Proxmox VE. Otherwise, the
[one-command install](install.md) does all of this for you.

You need a working GARM (0.2 or later) with GitHub credentials and a
repository or organization. See the
[GARM quick start](https://github.com/cloudbase/garm/blob/main/doc/quickstart-systemd.md).
The commands below assume that GARM runs as the user `garm` and reads its
files from `/etc/garm`, as in the GARM documentation.

## 1. Install the provider on the GARM host

Pick a version on the
[releases page](https://github.com/Impre-visible/garm-provider-proxmox/releases)
and your architecture (`amd64` or `arm64`):

```bash
VERSION=2026.12.0
ARCH=amd64
BASE=https://github.com/Impre-visible/garm-provider-proxmox/releases/download/$VERSION
```

With the Debian package (installs `/usr/bin/garm-provider-proxmox`):

```bash
curl -fsSLO "$BASE/garm-provider-proxmox_${VERSION}_${ARCH}.deb"
curl -fsSLO "$BASE/checksums.txt"
sha256sum --check --ignore-missing checksums.txt
apt install "./garm-provider-proxmox_${VERSION}_${ARCH}.deb"
```

Or with the archive, on any Linux:

```bash
curl -fsSLO "$BASE/garm-provider-proxmox_linux_${ARCH}.tar.gz"
curl -fsSLO "$BASE/checksums.txt"
sha256sum --check --ignore-missing checksums.txt
tar -xzf "garm-provider-proxmox_linux_${ARCH}.tar.gz" garm-provider-proxmox
install -m 0755 garm-provider-proxmox /usr/bin/
```

Check it with `garm-provider-proxmox version`.

## 2. Prepare Proxmox VE with `init`

[`init`](init.md) creates the Proxmox user, its API token, the runner
template, and writes the provider configuration. Run it **on the GARM
host**, as root, so that it writes the files where GARM reads them. It
connects to Proxmox with an admin account that it only uses during the run:

```bash
garm-provider-proxmox init --api-url https://pve1.example.lan:8006 --admin-user root@pam
```

It asks for the password and the settings (VMID range, storage, bridge,
...), then writes:

| File | What |
| ---- | ---- |
| `/etc/garm/garm-provider-proxmox.toml` | Provider configuration ([reference](configuration.md)) |
| `/etc/garm/proxmox-token-secret` | Secret of the Proxmox API token |
| `/etc/garm/pve-root-ca.pem` | CA of the Proxmox certificate, when one is needed |

[Running it from another machine](init.md#running-it-from-another-machine)
explains the other ways to log in, for example with an admin API token.

## 3. Let GARM read the files

init creates the files for root only. Give them to the `garm` group:

```bash
chgrp garm /etc/garm/garm-provider-proxmox.toml /etc/garm/proxmox-token-secret
chmod 0640 /etc/garm/garm-provider-proxmox.toml /etc/garm/proxmox-token-secret
```

init keeps this owner and mode when you run it again.

## 4. Add the provider to GARM

Add this to the GARM configuration (`/etc/garm/config.toml`). init prints
the same block at the end:

```toml
[[provider]]
name = "proxmox"
provider_type = "external"
description = "Proxmox VE runners"
  [provider.external]
  config_file = "/etc/garm/garm-provider-proxmox.toml"
  provider_executable = "/usr/bin/garm-provider-proxmox"
  interface_version = "v0.1.1"
```

Restart GARM, then check that it sees the provider:

```bash
systemctl restart garm
garm-cli provider list
```

## 5. Create a pool

A pool tells GARM which provider, template and size to use for a set of
labels. Find the ID of your repository with `garm-cli repo list` (or
`garm-cli org list`), then:

```bash
garm-cli pool add --repo <repository ID> --provider-name proxmox \
  --image default --flavor small --os-type linux --os-arch amd64 \
  --tags proxmox --min-idle-runners 0 --max-runners 4 --enabled
```

- `--image default` uses the template of the configuration file.
- `--flavor` is a VM size: `small` (2 vCPU, 4 GB), `medium` or `large`, see
  [flavors](configuration.md#flavorsname-vm-sizes).
- `--tags` are the labels to use in `runs-on`.
- `--min-idle-runners 0` creates VMs only when jobs are queued.

## 6. Check what the runners reach

Each runner VM calls GARM while it starts: it downloads its setup from the
**metadata URL** and reports its progress to the **callback URL**. Both must
use an address that the runner VMs can reach, on their bridge and VLAN:

```bash
garm-cli controller show
garm-cli controller update \
  --metadata-url http://192.168.1.50:9997/api/v1/metadata \
  --callback-url http://192.168.1.50:9997/api/v1/callbacks
```

Then add the webhook in GitHub as the
[GARM documentation](https://github.com/cloudbase/garm/blob/main/doc/webhooks.md)
explains, or with `garm-cli repo webhook install <repository ID>` when the
GitHub credentials are allowed to manage webhooks.

## Updating

Install the new version as in step 1. There is nothing to restart: GARM
runs the provider program for each operation. Run `init` again after a
change on the Proxmox side, for example a new certificate: it keeps what
still works.
