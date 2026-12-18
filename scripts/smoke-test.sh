#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 The garm-provider-proxmox Authors
#
# Smoke test of the GARM Proxmox Provider on a real Proxmox VE node.
#
# Run it in the shell of a Proxmox VE node, as root:
#
#   bash -c "$(curl -fsSL https://raw.githubusercontent.com/Impre-visible/garm-provider-proxmox/HEAD/scripts/smoke-test.sh)"
#
# It builds the provider from source, creates a template, a pool, a user and
# an API token, runs every provider command the way GARM does, and checks the
# result in Proxmox. GARM itself is not needed.
#
# Resources: about 600 MB of RAM for a few seconds while compiling, then test
# VMs of 1 GB each (up to 3 at once, for about a minute). On disk, about
# 600 MB in /root/garm-provider-proxmox-test, plus the template and VM disks.
#
# Remove everything it created with:
#
#   bash /root/garm-provider-proxmox-test/src/scripts/smoke-test.sh cleanup
#
# Settings can be given as environment variables to skip the questions:
# NODE, TEMPLATE_VMID, VMID_MIN, VMID_MAX, DISK_STORAGE, ISO_STORAGE, BRIDGE,
# POOL. GPP_REF selects the branch or tag to build (default: the default
# branch).

# shellcheck disable=SC2153 # NODE and POOL are set by ask().

set -euo pipefail

REPO=Impre-visible/garm-provider-proxmox
WORK=/root/garm-provider-proxmox-test
API_URL=${GPP_API_URL:-https://localhost:8006}
PVE_USER=garm@pve
TOKEN_NAME=smoke-test
TEMPLATE_NAME=garm-debian-13
IMAGE_URL=https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
POOL_ID=00000000-0000-0000-0000-000000000000
ROLES=(GarmProvider GarmDiskStorage GarmCloudInitStorage)

FAILS=0
if [[ -t 1 ]]; then B=$'\e[1m' G=$'\e[32m' R=$'\e[31m' Y=$'\e[33m' N=$'\e[0m'; else B='' G='' R='' Y='' N=''; fi
step() { printf '\n%s==> %s%s\n' "$B" "$*" "$N"; }
info() { printf '    %s\n' "$*"; }
pass() { printf '    %sPASS%s %s\n' "$G" "$N" "$*"; }
fail() { printf '    %sFAIL%s %s\n' "$R" "$N" "$*"; FAILS=$((FAILS + 1)); }
warn() { printf '    %sWARN%s %s\n' "$Y" "$N" "$*"; }
die() { printf '%sError:%s %s\n' "$R" "$N" "$*" >&2; exit 1; }

# ask VAR QUESTION DEFAULT: keeps $VAR if set, else asks (or takes DEFAULT).
ask() {
	local var=$1 question=$2 default=$3 answer=''
	[[ -n ${!var:-} ]] && return
	if [[ -t 0 ]]; then read -rp "$question [$default]: " answer; fi
	printf -v "$var" '%s' "${answer:-$default}"
}
confirm() {
	local answer=''
	[[ -t 0 ]] || return 1
	read -rp "$1 [y/N]: " answer
	[[ $answer == [yY]* ]]
}

# JSON helpers (Perl and JSON::PP are part of every Proxmox VE install).
# json_has KEY VALUE: stdin is a JSON array; succeeds if an item has KEY=VALUE.
json_has() { K=$1 V=$2 perl -MJSON::PP -0777 -ne 'exit !(grep { ($_->{$ENV{K}} // "") eq $ENV{V} } @{decode_json($_)})'; }
# json_get KEY: stdin is a JSON object; prints its KEY.
json_get() { K=$1 perl -MJSON::PP -0777 -ne 'my $d = eval { decode_json($_) }; print ref $d eq "HASH" ? ($d->{$ENV{K}} // "") : ""'; }
# guests: one line per guest: vmid|name|node|status|template|pool|tags.
guests() {
	pvesh get /cluster/resources --type vm --output-format json |
		perl -MJSON::PP -0777 -ne 'print join("|", map { $_ // "" } @$_{qw(vmid name node status template pool tags)}), "\n" for @{decode_json($_)}'
}
# test_guests: the guests tagged with the controller ID of this test.
test_guests() { guests | awk -F'|' -v c="garm-ctrl-$CONTROLLER_ID" 'index($7, c)'; }
# find_vm NAME: the guest line of the test VM named NAME. The name is read
# from the VM config: /cluster/resources only shows the name of a new VM
# after pvestatd's next update, about 10 seconds later.
find_vm() {
	local line vmid node
	while IFS= read -r line; do
		IFS='|' read -r vmid _ node _ <<<"$line"
		if [[ $(vm_config "$node" "$vmid" | json_get name) == "$1" ]]; then
			echo "$line"
			return
		fi
	done < <(test_guests)
}
guest_by_vmid() { guests | awk -F'|' -v id="$1" '$1 == id'; }
vm_status() { pvesh get "/nodes/$1/qemu/$2/status/current" --output-format json | json_get status; }
vm_config() { pvesh get "/nodes/$1/qemu/$2/config" --output-format json; }
iso_exists() { pvesh get "/nodes/$1/storage/$ISO_STORAGE/content" --content iso --output-format json | json_has volid "$ISO_STORAGE:iso/$2"; }

created() { grep -qx "$1" "$WORK/created" 2>/dev/null; }
mark_created() { created "$1" || echo "$1" >>"$WORK/created"; }

save_settings() {
	local v
	for v in NODE TEMPLATE_VMID VMID_MIN VMID_MAX DISK_STORAGE ISO_STORAGE BRIDGE POOL CONTROLLER_ID; do
		printf '%s=%q\n' "$v" "${!v}"
	done >"$WORK/settings.env"
}

# provider COMMAND [INSTANCE] [STDIN FILE]: runs the provider like GARM does.
# Sets OUT (stdout) and RC (exit code). Logs go to $WORK/provider.log.
provider() {
	set +e
	OUT=$(GARM_COMMAND=$1 GARM_INSTANCE_ID=${2:-} GARM_POOL_ID=$POOL_ID \
		GARM_CONTROLLER_ID=$CONTROLLER_ID GARM_PROVIDER_CONFIG_FILE=$WORK/config.toml \
		GARM_INTERFACE_VERSION=${IFACE-v0.1.1} "$WORK/garm-provider-proxmox" <"${3:-/dev/null}" 2>>"$WORK/provider.log")
	RC=$?
	set -e
}
fault() { json_get provider_fault <<<"$OUT" | base64 -d 2>/dev/null || true; }
bootstrap() { sed "s/garm-test-1/$1/; s/\"image\": \"default\"/\"image\": \"${2:-default}\"/" "$WORK/src/examples/bootstrap-instance.json" >"$WORK/$1.json"; }

preflight() {
	[[ $EUID -eq 0 ]] || die "run this script as root"
	command -v pveversion >/dev/null || die "this is not a Proxmox VE node"
	PVE_MAJOR=$(pveversion | sed -n 's#^pve-manager/\([0-9]*\)\..*#\1#p')
	[[ $PVE_MAJOR == 8 || $PVE_MAJOR == 9 ]] || die "Proxmox VE 8 or 9 is required (found $(pveversion))"
	mkdir -p "$WORK"
	chmod 700 "$WORK"
	if [[ -f $WORK/settings.env ]]; then
		# shellcheck source=/dev/null
		source "$WORK/settings.env"
	fi
}

settings() {
	step "Settings"
	ask NODE "Node that runs the test VMs" "$(hostname)"
	ask TEMPLATE_VMID "VMID of the test template" 7099
	ask VMID_MIN "First VMID for runners" 7000
	ask VMID_MAX "Last VMID for runners" 7098
	ask DISK_STORAGE "Storage for the template disk and linked clones" local-lvm
	ask ISO_STORAGE "Storage for cloud-init ISOs (content: ISO image)" local
	ask BRIDGE "Bridge with DHCP for the runners" vmbr0
	ask POOL "Proxmox pool for the runners" garm-runners
	CONTROLLER_ID=${CONTROLLER_ID:-$(cat /proc/sys/kernel/random/uuid)}
	for v in TEMPLATE_VMID VMID_MIN VMID_MAX; do
		[[ ${!v} =~ ^[0-9]+$ ]] || die "$v must be a number"
	done
	((VMID_MIN >= 100 && VMID_MIN <= VMID_MAX)) || die "invalid VMID range $VMID_MIN-$VMID_MAX"
	((TEMPLATE_VMID < VMID_MIN || TEMPLATE_VMID > VMID_MAX)) || die "the template VMID must be outside the runner range"
	cat <<EOF
    node=$NODE template=$TEMPLATE_VMID runners=$VMID_MIN-$VMID_MAX
    disk storage=$DISK_STORAGE iso storage=$ISO_STORAGE bridge=$BRIDGE pool=$POOL
EOF
	save_settings
}

checks() {
	step "Safety checks"
	pvesh get /nodes --output-format json | json_has node "$NODE" || die "node $NODE not found"
	pass "node $NODE exists (Proxmox VE $PVE_MAJOR)"
	pvesh get /storage --output-format json | json_has storage "$DISK_STORAGE" || die "storage $DISK_STORAGE not found"
	local content
	content=$(pvesh get "/storage/$ISO_STORAGE" --output-format json | json_get content) ||
		die "storage $ISO_STORAGE not found"
	[[ ,$content, == *,iso,* ]] || die "storage $ISO_STORAGE does not accept ISO images (content: $content)"
	pass "storages $DISK_STORAGE and $ISO_STORAGE are usable"
	if [[ $NODE == "$(hostname)" ]]; then
		ip link show "$BRIDGE" >/dev/null 2>&1 || die "bridge $BRIDGE not found on this node"
		pass "bridge $BRIDGE exists"
	fi

	local busy
	busy=$(guests | awk -F'|' -v a="$VMID_MIN" -v b="$VMID_MAX" -v c="$CONTROLLER_ID" \
		'$1 >= a && $1 <= b && index($7, "garm-ctrl-" c) == 0 { print $1 " (" $2 ")" }') ||
		die "could not list the guests"
	[[ -z $busy ]] || die "these guests use VMIDs of the runner range, choose another range: $busy"
	pass "no other guest in $VMID_MIN-$VMID_MAX"

	local tmpl
	tmpl=$(guest_by_vmid "$TEMPLATE_VMID")
	if [[ -n $tmpl ]]; then
		IFS='|' read -r _ name _ _ is_template _ <<<"$tmpl"
		[[ $name == "$TEMPLATE_NAME" && $is_template == 1 ]] ||
			die "VMID $TEMPLATE_VMID is already used by the guest \"$name\": choose another template VMID"
		pass "template $TEMPLATE_VMID already exists"
	else
		pass "VMID $TEMPLATE_VMID is free for the template"
	fi
}

create_template() {
	step "Template"
	if [[ -n $(guest_by_vmid "$TEMPLATE_VMID") ]]; then
		info "reusing template $TEMPLATE_VMID"
		return
	fi
	local image=$WORK/debian-13-genericcloud-amd64.qcow2
	info "downloading the Debian 13 cloud image"
	wget -q -O "$image" "$IMAGE_URL"
	qm create "$TEMPLATE_VMID" --name "$TEMPLATE_NAME" --ostype l26 --cpu x86-64-v2-AES \
		--cores 2 --memory 2048 --net0 "virtio,bridge=$BRIDGE" --scsihw virtio-scsi-single \
		--serial0 socket --vga serial0 >/dev/null
	mark_created template
	qm set "$TEMPLATE_VMID" --boot order=scsi0 \
		--scsi0 "$DISK_STORAGE:0,import-from=$image,discard=on" >/dev/null
	qm template "$TEMPLATE_VMID" >/dev/null
	rm -f "$image"
	pass "template $TEMPLATE_VMID ($TEMPLATE_NAME) created"
}

create_access() {
	step "Pool, roles, user and API token"
	if ! pvesh get /pools --output-format json | json_has poolid "$POOL"; then
		pveum pool add "$POOL" --comment "GARM Proxmox Provider runners"
		mark_created pool
	fi
	local agent_priv=VM.GuestAgent.Audit
	[[ $PVE_MAJOR == 8 ]] && agent_priv=VM.Monitor
	local -A privs=(
		[GarmProvider]="VM.Allocate,VM.Audit,VM.Config.CDROM,VM.Config.CPU,VM.Config.Cloudinit,VM.Config.Disk,VM.Config.Memory,VM.Config.Network,VM.Config.Options,VM.PowerMgmt,$agent_priv"
		[GarmDiskStorage]="Datastore.AllocateSpace,Datastore.Audit"
		[GarmCloudInitStorage]="Datastore.Allocate,Datastore.AllocateTemplate,Datastore.Audit"
	)
	local role
	for role in "${ROLES[@]}"; do
		if ! pvesh get /access/roles --output-format json | json_has roleid "$role"; then
			pveum role add "$role" --privs "${privs[$role]}"
			mark_created "role:$role"
		elif created "role:$role"; then
			pveum role modify "$role" --privs "${privs[$role]}"
		else
			warn "role $role already exists and is used as is"
		fi
	done
	if ! pvesh get /access/users --output-format json | json_has userid "$PVE_USER"; then
		pveum user add "$PVE_USER" --comment "GARM Proxmox Provider"
		mark_created user
	fi
	pveum acl modify "/pool/$POOL" --users "$PVE_USER" --roles GarmProvider
	pveum acl modify "/vms/$TEMPLATE_VMID" --users "$PVE_USER" --roles PVETemplateUser
	pveum acl modify "/storage/$DISK_STORAGE" --users "$PVE_USER" --roles GarmDiskStorage
	pveum acl modify "/storage/$ISO_STORAGE" --users "$PVE_USER" --roles GarmCloudInitStorage
	pveum acl modify "/sdn/zones/localnetwork/$BRIDGE" --users "$PVE_USER" --roles PVESDNUser
	# The secret is only shown at creation: create a fresh token every run.
	pveum user token remove "$PVE_USER" "$TOKEN_NAME" >/dev/null 2>&1 || true
	(
		umask 077
		pveum user token add "$PVE_USER" "$TOKEN_NAME" --privsep 0 --comment "garm-provider-proxmox smoke test" --output-format json |
			json_get value >"$WORK/token-secret"
	)
	[[ -s $WORK/token-secret ]] || die "could not create the API token"
	pass "user $PVE_USER, token $TOKEN_NAME and permissions ready (secret in $WORK/token-secret)"
}

build() {
	step "Build"
	local ref=${GPP_REF:-HEAD} archive
	if [[ $ref == HEAD ]]; then archive="https://github.com/$REPO/archive/HEAD.tar.gz"; else archive="https://github.com/$REPO/archive/refs/heads/$ref.tar.gz"; fi
	rm -rf "$WORK/src"
	mkdir -p "$WORK/src"
	wget -q -O- "$archive" | tar -xz --strip-components=1 -C "$WORK/src" || die "could not download $archive"
	local go_version arch
	go_version=$(awk '$1 == "go" { print $2 }' "$WORK/src/go.mod")
	arch=$(dpkg --print-architecture)
	if [[ $("$WORK/go/bin/go" env GOVERSION 2>/dev/null) != "go$go_version" ]]; then
		info "downloading Go $go_version"
		rm -rf "$WORK/go"
		wget -q -O- "https://go.dev/dl/go$go_version.linux-$arch.tar.gz" | tar -xz -C "$WORK"
	fi
	info "compiling"
	(
		cd "$WORK/src"
		export CGO_ENABLED=0 GOTOOLCHAIN=local GOPATH=$WORK/gopath GOCACHE=$WORK/gocache
		"$WORK/go/bin/go" mod download
		# -p 2 keeps the compiler under about 600 MB of RAM.
		"$WORK/go/bin/go" build -p 2 -o "$WORK/garm-provider-proxmox" .
	)
	pass "built $("$WORK/garm-provider-proxmox" version) from $ref"
}

write_config() {
	step "Provider configuration"
	local tls='ca_cert_file = "/etc/pve/pve-root-ca.pem"' code
	code=$(curl -s -o /dev/null -w '%{http_code}' --cacert /etc/pve/pve-root-ca.pem "$API_URL/api2/json/version" || true)
	if [[ $code != 401 && $code != 200 ]]; then
		warn "the API certificate is not signed by the Proxmox CA for localhost: TLS verification is off for this test"
		tls='insecure_skip_verify = true'
	fi
	cat >"$WORK/config.toml" <<EOF
log_level = "debug"

[proxmox]
api_url = "$API_URL"
token_id = "$PVE_USER!$TOKEN_NAME"
token_secret_file = "$WORK/token-secret"
$tls

[vm]
nodes = ["$NODE"]
template = "$TEMPLATE_NAME"
vmid_min = $VMID_MIN
vmid_max = $VMID_MAX
pool = "$POOL"
bridge = "$BRIDGE"

[cloud_init]
method = "iso"
storage = "$ISO_STORAGE"

# Small VMs: the test runs up to 3 of them at once.
[flavors.small]
cores = 1
memory_mb = 1024
disk_gb = 10
EOF
	chmod 600 "$WORK/config.toml"
	: >"$WORK/provider.log"
	pass "written to $WORK/config.toml"
}

test_lifecycle() {
	local name=garm-smoke-1 vmid node pool tags
	step "CreateInstance $name"
	bootstrap "$name"
	provider CreateInstance "" "$WORK/$name.json"
	if [[ $RC -ne 0 || $(json_get status <<<"$OUT") != running ]]; then
		fail "CreateInstance (exit $RC): $OUT $(fault)"
		return 1
	fi
	pass "status running"
	IFS='|' read -r vmid _ node _ _ pool tags <<<"$(find_vm "$name")"
	if [[ -z $vmid ]]; then
		fail "no VM named $name with the tag garm-ctrl-$CONTROLLER_ID"
		return 1
	fi
	if ((vmid >= VMID_MIN && vmid <= VMID_MAX)); then pass "VMID $vmid is in the range"; else fail "VMID '$vmid' is not in the range"; fi
	if [[ $pool == "$POOL" ]]; then pass "VM is in pool $POOL"; else fail "VM pool is '$pool'"; fi
	if [[ ";$tags;" == *";garm;"* && $tags == *"garm-ctrl-$CONTROLLER_ID"* && $tags == *"garm-pool-$POOL_ID"* ]]; then
		pass "tags: $tags"
	else
		fail "tags: $tags"
	fi
	if [[ $(vm_config "$node" "$vmid") == *"$ISO_STORAGE:iso/$name-cidata.iso"* ]]; then pass "cloud-init ISO attached"; else fail "cloud-init ISO not attached"; fi
	if [[ $(vm_status "$node" "$vmid") == running ]]; then pass "VM is running"; else fail "VM is not running"; fi

	if [[ -t 0 ]]; then
		info "Open the console of VM $vmid in the web interface to watch cloud-init."
		info "Without GARM, the runner setup ends with an error about 127.0.0.1:9: that is expected."
		read -rp "    Press Enter to continue the test... " _
	fi

	step "GetInstance, ListInstances, StopInstance, StartInstance"
	provider GetInstance "$name"
	if [[ $RC -eq 0 && $(json_get name <<<"$OUT") == "$name" ]]; then pass "GetInstance"; else fail "GetInstance (exit $RC): $OUT"; fi
	provider ListInstances
	if [[ $RC -eq 0 && $OUT == *"\"$name\""* ]]; then pass "ListInstances"; else fail "ListInstances (exit $RC): $OUT"; fi
	provider StopInstance "$name"
	if [[ $RC -eq 0 && $(vm_status "$node" "$vmid") == stopped ]]; then pass "StopInstance"; else fail "StopInstance (exit $RC)"; fi
	provider StartInstance "$name"
	if [[ $RC -eq 0 && $(vm_status "$node" "$vmid") == running ]]; then pass "StartInstance"; else fail "StartInstance (exit $RC)"; fi

	step "DeleteInstance $name"
	provider DeleteInstance "$name"
	if [[ $RC -eq 0 ]]; then pass "DeleteInstance"; else fail "DeleteInstance (exit $RC)"; fi
	if [[ -z $(guest_by_vmid "$vmid") ]]; then pass "VM $vmid is gone"; else fail "VM $vmid still exists"; fi
	if ! iso_exists "$node" "$name-cidata.iso"; then pass "ISO is gone"; else fail "ISO still exists"; fi
	provider GetInstance "$name"
	if [[ $RC -eq 30 ]]; then pass "GetInstance now exits with 30 (not found)"; else fail "GetInstance exit $RC, want 30"; fi
}

test_parallel() {
	step "Three CreateInstance in parallel"
	local i pids=() ids
	for i in 1 2 3; do
		bootstrap "garm-smoke-p$i"
		provider CreateInstance "" "$WORK/garm-smoke-p$i.json" &
		pids+=($!)
	done
	wait "${pids[@]}" || true
	ids=$(for i in 1 2 3; do find_vm "garm-smoke-p$i" | cut -d'|' -f1; done | sort -u | grep -c . || true)
	if [[ $ids -eq 3 ]]; then pass "3 VMs with 3 different VMIDs"; else fail "$ids distinct VMs instead of 3"; fi
	provider RemoveAllInstances
	if [[ $RC -eq 0 && -z $(test_guests) ]]; then
		pass "RemoveAllInstances removed them all"
	else
		fail "RemoveAllInstances (exit $RC)"
	fi
}

test_errors() {
	step "Error reporting"
	bootstrap garm-smoke-err does-not-exist
	provider CreateInstance "" "$WORK/garm-smoke-err.json"
	if [[ $RC -eq 0 && $(json_get status <<<"$OUT") == error ]]; then
		pass "status error, provider_fault: $(fault)"
	else
		fail "CreateInstance with a missing template (exit $RC): $OUT"
	fi
	if [[ -z $(test_guests) ]]; then pass "nothing left in Proxmox"; else fail "a VM was left behind"; fi
	IFACE='' provider ListInstances
	if [[ $RC -eq 0 && $OUT == "[]" ]]; then pass "interface v0.1.0 works"; else fail "interface v0.1.0 (exit $RC): $OUT"; fi
}

cleanup() {
	step "Cleanup"
	[[ -f $WORK/settings.env ]] || die "nothing to clean up in $WORK"
	if [[ -x $WORK/garm-provider-proxmox && -f $WORK/config.toml ]]; then
		provider RemoveAllInstances
		if [[ $RC -eq 0 ]]; then pass "runner VMs removed"; else warn "RemoveAllInstances failed (exit $RC), see $WORK/provider.log"; fi
	fi
	pveum user token remove "$PVE_USER" "$TOKEN_NAME" >/dev/null 2>&1 || true
	if created user; then
		pveum user delete "$PVE_USER" && pass "user $PVE_USER and its permissions removed"
	else
		warn "user $PVE_USER existed before the test: its permissions were left in place"
	fi
	local role
	for role in "${ROLES[@]}"; do
		if created "role:$role"; then pveum role delete "$role" && pass "role $role removed"; fi
	done
	if created template; then
		local tmpl name is_template
		tmpl=$(guest_by_vmid "$TEMPLATE_VMID")
		IFS='|' read -r _ name _ _ is_template _ <<<"$tmpl"
		if [[ $name == "$TEMPLATE_NAME" && $is_template == 1 ]]; then
			qm destroy "$TEMPLATE_VMID" --purge >/dev/null && pass "template $TEMPLATE_VMID removed"
		fi
	fi
	if created pool; then
		if pveum pool delete "$POOL" 2>/dev/null; then pass "pool $POOL removed"; else warn "pool $POOL is not empty, left in place"; fi
	fi
	rm -rf "$WORK"
	pass "$WORK removed"
}

main() {
	preflight
	if [[ ${1:-} == cleanup ]]; then
		cleanup
		return
	fi
	settings
	checks
	confirm "Create the test template, user and VMs with these settings?" || [[ ! -t 0 ]] || die "cancelled"
	create_template
	create_access
	build
	write_config
	test_lifecycle || true
	test_parallel
	test_errors

	step "Result"
	if ((FAILS == 0)); then
		printf '    %sAll checks passed.%s\n' "$G" "$N"
	else
		printf '    %s%d check(s) failed.%s Provider logs (no secrets): %s\n' "$R" "$FAILS" "$N" "$WORK/provider.log"
	fi
	if confirm "Remove the test template, user, roles and files now?"; then
		cleanup
	else
		info "Remove them later with: bash $WORK/src/scripts/smoke-test.sh cleanup"
	fi
	((FAILS == 0))
}

main "$@"
