# Proxmox privileges

The GARM Proxmox Provider talks to the Proxmox VE API with an API token. This
page lists the privileges that token needs, where to grant them, and why.
Grant nothing else: the provider never needs `root@pam`.

[`garm-provider-proxmox init`](init.md) creates all of this for you. This
page is for checking what it did, or for doing it by hand. init itself needs
an administrator account (`root@pam`, or an API token with the
`Administrator` role on `/`), but only while it runs: on a node it uses a
temporary root token that it deletes at the end, and the provider never
receives it.

The examples use:

| Thing                                  | Example value  |
| -------------------------------------- | -------------- |
| Proxmox user that owns the token       | `garm@pve`     |
| Resource pool for the runner VMs       | `garm-runners` |
| Template VMID                          | `7099`         |
| Storage of the template disks          | `local-lvm`    |
| Storage that receives cloud-init files | `garm-cloudinit` |
| Bridge of the runner network card      | `vmbr0`        |

Replace them with your own values.

## Commands

Run these in the shell of any Proxmox node, as root.

```bash
# Pool that holds the runner VMs.
pveum pool add garm-runners --comment "GARM Proxmox Provider runners"

# Small directory storage for the runner cloud-init ISOs.
mkdir -p /var/lib/vz/garm-cloudinit
pvesm add dir garm-cloudinit --path /var/lib/vz/garm-cloudinit --content iso,import

# Roles.
pveum role add GarmProvider --privs "VM.Allocate,VM.Audit,VM.Config.CDROM,VM.Config.CPU,VM.Config.Cloudinit,VM.Config.Disk,VM.Config.Memory,VM.Config.Network,VM.Config.Options,VM.PowerMgmt,VM.GuestAgent.Audit"
pveum role add GarmDiskStorage --privs "Datastore.AllocateSpace,Datastore.Audit"
pveum role add GarmCloudInitStorage --privs "Datastore.Allocate,Datastore.AllocateTemplate,Datastore.Audit"

# User and API token. The user has no password, so it cannot log in.
pveum user add garm@pve --comment "GARM Proxmox Provider"
pveum user token add garm@pve provider --privsep 0 --comment "garm-provider-proxmox"

# Permissions.
pveum acl modify /pool/garm-runners --users garm@pve --roles GarmProvider
pveum acl modify /vms/7099 --users garm@pve --roles PVETemplateUser
pveum acl modify /storage/local-lvm --users garm@pve --roles GarmDiskStorage
pveum acl modify /storage/garm-cloudinit --users garm@pve --roles GarmCloudInitStorage
pveum acl modify /sdn/zones/localnetwork/vmbr0 --users garm@pve --roles PVESDNUser
```

`pveum user token add` prints the token secret once. Store it in the file
named by `token_secret_file` in the provider config.

On **Proxmox VE 8**, replace `VM.GuestAgent.Audit` with `VM.Monitor` in the
`GarmProvider` role. Proxmox VE 9 replaced `VM.Monitor` with the
`VM.GuestAgent.*` privileges.

## Why each privilege is needed

### On the runner pool (`/pool/garm-runners`, role `GarmProvider`)

Permissions on a pool apply to every VM in it. The provider adds each runner
VM to the pool when it clones it, so it only gets power over its own VMs.

| Privilege             | Used for                                                      |
| --------------------- | ------------------------------------------------------------- |
| `VM.Allocate`         | Create the clone in the pool, and delete runner VMs.          |
| `VM.Audit`            | See runner VMs and read their configuration and status.       |
| `VM.Config.CDROM`     | Attach the cloud-init ISO, remove the template cloud-init drive. |
| `VM.Config.Cloudinit` | Remove or add a cloud-init drive, set `cicustom` (snippets).  |
| `VM.Config.CPU`       | Set the number of cores of a flavor.                          |
| `VM.Config.Memory`    | Set the memory of a flavor.                                   |
| `VM.Config.Disk`      | Grow the boot disk to the flavor size.                        |
| `VM.Config.Network`   | Set the bridge and VLAN of `net0`.                            |
| `VM.Config.Options`   | Set the tags that identify runner VMs.                        |
| `VM.PowerMgmt`        | Start and stop runner VMs.                                    |
| `VM.GuestAgent.Audit` | Read the IP addresses of a runner from the guest agent (optional). |

### On the template (`/vms/<template VMID>`, built-in role `PVETemplateUser`)

`PVETemplateUser` holds `VM.Audit` and `VM.Clone`: the provider can see and
clone the template, but not change or delete it. Grant it on every template
that a GARM pool uses. You can grant it on a second pool that holds only
templates instead.

### On the template storage (`/storage/local-lvm`, role `GarmDiskStorage`)

| Privilege                 | Used for                                       |
| ------------------------- | ---------------------------------------------- |
| `Datastore.AllocateSpace` | Create the clone disks and grow the boot disk. |
| `Datastore.Audit`         | Read the storage.                              |

With `clone_mode = "full"` and `vm.storage` set, grant this role on
`vm.storage` too.

### On the cloud-init storage (`/storage/garm-cloudinit`, role `GarmCloudInitStorage`)

| Privilege                    | Used for                                          |
| ---------------------------- | ------------------------------------------------- |
| `Datastore.AllocateTemplate` | Upload the cloud-init ISO of each runner.         |
| `Datastore.Allocate`         | Delete that ISO when the runner is deleted.       |
| `Datastore.Audit`            | Attach an ISO of this storage to a VM.            |

Proxmox only lets a user delete an ISO with `Datastore.Allocate`, which also
allows changing the settings of that storage. This is why init adds a small
directory storage used only for runner ISOs, `garm-cloudinit`, instead of
granting this role on `local`. You can use `local` (or any storage with the
"ISO image" content type) if you accept that.

With the snippet method, the provider writes files over SSH, so it does not
need `Datastore.AllocateTemplate` or `Datastore.Allocate`. It needs
`Datastore.AllocateSpace` and `Datastore.Audit` on the snippets storage
(role `GarmDiskStorage`).

### On the bridge (`/sdn/zones/localnetwork/vmbr0`, built-in role `PVESDNUser`)

Proxmox VE 8 and later check `SDN.Use` on the bridge of every network card a
user creates or clones. Grant it on the bridge of the template and on the
bridge set in `vm.bridge`. For an SDN VNet, use
`/sdn/zones/<zone>/<vnet>` instead: init finds the zone of the VNet and does
it for you.

### Optional: node statistics (`/nodes`, `Sys.Audit`)

In a cluster, the provider places a new runner on the online node with the
most free memory. Proxmox only shows node memory to users with `Sys.Audit`.
Without it, the provider picks a random allowed node.

```bash
pveum role add GarmNodeAudit --privs "Sys.Audit"
pveum acl modify /nodes --users garm@pve --roles GarmNodeAudit
```

## Tag policy

The provider identifies its VMs by tags such as `garm-ctrl-<GARM controller
ID>` and `garm-pool-<GARM pool ID>`. Keep the datacenter option "User Tag
Access" (`user-tag-access`) at its default, `free`. With any other value,
Proxmox refuses new tags unless the token has `Sys.Modify` on `/`.
