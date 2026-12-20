// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

// Roles created by init. docs/privileges.md explains each privilege.
const (
	roleProvider     = "GarmProvider"
	roleDiskStorage  = "GarmDiskStorage"
	roleISOStorage   = "GarmCloudInitStorage"
	roleTemplateUser = "PVETemplateUser" // built in: VM.Audit, VM.Clone
	roleSDNUser      = "PVESDNUser"      // built in: SDN.Audit, SDN.Use
)

// providerPrivs returns the privileges of the GarmProvider role. Proxmox
// VE 9 replaced VM.Monitor with VM.GuestAgent.Audit for guest agent
// queries.
func providerPrivs(major int) []string {
	privs := []string{
		"VM.Allocate", "VM.Audit", "VM.Config.CDROM", "VM.Config.CPU", "VM.Config.Cloudinit",
		"VM.Config.Disk", "VM.Config.Memory", "VM.Config.Network", "VM.Config.Options", "VM.PowerMgmt",
	}
	if major >= 9 {
		return append(privs, "VM.GuestAgent.Audit")
	}
	return append(privs, "VM.Monitor")
}

func (s *session) roles() []pve.Role {
	return []pve.Role{
		{ID: roleProvider, Privs: providerPrivs(s.major)},
		{ID: roleDiskStorage, Privs: []string{"Datastore.AllocateSpace", "Datastore.Audit"}},
		{ID: roleISOStorage, Privs: []string{"Datastore.Allocate", "Datastore.AllocateTemplate", "Datastore.Audit"}},
	}
}

func (s *session) ensurePool(ctx context.Context) error {
	s.ui.Step("Resource pool %s", s.pool)
	pools, err := s.api.Pools(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(pools, s.pool) {
		s.ui.Info("already exists")
		return nil
	}
	if err := s.api.CreatePool(ctx, s.pool, "GARM runner VMs"); err != nil {
		return err
	}
	s.ui.Info("created")
	return nil
}

func (s *session) ensureRoles(ctx context.Context) error {
	s.ui.Step("Roles")
	existing, err := s.api.Roles(ctx)
	if err != nil {
		return err
	}
	for _, want := range s.roles() {
		i := slices.IndexFunc(existing, func(r pve.Role) bool { return r.ID == want.ID })
		switch {
		case i < 0:
			if err := s.api.CreateRole(ctx, want.ID, want.Privs); err != nil {
				return err
			}
			s.ui.Info("%s created", want.ID)
		case sameSet(existing[i].Privs, want.Privs):
			s.ui.Info("%s is up to date", want.ID)
		default:
			if err := s.api.SetRolePrivs(ctx, want.ID, want.Privs); err != nil {
				return err
			}
			s.ui.Info("%s updated", want.ID)
		}
	}
	return nil
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// ensureISOStorage creates the directory storage that holds the runner
// ISOs and the downloaded cloud image. init only ever changes the storage
// it created; another storage must already accept ISO images and imports.
func (s *session) ensureISOStorage(ctx context.Context) error {
	s.ui.Step("ISO storage %s", s.isoStorage)
	want := []string{"iso", "import"}
	st, ok := s.storage(s.isoStorage)
	if !ok {
		if err := s.api.CreateDirStorage(ctx, s.isoStorage, s.isoPath, want, s.nodes); err != nil {
			return err
		}
		s.ui.Info("created a directory storage in %s on %s", s.isoPath, strings.Join(s.nodes, ", "))
		s.storages = append(s.storages, pve.StorageConfig{ID: s.isoStorage, Type: "dir", Path: s.isoPath, Content: want, Nodes: s.nodes})
		return nil
	}

	var missingContent, missingNodes []string
	for _, c := range want {
		if !slices.Contains(st.Content, c) {
			missingContent = append(missingContent, c)
		}
	}
	for _, n := range s.nodes {
		if len(st.Nodes) > 0 && !slices.Contains(st.Nodes, n) {
			missingNodes = append(missingNodes, n)
		}
	}
	if st.Disabled {
		return fmt.Errorf("storage %s is disabled", s.isoStorage)
	}
	if len(missingContent) == 0 && len(missingNodes) == 0 {
		s.ui.Info("already exists")
		return nil
	}
	if s.isoStorage != DefaultISOStorage {
		var fix []string
		if len(missingContent) > 0 {
			fix = append(fix, "content types "+strings.Join(missingContent, ", "))
		}
		if len(missingNodes) > 0 {
			fix = append(fix, "nodes "+strings.Join(missingNodes, ", "))
		}
		return fmt.Errorf("storage %s lacks %s: add them in Datacenter > Storage, or use the dedicated storage %s", s.isoStorage, strings.Join(fix, " and "), DefaultISOStorage)
	}
	content := append(slices.Clone(st.Content), missingContent...)
	var nodes []string
	if len(missingNodes) > 0 {
		nodes = append(slices.Clone(st.Nodes), missingNodes...)
	}
	if err := s.api.UpdateStorage(ctx, s.isoStorage, content, nodes); err != nil {
		return err
	}
	s.ui.Info("updated")
	return nil
}

// ensureUserAndToken creates the provider user and its API token. A token
// whose secret is still in the secret file is kept.
func (s *session) ensureUserAndToken(ctx context.Context) error {
	s.ui.Step("User %s and API token %s", s.user, DefaultTokenName)
	exists, err := s.api.UserExists(ctx, s.user)
	if err != nil {
		return err
	}
	if !exists {
		if err := s.api.CreateUser(ctx, s.user, "GARM Proxmox Provider (API token only)"); err != nil {
			return err
		}
		s.ui.Info("user created")
	}

	tokens, err := s.api.Tokens(ctx, s.user)
	if err != nil {
		return err
	}
	s.tokenID = s.user + "!" + DefaultTokenName
	if slices.Contains(tokens, DefaultTokenName) {
		if !s.o.RotateToken {
			if secret, err := readSecret(s.file(s.o.TokenSecretFile)); err == nil && s.tokenWorks(ctx, secret) {
				s.ui.Info("keeping the existing token (its secret is in %s)", s.o.TokenSecretFile)
				return nil
			}
			s.ui.Info("the secret of the existing token is not in %s: replacing the token", s.o.TokenSecretFile)
		}
		if err := s.api.DeleteToken(ctx, s.user, DefaultTokenName); err != nil {
			return err
		}
	}
	id, secret, err := s.api.CreateToken(ctx, s.user, DefaultTokenName, "GARM Proxmox Provider", 0)
	if err != nil {
		return err
	}
	s.tokenID, s.tokenSecret = id, secret
	// Save the secret at once: Proxmox never shows it again.
	if err := writeFileAtomic(s.file(s.o.TokenSecretFile), []byte(secret+"\n"), 0o600); err != nil {
		return fmt.Errorf("saving the token secret: %w", err)
	}
	s.ui.Info("token created, secret saved in %s", s.o.TokenSecretFile)
	return nil
}

func readSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return secret, nil
}

// tokenWorks reports whether the provider token authenticates with secret.
func (s *session) tokenWorks(ctx context.Context, secret string) bool {
	opts := s.adminConn
	opts.TokenID, opts.TokenSecret = s.tokenID, secret
	c, err := pve.New(opts)
	if err != nil {
		return false
	}
	_, err = c.Version(ctx)
	return err == nil
}

// grant is an ACL entry for the provider user.
type grant struct {
	path, role string
	propagate  bool
}

func (s *session) grants() []grant {
	zone := s.bridgeZone
	if zone == "" {
		zone = pve.LocalNetworkZone
	}
	g := []grant{
		{"/pool/" + s.pool, roleProvider, true},
		{"/storage/" + s.diskStorage.ID, roleDiskStorage, false},
		{"/storage/" + s.isoStorage, roleISOStorage, false},
		// Covers the VLAN sub-paths too.
		{"/sdn/zones/" + zone + "/" + s.bridge, roleSDNUser, true},
	}
	ids := make([]int, 0, len(s.templates))
	for _, id := range s.templates {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		g = append(g, grant{"/vms/" + strconv.Itoa(id), roleTemplateUser, false})
	}
	return g
}

func (s *session) ensureACLs(ctx context.Context) error {
	s.ui.Step("Permissions of %s", s.user)
	acls, err := s.api.ACLs(ctx)
	if err != nil {
		return err
	}
	for _, g := range s.grants() {
		has := slices.ContainsFunc(acls, func(a pve.ACL) bool {
			return a.Type == "user" && a.UGID == s.user && a.Path == g.path && a.RoleID == g.role && a.Propagate == g.propagate
		})
		if has {
			s.ui.Info("%s on %s: present", g.role, g.path)
			continue
		}
		if err := s.api.GrantUser(ctx, g.path, g.role, s.user, g.propagate); err != nil {
			return err
		}
		s.ui.Info("%s on %s: granted", g.role, g.path)
	}
	return nil
}

// writeFileAtomic writes data to path through a temporary file, so that a
// crash never leaves a half-written file. A new file gets perm; an existing
// one keeps its mode, owner and group, for example after
// "chgrp garm" so that GARM can read it.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	// The garm user must be able to reach the config file: the file
	// itself, not the directory, keeps secrets private.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	old, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if old != nil {
		perm = old.Mode().Perm()
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if st, ok := sysStat(old); ok {
		if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
			f.Close()
			return fmt.Errorf("keeping the owner of %s: %w", path, err)
		}
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// sysStat returns the owner information of fi, when there is one.
func sysStat(fi os.FileInfo) (*syscall.Stat_t, bool) {
	if fi == nil {
		return nil, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return st, ok
}
