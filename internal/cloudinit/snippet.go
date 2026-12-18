// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package cloudinit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SnippetWriter writes and removes snippet files on Proxmox VE nodes over
// SSH. The Proxmox API cannot upload snippets, hence SSH.
type SnippetWriter struct {
	// Dir is the snippets directory on the nodes.
	Dir string
	// User, Port, PrivateKeyFile and KnownHostsFile configure SSH.
	User           string
	Port           int
	PrivateKeyFile string
	KnownHostsFile string
	// Hosts maps node names to SSH addresses. Nodes not listed are reached
	// by their name.
	Hosts map[string]string
	// DialTimeout bounds the SSH connection setup.
	DialTimeout time.Duration
}

// Write creates or replaces the snippet file name on node. The file is
// created with mode 0600 because it contains a secret token.
func (w *SnippetWriter) Write(ctx context.Context, node, name string, data []byte) error {
	if !ValidFileName(name) {
		return fmt.Errorf("invalid snippet file name %q", name)
	}
	dst := path.Join(w.Dir, name)
	tmp := dst + ".tmp"
	cmd := fmt.Sprintf("umask 077 && cat > %s && mv -f %s %s", quote(tmp), quote(tmp), quote(dst))
	if err := w.run(ctx, node, cmd, data); err != nil {
		return fmt.Errorf("writing snippet %s on %s: %w", name, node, err)
	}
	return nil
}

// Remove deletes the snippet files on node. Missing files are ignored.
func (w *SnippetWriter) Remove(ctx context.Context, node string, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	args := make([]string, 0, len(names))
	for _, n := range names {
		if !ValidFileName(n) {
			return fmt.Errorf("invalid snippet file name %q", n)
		}
		args = append(args, quote(path.Join(w.Dir, n)))
	}
	if err := w.run(ctx, node, "rm -f "+strings.Join(args, " "), nil); err != nil {
		return fmt.Errorf("removing snippets on %s: %w", node, err)
	}
	return nil
}

func (w *SnippetWriter) run(ctx context.Context, node, cmd string, stdin []byte) error {
	cfg, err := w.clientConfig()
	if err != nil {
		return err
	}
	host := node
	if h, ok := w.Hosts[node]; ok && h != "" {
		host = h
	}
	port := w.Port
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	timeout := w.DialTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", addr, err)
	}
	// Abort the SSH handshake and command if ctx is cancelled.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("SSH handshake with %s: %w", addr, err)
	}
	client := ssh.NewClient(c, chans, reqs)
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("opening SSH session: %w", err)
	}
	defer sess.Close()

	var stderr bytes.Buffer
	sess.Stderr = &stderr
	if stdin != nil {
		sess.Stdin = bytes.NewReader(stdin)
	}
	if err := sess.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func (w *SnippetWriter) clientConfig() (*ssh.ClientConfig, error) {
	if w.KnownHostsFile == "" {
		return nil, errors.New("a known_hosts file is required to verify the node host keys")
	}
	hostKeyCallback, err := knownhosts.New(w.KnownHostsFile)
	if err != nil {
		return nil, fmt.Errorf("loading known_hosts: %w", err)
	}
	key, err := os.ReadFile(w.PrivateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("reading SSH private key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("parsing SSH private key: %w", err)
	}
	user := w.User
	if user == "" {
		user = "root"
	}
	return &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: hostKeyCallback,
		Timeout:         w.DialTimeout,
	}, nil
}

// quote quotes s for a POSIX shell.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
