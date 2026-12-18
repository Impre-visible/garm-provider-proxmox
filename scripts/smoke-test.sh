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
# It builds the provider from source, runs "garm-provider-proxmox init" (which
# asks its questions and creates the pool, roles, user, token, storage and
# template), runs init a second time to check that it changes nothing, then
# runs every provider command the way GARM does and checks the result in
# Proxmox. GARM itself is not needed. The configuration and the token secret
# stay in /root/garm-provider-proxmox-test, not in /etc/garm.
#
# Resources: about 600 MB of RAM for a few seconds while compiling, a 2 GB
# VM for about 5 minutes while init builds the template, then test VMs of
# 1 GB each (up to 3 at once, for about a minute). On disk, about 600 MB in
# /root/garm-provider-proxmox-test, plus the template and VM disks.
#
# Remove everything it created with:
#
#   bash /root/garm-provider-proxmox-test/src/scripts/smoke-test.sh cleanup
#
# GPP_REF selects the branch to build (default: the default branch).
# GPP_INIT_ARGS adds flags to init, for example "--vmid-range 7000-7099";
# without a terminal, init runs with --yes and needs at least --vmid-range.

set -euo pipefail

REPO=Impre-visible/garm-provider-proxmox
WORK=/root/garm-provider-proxmox-test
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
confirm() {
	local answer=''
	[[ -t 0 ]] || return 1
	read -rp "$1 [y/N]: " answer
	[[ $answer == [yY]* ]]
}

# JSON helpers (Perl and JSON::PP are part of every Proxmox VE install).
# json_get KEY: stdin is a JSON object; prints its KEY.
json_get() { K=$1 perl -MJSON::PP -0777 -ne 'my $d = eval { decode_json($_) }; print ref $d eq "HASH" ? ($d->{$ENV{K}} // "") : ""'; }
# json_list KEY: stdin is a JSON array; prints KEY of each item.
json_list() { K=$1 perl -MJSON::PP -0777 -ne 'print(($_->{$ENV{K}} // ""), "\n") for @{decode_json($_)}'; }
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
# listed PATH KEY VALUE: whether the API list at PATH has an item with KEY=VALUE.
listed() { grep -qxF "$3" <<<"$(pvesh get "$1" --output-format json | json_list "$2")"; }
iso_exists() { grep -qxF "$ISO_STORAGE:iso/$2" <<<"$(pvesh get "/nodes/$1/storage/$ISO_STORAGE/content" --content iso --output-format json | json_list volid)"; }
# toml_get SECTION KEY: a value of the provider config written by init.
toml_get() {
	awk -v s="[$1]" -v k="$2" '
		/^\[/ { in_s = ($0 == s); next }
		in_s && $1 == k && $2 == "=" { v = substr($0, index($0, "=") + 1); gsub(/^ +| +$|"/, "", v); print v; exit }
	' "$WORK/config.toml"
}
# existed KIND ID: whether ID was there before the first test run.
existed() { grep -qxF "$2" "$WORK/before/$1" 2>/dev/null; }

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
bootstrap() {
	sed "s/garm-test-1/$1/; s/\"image\": \"default\"/\"image\": \"${2:-default}\"/; s/\"flavor\": \"small\"/\"flavor\": \"smoke\"/" \
		"$WORK/src/examples/bootstrap-instance.json" >"$WORK/$1.json"
}

preflight() {
	[[ $EUID -eq 0 ]] || die "run this script as root"
	command -v pveversion >/dev/null || die "this is not a Proxmox VE node"
	if [[ -f $WORK/settings.env ]] && grep -q '^TEMPLATE_VMID=' "$WORK/settings.env"; then
		die "the test of the previous version is still in place: run 'bash $WORK/src/scripts/smoke-test.sh cleanup' first"
	fi
	mkdir -p "$WORK"
	chmod 700 "$WORK"
	if [[ -f $WORK/controller-id ]]; then
		CONTROLLER_ID=$(<"$WORK/controller-id")
	else
		CONTROLLER_ID=$(cat /proc/sys/kernel/random/uuid)
		echo "$CONTROLLER_ID" >"$WORK/controller-id"
	fi
}

# snapshot records what exists before the first run, so that cleanup only
# removes what the test created.
snapshot() {
	[[ -d $WORK/before ]] && return
	mkdir -p "$WORK/before"
	pvesh get /pools --output-format json | json_list poolid >"$WORK/before/pools"
	pvesh get /access/roles --output-format json | json_list roleid >"$WORK/before/roles"
	pvesh get /access/users --output-format json | json_list userid >"$WORK/before/users"
	pvesh get /storage --output-format json | json_list storage >"$WORK/before/storages"
	guests | cut -d'|' -f1 >"$WORK/before/guests"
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

# run_init [FLAGS...]: runs init with the test file paths.
run_init() {
	local args=(--config "$WORK/config.toml" --token-secret-file "$WORK/token-secret"
		--ca-cert-out "$WORK/pve-root-ca.pem" --provider-executable "$WORK/garm-provider-proxmox")
	# shellcheck disable=SC2206 # GPP_INIT_ARGS holds several flags on purpose.
	args+=(${GPP_INIT_ARGS:-} "$@")
	[[ -t 0 ]] || args+=(--yes)
	"$WORK/garm-provider-proxmox" init "${args[@]}"
}

test_init() {
	step "garm-provider-proxmox init"
	info "init asks its questions below; Enter keeps the default in brackets."
	if ! run_init; then
		die "init failed (see the message above). Remove what it created with: bash $WORK/src/scripts/smoke-test.sh cleanup"
	fi
	pass "init finished"

	TEMPLATE=$(toml_get vm template)
	VMID_MIN=$(toml_get vm vmid_min)
	VMID_MAX=$(toml_get vm vmid_max)
	POOL=$(toml_get vm pool)
	ISO_STORAGE=$(toml_get cloud_init storage)
	# The name and the template flag are read from the VM config: in
	# /cluster/resources they change about 10 seconds later.
	local config vmid node tags count=0
	while IFS='|' read -r vmid _ node _ _ _ tags; do
		[[ ";$tags;" == *";garm-template;"* ]] || continue
		config=$(vm_config "$node" "$vmid")
		[[ $(json_get name <<<"$config") == "$TEMPLATE" ]] || continue
		count=$((count + 1))
		if [[ $(json_get template <<<"$config") == 1 ]]; then pass "template $TEMPLATE (VMID $vmid) on $node"; else fail "VM $vmid ($TEMPLATE) is not a template"; fi
		if ((vmid >= VMID_MIN && vmid <= VMID_MAX)); then pass "template VMID in the range $VMID_MIN-$VMID_MAX"; else fail "template VMID $vmid outside the range"; fi
		if [[ $config != *'"ide2"'* ]]; then pass "setup ISO detached"; else fail "the setup ISO is still attached"; fi
	done < <(guests)
	((count > 0)) || fail "no template named $TEMPLATE"
	if [[ $(stat -c %a "$WORK/token-secret") == 600 ]]; then pass "token secret file is private (600)"; else fail "token secret file mode $(stat -c %a "$WORK/token-secret")"; fi
	if ! grep -qF "$(<"$WORK/token-secret")" "$WORK/config.toml"; then pass "the config file holds no secret"; else fail "the config file holds the token secret"; fi
	if grep -q '^garm-init-' <<<"$(pvesh get /access/users/root@pam/token --output-format json | json_list tokenid)"; then
		fail "a temporary root token of init is left"
	else
		pass "the temporary root token of init is gone"
	fi

	step "garm-provider-proxmox init, second run"
	local secret before out
	secret=$(sha256sum "$WORK/token-secret")
	before=$(guests | cut -d'|' -f1 | sort)
	if out=$(run_init --yes 2>&1); then pass "second run succeeded"; else fail "second run failed: $out"; fi
	if [[ $out != *created* && $out != *granted* && $out != *updated* ]]; then pass "nothing was created or changed"; else fail "the second run changed something: $(grep -E 'created|granted|updated' <<<"$out" | tr -s ' ')"; fi
	if [[ $(sha256sum "$WORK/token-secret") == "$secret" ]]; then pass "the token was kept"; else fail "the token was replaced"; fi
	if [[ $(guests | cut -d'|' -f1 | sort) == "$before" ]]; then pass "no VM was added or removed"; else fail "the VM list changed"; fi

	# Small VMs and verbose logs for the test. init keeps both when it runs
	# again, so the flavor is only added once.
	sed -i 's/^log_level = .*/log_level = "debug"/' "$WORK/config.toml"
	grep -qxF '[flavors.smoke]' "$WORK/config.toml" || cat >>"$WORK/config.toml" <<EOF

# Added by the smoke test: small VMs, up to 3 run at once.
[flavors.smoke]
cores = 1
memory_mb = 1024
disk_gb = 10
EOF
	: >"$WORK/provider.log"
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
	[[ -d $WORK/before ]] || die "nothing to clean up in $WORK"
	local pool=garm-runners user=garm@pve storage=garm-cloudinit
	if [[ -f $WORK/config.toml ]]; then
		pool=$(toml_get vm pool)
		user=$(toml_get proxmox token_id)
		user=${user%%!*}
		storage=$(toml_get cloud_init storage)
		if [[ -x $WORK/garm-provider-proxmox ]]; then
			provider RemoveAllInstances
			if [[ $RC -eq 0 ]]; then pass "runner VMs removed"; else warn "RemoveAllInstances failed (exit $RC), see $WORK/provider.log"; fi
		fi
	fi
	local vmid name node tags
	while IFS='|' read -r vmid name node _ _ _ tags; do
		[[ ";$tags;" == *";garm-template;"* ]] || continue
		existed guests "$vmid" && continue
		if [[ $(vm_status "$node" "$vmid") == running ]]; then
			pvesh create "/nodes/$node/qemu/$vmid/status/stop" >/dev/null 2>&1 || true
		fi
		if pvesh delete "/nodes/$node/qemu/$vmid" --purge 1 >/dev/null 2>&1; then
			pass "template $name (VMID $vmid) removed"
		else
			warn "could not remove VM $vmid ($name)"
		fi
	done < <(guests)
	if ! existed users "$user" && listed /access/users userid "$user"; then
		pveum user delete "$user" && pass "user $user, its token and its permissions removed"
	fi
	local role
	for role in "${ROLES[@]}"; do
		if ! existed roles "$role" && listed /access/roles roleid "$role"; then
			pveum role delete "$role" && pass "role $role removed"
		fi
	done
	if ! existed storages "$storage" && listed /storage storage "$storage"; then
		local path
		path=$(pvesh get "/storage/$storage" --output-format json | json_get path || true)
		pvesm remove "$storage" && pass "storage $storage removed"
		if [[ $path == /var/lib/vz/garm-* && -d $path ]]; then rm -rf "$path" && pass "$path removed"; fi
	fi
	if ! existed pools "$pool" && listed /pools poolid "$pool"; then
		if pveum pool delete "$pool" 2>/dev/null; then pass "pool $pool removed"; else warn "pool $pool is not empty, left in place"; fi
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
	snapshot
	build
	test_init
	test_lifecycle || true
	test_parallel
	test_errors

	step "Result"
	if ((FAILS == 0)); then
		printf '    %sAll checks passed.%s\n' "$G" "$N"
	else
		printf '    %s%d check(s) failed.%s Provider logs (no secrets): %s\n' "$R" "$FAILS" "$N" "$WORK/provider.log"
	fi
	if confirm "Remove the template, user, roles, storage and files created by the test now?"; then
		cleanup
	else
		info "Remove them later with: bash $WORK/src/scripts/smoke-test.sh cleanup"
	fi
	((FAILS == 0))
}

main "$@"
