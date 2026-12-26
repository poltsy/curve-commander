package main

import (
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"
)

// restrictSocket gates the agent's root-powered ops behind one user: when the
// user exists the socket is group-owned by them (0660), otherwise owner-only
// (0600). Without this, the world-writable socket would be a local root
// escalation via the unrestricted read-file op.
func TestRestrictSocket(t *testing.T) {
	// Unknown user -> owner-only fallback.
	p := filepath.Join(t.TempDir(), "sock")
	if err := os.WriteFile(p, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := restrictSocket(p, "curve-commander-does-not-exist"); err != nil {
		t.Fatal(err)
	}
	if mode := socketMode(t, p); mode != 0o600 {
		t.Errorf("unknown user: mode = %04o, want 0600", mode)
	}

	// Known user (the test runner) -> group-owned, 0660.
	self, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	p2 := filepath.Join(t.TempDir(), "sock")
	if err := os.WriteFile(p2, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := restrictSocket(p2, self.Username); err != nil {
		t.Fatal(err)
	}
	if mode := socketMode(t, p2); mode != 0o660 {
		t.Errorf("known user: mode = %04o, want 0660", mode)
	}
}

// peerAllowed is the second access gate: even when the socket file mode lets
// a connection through, only the expected user (or root) may issue ops.
func TestPeerAllowed(t *testing.T) {
	self, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	selfUID, err := strconv.Atoi(self.Uid)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	got := make(chan []bool, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr != nil {
			got <- nil
			return
		}
		defer c.Close()
		res := []bool{peerAllowed(c, selfUID), peerAllowed(c, -1)}
		if selfUID != 0 {
			// A different uid must be rejected; root peers always pass.
			res = append(res, !peerAllowed(c, selfUID+4242))
		}
		got <- res
	}()
	c, derr := net.Dial("unix", ln.Addr().String())
	if derr != nil {
		t.Fatal(derr)
	}
	defer c.Close()
	res := <-got
	if res == nil {
		t.Fatal("accept failed")
	}
	if !res[0] {
		t.Error("peerAllowed(self) = false, want true")
	}
	if !res[1] {
		t.Error("peerAllowed(disabled) = false, want true")
	}
	if selfUID != 0 && !res[2] {
		t.Error("peerAllowed(other uid) = true, want false")
	}
}

// validSysfsName is the agent's filesystem trust boundary for the semantic
// ops: the agent joins names onto its own class roots, so a name must be a
// single safe path element.
func TestValidSysfsName(t *testing.T) {
	ok := []string{"hwmon0", "intel-rapl:0", "energy_uj", "a-b"}
	for _, n := range ok {
		if !validSysfsName(n) {
			t.Errorf("validSysfsName(%q) = false, want true", n)
		}
	}
	bad := []string{"", ".", "..", "a/b", "/sys/class/hwmon", "a//b", "a/", "../x", " ./x"}
	for _, n := range bad {
		if validSysfsName(n) {
			t.Errorf("validSysfsName(%q) = true, want false", n)
		}
	}
}

// The hwmon ops reject bad arguments before touching the filesystem.
func TestHwmonFileOpRejectsBadArgs(t *testing.T) {
	bad := [][]string{
		{},
		{"hwmon0"},
		{"../etc", "1"},
		{"a/b", "1"},
		{"hwmon0", "zero"},
		{"hwmon0", "0"},
		{"hwmon0", "-1"},
		{"hwmon0", "1", "not-an-int"},
	}
	for _, args := range bad {
		if _, err := hwmonFileOp(args, "temp%d_input"); err == nil {
			t.Errorf("hwmonFileOp(%v) = ok, want rejection", args)
		}
	}
}

func socketMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}
