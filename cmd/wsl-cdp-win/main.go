//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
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
	"syscall"
	"time"
	"unsafe"
)

type config struct {
	dataDir string
	edgeExe string
	port    int
	listen  string
}

func main() {
	os.Exit(run())
}

func run() int {
	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}

	defaultDataDir := filepath.Join(os.Getenv("USERPROFILE"), ".wsl-cdp")
	var cfg config
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.StringVar(&cfg.dataDir, "data-dir", defaultDataDir, "Edge user data directory")
	fs.StringVar(&cfg.edgeExe, "edge", defaultEdgeExe(), "path to msedge.exe")
	fs.IntVar(&cfg.port, "port", 9222, "Edge remote debugging port")
	fs.StringVar(&cfg.listen, "listen", "", "address to forward CDP to (default: WSL vEthernet IP:port)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if cfg.dataDir == "" || cfg.dataDir == ".wsl-cdp" {
		fmt.Fprintln(os.Stderr, "USERPROFILE is empty; pass -data-dir explicitly")
		return 2
	}
	cfg.dataDir = filepath.Clean(cfg.dataDir)

	switch cmd {
	case "serve":
		if err := serve(cfg); err != nil {
			log.Printf("error: %v", err)
			return 1
		}
	case "stop":
		if err := stop(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "status":
		running := probeLocal(cfg.port)
		fmt.Printf("{\"running\":%t,\"port\":%d,\"dataDir\":%q}\n", running, cfg.port, cfg.dataDir)
		if !running {
			return 1
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (use serve|stop|status)\n", cmd)
		return 2
	}
	return 0
}

func defaultEdgeExe() string {
	candidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("LOCALAPPDATA"), `Microsoft\Edge\Application\msedge.exe`),
	}
	for _, c := range candidates {
		if c == "" || c == `Microsoft\Edge\Application\msedge.exe` {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[0]
}

func serve(cfg config) error {
	if err := os.MkdirAll(cfg.dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", cfg.dataDir, err)
	}
	logFile, err := os.OpenFile(filepath.Join(cfg.dataDir, "wsl-cdp.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		defer logFile.Close()
		log.SetOutput(logFile)
	}
	log.SetFlags(log.LstdFlags)

	if cfg.listen == "" {
		ip, err := findWSLIP()
		if err != nil {
			return fmt.Errorf("resolve WSL host IP: %w (pass -listen)", err)
		}
		cfg.listen = net.JoinHostPort(ip, strconv.Itoa(cfg.port))
	}

	fwd, err := newForwarder(cfg.listen, fmt.Sprintf("127.0.0.1:%d", cfg.port))
	if err != nil {
		if isAddrInUse(err) {
			log.Printf("forwarder already active on %s; exiting", cfg.listen)
			return nil
		}
		return fmt.Errorf("listen on %s: %w", cfg.listen, err)
	}
	defer fwd.close()
	go fwd.serve()

	lock, err := acquireLifecycleMutex(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("acquire lifecycle mutex: %w", err)
	}

	owned := false
	var edgeDone chan struct{}
	var edgeExitErr error

	if !probeLocal(cfg.port) {
		edgeArgs := []string{
			"--remote-debugging-port=" + strconv.Itoa(cfg.port),
			"--user-data-dir=" + cfg.dataDir,
			"--no-first-run",
			"--no-default-browser-check",
			"about:blank",
		}
		edgeCmd := exec.Command(cfg.edgeExe, edgeArgs...)
		edgeCmd.Dir = cfg.dataDir
		if err := edgeCmd.Start(); err != nil {
			lock.release()
			return fmt.Errorf("start edge %s: %w", cfg.edgeExe, err)
		}
		owned = true
		edgeDone = make(chan struct{})
		go func() {
			edgeExitErr = edgeCmd.Wait()
			close(edgeDone)
		}()
		log.Printf("edge started (pid %d, port %d, data-dir %s)", edgeCmd.Process.Pid, cfg.port, cfg.dataDir)

		deadline := time.Now().Add(25 * time.Second)
		for !probeLocal(cfg.port) {
			select {
			case <-edgeDone:
				lock.release()
				return fmt.Errorf("edge exited before CDP became ready: %v", edgeExitErr)
			default:
			}
			if time.Now().After(deadline) {
				_ = killEdge(cfg)
				lock.release()
				return fmt.Errorf("timeout waiting for Edge CDP on 127.0.0.1:%d", cfg.port)
			}
			time.Sleep(200 * time.Millisecond)
		}
	} else {
		log.Printf("edge already listening on 127.0.0.1:%d; forwarding only", cfg.port)
	}

	lock.release()
	log.Printf("forwarding %s -> 127.0.0.1:%d", cfg.listen, cfg.port)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	if owned {
		select {
		case <-edgeDone:
			log.Printf("edge exited: %v", edgeExitErr)
		case sig := <-sigCh:
			log.Printf("received %s, stopping forwarder (browser left running)", sig)
		}
	} else {
		failures := 0
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
	loop:
		for {
			select {
			case <-ticker.C:
				if probeLocal(cfg.port) {
					failures = 0
				} else if failures++; failures >= 3 {
					log.Printf("edge no longer reachable; exiting")
					break loop
				}
			case sig := <-sigCh:
				log.Printf("received %s, stopping forwarder", sig)
				break loop
			}
		}
	}
	log.Printf("stopped")
	return nil
}

func findWSLIP() (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var fallback string
	for _, iface := range ifaces {
		name := strings.ToLower(iface.Name)
		if !strings.Contains(name, "wsl") && !strings.Contains(name, "vethernet") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() {
				continue
			}
			if strings.Contains(name, "wsl") {
				return ip4.String(), nil
			}
			fallback = ip4.String()
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New("no WSL vEthernet adapter found")
}

func probeLocal(port int) bool {
	client := http.Client{
		Timeout:   400 * time.Millisecond,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func stop(cfg config) error {
	lock, err := acquireLifecycleMutex(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("acquire lifecycle mutex: %w", err)
	}
	defer lock.release()
	return killEdge(cfg)
}

func killEdge(cfg config) error {
	script := strings.Join([]string{
		`$dir = $env:WSL_CDP_DATA_DIR;`,
		`Get-CimInstance Win32_Process -Filter "Name='msedge.exe'" |`,
		`Where-Object { $_.CommandLine -and $_.CommandLine.IndexOf($dir, [System.StringComparison]::OrdinalIgnoreCase) -ge 0 } |`,
		`ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }`,
	}, " ")
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "WSL_CDP_DATA_DIR="+cfg.dataDir)
	cmd.Dir = os.Getenv("USERPROFILE")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("stop edge: %v: %s", err, strings.TrimSpace(string(out)))
	}
	deadline := time.Now().Add(5 * time.Second)
	for probeLocal(cfg.port) {
		if time.Now().After(deadline) {
			return errors.New("edge still listening after stop")
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil
}

func isAddrInUse(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == 10048 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "only one usage of each socket address") || strings.Contains(msg, "address already in use")
}

type winMutex struct {
	handle syscall.Handle
}

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW        = kernel32.NewProc("CreateMutexW")
	procReleaseMutex        = kernel32.NewProc("ReleaseMutex")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	procCloseHandle         = kernel32.NewProc("CloseHandle")
)

func acquireLifecycleMutex(dataDir string) (*winMutex, error) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(dataDir)))
	name := fmt.Sprintf(`Local\wsl-cdp-%08x`, h.Sum32())
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(namePtr)))
	if handle == 0 {
		return nil, callErr
	}
	res, _, callErr := procWaitForSingleObject.Call(handle, 0xFFFFFFFF)
	if res != 0 && res != 0x80 {
		procCloseHandle.Call(handle)
		return nil, callErr
	}
	return &winMutex{handle: syscall.Handle(handle)}, nil
}

func (m *winMutex) release() {
	procReleaseMutex.Call(uintptr(m.handle))
	procCloseHandle.Call(uintptr(m.handle))
}

type forwarder struct {
	listenAddr string
	targetAddr string

	ln     net.Listener
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

func newForwarder(listenAddr, targetAddr string) (*forwarder, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	return &forwarder{
		listenAddr: listenAddr,
		targetAddr: targetAddr,
		ln:         ln,
		conns:      make(map[net.Conn]struct{}),
	}, nil
}

func (f *forwarder) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			if f.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			log.Printf("accept error: %v", err)
			return
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			f.handle(c)
		}()
	}
}

func (f *forwarder) handle(in net.Conn) {
	defer in.Close()
	if !f.track(in) {
		return
	}
	defer f.untrack(in)

	out, err := net.DialTimeout("tcp", f.targetAddr, 5*time.Second)
	if err != nil {
		return
	}
	defer out.Close()
	if !f.track(out) {
		return
	}
	defer f.untrack(out)

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(out, in)
		if tc, ok := out.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(in, out)
		if tc, ok := in.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

func (f *forwarder) track(c net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.conns[c] = struct{}{}
	return true
}

func (f *forwarder) untrack(c net.Conn) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
}

func (f *forwarder) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *forwarder) close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	for c := range f.conns {
		_ = c.Close()
	}
	f.mu.Unlock()

	_ = f.ln.Close()
	f.wg.Wait()
}
