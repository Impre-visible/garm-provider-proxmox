// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package cloudinit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sshServer is a minimal SSH server that runs exec requests with /bin/sh on
// the test machine, like the shell of a Proxmox node would.
type sshServer struct {
	addr     string
	hostKey  ssh.PublicKey
	commands chan string
}

func newSSHServer(t *testing.T, clientKey ssh.PublicKey) *sshServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), clientKey.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s := &sshServer{addr: ln.Addr().String(), hostKey: hostSigner.PublicKey(), commands: make(chan string, 16)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, cfg)
		}
	}()
	return s
}

func (s *sshServer) serve(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close()
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			defer ch.Close()
			for req := range requests {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				var payload struct{ Command string }
				if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
					_ = req.Reply(false, nil)
					return
				}
				_ = req.Reply(true, nil)
				s.commands <- payload.Command
				cmd := exec.Command("/bin/sh", "-c", payload.Command)
				cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
				status := uint32(0)
				if err := cmd.Run(); err != nil {
					status = 1
					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) {
						status = uint32(exitErr.ExitCode())
					}
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				return
			}
		}()
	}
}

func newSnippetWriter(t *testing.T) (*SnippetWriter, *sshServer) {
	t.Helper()
	dir := t.TempDir()
	snippets := filepath.Join(dir, "snippets")
	if err := os.Mkdir(snippets, 0o755); err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	srv := newSSHServer(t, sshPub)

	keyFile := filepath.Join(dir, "id_ed25519")
	knownHosts := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(srv.addr)}, srv.hostKey)
	if err := os.WriteFile(knownHosts, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(srv.addr)
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return &SnippetWriter{
		Dir:            snippets,
		User:           "root",
		Port:           portNum,
		PrivateKeyFile: keyFile,
		KnownHostsFile: knownHosts,
		Hosts:          map[string]string{"pve1": host},
		DialTimeout:    5 * time.Second,
	}, srv
}

func TestSnippetWriter(t *testing.T) {
	w, srv := newSnippetWriter(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	content := []byte("#cloud-config\nruncmd: [\"echo it's fine\"]\n")
	if err := w.Write(ctx, "pve1", "garm-runner-1-user-data.yaml", content); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(w.Dir, "garm-runner-1-user-data.yaml")
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("snippet content = %q, %v", got, err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snippet mode = %v, %v", fi.Mode(), err)
	}
	if cmd := <-srv.commands; !strings.Contains(cmd, "umask 077") {
		t.Fatalf("unexpected command %q", cmd)
	}

	// Replacing works, and no temporary file is left behind.
	if err := w.Write(ctx, "pve1", "garm-runner-1-user-data.yaml", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	<-srv.commands
	entries, _ := os.ReadDir(w.Dir)
	if len(entries) != 1 {
		t.Fatalf("snippets dir has %d entries", len(entries))
	}

	if err := w.Remove(ctx, "pve1", "garm-runner-1-user-data.yaml", "missing.yaml"); err != nil {
		t.Fatal(err)
	}
	<-srv.commands
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("snippet still exists: %v", err)
	}

	if err := w.Write(ctx, "pve1", "../escape.yaml", nil); err == nil {
		t.Fatal("a path in the file name must be rejected")
	}
}

func TestSnippetWriterRejectsUnknownHostKey(t *testing.T) {
	w, _ := newSnippetWriter(t)
	other, _ := newSnippetWriter(t)
	w.KnownHostsFile = other.KnownHostsFile // knows another server only
	err := w.Write(context.Background(), "pve1", "x.yaml", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "handshake") {
		t.Fatalf("error = %v, want a handshake failure", err)
	}
}

func TestSnippetWriterReportsCommandErrors(t *testing.T) {
	w, srv := newSnippetWriter(t)
	w.Dir = filepath.Join(w.Dir, "does-not-exist")
	err := w.Write(context.Background(), "pve1", "x.yaml", []byte("x"))
	<-srv.commands
	if err == nil || !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("error = %v, want the shell error", err)
	}
}
