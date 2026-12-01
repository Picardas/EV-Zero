// SPDX-License-Identifier: MIT

package reboot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileRequestAndCancel(t *testing.T) {
	f := File{Path: filepath.Join(t.TempDir(), "reboot-request")}
	if err := f.Cancel(); err != nil {
		t.Fatalf("Cancel with no file: %v", err)
	}
	if err := f.Request(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() != 0 {
		t.Fatalf("request file %v, size %d", st.Mode(), st.Size())
	}
	if err := f.Request(); err != nil {
		t.Fatalf("second Request: %v", err)
	}
	if err := f.Cancel(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.Path); !os.IsNotExist(err) {
		t.Fatalf("file not removed: %v", err)
	}
	if err := f.Cancel(); err != nil {
		t.Fatalf("second Cancel: %v", err)
	}
}

func TestFileRequestDoesNotFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	f := File{Path: filepath.Join(dir, "reboot-request")}
	if err := os.Symlink(target, f.Path); err != nil {
		t.Skip(err)
	}
	if err := f.Request(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("Request created the symlink target: %v", err)
	}
	if err := f.Cancel(); err != nil {
		t.Fatal(err)
	}
}

func TestFileRequestMissingDir(t *testing.T) {
	f := File{Path: filepath.Join(t.TempDir(), "missing", "reboot-request")}
	if err := f.Request(); err == nil {
		t.Fatal("Request into a missing directory succeeded")
	}
}
