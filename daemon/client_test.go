package main

import (
	"bufio"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAgent is a minimal stand-in for the root agent: "echo" replies OK with
// the request's args joined back, "fail" replies ERR boom, "notsup" replies
// ERR not-supported, anything else ERR unknown-op.
func fakeAgent(t *testing.T) (addr string, stop func()) {
	t.Helper()
	addr = filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				close(done)
				return
			}
			go func() {
				defer conn.Close()
				sc := bufio.NewScanner(conn)
				w := bufio.NewWriter(conn)
				for sc.Scan() {
					fields := strings.Fields(sc.Text())
					var resp string
					switch fields[0] {
					case "echo":
						resp = "OK " + strings.Join(fields[1:], " ")
					case "fail":
						resp = "ERR boom"
					case "notsup":
						resp = "ERR not-supported"
					default:
						resp = "ERR unknown-op"
					}
					w.WriteString(resp + "\n")
					w.Flush()
				}
			}()
		}
	}()
	return addr, func() { ln.Close(); <-done }
}

func TestAgentClientRoundTrip(t *testing.T) {
	addr, stop := fakeAgent(t)
	defer stop()
	c, err := connectAgent(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if got, err := c.do("echo", "a", "b"); err != nil || got != "a b" {
		t.Fatalf("echo round-trip = (%q, %v), want (%q, nil)", got, err, "a b")
	}
	_, err = c.do("fail")
	if err == nil || err.Error() != "boom" {
		t.Fatalf("fail error = %v, want boom", err)
	}
	_, err = c.do("notsup")
	if !isNotSupported(err) {
		t.Fatalf("isNotSupported(%v) = false, want true for exact not-supported", err)
	}
	if isNotSupported(errors.New("boom")) || isNotSupported(nil) {
		t.Fatal("isNotSupported matched a non-matching error")
	}
	// Whitespace in args is rejected client-side, not sent to the agent.
	if _, err := c.do("echo", "bad arg"); err == nil {
		t.Fatal("do accepted an arg with whitespace")
	}
}

func TestAgentClientReconnectAfterAgentRestart(t *testing.T) {
	addr, stop := fakeAgent(t)
	c, err := connectAgent(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, err := c.do("echo", "before"); err != nil || got != "before" {
		t.Fatalf("first do = (%q, %v), want (before, nil)", got, err)
	}

	// Kill the agent, then bring a fresh one up on the same path. The client
	// must reconnect on the next do instead of failing permanently.
	stop()
	_, stop2 := fakeAgent(t)
	defer stop2()

	if got, err := c.do("echo", "after"); err != nil || got != "after" {
		t.Fatalf("do after agent restart = (%q, %v), want (after, nil)", got, err)
	}
}

func TestDialAgentFailsFastOnPermissionDenial(t *testing.T) {
	// Root bypasses socket permissions, so the denial can only be tested
	// unprivileged.
	if os.Geteuid() == 0 {
		t.Skip("running as root: socket permissions are not enforced")
	}
	addr := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(addr, 0o000); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err = dialAgent(addr, time.Minute, time.Millisecond)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("dialAgent error = %v, want EACCES", err)
	}
	// A denial must fail immediately, not burn the retry window.
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("dialAgent took %v on EACCES; want an immediate failure", elapsed)
	}
}
