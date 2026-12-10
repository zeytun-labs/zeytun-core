//go:build darwin

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

// The privileged helper is a launchd daemon that owns the root core on
// macOS. The app installs it once (one admin prompt) and then sends intents
// over a unix socket: start this config, stop, report status. The helper
// validates every config (helper_policy.go), stages it in its own root-owned
// directory and runs `zeytun-core run` on it as a child, so the app never
// needs another password and the core stays root across TUN on/off.

const helperProtocolVersion = 1

// helperMaxRequest bounds one request line. Configs with large
// subscriptions are a few MB at most.
const helperMaxRequest = 32 << 20

// helperOutputLines is how many core output lines status reports.
const helperOutputLines = 8

var (
	helperSocketPath string
	helperAllowedUID int
)

var commandHelper = &cobra.Command{
	Use:    "helper",
	Short:  "Run the privileged helper (started by launchd)",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runHelper(); err != nil {
			log.Fatal(err)
		}
	},
}

func init() {
	commandHelper.Flags().StringVar(&helperSocketPath, "socket", "", "unix socket path, inside a root-owned directory")
	commandHelper.Flags().IntVar(&helperAllowedUID, "uid", -1, "the only user id allowed to connect")
	mainCommand.AddCommand(commandHelper)
}

func runHelper() error {
	if os.Getuid() != 0 || os.Geteuid() != 0 {
		return E.New("the helper must be started by launchd as root")
	}
	if helperSocketPath == "" || !filepath.IsAbs(helperSocketPath) {
		return E.New("--socket must be an absolute path")
	}
	if helperAllowedUID <= 0 {
		return E.New("--uid must name the user allowed to connect")
	}
	runDir := filepath.Dir(helperSocketPath)
	if err := validateHelperRunDir(runDir); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return E.Cause(err, "locate the core executable")
	}
	server := newHelperServer(runDir, uint32(helperAllowedUID), func(configPath string) *exec.Cmd {
		return exec.Command(executable, "run", "-c", configPath, "--disable-color")
	})
	listener, err := listenHelperSocket(helperSocketPath)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer server.stop()
	return server.serve(listener)
}

// validateHelperRunDir requires the directory that holds the socket, the
// staged config and the cache to be root-owned and not writable by others.
func validateHelperRunDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return E.Cause(err, "stat helper directory")
	}
	if !info.IsDir() {
		return E.New("helper directory ", dir, " is not a directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return E.New("cannot read owner of ", dir)
	}
	return validateTrustedOwner("helper directory", dir, stat.Uid, info.Mode())
}

func listenHelperSocket(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, E.New("refusing to replace non-socket ", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, E.Cause(err, "remove stale socket")
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, E.Cause(err, "listen on helper socket")
	}
	// The directory is root-owned; the peer uid check below decides who may
	// talk, so the socket itself is open to connect.
	if err := os.Chmod(path, 0o666); err != nil {
		listener.Close()
		return nil, E.Cause(err, "chmod helper socket")
	}
	return listener, nil
}

type helperRequest struct {
	Op      string          `json:"op"`
	Version int             `json:"version,omitempty"`
	Config  json.RawMessage `json:"config,omitempty"`
}

type helperResponse struct {
	OK       bool     `json:"ok"`
	Error    string   `json:"error,omitempty"`
	Protocol int      `json:"protocol,omitempty"`
	Version  string   `json:"version,omitempty"`
	Running  bool     `json:"running"`
	PID      int      `json:"pid,omitempty"`
	Output   []string `json:"output,omitempty"`
	LastExit string   `json:"last_exit,omitempty"`
}

type helperServer struct {
	runDir      string
	allowedUID  uint32
	coreCommand func(configPath string) *exec.Cmd

	// ops serializes start/stop: stopLocked drops access while it waits.
	ops      sync.Mutex
	access   sync.Mutex
	child    *exec.Cmd
	exited   chan struct{}
	owner    net.Conn
	output   []string
	lastExit string
}

func newHelperServer(runDir string, allowedUID uint32, coreCommand func(string) *exec.Cmd) *helperServer {
	return &helperServer{runDir: runDir, allowedUID: allowedUID, coreCommand: coreCommand}
}

func (s *helperServer) serve(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handle(conn)
	}
}

func (s *helperServer) handle(conn net.Conn) {
	defer conn.Close()
	uid, err := helperPeerUID(conn)
	if err != nil || uid != s.allowedUID {
		return
	}
	// The core belongs to the connection that started it: when the app
	// quits or crashes, its connection closes and the core stops with it.
	defer s.releaseOwner(conn)
	reader := bufio.NewReaderSize(conn, 64<<10)
	encoder := json.NewEncoder(conn)
	for {
		line, err := readHelperLine(reader)
		if err != nil {
			return
		}
		var request helperRequest
		var response helperResponse
		if err := json.Unmarshal(line, &request); err != nil {
			response = helperResponse{Error: "malformed request"}
		} else {
			response = s.dispatch(conn, request)
		}
		if encoder.Encode(response) != nil {
			return
		}
	}
}

func readHelperLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > helperMaxRequest {
			return nil, E.New("request too large")
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func (s *helperServer) dispatch(conn net.Conn, request helperRequest) helperResponse {
	switch request.Op {
	case "hello":
		if request.Version != helperProtocolVersion {
			return helperResponse{Error: "unsupported helper protocol", Protocol: helperProtocolVersion, Version: C.Version}
		}
		return helperResponse{OK: true, Protocol: helperProtocolVersion, Version: C.Version}
	case "start":
		if err := s.start(conn, request.Config); err != nil {
			response := s.status()
			response.OK = false
			response.Error = err.Error()
			return response
		}
		response := s.status()
		response.OK = true
		return response
	case "stop":
		s.stop()
		response := s.status()
		response.OK = true
		return response
	case "status":
		response := s.status()
		response.OK = true
		return response
	default:
		return helperResponse{Error: "unknown op " + request.Op}
	}
}

func (s *helperServer) start(conn net.Conn, raw json.RawMessage) error {
	config, err := validateHelperConfig(raw)
	if err != nil {
		return err
	}
	s.ops.Lock()
	defer s.ops.Unlock()
	s.access.Lock()
	defer s.access.Unlock()
	s.stopLocked()
	configPath := filepath.Join(s.runDir, "config.json")
	if err := writeHelperFile(s.runDir, configPath, config); err != nil {
		return err
	}
	cmd := s.coreCommand(configPath)
	cmd.Dir = s.runDir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	s.output = nil
	s.lastExit = ""
	if err := cmd.Start(); err != nil {
		return E.Cause(err, "start core")
	}
	exited := make(chan struct{})
	var readers sync.WaitGroup
	readers.Add(2)
	go s.collect(stdout, &readers)
	go s.collect(stderr, &readers)
	go func() {
		readers.Wait()
		err := cmd.Wait()
		s.access.Lock()
		if s.child == cmd {
			s.child = nil
			s.owner = nil
			if err != nil {
				s.lastExit = err.Error()
			} else {
				s.lastExit = "exit status 0"
			}
		}
		s.access.Unlock()
		close(exited)
	}()
	s.child = cmd
	s.exited = exited
	s.owner = conn
	return nil
}

// writeHelperFile stages content root:wheel 0600 by atomic rename, so the
// core's root-owned-config check always sees a complete file.
func writeHelperFile(dir string, path string, content []byte) error {
	temp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return E.Cause(err, "stage config")
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return E.Cause(err, "stage config")
	}
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return E.Cause(err, "stage config")
	}
	if err := temp.Close(); err != nil {
		return E.Cause(err, "stage config")
	}
	return os.Rename(name, path)
}

func (s *helperServer) collect(pipe io.Reader, readers *sync.WaitGroup) {
	defer readers.Done()
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		s.access.Lock()
		s.output = append(s.output, line)
		if len(s.output) > helperOutputLines {
			s.output = s.output[len(s.output)-helperOutputLines:]
		}
		s.access.Unlock()
	}
}

func (s *helperServer) stop() {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.access.Lock()
	defer s.access.Unlock()
	s.stopLocked()
}

// stopLocked asks the core to shut down, then kills it after a grace period.
// A clean SIGTERM lets the core close its listeners itself.
func (s *helperServer) stopLocked() {
	cmd, exited := s.child, s.exited
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	s.access.Unlock()
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}
	s.access.Lock()
	if s.child == cmd {
		s.child = nil
		s.owner = nil
	}
}

func (s *helperServer) releaseOwner(conn net.Conn) {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.access.Lock()
	defer s.access.Unlock()
	if s.owner == conn {
		s.stopLocked()
	}
}

func (s *helperServer) status() helperResponse {
	s.access.Lock()
	defer s.access.Unlock()
	response := helperResponse{
		Protocol: helperProtocolVersion,
		Version:  C.Version,
		Output:   append([]string(nil), s.output...),
		LastExit: s.lastExit,
	}
	if s.child != nil && s.child.Process != nil {
		response.Running = true
		response.PID = s.child.Process.Pid
	}
	return response
}

// helperPeerUID reads the connecting process's effective uid from the
// kernel (LOCAL_PEERCRED), which the peer cannot forge.
func helperPeerUID(conn net.Conn) (uint32, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, E.New("not a unix socket")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		cred    *unix.Xucred
		credErr error
	)
	err = raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	})
	if err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}
