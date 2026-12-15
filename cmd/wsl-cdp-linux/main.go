package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type toolParams struct {
	Name string `json:"name"`
}

type toolName struct {
	Name string `json:"name"`
}

const (
	probeTimeout = 200 * time.Millisecond
	pollInterval = 100 * time.Millisecond
	startTimeout = 8 * time.Second
	stopTimeout  = 5 * time.Second
)

const (
	lifecycleStatus = "browser_status"
	lifecycleStart  = "browser_start"
	lifecycleStop   = "browser_stop"
)

var lifecycleTools = buildLifecycleTools()

func buildLifecycleTools() []json.RawMessage {
	defs := []map[string]any{
		{
			"name":        lifecycleStatus,
			"description": "Check whether the Windows Edge CDP browser instance (dedicated profile %USERPROFILE%\\.wsl-cdp) is running and reachable. Does not start the browser.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        lifecycleStart,
			"description": "Launch the Windows Edge CDP browser instance with the dedicated .wsl-cdp profile if it is not already running. Other browser tools also auto-start it when needed.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        lifecycleStop,
			"description": "Close the Windows Edge CDP browser instance started for the .wsl-cdp profile and release the debugging port. Does not affect the user's normal Edge windows.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
	out := make([]json.RawMessage, 0, len(defs))
	for _, d := range defs {
		b, err := json.Marshal(d)
		if err != nil {
			panic(err)
		}
		out = append(out, b)
	}
	return out
}

func isLifecycleTool(name string) bool {
	return name == lifecycleStatus || name == lifecycleStart || name == lifecycleStop
}

func injectLifecycleTools(raw []byte) []byte {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return raw
	}
	resRaw, ok := msg["result"]
	if !ok {
		return raw
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return raw
	}
	toolsRaw, ok := res["tools"]
	if !ok {
		return raw
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(toolsRaw, &tools); err != nil {
		return raw
	}
	for _, t := range tools {
		var n toolName
		if json.Unmarshal(t, &n) == nil && n.Name == lifecycleStatus {
			return raw
		}
	}
	tools = append(tools, lifecycleTools...)
	patchedTools, err := json.Marshal(tools)
	if err != nil {
		return raw
	}
	res["tools"] = patchedTools
	patchedRes, err := json.Marshal(res)
	if err != nil {
		return raw
	}
	msg["result"] = patchedRes
	patched, err := json.Marshal(msg)
	if err != nil {
		return raw
	}
	return patched
}

type bridge struct {
	cdpURL     string
	listenAddr string
	port       string
	winExe     string
	dataDir    string

	out   io.Writer
	outMu sync.Mutex

	lifeMu       sync.Mutex
	clientClosed atomic.Bool
}

func newBridge() (*bridge, error) {
	host := os.Getenv("WSL_CDP_HOST")
	if host == "" {
		var err error
		host, err = linuxGatewayIP()
		if err != nil {
			return nil, err
		}
	}
	port := os.Getenv("WSL_CDP_PORT")
	if port == "" {
		port = "9222"
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		return nil, fmt.Errorf("invalid WSL_CDP_PORT %q", port)
	}
	exe := os.Getenv("WSL_CDP_WIN_EXE")
	if exe == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		exe = filepath.Join(filepath.Dir(self), "wsl-cdp-win.exe")
	}
	listenAddr := net.JoinHostPort(host, port)
	return &bridge{
		cdpURL:     "http://" + listenAddr,
		listenAddr: listenAddr,
		port:       port,
		winExe:     exe,
		dataDir:    os.Getenv("WSL_CDP_DATA_DIR"),
		out:        os.Stdout,
	}, nil
}

func linuxGatewayIP() (string, error) {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return "", fmt.Errorf("read /proc/net/route: %w", err)
	}
	defer f.Close()
	return parseGatewayRoutes(f)
}

func parseGatewayRoutes(r io.Reader) (string, error) {
	scanner := bufio.NewScanner(r)
	first := true
	for scanner.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || flags&0x2 == 0 {
			continue
		}
		gw, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil {
			continue
		}
		ip := net.IPv4(byte(gw), byte(gw>>8), byte(gw>>16), byte(gw>>24))
		return ip.String(), nil
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", errors.New("no default gateway found in /proc/net/route")
}

var cdpProbeClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
}

func isCDPReady(cdpURL string) bool {
	return isCDPReadyWithin(cdpURL, probeTimeout)
}

func isCDPReadyWithin(cdpURL string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdpURL+"/json/version", nil)
	if err != nil {
		return false
	}
	resp, err := cdpProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func clampDuration(d, limit time.Duration) time.Duration {
	if d > limit {
		return limit
	}
	return d
}

func (b *bridge) writeLine(line []byte) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	buf := make([]byte, 0, len(line)+1)
	buf = append(buf, line...)
	buf = append(buf, '\n')
	_, err := b.out.Write(buf)
	return err
}

func (b *bridge) writeJSON(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.writeLine(line)
}

func (b *bridge) respondToolResult(id json.RawMessage, text string, isError bool) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
			"isError": isError,
		},
	}
	if err := b.writeJSON(resp); err != nil {
		log.Printf("write tool result: %v", err)
	}
}

func hasID(id json.RawMessage) bool {
	return len(id) > 0 && string(id) != "null"
}

func (b *bridge) helperArgs(cmd string) []string {
	args := []string{cmd, "-port", b.port}
	if b.dataDir != "" {
		args = append(args, "-data-dir", b.dataDir)
	}
	return args
}

func (b *bridge) launchAndWaitLocked(deadline time.Time) error {
	info, err := os.Stat(b.winExe)
	if err != nil {
		return fmt.Errorf("Windows helper %s not found: %w", b.winExe, err)
	}
	if info.IsDir() {
		return fmt.Errorf("Windows helper path is a directory: %s", b.winExe)
	}
	args := append(b.helperArgs("serve"), "-listen", b.listenAddr)
	cmd := exec.Command(b.winExe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch helper: %w", err)
	}
	helperDone := make(chan error, 1)
	go func() {
		helperDone <- cmd.Wait()
	}()

	for {
		if helperDone != nil {
			select {
			case err := <-helperDone:
				helperDone = nil
				if err != nil {
					return fmt.Errorf("helper exited before CDP became ready: %v", err)
				}
			default:
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timeout waiting %s for Edge CDP at %s", startTimeout, b.cdpURL)
		}
		if isCDPReadyWithin(b.cdpURL, clampDuration(probeTimeout, remaining)) {
			return nil
		}
		if helperDone != nil {
			select {
			case err := <-helperDone:
				helperDone = nil
				if err != nil {
					return fmt.Errorf("helper exited before CDP became ready: %v", err)
				}
			default:
			}
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timeout waiting %s for Edge CDP at %s", startTimeout, b.cdpURL)
		}
		time.Sleep(clampDuration(pollInterval, remaining))
	}
}

func (b *bridge) ensureBrowserLocked() error {
	deadline := time.Now().Add(startTimeout)
	if isCDPReadyWithin(b.cdpURL, clampDuration(probeTimeout, time.Until(deadline))) {
		return nil
	}
	return b.launchAndWaitLocked(deadline)
}

func (b *bridge) ensureBrowser() error {
	b.lifeMu.Lock()
	defer b.lifeMu.Unlock()
	return b.ensureBrowserLocked()
}

func (b *bridge) stopBrowser() error {
	deadline := time.Now().Add(stopTimeout)
	if _, err := os.Stat(b.winExe); err != nil {
		if !isCDPReadyWithin(b.cdpURL, clampDuration(probeTimeout, time.Until(deadline))) {
			return nil
		}
		return fmt.Errorf("Windows helper %s not found: %w", b.winExe, err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.winExe, b.helperArgs("stop")...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("helper stop timed out after %s", stopTimeout)
		}
		return fmt.Errorf("helper stop failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("browser still reachable at %s after %s stop timeout", b.cdpURL, stopTimeout)
		}
		if !isCDPReadyWithin(b.cdpURL, clampDuration(probeTimeout, remaining)) {
			return nil
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("browser still reachable at %s after %s stop timeout", b.cdpURL, stopTimeout)
		}
		time.Sleep(clampDuration(pollInterval, remaining))
	}
}

func (b *bridge) statusText() string {
	running := isCDPReady(b.cdpURL)
	res := map[string]any{"running": running, "cdpUrl": b.cdpURL}
	line, _ := json.Marshal(res)
	return string(line)
}

func (b *bridge) handleLifecycleCall(id json.RawMessage, name string) {
	switch name {
	case lifecycleStatus:
		b.respondToolResult(id, b.statusText(), false)
	case lifecycleStart:
		b.lifeMu.Lock()
		err := b.ensureBrowserLocked()
		b.lifeMu.Unlock()
		if err != nil {
			b.respondToolResult(id, fmt.Sprintf("Failed to start browser: %v", err), true)
			return
		}
		b.respondToolResult(id, b.statusText(), false)
	case lifecycleStop:
		b.lifeMu.Lock()
		err := b.stopBrowser()
		b.lifeMu.Unlock()
		if err != nil {
			b.respondToolResult(id, fmt.Sprintf("Failed to stop browser: %v", err), true)
			return
		}
		b.respondToolResult(id, b.statusText(), false)
	}
}

func (b *bridge) handleClientLine(line []byte, child *childProcess) {
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err == nil && msg.Method == "tools/call" {
		var p toolParams
		if err := json.Unmarshal(msg.Params, &p); err == nil && isLifecycleTool(p.Name) {
			if hasID(msg.ID) {
				b.handleLifecycleCall(msg.ID, p.Name)
			}
			return
		}
		if err := b.ensureBrowser(); err != nil {
			if hasID(msg.ID) {
				b.respondToolResult(msg.ID, fmt.Sprintf("Failed to start browser: %v", err), true)
			}
			return
		}
	}
	if err := child.write(append(append([]byte{}, line...), '\n')); err != nil {
		log.Printf("write to chrome-devtools-mcp: %v", err)
	}
}

func (b *bridge) readClient(r io.Reader, child *childProcess) {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimRight(line, "\r\n"); len(trimmed) > 0 {
			b.handleClientLine(trimmed, child)
		}
		if err != nil {
			b.clientClosed.Store(true)
			child.closeStdin()
			return
		}
	}
}

func (b *bridge) readChildOutput(r io.Reader) {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimRight(line, "\r\n"); len(trimmed) > 0 {
			if werr := b.writeLine(injectLifecycleTools(trimmed)); werr != nil {
				log.Printf("write stdout: %v", werr)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type childProcess struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	inMu    sync.Mutex
	done    chan struct{}
	exitErr error
	once    sync.Once
}

func (c *childProcess) write(p []byte) error {
	c.inMu.Lock()
	defer c.inMu.Unlock()
	_, err := c.in.Write(p)
	return err
}

func (c *childProcess) closeStdin() {
	c.inMu.Lock()
	defer c.inMu.Unlock()
	_ = c.in.Close()
}

func (c *childProcess) close() {
	c.once.Do(func() {
		c.closeStdin()
		select {
		case <-c.done:
			return
		case <-time.After(2 * time.Second):
		}
		if c.cmd.Process != nil {
			_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-c.done:
				return
			case <-time.After(time.Second):
			}
			_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
			<-c.done
		}
	})
}

func chromeDevtoolsCommand(cdpURL string) (string, []string) {
	if custom := strings.TrimSpace(os.Getenv("WSL_CDP_CHROME_CMD")); custom != "" {
		parts := strings.Fields(custom)
		return parts[0], append(parts[1:], "--browserUrl", cdpURL)
	}
	return "npx", []string{"-y", "chrome-devtools-mcp@latest", "--browserUrl", cdpURL}
}

func (b *bridge) startChild() (*childProcess, error) {
	name, args := chromeDevtoolsCommand(b.cdpURL)
	cmd := exec.Command(name, args...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	cp := &childProcess{
		cmd:  cmd,
		in:   stdin,
		done: make(chan struct{}),
	}
	go func() {
		cp.exitErr = cmd.Wait()
		close(cp.done)
	}()
	go b.readChildOutput(stdout)
	return cp, nil
}

func run() error {
	b, err := newBridge()
	if err != nil {
		return err
	}
	cp, err := b.startChild()
	if err != nil {
		return err
	}
	defer cp.close()

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		b.readClient(os.Stdin, cp)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case <-clientDone:
		cp.close()
		return nil
	case <-cp.done:
		if b.clientClosed.Load() {
			return nil
		}
		return fmt.Errorf("chrome-devtools-mcp exited: %v", cp.exitErr)
	case sig := <-sigCh:
		log.Printf("received %s, shutting down", sig)
		cp.close()
		return nil
	}
}

func main() {
	log.SetFlags(log.LstdFlags)
	if err := run(); err != nil {
		log.Printf("wsl-cdp: %v", err)
		os.Exit(1)
	}
}
