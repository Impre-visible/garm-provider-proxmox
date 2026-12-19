// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Impre-visible/garm-provider-proxmox/internal/garm"
)

// TestRealGARM runs Configure against a real GARM. It is skipped unless
// GPP_GARM_DIR names a directory that holds the garm and garm-cli programs
// of a GARM release, for example:
//
//	GPP_GARM_DIR=/tmp/garm-v0.2.2 go test ./internal/install -run RealGARM -v
//
// It needs no GitHub access: GARM does not check credentials when they are
// added.
func TestRealGARM(t *testing.T) {
	bin := os.Getenv("GPP_GARM_DIR")
	if bin == "" {
		t.Skip("set GPP_GARM_DIR to run against a real GARM")
	}
	dir := t.TempDir()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	// The configuration that install writes, with the paths of the test.
	cfg, err := renderGARMConfig()
	if err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "provider")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	provCfg := filepath.Join(dir, "provider.toml")
	if err := os.WriteFile(provCfg, []byte("# unused\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(
		`bind = "0.0.0.0"`, `bind = "127.0.0.1"`,
		fmt.Sprintf("port = %d", GARMPort), fmt.Sprintf("port = %d", port),
		ctStateDir+"/garm.db", filepath.Join(dir, "garm.db"),
		ctProviderConfig, provCfg,
		ctProvider, stub,
	).Replace(string(cfg))
	cfgFile := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgFile, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs bytes.Buffer
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "garm"), "--config", cfgFile)
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() || testing.Verbose() {
			t.Logf("GARM logs:\n%s", logs.String())
		}
	}()

	password, err := randomString(24)
	if err != nil {
		t.Fatal(err)
	}
	pwFile := filepath.Join(dir, "admin-password")
	if err := os.WriteFile(pwFile, []byte(password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	req := SetupRequest{
		GARMURL: base,
		Admin:   Admin{Username: "admin", Email: "admin@garm.local", PasswordFile: pwFile},
		Controller: garm.ControllerURLs{
			MetadataURL: "http://192.168.0.50:9997/api/v1/metadata",
			CallbackURL: "http://192.168.0.50:9997/api/v1/callbacks",
			WebhookURL:  "https://garm.example.com/webhooks",
			AgentURL:    "http://192.168.0.50:9997/agent",
		},
		Credentials: &Credentials{Name: CredentialsName, AuthType: "pat", Token: "test-github-token-not-a-real-one"},
		Entity:      &EntityRequest{Kind: garm.KindRepo, Owner: "octo", Name: "hello", Credentials: CredentialsName, WebhookSecretFile: filepath.Join(dir, "webhook-secret")},
		Pool: &garm.NewPool{
			ProviderName: "proxmox", MaxRunners: 2, Image: "garm-debian-13", Flavor: "small",
			OSType: "linux", OSArch: "amd64", Tags: []string{"proxmox"}, Enabled: true, RunnerBootstrapTimeout: 20,
		},
		Profile: &Profile{Name: ProfileName, Home: dir, GARMCLI: filepath.Join(bin, "garm-cli")},
	}

	// Status of a new GARM.
	st, err := Configure(ctx, SetupRequest{GARMURL: base, Admin: req.Admin, StatusOnly: true}, runCLI)
	if err != nil || st.Initialized {
		t.Fatalf("status of a new GARM = %+v, %v", st, err)
	}

	res, err := Configure(ctx, req, runCLI)
	if err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if !res.AdminCreated || !res.CredsCreated || !res.EntityCreated || !res.PoolCreated || !res.ProfileCreated ||
		res.Controller.ControllerWebhookURL != "https://garm.example.com/webhooks/"+res.Controller.ControllerID ||
		res.Controller.AgentURL != req.Controller.AgentURL || len(res.WebhookSecret) != 64 ||
		strings.Join(res.PoolTags, ",") != "proxmox" || strings.Join(res.Repositories, ",") != "octo/hello" {
		t.Fatalf("first run = %+v", res)
	}

	// A second run changes nothing and finds the same objects.
	res2, err := Configure(ctx, req, runCLI)
	if err != nil {
		t.Fatalf("second Configure: %v", err)
	}
	if res2.AdminCreated || res2.CredsCreated || res2.EntityCreated || res2.PoolCreated || res2.ProfileCreated ||
		res2.EntityID != res.EntityID || res2.PoolID != res.PoolID || res2.WebhookSecret != res.WebhookSecret {
		t.Fatalf("second run = %+v", res2)
	}

	// The garm-cli profile works.
	c := exec.CommandContext(ctx, filepath.Join(bin, "garm-cli"), "pool", "list", "--all")
	c.Env = append(os.Environ(), "HOME="+dir)
	out, err := c.CombinedOutput()
	if err != nil || !strings.Contains(string(out), res.PoolID) {
		t.Fatalf("garm-cli pool list: %v\n%s", err, out)
	}
}
