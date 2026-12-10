//go:build darwin

package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// startTestHelper serves on a temp socket. The fake core is `sleep`, so the
// tests exercise the protocol and process ownership without root or network.
func startTestHelper(t *testing.T, allowedUID uint32) (*helperServer, string) {
	t.Helper()
	// Unix socket paths are short on macOS; t.TempDir() can exceed the limit.
	dir, err := os.MkdirTemp("/tmp", "zh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	server := newHelperServer(dir, allowedUID, func(string) *exec.Cmd {
		return exec.Command("/bin/sleep", "30")
	})
	socket := filepath.Join(dir, "h.sock")
	listener, err := listenHelperSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	go server.serve(listener)
	t.Cleanup(func() {
		listener.Close()
		server.stop()
	})
	return server, socket
}

type testHelperClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func dialTestHelper(t *testing.T, socket string) *testHelperClient {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &testHelperClient{conn: conn, reader: bufio.NewReader(conn)}
}

func (c *testHelperClient) call(t *testing.T, request map[string]any) (helperResponse, error) {
	t.Helper()
	line, _ := json.Marshal(request)
	if _, err := c.conn.Write(append(line, '\n')); err != nil {
		return helperResponse{}, err
	}
	c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := c.reader.ReadBytes('\n')
	if err != nil {
		return helperResponse{}, err
	}
	var response helperResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	return response, nil
}

func waitHelperStopped(t *testing.T, server *helperServer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for server.status().Running {
		if time.Now().After(deadline) {
			t.Fatal("core still running")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHelperProtocolStartStatusStop(t *testing.T) {
	server, socket := startTestHelper(t, uint32(os.Getuid()))
	client := dialTestHelper(t, socket)

	hello, err := client.call(t, map[string]any{"op": "hello", "version": helperProtocolVersion})
	if err != nil || !hello.OK || hello.Protocol != helperProtocolVersion {
		t.Fatalf("hello: %+v %v", hello, err)
	}
	if old, _ := client.call(t, map[string]any{"op": "hello", "version": 99}); old.OK {
		t.Fatal("accepted an unknown protocol version")
	}

	refused, _ := client.call(t, map[string]any{"op": "start", "config": json.RawMessage(`{"log":{"output":"/tmp/x"}}`)})
	if refused.OK || refused.Running {
		t.Fatalf("started a refused config: %+v", refused)
	}

	started, err := client.call(t, map[string]any{"op": "start", "config": json.RawMessage(helperAppConfig)})
	if err != nil || !started.OK || !started.Running || started.PID == 0 {
		t.Fatalf("start: %+v %v", started, err)
	}
	info, err := os.Stat(filepath.Join(server.runDir, "config.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("staged config: %v %v", info, err)
	}

	restarted, _ := client.call(t, map[string]any{"op": "start", "config": json.RawMessage(helperAppConfig)})
	if !restarted.Running || restarted.PID == started.PID {
		t.Fatalf("restart kept the old core: %+v", restarted)
	}

	stopped, _ := client.call(t, map[string]any{"op": "stop"})
	if !stopped.OK || stopped.Running {
		t.Fatalf("stop: %+v", stopped)
	}
}

func TestHelperStopsTheCoreWhenItsOwnerDisconnects(t *testing.T) {
	server, socket := startTestHelper(t, uint32(os.Getuid()))
	client := dialTestHelper(t, socket)
	started, _ := client.call(t, map[string]any{"op": "start", "config": json.RawMessage(helperAppConfig)})
	if !started.Running {
		t.Fatalf("start: %+v", started)
	}
	// A second client (e.g. a status probe) closing must not stop the core.
	probe := dialTestHelper(t, socket)
	if status, _ := probe.call(t, map[string]any{"op": "status"}); !status.Running {
		t.Fatal("probe sees no core")
	}
	probe.conn.Close()
	time.Sleep(100 * time.Millisecond)
	if !server.status().Running {
		t.Fatal("a non-owner disconnect stopped the core")
	}
	client.conn.Close()
	waitHelperStopped(t, server)
}

func TestHelperRejectsOtherUsers(t *testing.T) {
	_, socket := startTestHelper(t, uint32(os.Getuid())+1)
	client := dialTestHelper(t, socket)
	if _, err := client.call(t, map[string]any{"op": "hello", "version": helperProtocolVersion}); err == nil {
		t.Fatal("a different uid got an answer")
	}
}
