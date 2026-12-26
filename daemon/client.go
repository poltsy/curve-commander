package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// agentClient is the daemon's only path to hardware: every NVML read/write
// and hwmon file access is an op sent over the Unix socket to the root agent.
// The daemon itself never imports NVML and never writes to /sys.
type agentClient struct {
	addr string
	mu   sync.Mutex // serialize request/response over the one connection
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
}

// agent is the daemon's one connection to the root hardware agent, dialed
// once in run() before anything touches hardware. Every hardware read and
// write in this binary goes through it; the daemon never opens a device,
// never touches NVML and never writes to /sys itself.
var agent *agentClient

// defaultAgentSocket is where the root agent listens unless overridden.
const defaultAgentSocket = "/run/curve-commander-agent.sock"

// isENOENT reports whether an agent error is the sentinel the agent returns
// for a write op whose target file does not exist (some hwmon chips expose a
// writable pwm%d but no pwm%d_enable; that ENOENT is expected).
func isENOENT(err error) bool {
	return err != nil && err.Error() == "ENOENT"
}

// agentSocketPath returns the agent's socket path: CC_AGENT_SOCKET or the
// system default.
func agentSocketPath() string {
	if v := os.Getenv("CC_AGENT_SOCKET"); v != "" {
		return v
	}
	return defaultAgentSocket
}

// dialAgent connects to the agent, retrying until timeout elapses: an
// early-boot service start waits for the agent (and through it the driver)
// instead of failing or sleeping blind. A permission denial is not a
// not-yet-up state: it is surfaced immediately instead of being retried
// until the timeout.
func dialAgent(addr string, timeout, interval time.Duration) (*agentClient, error) {
	deadline := time.Now().Add(timeout)
	var err error
	for {
		if c, cerr := connectAgent(addr); cerr == nil {
			return c, nil
		} else {
			err = cerr
			if errors.Is(cerr, os.ErrPermission) {
				return nil, cerr
			}
		}
		if !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(interval)
	}
}

func connectAgent(addr string) (*agentClient, error) {
	conn, err := net.DialTimeout("unix", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return &agentClient{
		addr: addr,
		conn: conn,
		r:    bufio.NewReader(conn),
		w:    bufio.NewWriter(conn),
	}, nil
}

// do sends one request line and returns the OK payload. On an I/O failure it
// reconnects once and retries, so an agent restart doesn't kill the daemon.
func (c *agentClient) do(op string, args ...string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, a := range args {
		if strings.ContainsAny(a, " \t\n\r") {
			return "", fmt.Errorf("agent arg %d contains whitespace: %q", i, a)
		}
	}
	line := op
	if len(args) > 0 {
		line += " " + strings.Join(args, " ")
	}
	line += "\n"

	resp, err := c.exchange(line)
	if err != nil {
		c.closeConn()
		if rerr := c.redial(); rerr != nil {
			return "", err
		}
		if resp, err = c.exchange(line); err != nil {
			return "", err
		}
	}
	return parseAgentResponse(resp)
}

func (c *agentClient) exchange(line string) (string, error) {
	if _, err := c.w.WriteString(line); err != nil {
		return "", err
	}
	if err := c.w.Flush(); err != nil {
		return "", err
	}
	resp, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(resp, "\r\n"), nil
}

func (c *agentClient) redial() error {
	c.closeConn()
	conn, err := net.DialTimeout("unix", c.addr, 5*time.Second)
	if err != nil {
		return err
	}
	c.conn = conn
	c.r = bufio.NewReader(conn)
	c.w = bufio.NewWriter(conn)
	return nil
}

func (c *agentClient) closeConn() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

// Close shuts the connection down; the agent keeps running.
func (c *agentClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeConn()
	return nil
}

func parseAgentResponse(line string) (string, error) {
	if payload, ok := strings.CutPrefix(line, "OK"); ok {
		return strings.TrimPrefix(payload, " "), nil
	}
	if msg, ok := strings.CutPrefix(line, "ERR"); ok {
		return "", errors.New(strings.TrimPrefix(msg, " "))
	}
	return "", fmt.Errorf("malformed agent response: %q", line)
}
