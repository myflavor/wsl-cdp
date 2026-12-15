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

type toolRef struct {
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

var lifecycleTools = []json.RawMessage{
	json.RawMessage(`{"name":"browser_status","description":"Check whether the Windows Edge CDP browser instance (dedicated profile %USERPROFILE%\\.wsl-cdp) is running and reachable. Does not start the browser.","inputSchema":{"type":"object","properties":{}}}`),
	json.RawMessage(`{"name":"browser_start","description":"Launch the Windows Edge CDP browser instance with the dedicated .wsl-cdp profile if it is not already running. Other browser tools also auto-start it when needed.","inputSchema":{"type":"object","properties":{}}}`),
	json.RawMessage(`{"name":"browser_stop","description":"Close the Windows Edge CDP browser instance started for the .wsl-cdp profile and release the debugging port. Does not affect the user's normal Edge windows.","inputSchema":{"type":"object","properties":{}}}`),
}

func isLifecycleTool(name string) bool {
	return name == lifecycleStatus || name == lifecycleStart || name == lifecycleStop
}

func injectLifecycleTools(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`"tools"`)) {
		return raw
	}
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
		var n toolRef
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

func (b *bridge) writeLine(line []byte) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	buf := make([]byte, len(line)+1)
	copy(buf, line)
	buf[len(line)] = '\n'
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

	checkHelper := func() error {
		if helperDone == nil {
			return nil
		}
		select {
		case err := <-helperDone:
			helperDone = nil
			if err != nil {
				return fmt.Errorf("helper exited before CDP became ready: %v", err)
			}
		default:
		}
		return nil
	}
	timeoutErr := fmt.Errorf("timeout waiting %s for Edge CDP at %s", startTimeout, b.cdpURL)
	if wait := min(pollInterval, time.Until(deadline)); wait > 0 {
		time.Sleep(wait)
	}
	for {
		if err := checkHelper(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr
		}
		if isCDPReadyWithin(b.cdpURL, min(probeTimeout, remaining)) {
			return nil
		}
		if err := checkHelper(); err != nil {
			return err
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr
		}
		time.Sleep(min(pollInterval, remaining))
	}
}

func (b *bridge) ensureBrowserLocked() error {
	deadline := time.Now().Add(startTimeout)
	if isCDPReadyWithin(b.cdpURL, min(probeTimeout, time.Until(deadline))) {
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
		if !isCDPReadyWithin(b.cdpURL, min(probeTimeout, time.Until(deadline))) {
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
	timeoutErr := fmt.Errorf("browser still reachable at %s after %s stop timeout", b.cdpURL, stopTimeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr
		}
		if !isCDPReadyWithin(b.cdpURL, min(probeTimeout, remaining)) {
			return nil
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return timeoutErr
		}
		time.Sleep(min(pollInterval, remaining))
	}
}

func (b *bridge) statusJSON(running bool) string {
	line, _ := json.Marshal(map[string]any{"running": running, "cdpUrl": b.cdpURL})
	return string(line)
}

func (b *bridge) statusText() string {
	return b.statusJSON(isCDPReady(b.cdpURL))
}

func (b *bridge) handleLifecycleCall(id json.RawMessage, name string) {
	if name == lifecycleStatus {
		b.respondToolResult(id, b.statusText(), false)
		return
	}
	b.lifeMu.Lock()
	var err error
	if name == lifecycleStart {
		err = b.ensureBrowserLocked()
	} else {
		err = b.stopBrowser()
	}
	b.lifeMu.Unlock()
	if err != nil {
		verb := "start"
		if name == lifecycleStop {
			verb = "stop"
		}
		b.respondToolResult(id, fmt.Sprintf("Failed to %s browser: %v", verb, err), true)
		return
	}
	b.respondToolResult(id, b.statusJSON(name == lifecycleStart), false)
}

func (b *bridge) handleClientLine(line []byte, child *childProcess) {
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err == nil && msg.Method == "tools/call" {
		var p toolRef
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
	if err := child.writeLine(line); err != nil {
		log.Printf("write to chrome-devtools-mcp: %v", err)
	}
}

func forEachLine(r io.Reader, fn func([]byte)) {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimRight(line, "\r\n"); len(trimmed) > 0 {
			fn(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (b *bridge) readClient(r io.Reader, child *childProcess) {
	forEachLine(r, func(line []byte) {
		b.handleClientLine(line, child)
	})
	b.clientClosed.Store(true)
	child.closeStdin()
}

func (b *bridge) readChildOutput(r io.Reader) {
	forEachLine(r, func(line []byte) {
		if err := b.writeLine(injectLifecycleTools(line)); err != nil {
			log.Printf("write stdout: %v", err)
		}
	})
}

type childProcess struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	done    chan struct{}
	exitErr error
	once    sync.Once
}

func (c *childProcess) writeLine(line []byte) error {
	_, err := c.in.Write(append(line, '\n'))
	return err
}

func (c *childProcess) closeStdin() {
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
			select {
			case <-c.done:
			case <-time.After(time.Second):
			}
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
		b.readChildOutput(stdout)
		cp.exitErr = cmd.Wait()
		close(cp.done)
	}()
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
