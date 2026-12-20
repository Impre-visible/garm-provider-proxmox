# Setting up Proxmox with `garm-provider-proxmox init`

`garm-provider-proxmox init` prepares Proxmox VE for the GARM Proxmox
Provider and writes the provider configuration file. It asks a few
questions, shows a plan, then does the work. Running it again is safe: it
keeps what is already in place and only fixes what is missing.

It needs Proxmox VE 8.4 or later.

## What it creates

| What                     | Default name                            | Why                                                        |
| ------------------------ | --------------------------------------- | ---------------------------------------------------------- |
| Resource pool            | `garm-runners`                          | Holds the runner VMs. The provider only has power there.   |
| Roles                    | `GarmProvider`, `GarmDiskStorage`, `GarmCloudInitStorage` | The minimal privileges, see [privileges.md](privileges.md). |
| User and API token       | `garm@pve`, token `provider`            | The provider logs in with this token. The user has no password. |
| Directory storage        | `garm-cloudinit` in `/var/lib/vz/garm-cloudinit` | Receives the small cloud-init ISO of each runner and the image download. |
| Runner template          | `garm-debian-13`, highest free VMID of the range | The VM that every runner is cloned from.                  |
| Permissions              | 5 entries for `garm@pve`                | See [privileges.md](privileges.md).                       |
| Token secret file        | `/etc/garm/proxmox-token-secret` (mode 600) | The secret never goes in the configuration file.        |
| Configuration file       | `/etc/garm/garm-provider-proxmox.toml`  | Read by the provider each time GARM runs it.               |

The **VMID range** (for example `7000-7099`) is reserved for GARM: the
template and every runner VM get a VMID from it, and the provider never
touches a VM outside it. init refuses a range that holds guests it did not
create.

## The runner template

init downloads an official cloud image straight to Proxmox, checks its
checksum, creates a VM from it and boots it **once**. During that boot,
cloud-init installs:

- `qemu-guest-agent`, so Proxmox can see the VM IP address;
- the latest updates;
- the GitHub Actions runner dependencies (`curl`, `tar`, `git`, `jq`,
  `libicu`, ...) and build tools (`build-essential`, `pkg-config`);
- Docker CE from download.docker.com, unless you pass `--no-docker`.

Then the VM powers off and init turns it into a template. This takes about
5 minutes and uses 2 GB of RAM while it runs. The template uses the CPU type
`x86-64-v2-AES`, so runners work on any 64-bit CPU from about 2010 on, even
without AVX.

[The runner VMs](runners.md) lists what runners have, and what workflows
written for GitHub-hosted runners may need to add.

| `--image`           | Template name        |
| ------------------- | -------------------- |
| `debian-13` (default) | `garm-debian-13`   |
| `debian-12`         | `garm-debian-12`     |
| `ubuntu-24.04`      | `garm-ubuntu-2404`   |
| `ubuntu-22.04`      | `garm-ubuntu-2204`   |

The node needs access to `cloud.debian.org` or `cloud-images.ubuntu.com`,
and the template VM needs access to the Debian or Ubuntu mirrors and to
`download.docker.com` while it boots.

If the setup fails, init stops and keeps the VM, named
`<template>-build`, so you can look at its console and at
`/var/log/garm-template-setup.log` inside it. Run init again when the
problem is fixed: it removes that VM first.

## Running it on a Proxmox node (the usual way)

```bash
garm-provider-proxmox init
```

Run it as root in the shell of a node. init then creates a temporary
`root@pam` API token that expires after one hour, uses it, and deletes it
at the end. It trusts the node certificate without asking.

## Running it from another machine

Pass the API URL and an admin account. With an API token (the secret is
read from `$GPP_ADMIN_TOKEN_SECRET` or a file, never from the command line):

```bash
garm-provider-proxmox init --api-url https://pve1.example.lan:8006 \
  --admin-token-id 'root@pam!admin' --admin-token-secret-file /root/admin-token
```

With a user and password (asked, or read from `$GPP_ADMIN_PASSWORD`):

```bash
garm-provider-proxmox init --api-url https://pve1.example.lan:8006 --admin-user root@pam
```

Accounts with two-factor authentication need an API token instead. The
token must not be privilege-separated, or must itself have the
`Administrator` role on `/`.

When the certificate of the node is not signed by a known CA, init shows its
SHA-256 fingerprint and asks whether to trust it. Compare it with the one in
the web interface: *node > System > Certificates*. Without a terminal, pass
it with `--tls-fingerprint`.

## Without questions

With `--yes`, or without a terminal, init uses the flags and the defaults
without asking. Only `--vmid-range` is required the first time:

```bash
garm-provider-proxmox init --yes --vmid-range 16000-16999 \
  --disk-storage local-lvm --bridge vmbr0
```

Run `garm-provider-proxmox init --help` for every flag.

## Running it again

init reads the existing configuration file and offers its values as
defaults. On a second run, it:

- keeps the pool, the storage and the user, and resets the privileges of
  the three roles if someone changed them;
- keeps the API token while the secret file still works. `--rotate-token`
  replaces it;
- keeps the template. `--rebuild-template` builds a new one, for example to
  get newer packages. The old template is deleted, or, while runner VMs
  still use it as linked clones, renamed `<template>-old-<VMID>` and deleted
  by a later run;
- keeps your changes to `log_level`, `log_file`, `clone_mode`, `storage`
  and the flavors in the configuration file. On LVM storage, which cannot
  hold linked clones, `clone_mode` is always `full`.

## Where the provider connects

The configuration file holds the API URL that the provider uses. By default
it is the cluster address of the node init runs on, or the URL init
connected to when it runs elsewhere. Use `--provider-api-url` when GARM
reaches Proxmox by another name, for example `https://pve.example.lan:8006`.

To check the API certificate, the provider uses, in this order: the CA file
given with `--ca-cert-file`, the Proxmox cluster CA (copied to
`/etc/garm/pve-root-ca.pem`), the system CAs when the certificate is signed
by a public CA, or else the certificate fingerprint (`tls_fingerprint`).
With a fingerprint, run init again after the certificate changes.

## Removing everything

Run these in the shell of a node, as root. Delete the runner VMs first (in
GARM, set the pools to 0 runners), and replace `7099` with the VMID of your
template.

```bash
qm destroy 7099
pveum user delete garm@pve        # also deletes its token and permissions
pveum role delete GarmProvider
pveum role delete GarmDiskStorage
pveum role delete GarmCloudInitStorage
pvesm remove garm-cloudinit && rm -r /var/lib/vz/garm-cloudinit
pveum pool delete garm-runners
rm -f /etc/garm/garm-provider-proxmox.toml /etc/garm/proxmox-token-secret /etc/garm/pve-root-ca.pem
```
