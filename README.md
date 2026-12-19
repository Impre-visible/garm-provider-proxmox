# garm-provider-proxmox

Ephemeral GitHub Actions runners as Proxmox VMs, created when a job is queued
and deleted when it finishes.

The GARM Proxmox Provider is an external provider for
[GARM](https://github.com/cloudbase/garm) (GitHub Actions Runner Manager).

> **Status: under development.** The provider, `init` and the one-command
> installer work; the first release is a release candidate.

## Quick start

In the shell of a Proxmox VE node, as root:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)"
```

It asks a few questions, then prints the 3 things to do: point your tunnel
or reverse proxy to GARM, add a webhook in GitHub, and use
`runs-on: proxmox` in your workflows. See [docs/install.md](docs/install.md).

- [One-command install](docs/install.md)
- [Set up Proxmox with `garm-provider-proxmox init`](docs/init.md)
- [Configuration reference](docs/configuration.md)
- [Required Proxmox privileges](docs/privileges.md)
- [Test the provider on a real Proxmox node](docs/manual-testing.md)
- [Example configuration](examples/garm-provider-proxmox.toml)

## License

Apache-2.0. See [LICENSE](LICENSE).
