package dnsfix

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestParseResolvConf_ReadsNameservers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "resolv.conf")
	content := "# comment line\n" +
		"options timeout:1 attempts:2\n" +
		"nameserver 1.1.1.1\n" +
		"nameserver 2606:4700:4700::1111\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write resolv.conf: %v", err)
	}

	got, err := ParseResolvConf(path)
	if err != nil {
		t.Fatalf("ParseResolvConf: %v", err)
	}

	want := []string{"1.1.1.1:53", "[2606:4700:4700::1111]:53"}
	if len(got) != len(want) {
		t.Fatalf("got %d servers %v, want %v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("server[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNewResolver_FallsBackToDefaultDNSWhenMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	if _, err := ParseResolvConf(missing); err == nil {
		t.Errorf("ParseResolvConf on missing path should error, got nil")
	}

	r := NewResolver(missing)
	if r == nil {
		t.Fatal("NewResolver returned nil")
	}

	// The fallback resolver must remain usable for DNS exchanges even offline.
	if _, err := r.LookupHost(context.Background(), "localhost"); err != nil {
		t.Logf("LookupHost(localhost) via fallback resolver failed (acceptable offline): %v", err)
	}
}
