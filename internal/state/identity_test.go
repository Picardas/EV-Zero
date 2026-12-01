// SPDX-License-Identifier: MIT

package state

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	testMAC  = "02:00:00:00:00:03"
	testMAC2 = "02:00:00:00:00:04"
)

// broadcast is the all-ones broadcast MAC, built at run time: the repository only holds placeholder MACs.
var broadcast = strings.Repeat("ff:", 5) + "ff"

func TestFormatIdentity(t *testing.T) {
	if got, want := string(FormatIdentity(Identity{WlanMAC: strings.ToUpper(testMAC)})), "version=1\nwlan_mac="+testMAC+"\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseIdentity(t *testing.T) {
	for _, c := range []struct {
		in    string
		want  string
		warns int
	}{
		{"version=1\nwlan_mac=" + testMAC + "\n", testMAC, 0},
		{"version=1\r\nwlan_mac=" + testMAC + "\r\n", testMAC, 0},                // CRLF
		{"wlan_mac=" + strings.ToUpper(testMAC), testMAC, 0},                     // no version, upper case, no newline
		{"  wlan_mac = " + testMAC + "  \n", testMAC, 0},                         // spaces
		{"version=1\nfuture_key=x\nnoequals\n\nwlan_mac=" + testMAC, testMAC, 0}, // unknown keys and junk
		{"wlan_mac=0200.0000.0003\n", testMAC, 0},                                // other net.ParseMAC forms
		{"version=2\nwlan_mac=" + testMAC + "\n", testMAC, 1},
		{"wlan_mac=" + testMAC + "\nwlan_mac=" + testMAC2 + "\n", testMAC2, 0}, // last one wins
		{"wlan_mac=" + testMAC + "\nwlan_mac=bogus\n", "", 1},                  // an invalid later line clears it
		{"wlan_mac=00:00:00:00:00:00\n", "", 1},
		{"wlan_mac=" + broadcast + "\n", "", 1},
		{"wlan_mac=" + multicast(testMAC) + "\n", "", 1},
		{"wlan_mac=02:00:00:00:00:00:00:01\n", "", 1}, // EUI-64
		{"wlan_mac=02:00:00:00:00\n", "", 1},
		{"wlan_mac=\n", "", 1},
		{"", "", 0},
		{"\x00\xff garbage", "", 0},
	} {
		id, warns := ParseIdentity([]byte(c.in))
		if id.WlanMAC != c.want || len(warns) != c.warns {
			t.Errorf("%q: got %q %q, want %q with %d warnings", c.in, id.WlanMAC, warns, c.want, c.warns)
		}
	}
}

// multicast sets the group bit of mac's first octet (built at run time: the repository only holds
// placeholder MACs).
func multicast(mac string) string {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		panic(err)
	}
	hw[0] |= 1
	return hw.String()
}

func TestIdentityRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity-file-example.txt")
	if id, warns, err := LoadIdentity(path); err != nil || warns != nil || id != (Identity{}) {
		t.Fatalf("missing file: %+v %q %v", id, warns, err)
	}
	if err := SaveIdentity(path, Identity{WlanMAC: strings.ToUpper(testMAC)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "version=1\nwlan_mac="+testMAC+"\n" {
		t.Fatalf("file %q %v", b, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	id, warns, err := LoadIdentity(path)
	if err != nil || len(warns) != 0 || id.WlanMAC != testMAC {
		t.Fatalf("load: %+v %q %v", id, warns, err)
	}
	// Overwrite, replacing a stale temp file left with another mode.
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(path, Identity{WlanMAC: testMAC2}); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := LoadIdentity(path); id.WlanMAC != testMAC2 {
		t.Errorf("overwrite: %+v", id)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("temp still exists: %v", err)
	}
}

func TestLoadIdentityErrors(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, append(FormatIdentity(Identity{WlanMAC: testMAC}), bytes.Repeat([]byte("#"), maxIdentityBytes)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, _, err := LoadIdentity(big); err == nil || !strings.Contains(err.Error(), "larger than") || id != (Identity{}) {
		t.Errorf("oversized: %+v %v", id, err)
	}
	if _, _, err := LoadIdentity(dir); err == nil {
		t.Error("directory read succeeded")
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("version=1\nwlan_mac=00:00:00:00:00:00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, warns, err := LoadIdentity(bad); err != nil || len(warns) != 1 || id.WlanMAC != "" {
		t.Errorf("invalid MAC: %+v %q %v", id, warns, err)
	}
}

func TestSaveIdentityErrors(t *testing.T) {
	dir := t.TempDir()
	for _, mac := range []string{"", "bogus", "00:00:00:00:00:00", broadcast} {
		p := filepath.Join(dir, "identity-file-example.txt")
		if err := SaveIdentity(p, Identity{WlanMAC: mac}); err == nil {
			t.Errorf("%q saved", mac)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%q: file written", mac)
		}
	}
	err := SaveIdentity(filepath.Join(dir, "missing", "identity-file-example.txt"), Identity{WlanMAC: testMAC})
	if err == nil || !strings.HasPrefix(err.Error(), "save identity: ") {
		t.Errorf("missing dir: %v", err)
	}
}

func FuzzIdentityFile(f *testing.F) {
	f.Add(FormatIdentity(Identity{WlanMAC: testMAC}))
	f.Add([]byte("version=1\r\nwlan_mac=02-00-00-00-00-03\r\nextra=1"))
	f.Add([]byte("wlan_mac=" + broadcast + "\nwlan_mac=\n=\n=="))
	f.Fuzz(func(t *testing.T, data []byte) {
		id, _ := ParseIdentity(data)
		if id.WlanMAC == "" {
			return
		}
		hw, err := net.ParseMAC(id.WlanMAC)
		if err != nil || len(hw) != 6 || hw[0]&1 != 0 || bytes.Equal(hw, make(net.HardwareAddr, 6)) || hw.String() != id.WlanMAC {
			t.Fatalf("accepted %q from %q", id.WlanMAC, data)
		}
		// Format is a fixed point after one round trip.
		out := FormatIdentity(id)
		id2, warns := ParseIdentity(out)
		if len(warns) != 0 || id2 != id {
			t.Fatalf("round trip %q -> %+v (%q)", out, id2, warns)
		}
	})
}
