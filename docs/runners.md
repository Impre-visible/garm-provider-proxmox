# The runner VMs

Each job runs in a new VM cloned from the runner template, which is then
deleted. The template is a small Debian or Ubuntu cloud image, not the
image of GitHub-hosted runners (`ubuntu-latest`), which comes with dozens
of languages and tools. A workflow that moves from `ubuntu-latest` to your
own labels may need a few more steps.

## What a runner has

- `git`, `curl`, `jq`, `tar`, `zip`, `unzip`, `gnupg`, `xz-utils`, `zstd`;
- `build-essential` (`gcc`, `g++`, `make`) and `pkg-config`, for code that
  compiles C, such as many Rust crates, cgo, node-gyp or Python wheels;
- Docker CE with buildx and compose, unless init ran with `--no-docker`;
- `sudo` without a password, for the `runner` user;
- in the `PATH`, like on GitHub-hosted runners: `~/.local/bin`,
  `~/.cargo/bin` and the `sbin` folders.

Templates built before 2026.12.3 lack `build-essential`, `pkg-config`,
`xz-utils` and `zstd`: rebuild the template to get them (see below). The
`PATH` comes from the provider and needs no rebuild.

## What it does not have

Languages and their tools (Node.js, Python versions, Go, Java, Rust...),
cloud CLIs (`aws`, `az`, `gcloud`), the GitHub CLI `gh`, `shellcheck`,
browsers. Install them in the workflow:

| Need             | Step                                                         |
| ---------------- | ------------------------------------------------------------ |
| Node.js          | `uses: actions/setup-node`                                   |
| Python           | `uses: actions/setup-python`                                 |
| Go               | `uses: actions/setup-go`                                     |
| Java             | `uses: actions/setup-java`                                   |
| Rust             | `uses: dtolnay/rust-toolchain` (installs rustup if needed)   |
| OpenTofu         | `uses: opentofu/setup-opentofu`                              |
| `gh`, `shellcheck`, `aws` | `run: sudo apt-get update && sudo apt-get install -y gh shellcheck awscli` |

Each VM starts empty: nothing stays from one job to the next. Use
`actions/cache` for downloads and build outputs.

## Network

Each runner gets its address by DHCP on `net0`. Proxmox gives every clone
a new random MAC address. Before 2026.12.4, each job therefore looked like
a new device to the DHCP server and kept an address until its lease
expired: a busy pool could fill the DHCP range of a home router in a few
hours. New runners then had no IPv4 address, only IPv6, and their jobs
failed.

Now `net0` gets a MAC address derived from the VMID (`02:xx:xx:` followed
by the VMID), and the runner sends that MAC address as its DHCP client ID.
A new runner gets the address of the older runner that had its VMID, so
the runners never hold more addresses than there are VMIDs in the range:
100 for 7000-7099. The DHCP range must have room for that many addresses
on top of your other devices.

- Addresses taken by older runners come back when their lease expires
  (often after 12 or 24 hours). Until then, you can widen the DHCP range
  in your router.
- To keep the random MAC addresses of Proxmox, for example because your
  network filters MAC addresses, set `random_mac = true` in `[vm]`.
- A template with its own `ipconfig0` keeps the network settings that
  Proxmox writes from it (snippet method only).

## Adding packages to every runner

Two ways, for packages from the Debian or Ubuntu archive:

- In the pool, the `extra_packages` extra spec: cloud-init installs them
  when each VM boots. Easy, but each job waits for the download.

  ```bash
  pct exec <container VMID> -- garm-cli pool update <pool ID> \
    --extra-specs '{"extra_packages": ["shellcheck", "gh"]}'
  ```

- In the template, once: build your own template from the one init made
  (clone it, install what you need, convert the clone to a template), then
  point the pool at it with `garm-cli pool update <pool ID> --image <name>`.

## Rebuilding the template

To get the packages of a newer provider release, or security updates,
run the install command again with `--rebuild-template`, or
`garm-provider-proxmox init --rebuild-template` for a manual install.
Runners that are running keep working: when the old template still has
linked clones, it is renamed `<template>-old-<VMID>` and a later run
removes it.

The package names in this page are those of Debian 13. Ubuntu has `gh` and
`shellcheck` too, but no `awscli`: install the AWS CLI with its official
installer there.
