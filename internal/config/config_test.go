// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimal = `
[proxmox]
api_url = "https://pve1.example.lan:8006"
token_id = "garm@pve!provider"
token_secret = "s3cr3t-value"

[vm]
vmid_min = 7000
vmid_max = 7099
`

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VM.CloneMode != CloneLinked || cfg.CloudInit.Method != CloudInitISO ||
		cfg.CloudInit.Storage != "local" || cfg.LogLevel != "info" ||
		cfg.CloudInit.SnippetsDir != "/var/lib/vz/snippets" || cfg.Proxmox.RequestTimeoutSeconds != 60 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if !cfg.InRange(7000) || !cfg.InRange(7099) || cfg.InRange(6999) || cfg.InRange(7100) {
		t.Fatal("InRange is wrong")
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "garm-provider-proxmox.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// The example points at files that do not exist here.
	doc := strings.NewReplacer(
		`token_secret_file = "/etc/garm/proxmox-token-secret"`, `token_secret = "x"`,
		`ca_cert_file = "/etc/garm/pve-root-ca.pem"`, ``,
	).Replace(string(data))
	if doc == string(data) {
		t.Fatal("the example config changed: update this test")
	}
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VM.VMIDMin != 7000 || cfg.VM.Pool != "garm-runners" || len(cfg.Flavors) != 3 {
		t.Fatalf("unexpected example values: %+v", cfg.VM)
	}
}

func TestTokenSecretFile(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(minimal, `token_secret = "s3cr3t-value"`, `token_secret_file = "`+secret+`"`, 1)
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxmox.TokenSecret != "from-file" {
		t.Fatalf("secret = %q", cfg.Proxmox.TokenSecret)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]struct {
		from, to string
		want     string
	}{
		"bad url":          {`https://pve1.example.lan:8006`, `ftp://pve1`, "scheme must be https or http"},
		"bad token id":     {`garm@pve!provider`, `garm`, "token_id must look like"},
		"two secrets":      {`token_secret = "s3cr3t-value"`, `token_secret = "a"` + "\n" + `token_secret_file = "/x"`, "mutually exclusive"},
		"inverted range":   {`vmid_min = 7000`, `vmid_min = 8000`, "must not be greater"},
		"range too low":    {`vmid_min = 7000`, `vmid_min = 50`, "must be between 100"},
		"bad clone mode":   {`vmid_max = 7099`, "vmid_max = 7099\nclone_mode = \"copy\"", "clone_mode"},
		"vlan no bridge":   {`vmid_max = 7099`, "vmid_max = 7099\nvlan = 10", "vm.vlan requires vm.bridge"},
		"huge range":       {`vmid_max = 7099`, "vmid_max = 20000000", "needs vm.random_mac = true"},
		"unknown key":      {`vmid_max = 7099`, "vmid_max = 7099\nbridgee = \"vmbr0\"", "unknown config keys: vm.bridgee"},
		"snippet no ssh":   {`vmid_max = 7099`, "vmid_max = 7099\n[cloud_init]\nmethod = \"snippet\"", "private_key_file is required"},
		"bad method":       {`vmid_max = 7099`, "vmid_max = 7099\n[cloud_init]\nmethod = \"floppy\"", "cloud_init.method"},
		"negative flavor":  {`vmid_max = 7099`, "vmid_max = 7099\n[flavors.x]\ncores = -1", "flavors.x"},
		"bad log level":    {`[proxmox]`, "log_level = \"loud\"\n[proxmox]", "log_level"},
		"bad bridge":       {`vmid_max = 7099`, "vmid_max = 7099\nbridge = \"vmbr0; rm -rf\"", "vm.bridge"},
		"url credentials":  {`https://pve1.example.lan:8006`, `https://root:pw@pve1:8006`, "credentials must not be part of the URL"},
		"missing vmid max": {`vmid_max = 7099`, ``, "vmid_min and vm.vmid_max are required"},
		"bad fingerprint":  {`[vm]`, "tls_fingerprint = \"AB:CD\"\n[vm]", "proxmox.tls_fingerprint"},
		"two tls modes":    {`[vm]`, "tls_fingerprint = \"" + strings.Repeat("ab", 32) + "\"\ninsecure_skip_verify = true\n[vm]", "mutually exclusive"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(minimal, tc.from, tc.to, 1)
			_, err := Parse([]byte(doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "s3cr3t-value") {
				t.Fatal("the error leaks the token secret")
			}
		})
	}
}

func TestHugeRangeWithRandomMAC(t *testing.T) {
	doc := strings.Replace(minimal, `vmid_max = 7099`, "vmid_max = 20000000\nrandom_mac = true", 1)
	if _, err := Parse([]byte(doc)); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprint(t *testing.T) {
	fp := strings.Repeat("0A", 32)
	b, err := ParseFingerprint(strings.ToLower(fp))
	if err != nil {
		t.Fatal(err)
	}
	if got := FormatFingerprint(b); got != strings.TrimSuffix(strings.Repeat("0A:", 32), ":") {
		t.Fatalf("FormatFingerprint = %q", got)
	}
	if _, err := ParseFingerprint(FormatFingerprint(b)); err != nil {
		t.Fatalf("colon form: %v", err)
	}
	doc := strings.Replace(minimal, "[vm]", "tls_fingerprint = \""+FormatFingerprint(b)+"\"\n[vm]", 1)
	if _, err := Parse([]byte(doc)); err != nil {
		t.Fatalf("config with tls_fingerprint: %v", err)
	}
}

func TestResolve(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "\n[flavors.small]\ncores = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ResolveTemplate("default"); err == nil {
		t.Fatal("default image without vm.template must fail")
	}
	cfg.VM.Template = "garm-debian-13"
	if got, _ := cfg.ResolveTemplate("default"); got != "garm-debian-13" {
		t.Fatalf("ResolveTemplate(default) = %q", got)
	}
	if got, _ := cfg.ResolveTemplate("9000"); got != "9000" {
		t.Fatalf("ResolveTemplate(9000) = %q", got)
	}
	if f, err := cfg.ResolveFlavor("small"); err != nil || f.Cores != 2 {
		t.Fatalf("ResolveFlavor(small) = %+v, %v", f, err)
	}
	if f, err := cfg.ResolveFlavor("default"); err != nil || f != (Flavor{}) {
		t.Fatalf("ResolveFlavor(default) = %+v, %v", f, err)
	}
	if _, err := cfg.ResolveFlavor("huge"); err == nil || !strings.Contains(err.Error(), "small, default") {
		t.Fatalf("ResolveFlavor(huge) = %v", err)
	}
}

func TestNormalizeAPIURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://pve1:8006":            "https://pve1:8006/api2/json",
		"https://pve1:8006/":           "https://pve1:8006/api2/json",
		"https://pve1:8006/api2/json":  "https://pve1:8006/api2/json",
		"https://pve1:8006/api2/json/": "https://pve1:8006/api2/json",
	} {
		got, err := NormalizeAPIURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeAPIURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestParseVMID(t *testing.T) {
	if id, ok := ParseVMID("9000"); !ok || id != 9000 {
		t.Fatal("9000 should parse")
	}
	for _, s := range []string{"garm-debian-13", "12", "-1", ""} {
		if _, ok := ParseVMID(s); ok {
			t.Errorf("%q should not parse", s)
		}
	}
}
