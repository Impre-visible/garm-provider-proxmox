// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	commonParams "github.com/cloudbase/garm-provider-common/params"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

// The end-to-end tests run this test binary as the provider, the way GARM
// runs garm-provider-proxmox: environment variables in, JSON on stdout.
const runAsProviderEnv = "GARM_PROVIDER_PROXMOX_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runAsProviderEnv) == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

const (
	e2eTokenID      = "garm@pve!provider"
	e2eTokenSecret  = "e2e00000-1111-2222-3333-444444444444"
	e2eControllerID = "3c4e5f60-7a8b-4c9d-8e0f-102132435465"
	e2ePoolID       = "a1b2c3d4-e5f6-4a0b-9c1d-2e3f4a5b6c7d"
	e2eJWT          = "e2e-instance-jwt-must-not-leak"
)

type e2e struct {
	t          *testing.T
	srv        *pvefake.Server
	configFile string
	logFile    string
	version    string // GARM_INTERFACE_VERSION
}

type result struct {
	stdout, stderr string
	code           int
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	srv := pvefake.New(e2eTokenID, e2eTokenSecret, "pve1")
	t.Cleanup(srv.Close)
	srv.AddVM(pvefake.VM{VMID: 9000, Node: "pve1", Template: true, Config: map[string]string{
		"name":  "garm-debian-13",
		"scsi0": "VM-Thin:base-9000-disk-0,size=3G",
		"ide2":  "VM-Thin:vm-9000-cloudinit,media=cdrom",
		"net0":  "virtio=BC:24:11:AA:BB:CC,bridge=vmbr0",
		"boot":  "order=scsi0;net0",
	}})
	srv.AddVM(pvefake.VM{VMID: 1003, Node: "pve1", Status: "running", Config: map[string]string{"name": "nas"}})

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	secretFile := filepath.Join(dir, "token-secret")
	logFile := filepath.Join(dir, "provider.log")
	configFile := filepath.Join(dir, "garm-provider-proxmox.toml")
	config := `log_level = "debug"
log_file = "` + logFile + `"

[proxmox]
api_url = "` + srv.URL + `"
token_id = "` + e2eTokenID + `"
token_secret_file = "` + secretFile + `"
ca_cert_file = "` + caFile + `"

[vm]
nodes = ["pve1"]
template = "garm-debian-13"
vmid_min = 7000
vmid_max = 7099
pool = "garm-runners"
bridge = "vmbr0"

[flavors.small]
cores = 2
memory_mb = 4096
disk_gb = 20
`
	for name, data := range map[string]string{caFile: string(ca), secretFile: e2eTokenSecret + "\n", configFile: config} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &e2e{t: t, srv: srv, configFile: configFile, logFile: logFile}
}

// run executes the provider with the GARM environment of command.
func (e *e2e) run(command, instance string, stdin []byte) result {
	e.t.Helper()
	cmd := exec.Command(os.Args[0])
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GARM_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env,
		runAsProviderEnv+"=1",
		"GARM_COMMAND="+command,
		"GARM_PROVIDER_CONFIG_FILE="+e.configFile,
		"GARM_CONTROLLER_ID="+e2eControllerID,
		"GARM_POOL_ID="+e2ePoolID,
		"GARM_INSTANCE_ID="+instance,
		"GARM_INTERFACE_VERSION="+e.version,
	)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	res := result{stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		res.code = exitErr.ExitCode()
	case err != nil:
		e.t.Fatalf("running the provider: %v", err)
	}
	for _, secret := range []string{e2eTokenSecret, e2eJWT} {
		if strings.Contains(res.stdout+res.stderr, secret) {
			e.t.Fatalf("%s: a secret leaked to stdout or stderr", command)
		}
	}
	return res
}

func (e *e2e) mustInstance(res result) commonParams.ProviderInstance {
	e.t.Helper()
	if res.code != 0 {
		e.t.Fatalf("exit code %d, stderr:\n%s", res.code, res.stderr)
	}
	var inst commonParams.ProviderInstance
	if err := json.Unmarshal([]byte(res.stdout), &inst); err != nil {
		e.t.Fatalf("stdout is not an instance: %v\n%s", err, res.stdout)
	}
	return inst
}

func bootstrapJSON(t *testing.T, name string) []byte {
	t.Helper()
	s := func(v string) *string { return &v }
	data, err := json.Marshal(commonParams.BootstrapInstance{
		Name: name,
		Tools: []commonParams.RunnerApplicationDownload{{
			OS: s("linux"), Architecture: s("x64"), Filename: s("actions-runner-linux-x64-2.330.0.tar.gz"),
			DownloadURL: s("https://github.com/actions/runner/releases/download/v2.330.0/actions-runner-linux-x64-2.330.0.tar.gz"),
		}},
		RepoURL:       "https://github.com/example/repo",
		CallbackURL:   "https://garm.example.lan/api/v1/callbacks",
		MetadataURL:   "https://garm.example.lan/api/v1/metadata",
		InstanceToken: e2eJWT,
		OSType:        commonParams.Linux,
		OSArch:        commonParams.Amd64,
		Flavor:        "small",
		Image:         "default",
		PoolID:        e2ePoolID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestEndToEnd(t *testing.T) {
	for _, version := range []string{"", "v0.1.0", "v0.1.1"} {
		t.Run("interface="+version, func(t *testing.T) {
			e := newE2E(t)
			e.version = version
			const name = "garm-e2e-runner-1"

			inst := e.mustInstance(e.run("CreateInstance", "", bootstrapJSON(t, name)))
			if inst.Status != commonParams.InstanceRunning || inst.ProviderID != name || inst.Name != name || len(inst.ProviderFault) != 0 {
				t.Fatalf("CreateInstance returned %+v", inst)
			}
			vmids := e.srv.VMIDs()
			if len(vmids) != 3 || vmids[1] < 7000 || vmids[1] > 7099 {
				t.Fatalf("VMIDs after create: %v", vmids)
			}

			got := e.mustInstance(e.run("GetInstance", name, nil))
			if got.ProviderID != name || got.Status != commonParams.InstanceRunning {
				t.Fatalf("GetInstance returned %+v", got)
			}

			res := e.run("ListInstances", "", nil)
			var list []commonParams.ProviderInstance
			if err := json.Unmarshal([]byte(res.stdout), &list); err != nil || res.code != 0 || len(list) != 1 || list[0].Name != name {
				t.Fatalf("ListInstances: code %d, %v, %s", res.code, err, res.stdout)
			}

			for _, cmd := range []string{"StopInstance", "StartInstance"} {
				if res := e.run(cmd, name, nil); res.code != 0 || res.stdout != "" {
					t.Fatalf("%s: code %d, stdout %q, stderr:\n%s", cmd, res.code, res.stdout, res.stderr)
				}
			}

			if res := e.run("DeleteInstance", name, nil); res.code != 0 || res.stdout != "" {
				t.Fatalf("DeleteInstance: code %d, stderr:\n%s", res.code, res.stderr)
			}
			if vmids := e.srv.VMIDs(); len(vmids) != 2 {
				t.Fatalf("VMIDs after delete: %v", vmids)
			}
			if vols := e.srv.Volumes(); len(vols) != 0 {
				t.Fatalf("volumes left behind: %v", vols)
			}
			// GARM treats exit code 30 as "not found".
			if res := e.run("GetInstance", name, nil); res.code != 30 || res.stdout != "" {
				t.Fatalf("GetInstance after delete: code %d, stdout %q", res.code, res.stdout)
			}
			if res := e.run("DeleteInstance", name, nil); res.code != 0 {
				t.Fatalf("DeleteInstance of a missing instance: code %d", res.code)
			}
			if res := e.run("RemoveAllInstances", "", nil); res.code != 0 {
				t.Fatalf("RemoveAllInstances: code %d", res.code)
			}
			if res := e.run("GetVersion", "", nil); res.code != 0 || res.stdout == "" {
				t.Fatalf("GetVersion: code %d, stdout %q", res.code, res.stdout)
			}

			logs, err := os.ReadFile(e.logFile)
			if err != nil {
				t.Fatal(err)
			}
			if testing.Verbose() {
				t.Logf("provider log:\n%s", logs)
			}
			if len(logs) == 0 || bytes.Contains(logs, []byte(e2eTokenSecret)) || bytes.Contains(logs, []byte(e2eJWT)) {
				t.Fatalf("unexpected log file content:\n%s", logs)
			}
		})
	}
}

func TestEndToEndInterfaceV011(t *testing.T) {
	e := newE2E(t)
	e.version = "v0.1.1"

	res := e.run("GetSupportedInterfaceVersions", "", nil)
	var versions []string
	if err := json.Unmarshal([]byte(res.stdout), &versions); err != nil || res.code != 0 || strings.Join(versions, ",") != "v0.1.0,v0.1.1" {
		t.Fatalf("GetSupportedInterfaceVersions: code %d, %v, %q", res.code, err, res.stdout)
	}
	for _, cmd := range []string{"GetConfigJSONSchema", "GetExtraSpecsJSONSchema"} {
		res := e.run(cmd, "", nil)
		if res.code != 0 || !json.Valid([]byte(res.stdout)) {
			t.Fatalf("%s: code %d, stdout %q", cmd, res.code, res.stdout)
		}
	}
	if res := e.run("ValidatePoolInfo", "", nil); res.code != 0 || res.stdout != "" {
		t.Fatalf("ValidatePoolInfo: code %d, stdout %q, stderr:\n%s", res.code, res.stdout, res.stderr)
	}
}

func TestEndToEndBadConfig(t *testing.T) {
	e := newE2E(t)
	if err := os.WriteFile(e.configFile, []byte("[vm]\nvmid_min = 7000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const name = "garm-e2e-runner-2"

	// CreateInstance reports the error in the instance, so GARM shows it.
	inst := e.mustInstance(e.run("CreateInstance", "", bootstrapJSON(t, name)))
	if inst.Status != commonParams.InstanceError || inst.ProviderID != name ||
		!strings.Contains(string(inst.ProviderFault), "invalid provider config") {
		t.Fatalf("CreateInstance returned %+v (%s)", inst, inst.ProviderFault)
	}
	// Other commands fail with a generic error and print nothing.
	if res := e.run("GetInstance", name, nil); res.code != 1 || res.stdout != "" || !strings.Contains(res.stderr, "proxmox.api_url is required") {
		t.Fatalf("GetInstance: code %d, stdout %q, stderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if got := e.srv.Requests(); len(got) != 0 {
		t.Fatalf("the provider called the API with an invalid config: %v", got)
	}
}

func TestEndToEndWrongToken(t *testing.T) {
	e := newE2E(t)
	e.srv.TokenSecret = "another-secret"
	inst := e.mustInstance(e.run("CreateInstance", "", bootstrapJSON(t, "garm-e2e-runner-3")))
	if inst.Status != commonParams.InstanceError || len(inst.ProviderFault) == 0 {
		t.Fatalf("CreateInstance returned %+v", inst)
	}
	if res := e.run("ListInstances", "", nil); res.code == 0 || res.stdout != "" {
		t.Fatalf("ListInstances with a wrong token: code %d, stdout %q", res.code, res.stdout)
	}
}

func TestArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 || strings.TrimSpace(stdout.String()) == "" {
		t.Fatalf("version: code %d, stdout %q", code, stdout.String())
	}
	stdout.Reset()
	if code := run([]string{"bogus"}, &stdout, &stderr); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "Usage") {
		t.Fatalf("bogus: code %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	stderr.Reset()
	if code := run([]string{"init", "--help"}, &stdout, &stderr); code != 0 || !strings.Contains(stderr.String(), "--vmid-range") && !strings.Contains(stderr.String(), "-vmid-range") {
		t.Fatalf("init --help: code %d, stderr %q", code, stderr.String())
	}
	stderr.Reset()
	if code := run([]string{"init", "--no-such-flag"}, &stdout, &stderr); code != 2 {
		t.Fatalf("init with a bad flag: code %d, stderr %q", code, stderr.String())
	}
}

// The example payload used by the manual test guide must work.
func TestEndToEndExampleBootstrap(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("examples", "bootstrap-instance.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := newE2E(t)
	inst := e.mustInstance(e.run("CreateInstance", "", data))
	if inst.Status != commonParams.InstanceRunning || inst.Name != "garm-test-1" {
		t.Fatalf("CreateInstance returned %+v (%s)", inst, inst.ProviderFault)
	}
	if res := e.run("DeleteInstance", "garm-test-1", nil); res.code != 0 {
		t.Fatalf("DeleteInstance: code %d, stderr:\n%s", res.code, res.stderr)
	}
}
