// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package cloudinit

import (
	"strings"
	"testing"
)

func TestNoCloudISO(t *testing.T) {
	user := "#cloud-config\nruncmd:\n  - echo hello\n"
	meta := MetaData("garm-abc", "garm-abc")
	iso, err := NoCloudISO(user, meta, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadISOFile(iso, "user-data")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != user {
		t.Fatalf("user-data = %q, want %q", got, user)
	}
	got, err = ReadISOFile(iso, "meta-data")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "instance-id: garm-abc") {
		t.Fatalf("meta-data = %q", got)
	}
	if _, err := ReadISOFile(iso, "network-config"); err == nil {
		t.Fatal("network-config must not exist when empty")
	}
}

func TestValidFileName(t *testing.T) {
	for _, n := range []string{"garm-Ab12-user.yaml", "a.iso", "x_y"} {
		if !ValidFileName(n) {
			t.Errorf("%q should be valid", n)
		}
	}
	for _, n := range []string{"", "../x", "a b", "a;rm", "-x", "a/b", "a'b"} {
		if ValidFileName(n) {
			t.Errorf("%q should be invalid", n)
		}
	}
}

func TestQuote(t *testing.T) {
	if got := quote("a'b"); got != `'a'\''b'` {
		t.Fatalf("quote() = %s", got)
	}
}
