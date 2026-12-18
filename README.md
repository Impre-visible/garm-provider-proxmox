# garm-provider-proxmox

Ephemeral GitHub Actions runners as Proxmox VMs, created when a job is queued
and deleted when it finishes.

The GARM Proxmox Provider is an external provider for
[GARM](https://github.com/cloudbase/garm) (GitHub Actions Runner Manager).

> **Status: under development.** The provider itself works; the `init`
> command, the one-command installer and releases are not ready yet.

- [Test the provider on a real Proxmox node](docs/manual-testing.md)
- [Required Proxmox privileges](docs/privileges.md)
- [Example configuration](examples/garm-provider-proxmox.toml)

## License

Apache-2.0. See [LICENSE](LICENSE).
