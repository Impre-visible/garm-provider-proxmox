# Security policy

The GARM Proxmox Provider holds a Proxmox API token and creates VMs that run
code from GitHub workflows, so security reports matter.

## Reporting a vulnerability

Please do not open a public issue. Report it privately through
[GitHub security advisories](https://github.com/Impre-visible/garm-provider-proxmox/security/advisories/new),
with the steps to reproduce it and the versions involved.

## Supported versions

Fixes go into the latest release. Update with the same command you
installed with: see [Running it again](docs/install.md#running-it-again).

## Good to know

- Runner VMs run the code of the jobs they receive. On a public repository,
  a pull request from a fork can run a workflow on them unless you require
  an approval first: GitHub advises against self-hosted runners for public
  repositories.
- The provider's Proxmox user only has the privileges listed in
  [docs/privileges.md](docs/privileges.md), on its own pool, template,
  storages and bridge.
- GARM's API and web interface use plain HTTP in the one-command install:
  keep port 9997 on your local network and publish only `/webhooks`.
