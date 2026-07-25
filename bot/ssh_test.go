package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPullVPNConfigReadsTerraformIPAndSSHOutput(t *testing.T) {
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "terraform"), `#!/bin/sh
printf '192.0.2.10'
`)
	writeExecutable(t, filepath.Join(binDir, "ssh"), `#!/bin/sh
printf 'client\nremote 192.0.2.10 1194\n'
`)
	t.Setenv("PATH", binDir)

	app := &application{
		terraformDir:  t.TempDir(),
		sshPrivateKey: "/tmp/test-key",
	}
	config, err := app.pullVPNConfig(context.Background(), 123)
	if err != nil {
		t.Fatal(err)
	}
	const want = "client\nremote 192.0.2.10 1194\n"
	if string(config) != want {
		t.Fatalf("config = %q, want %q", config, want)
	}
}

func TestLimitedBufferCapsRetainedData(t *testing.T) {
	buffer := newLimitedBuffer(5)
	if count, err := buffer.Write([]byte("123")); err != nil || count != 3 {
		t.Fatalf("first write = (%d, %v), want (3, nil)", count, err)
	}
	if count, err := buffer.Write([]byte("4567")); err != nil || count != 4 {
		t.Fatalf("second write = (%d, %v), want (4, nil)", count, err)
	}
	if got := string(buffer.Bytes()); got != "12345" {
		t.Fatalf("buffer = %q, want %q", got, "12345")
	}
	if !buffer.Overflowed() {
		t.Fatal("overflow was not recorded")
	}
	if count, err := buffer.Write([]byte("89")); err != nil || count != 2 {
		t.Fatalf("overflow write = (%d, %v), want (2, nil)", count, err)
	}
	if got := len(buffer.Bytes()); got != 5 {
		t.Fatalf("retained bytes = %d, want 5", got)
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}
