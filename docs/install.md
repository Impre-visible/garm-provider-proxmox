# Installing GARM and the provider with one command

`install.sh` sets up everything on a Proxmox VE node: the runner template,
a small Debian container that runs GARM, and the connection to GitHub. At
the end, it prints the 3 things to do on GitHub's side. If you already run
GARM, see the [manual install](manual-install.md) instead.

```text
GitHub ──webhook──> your tunnel or reverse proxy ──> GARM (container) ──> garm-provider-proxmox ──> Proxmox API ──> runner VMs
```

## Before you start

You need:

- **Proxmox VE 8.4 or later** (8 or 9), and a root shell on a node.
- **A public HTTPS address that reaches your network**, for example
  `https://garm.example.com` through a Cloudflare tunnel or a reverse proxy.
  GitHub sends a message (a *webhook*) there each time a job is queued. Only
  the `/webhooks` path needs to be public.
- **A GitHub token**, or a GitHub App. GARM uses it to register runners.
  - Fine-grained token for a repository: *Repository permissions >
    Administration: Read and write* (Metadata: Read is added by GitHub).
  - Fine-grained token for an organization: *Organization permissions >
    Self-hosted runners: Read and write*.
  - Classic token: the `repo` scope (`public_repo` is enough for public
    repositories), plus `admin:org` for an organization.

  A fine-grained token works for one account or organization only: pick
  the organization as its *Resource owner*. Some organizations must approve
  fine-grained tokens first (organization settings > Personal access tokens
  > Pending requests). Install checks the token with GitHub before it
  changes anything: it asks for a runner registration token, as GARM
  does. That token expires after an hour and is not kept.
- About **1 GB of RAM** for the GARM container, plus the RAM of the
  runners (4 GB each with the default `small` size).

## Run it

In the shell of the node (Datacenter > your node > Shell), as root:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)"
```

The script downloads `garm-provider-proxmox` from the GitHub releases,
checks its checksum, and runs `garm-provider-proxmox install`. It asks:

1. the runner settings, as [`init`](init.md) does: the **VMID range**
   reserved for GARM (for example `7000-7099`), the image, the disk storage,
   the network bridge, the resource pool;
2. the container settings: its VMID (default: the one right after the
   range), disk storage, bridge, VLAN, and address (`dhcp`, or a fixed one
   like `192.168.1.50/24` with its gateway);
3. the **public URL** of GARM, for example `https://garm.example.com`;
4. how GARM signs in to GitHub: a token (`pat`, typed hidden) or a GitHub
   App (`app`: its ID, installation ID and the path of its `.pem` key);
5. the **repository** (`owner/name`) or **organization** that the runners
   serve;
6. the runner labels (default `proxmox`) and the maximum number of runners
   at the same time (default 4).

Then it shows a plan and asks before changing anything. The template build
takes about 5 minutes the first time.

To pass flags, put them after the word `install`:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)" install --vmid-range 16000-16999
```

`GPP_VERSION=2026.12.0 bash -c "$(curl ...)"` installs a given release
instead of the latest one. Versions are dates: year, month, then a counter
that starts at 0 each month.

## After the install

The end of the output looks like this:

```text
1. Make GARM reachable from GitHub. In your tunnel or reverse proxy, send
   https://garm.example.com to http://192.168.1.50:9997
   (only the /webhooks path has to be public).

2. On GitHub, in the repository octo/hello, open Settings > Webhooks > Add webhook:
     Payload URL:   https://garm.example.com/webhooks/<controller ID>
     Content type:  application/json
     Secret:        <webhook secret>
     Events:        "Let me select individual events", then only "Workflow jobs"

3. Use the runners in a workflow:
     runs-on: proxmox
```

For an organization, the webhook goes in the organization settings instead.

When a job with `runs-on: proxmox` is queued, GitHub calls the webhook,
GARM asks the provider for a VM, the VM boots, registers as a runner, runs
the job and is deleted.

Use only your own labels in `runs-on`: GARM picks a pool whose labels
contain every label of the job. A job that asks for `self-hosted` only
matches if `self-hosted` is one of the pool labels.

## What it creates

On Proxmox, everything [`init`](init.md) creates, plus:

| What               | Default                                   |
| ------------------ | ----------------------------------------- |
| Container          | VMID after the runner range, host name `garm`, tag `garm-server`, Debian 13, unprivileged, 2 cores, 1 GB RAM, 8 GB disk, starts with the node |
| Container template | `debian-13-standard` in the `local` storage |

In the container:

| Path                                    | What                                    |
| --------------------------------------- | --------------------------------------- |
| `/usr/local/bin/garm`, `garm-cli`       | GARM, from its GitHub release (checksum checked) |
| `/usr/local/bin/garm-provider-proxmox`  | The provider                            |
| `/etc/garm/config.toml`                 | GARM configuration: port 9997, SQLite database in `/var/lib/garm` |
| `/etc/garm/garm-provider-proxmox.toml`  | Provider configuration, written by init |
| `/etc/garm/proxmox-token-secret`        | Proxmox API token secret (readable by root and the `garm` group) |
| `/etc/garm/admin-password`              | Password of the GARM user `admin` (root only) |
| `/etc/garm/webhook-secrets/`            | One webhook secret per repository or organization (root only) |
| `garm.service`                          | systemd service, runs as the `garm` user |

In GARM: the `admin` user, the GitHub credentials named `github` (and
`github-<owner>` for each other owner), the repository or organization,
and a pool of runners using the provider `proxmox`. In the container, `garm-cli` is already logged in for root.

No secret is written on the Proxmox host, and none is printed except the
webhook secret, which you need for GitHub.

## Managing GARM

From the Proxmox node:

```bash
pct exec <container VMID> -- garm-cli pool list
pct exec <container VMID> -- garm-cli runner list
pct exec <container VMID> -- garm-cli pool update <pool ID> --max-runners 8
pct exec <container VMID> -- journalctl -u garm -f
pct exec <container VMID> -- garm-provider-proxmox version
```

Or open a shell in the container with `pct enter <container VMID>` and run
the same commands without the `pct exec` part.

The web interface is at `http://<container address>:9997/ui/`, user
`admin`. Read the password with:

```bash
pct exec <container VMID> -- cat /etc/garm/admin-password
```

GARM's API and web interface use plain HTTP: keep them on your local
network, and publish only `/webhooks`.

## Running it again

Run the same command again at any time. It finds the container by its
`garm-server` tag, keeps the settings, the passwords and what GARM already
knows, and updates the programs. GARM restarts only if something changed.
Use it to:

- update the provider (the latest release) or GARM (`--garm-version`);
- serve another repository or organization (`--repo` or `--org`): it is
  added next to the first one, with its own pool and webhook secret;
- rebuild the runner template with newer packages (`--rebuild-template`).

### Another account or organization

A fine-grained token only works for its owner. When the new repository or
organization belongs to another owner, install asks for a token for it and
saves it in GARM as the credentials `github-<owner>`. To reuse a token that
works for both, such as a classic token, answer with the name of the
existing credentials, or pass `--github-credentials github`:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/install.sh)" install --org my-org
```

### Added in the GARM web interface

A repository or organization added in the web interface has no runner
pool. Run install with `--repo` or `--org` to give it one. Install also
makes it use the right credentials and gives it a new webhook secret,
because it cannot read the one typed in the web interface: edit the webhook
in GitHub with the secret that install prints.

## Without questions

With `--yes`, install uses the flags and defaults and asks nothing. The
GitHub token then comes from a file or from the environment, never from a
flag:

```bash
GPP_GITHUB_TOKEN=github_pat_... garm-provider-proxmox install --yes \
  --vmid-range 7000-7099 --public-url https://garm.example.com --repo octo/hello
```

`garm-provider-proxmox install --help` lists every flag.

## Removing everything

Stop the runners first (in GARM, set the pools to 0 runners and wait), then
remove the container and the webhook in GitHub:

```bash
pct stop <container VMID> && pct destroy <container VMID>
```

Then remove what init created: see [Removing everything](init.md#removing-everything)
in the init page.
