# garm-provider-proxmox

Ephemeral GitHub Actions runners as Proxmox VMs, created when a job is queued
and deleted when it finishes.

The GARM Proxmox Provider is an external provider for
[GARM](https://github.com/cloudbase/garm) (GitHub Actions Runner Manager).

> **Status: under development.** The provider and its `init` command work;
> the one-command installer and releases are not ready yet.

- [Set up Proxmox with `garm-provider-proxmox init`](docs/init.md)
- [Configuration reference](docs/configuration.md)
- [Required Proxmox privileges](docs/privileges.md)
- [Test the provider on a real Proxmox node](docs/manual-testing.md)
- [Example configuration](examples/garm-provider-proxmox.toml)

## License

Apache-2.0. See [LICENSE](LICENSE).
