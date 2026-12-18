# Testing the provider on a real Proxmox VE node

The unit tests run against a fake Proxmox API and never need a real server.
This guide is for checking a change on a real node, without GARM: you run the
provider by hand, the way GARM would, and watch what happens in Proxmox.

GARM runs the provider with a few environment variables (`GARM_COMMAND`,
`GARM_CONTROLLER_ID`, `GARM_POOL_ID`, `GARM_INSTANCE_ID`,
`GARM_PROVIDER_CONFIG_FILE`, `GARM_INTERFACE_VERSION`). For `CreateInstance`
it also writes a JSON description of the runner on stdin. The provider
answers with JSON on stdout and writes its logs on stderr.

Without GARM, the runner cannot register with GitHub: the example payload
points at a closed local port. Everything else (clone, tags, cloud-init,
start, stop, delete) runs for real.

## The quick way: one command

`scripts/smoke-test.sh` does everything below for you and checks each
result. Run it in the shell of a Proxmox VE node, as root:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/scripts/smoke-test.sh)"
```

It builds the provider from source and runs
[`garm-provider-proxmox init`](init.md), which asks its questions (VMID
range, storage, bridge, ...) and builds the template. It then runs init a
second time to check that nothing changes, runs every provider command the
way GARM does, and prints PASS or FAIL for each check. It pauses after the
first runner VM is created so you can watch cloud-init in its console.

It needs about 600 MB of RAM for a few seconds while compiling, a 2 GB VM
for about 5 minutes while init builds the template, then test VMs of 1 GB
each, up to 3 at once. The configuration and the token secret stay in
`/root/garm-provider-proxmox-test`, not in `/etc/garm`. This command removes
everything the test created (VMs, template, token, user, roles, storage,
pool and files) and leaves what existed before:

```bash
bash /root/garm-provider-proxmox-test/src/scripts/smoke-test.sh cleanup
```

Without a terminal, pass init flags in `GPP_INIT_ARGS`, at least the range:
`GPP_INIT_ARGS="--vmid-range 7000-7099"`.

The rest of this page does the same thing by hand, without init.

## 1. Choose your values

Run the commands of steps 2 to 5 in the shell of a Proxmox node, as root.
Set these variables first, with values that fit your setup. Pick a template
VMID and a runner VMID range that no other guest uses.

```bash
NODE=pve1                 # node that runs the runners
TEMPLATE_VMID=7099        # VMID of the template created below
VMID_MIN=7000             # runner VMIDs: VMID_MIN to VMID_MAX
VMID_MAX=7098
DISK_STORAGE=local-lvm    # storage of the template disk (and linked clones)
ISO_STORAGE=local         # storage with the "ISO image" content type
BRIDGE=vmbr0              # bridge with DHCP
POOL=garm-runners
```

## 2. Create a template

This builds a minimal Debian 13 template from the official cloud image. The
CPU type `x86-64-v2-AES` runs on any 64-bit CPU from 2010 on, even without
AVX.

```bash
wget -O /var/tmp/debian-13-genericcloud-amd64.qcow2 \
  https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
qm create "$TEMPLATE_VMID" --name garm-debian-13 --ostype l26 \
  --cpu x86-64-v2-AES --cores 2 --memory 2048 \
  --net0 "virtio,bridge=$BRIDGE" --scsihw virtio-scsi-single \
  --serial0 socket --vga serial0
qm set "$TEMPLATE_VMID" --boot order=scsi0 \
  --scsi0 "$DISK_STORAGE:0,import-from=/var/tmp/debian-13-genericcloud-amd64.qcow2,discard=on"
qm template "$TEMPLATE_VMID"
rm /var/tmp/debian-13-genericcloud-amd64.qcow2
```

## 3. Create the pool, the user and the API token

```bash
pveum pool add "$POOL" --comment "GARM Proxmox Provider runners"
pveum role add GarmProvider --privs "VM.Allocate,VM.Audit,VM.Config.CDROM,VM.Config.CPU,VM.Config.Cloudinit,VM.Config.Disk,VM.Config.Memory,VM.Config.Network,VM.Config.Options,VM.PowerMgmt,VM.GuestAgent.Audit"
pveum role add GarmDiskStorage --privs "Datastore.AllocateSpace,Datastore.Audit"
pveum role add GarmCloudInitStorage --privs "Datastore.Allocate,Datastore.AllocateTemplate,Datastore.Audit"
pveum user add garm@pve --comment "GARM Proxmox Provider"
pveum acl modify "/pool/$POOL" --users garm@pve --roles GarmProvider
pveum acl modify "/vms/$TEMPLATE_VMID" --users garm@pve --roles PVETemplateUser
pveum acl modify "/storage/$DISK_STORAGE" --users garm@pve --roles GarmDiskStorage
pveum acl modify "/storage/$ISO_STORAGE" --users garm@pve --roles GarmCloudInitStorage
pveum acl modify "/sdn/zones/localnetwork/$BRIDGE" --users garm@pve --roles PVESDNUser

mkdir -p /root/gpp-test
(umask 077; pveum user token add garm@pve provider --privsep 0 --output-format json \
  | perl -MJSON::PP -0ne 'print decode_json($_)->{value}' > /root/gpp-test/token-secret)
```

On Proxmox VE 8, replace `VM.GuestAgent.Audit` with `VM.Monitor`.
[privileges.md](privileges.md) explains each privilege.

## 4. Build the provider and write its configuration

Build on any Linux or macOS machine with Go 1.21 or later (Go downloads the
1.26 toolchain the project needs), then copy the binary to the node:

```bash
git clone https://github.com/Impre-visible/garm-provider-proxmox.git
cd garm-provider-proxmox
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o garm-provider-proxmox .
scp garm-provider-proxmox examples/bootstrap-instance.json root@pve1:/root/gpp-test/
```

With Docker instead of Go:

```bash
docker run --rm -v "$PWD":/src -w /src -e CGO_ENABLED=0 golang:1.26 go build -o garm-provider-proxmox .
```

Back on the node, write the configuration:

```bash
cat > /root/gpp-test/config.toml <<EOF
log_level = "debug"

[proxmox]
api_url = "https://localhost:8006"
token_id = "garm@pve!provider"
token_secret_file = "/root/gpp-test/token-secret"
ca_cert_file = "/etc/pve/pve-root-ca.pem"

[vm]
nodes = ["$NODE"]
template = "garm-debian-13"
vmid_min = $VMID_MIN
vmid_max = $VMID_MAX
pool = "$POOL"
bridge = "$BRIDGE"

[cloud_init]
method = "iso"
storage = "$ISO_STORAGE"

[flavors.small]
cores = 1
memory_mb = 1024
disk_gb = 10
EOF
```

If you replaced the certificate of the node web interface (for example
with ACME), set `api_url` to the name in that certificate and remove the
`ca_cert_file` line.

## 5. Run the commands

```bash
cd /root/gpp-test
export GARM_PROVIDER_CONFIG_FILE=/root/gpp-test/config.toml
export GARM_CONTROLLER_ID=$(cat /proc/sys/kernel/random/uuid)
export GARM_POOL_ID=00000000-0000-0000-0000-000000000000   # same as pool_id in the JSON
export GARM_INTERFACE_VERSION=v0.1.1

GARM_COMMAND=CreateInstance ./garm-provider-proxmox < bootstrap-instance.json; echo " exit=$?"
```

Expected: a JSON object with `"status":"running"` and exit code 0. In the
Proxmox web interface you should see:

- a VM named `garm-test-1` in the `garm-runners` pool, with a VMID in your
  range;
- the tags `garm`, `garm-ctrl-<controller ID>` and
  `garm-pool-00000000-0000-0000-0000-000000000000`;
- a CD drive with `garm-test-1-cidata.iso`, and that ISO in the ISO storage;
- on the console, cloud-init running, then the runner setup failing to reach
  `127.0.0.1:9`. That failure is expected without GARM.

To log in to the VM, add your SSH public key to `ssh-keys` in
`bootstrap-instance.json` before creating it, then run `ssh runner@<VM IP>`.

Then try the other commands:

```bash
GARM_COMMAND=GetInstance GARM_INSTANCE_ID=garm-test-1 ./garm-provider-proxmox; echo " exit=$?"
GARM_COMMAND=ListInstances ./garm-provider-proxmox; echo " exit=$?"
GARM_COMMAND=StopInstance GARM_INSTANCE_ID=garm-test-1 ./garm-provider-proxmox; echo " exit=$?"
GARM_COMMAND=StartInstance GARM_INSTANCE_ID=garm-test-1 ./garm-provider-proxmox; echo " exit=$?"
GARM_COMMAND=DeleteInstance GARM_INSTANCE_ID=garm-test-1 ./garm-provider-proxmox; echo " exit=$?"
GARM_COMMAND=GetInstance GARM_INSTANCE_ID=garm-test-1 ./garm-provider-proxmox; echo " exit=$?"
```

After `DeleteInstance`, the VM and its ISO are gone, and `GetInstance` exits
with code 30 ("not found" for GARM).

More checks:

- **Parallel creation**: create three runners at once; each gets its own
  VMID.

  ```bash
  for i in 1 2 3; do
    sed "s/garm-test-1/garm-test-p$i/" bootstrap-instance.json \
      | GARM_COMMAND=CreateInstance ./garm-provider-proxmox &
  done; wait
  GARM_COMMAND=RemoveAllInstances ./garm-provider-proxmox; echo " exit=$?"
  ```

  `RemoveAllInstances` deletes every VM of this controller ID, and nothing
  else.

- **Error reporting**: use an image that does not exist. `CreateInstance`
  exits with 0 and returns `"status":"error"` with a `provider_fault`
  (base64) that explains the problem. Nothing is left in Proxmox.

  ```bash
  sed 's/"image": "default"/"image": "does-not-exist"/' bootstrap-instance.json \
    | GARM_COMMAND=CreateInstance ./garm-provider-proxmox \
    | perl -MJSON::PP -MMIME::Base64 -0ne 'print decode_base64(decode_json($_)->{provider_fault}), "\n"'
  ```

- **Interface v0.1.0**: run the same commands with
  `GARM_INTERFACE_VERSION` unset.

## 6. Clean up

```bash
GARM_COMMAND=RemoveAllInstances ./garm-provider-proxmox
qm destroy "$TEMPLATE_VMID"
pveum user delete garm@pve        # also deletes its token and permissions
pveum role delete GarmProvider; pveum role delete GarmDiskStorage; pveum role delete GarmCloudInitStorage
pveum pool delete "$POOL"
rm -r /root/gpp-test
```
