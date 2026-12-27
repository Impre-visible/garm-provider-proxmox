# garm-provider-proxmox

Ephemeral GitHub Actions runners as Proxmox VMs, created when a job is queued
and deleted when it finishes.

```text
GitHub ──webhook──> GARM ──> garm-provider-proxmox ──> Proxmox VE
  ^                                                         │
  │                                                   new runner VM
  └────────── registers, runs one job, then is deleted ─────┘
```

- A **runner** is the machine that runs the jobs of a GitHub Actions
  workflow. Here, each job gets a fresh VM that nobody used before.
- A **webhook** is a message that GitHub sends to a URL of yours when
  something happens: here, when a job is waiting for a runner.
- [GARM](https://github.com/cloudbase/garm) (GitHub Actions Runner Manager)
  receives that message and asks the GARM Proxmox Provider for a VM.
- The provider clones a **template** (a VM that Proxmox copies to make new
  ones), starts the clone and deletes it when GARM says the job is done.

## Quick start

In the shell of a Proxmox VE node (Datacenter > your node > Shell):

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)"
```

It asks a few questions, builds the template, and runs GARM in a small
Debian container. Then do the 3 things it prints at the end:

1. In your tunnel or reverse proxy, send your public URL (for example
   `https://garm.example.com`) to the container, port 9997. Only the
   `/webhooks` path needs to be public.
2. In GitHub, in the repository or organization settings, open
   **Webhooks > Add webhook**, paste the payload URL and the secret, choose
   `application/json`, and select only the **Workflow jobs** event.
3. In your workflows, use the label you chose:

   ```yaml
   runs-on: proxmox
   ```

The details are in [docs/install.md](docs/install.md).

## Requirements

- **Proxmox VE 8.4 or later, or 9.** A single node or a cluster. You need a
  root shell on one node for the install.
- **A 64-bit x86 CPU.** The runners only need x86-64-v2: they work on CPUs
  from about 2010 on, even without AVX (for example a Xeon X5670).
- **A public HTTPS URL** that reaches your network, through a tunnel (for
  example Cloudflare Tunnel) or a reverse proxy. GitHub must be able to send
  the webhook there. Nothing else needs to be open.
- **Internet access** for the node and the runner VMs (GitHub, the
  Debian or Ubuntu mirrors, Docker).
- **A GitHub token or a GitHub App**, so GARM can register runners. The
  [install page](docs/install.md#before-you-start) lists the permissions.
- **Memory:** about 1 GB for GARM, plus 4 GB for each runner running at the
  same time (2 vCPU, 4 GB, 20 GB of disk by default).

Runners run the code of your workflows on your network: use them for
repositories you trust. See [SECURITY.md](SECURITY.md).

## Documentation

- [One-command install](docs/install.md): what `install.sh` asks, creates
  and prints.
- [Manual install](docs/manual-install.md): add the provider to a GARM that
  you already run.
- [Set up Proxmox with `init`](docs/init.md): the role, user, API token and
  template.
- [The runner VMs](docs/runners.md): what they have, and what to change in
  a workflow written for `ubuntu-latest`.
- [Configuration reference](docs/configuration.md) and an
  [example configuration](examples/garm-provider-proxmox.toml).
- [Required Proxmox privileges](docs/privileges.md), with the `pveum`
  commands.
- [Testing on a real node](docs/manual-testing.md), without GARM.

## Tested versions

| Proxmox VE | GARM  | Setup | Status |
| ---------- | ----- | ----- | ------ |
| 9.3        | 0.2.2 | Single node, LVM-thin | Tested end to end: install, 10 jobs in parallel, Docker builds |
| 8.4, 9.x   | 0.2.x | Single node or cluster | Covered by the tests against a fake Proxmox API |

If it works (or not) on another setup, please
[open an issue](https://github.com/Impre-visible/garm-provider-proxmox/issues).

## FAQ and troubleshooting

In the commands below, replace `<ID>` with the VMID of the GARM container.

**The job stays "Queued" and no VM is created.**
Check the webhook first (next question). Then check the labels: GARM only
picks a pool that has *every* label listed in `runs-on`. Use only your own
labels, like `runs-on: proxmox`, not `[self-hosted, proxmox]`. List the
pools and their labels with `pct exec <ID> -- garm-cli pool list`. Last,
`pct exec <ID> -- garm-cli org show <organization>` (or `repo show
<owner/name>`) lists GitHub errors under *Events*: `403 Resource not
accessible` means the token lacks *Read and write*. Edit its permissions
in GitHub: the token stays the same, nothing to reinstall.

**The webhook shows a red mark in GitHub.**
Open the webhook, then **Recent Deliveries**, to see the error. A timeout
or a 502 means the tunnel or proxy does not reach
`http://<container address>:9997`. A 401 means the secret does not match:
run the install again to print it. GARM logs:
`pct exec <ID> -- journalctl -u garm -n 50`.

**A VM starts, but the runner never shows up in GitHub.**
The VM must reach the GARM container on port 9997, and the internet. Check
the DHCP, the bridge and the VLAN of the runners. A VM with an IPv6 address
but no IPv4 often means a full DHCP range: see
[docs/runners.md](docs/runners.md#network). GARM deletes a runner that
is not ready after 20 minutes. `pct exec <ID> -- garm-cli runner show <name>`
shows the messages that the VM sent while it started.

**The VM is not created, or the runner is in the `error` state.**
`pct exec <ID> -- garm-cli runner show <name>` shows the reason in
*Provider Fault*. Common ones: not enough free memory on the node, a full
storage, or no free VMID left in the range. Free some space, or lower the
number of runners:
`pct exec <ID> -- garm-cli pool update <pool ID> --max-runners 2`.

**It stopped working after I changed something in Proxmox.**
For example a new certificate, a deleted API token, or a template removed
by hand. Run the install command again: it checks everything and repairs
what is missing, without touching what still works.

## Contributing

Bug reports, tests on other setups and pull requests are welcome. Read
[CONTRIBUTING.md](CONTRIBUTING.md) first: it explains how to build, test
and release.

## License

Apache-2.0. See [LICENSE](LICENSE).
