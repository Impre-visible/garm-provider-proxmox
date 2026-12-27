# Configuration reference

The GARM Proxmox Provider reads a TOML file. GARM passes its path to the
provider (`config_file` in the GARM `[provider.external]` section).
`garm-provider-proxmox init` writes it for you, at
`/etc/garm/garm-provider-proxmox.toml` by default. A commented example is in
[examples/garm-provider-proxmox.toml](../examples/garm-provider-proxmox.toml).

The provider refuses unknown keys, so a typo is reported instead of being
ignored. Keep the file readable only by the user that runs GARM.

## Top level

| Key         | Default  | Description |
| ----------- | -------- | ----------- |
| `log_level` | `"info"` | `debug`, `info`, `warn` or `error`. Logs go to stderr, never to stdout (GARM reads stdout). |
| `log_file`  | none     | Also append logs to this file. GARM does not keep the stderr of successful calls, so this helps when debugging. |

## `[proxmox]`: the API connection

| Key                       | Default  | Description |
| ------------------------- | -------- | ----------- |
| `api_url`                 | required | URL of the Proxmox VE API, for example `https://pve1.example.lan:8006`. In a cluster, any node works. The `/api2/json` suffix is optional. |
| `token_id`                | required | API token ID, `user@realm!tokenname`, for example `garm@pve!provider`. |
| `token_secret_file`       | none     | File that holds only the token secret. Use this or `token_secret`. |
| `token_secret`            | none     | The token secret itself. Prefer `token_secret_file`. |
| `ca_cert_file`            | none     | PEM file of the CA that signed the API certificate, for example a copy of `/etc/pve/pve-root-ca.pem`. |
| `tls_fingerprint`         | none     | SHA-256 fingerprint of the API certificate, as shown in *node > System > Certificates* (hex, colons optional). The certificate is then accepted whoever signed it. Run init again after the certificate changes. |
| `insecure_skip_verify`    | `false`  | Do not check the API certificate at all. Last resort. |
| `request_timeout_seconds` | `60`     | Timeout of one API request. |

`ca_cert_file`, `tls_fingerprint` and `insecure_skip_verify` are mutually
exclusive. With none of them, the certificate must be signed by a CA the
system trusts (for example one from Let's Encrypt).

## `[vm]`: the runner VMs

| Key                | Default        | Description |
| ------------------ | -------------- | ----------- |
| `vmid_min`         | required       | First VMID the provider may use. |
| `vmid_max`         | required       | Last VMID the provider may use. The provider never creates, changes or deletes a VM outside `vmid_min`-`vmid_max`. |
| `template`         | none           | Template (name or VMID) used when a GARM pool has the image `default`. |
| `nodes`            | all online nodes | Nodes that may run runners. In a cluster, a new runner goes to the allowed node with the most free memory. |
| `pool`             | none           | Proxmox resource pool that runner VMs are added to. It must exist. |
| `clone_mode`       | `"linked"`     | `linked`: fast and small, the clone stays on the template storage. `full`: a full copy, on `storage` when set. LVM (not LVM-thin) cannot hold linked clones: init writes `full` for it, and the provider makes a full copy when Proxmox refuses a linked clone. |
| `storage`          | none           | Target storage of full clones. |
| `bridge`           | none           | Bridge of the runner network card (`net0`). Empty keeps the template network settings. |
| `vlan`             | `0`            | VLAN tag of `net0`. `0` means no tag. |
| `cross_node_clone` | `false`        | Clone a template to another node. Only works when the template disks are on shared storage. Without it, the provider looks for a template with the same name on each node. |
| `random_mac`       | `false`        | Keep the random MAC address that Proxmox gives each clone. By default, `net0` gets a MAC address derived from the VMID, so that runners reuse their DHCP leases instead of filling the DHCP range: see [The runner VMs](runners.md#network). |

## `[cloud_init]`: how the runner setup reaches the VM

Each runner VM receives a cloud-init configuration that downloads the
GitHub Actions runner, registers it with GitHub through GARM, and starts it.

| Key            | Default                 | Description |
| -------------- | ----------------------- | ----------- |
| `method`       | `"iso"`                 | `iso`: the provider builds a small NoCloud ISO and uploads it through the API. `snippet`: it writes snippet files over SSH and attaches them with `cicustom`. |
| `storage`      | `"local"`               | Storage that receives the ISO (content type "ISO image") or the snippet (content type "Snippets"). init creates `garm-cloudinit` for this. |
| `snippets_dir` | `"/var/lib/vz/snippets"` | Snippet method only: the snippets directory of `storage` on the nodes. |

The Proxmox API cannot upload snippets, hence the SSH connection of the
snippet method. Its settings go in `[cloud_init.ssh]`:

| Key                | Default  | Description |
| ------------------ | -------- | ----------- |
| `user`             | `"root"` | SSH user on the nodes. |
| `port`             | `22`     | SSH port. |
| `private_key_file` | required | Private key used to log in. |
| `known_hosts_file` | required | `known_hosts` file used to check the node host keys. |

`[cloud_init.ssh.hosts]` maps a node name to the address to connect to, for
example `pve1 = "192.0.2.11"`. By default the provider connects to the node
name.

## `[flavors.<name>]`: VM sizes

A GARM pool picks a flavor by name (`garm-cli pool add --flavor small`).
Each value that is 0 or missing keeps the template setting. Disks only grow.

| Key         | Description |
| ----------- | ----------- |
| `cores`     | Number of vCPU cores. |
| `memory_mb` | Memory in MiB. |
| `disk_gb`   | Minimum size of the boot disk in GiB. |

The flavor `default` keeps the template hardware, unless you define
`[flavors.default]`. init writes `small` (2 cores, 4 GB, 20 GB), `medium`
(4, 8 GB, 40 GB) and `large` (8, 16 GB, 80 GB).

## GARM pool settings

| GARM pool field | Meaning for this provider |
| --------------- | ------------------------- |
| `image`         | `default` (the `vm.template` setting), or the name or VMID of another template. |
| `flavor`        | A `[flavors.<name>]` section, or `default`. |
| `extra_specs`   | Optional JSON settings for the VMs of this pool, below. |

`extra_specs` keys:

| Key                 | Description |
| ------------------- | ----------- |
| `cores`, `memory_mb`, `disk_gb` | Override the flavor. |
| `nodes`             | Override `vm.nodes`. |
| `bridge`, `vlan`    | Override `vm.bridge` and `vm.vlan`. |
| `extra_packages`    | Packages cloud-init installs at boot. |
| `disable_updates`   | Skip the package upgrade that cloud-init runs at boot. The template built by init is already up to date, so this makes runners start faster. |
| `enable_boot_debug` | Run the runner install script with `set -x`. |
| `runner_install_template`, `pre_install_scripts`, `extra_context` | The cloud-init options shared by all GARM providers, see [garm-provider-common](https://github.com/cloudbase/garm-provider-common). |

For example:

```bash
garm-cli pool update <pool ID> --extra-specs '{"disable_updates": true, "memory_mb": 2048}'
```
