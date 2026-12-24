package devbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"webtyp.com/devbrowser/chromedp"
	"webtyp.com/device"
)

const (
	// headlessMemPerSlotGB is the conservative RAM budget per concurrent browser context (incl. test server).
	headlessMemPerSlotGB = 0.6
	headlessCPUsPerSlot  = 2
	headlessMaxSlots     = 8
	headlessStartTimeout = 15 * time.Second
	headlessPollInterval = 50 * time.Millisecond
)

type headlessState struct {
	WSURL   string `json:"ws_url"`
	Port    int    `json:"port"`
	PID     int    `json:"pid"`
	DataDir string `json:"data_dir"`
	// Flags are the switches the process was started with (sharedHeadlessFlags): a Chrome another version of this
	// package started with other switches is replaced, never reused.
	Flags []string `json:"flags"`
}

// sharedHeadlessFlags are the switches of the shared headless Chrome, besides its port and profile.
var sharedHeadlessFlags = []string{
	"--headless=new",
	"--no-sandbox",
	"--disable-gpu",
	"--disable-dev-shm-usage",
	"--ignore-certificate-errors",
	"--no-first-run",
	"--no-default-browser-check",
	// A test that opens the camera gets Chrome's own moving test picture, with no permission prompt: the
	// same run on every machine, with or without a webcam. The headed dev browser keeps the real camera.
	"--use-fake-ui-for-media-stream",
	"--use-fake-device-for-media-stream",
}

func sameFlags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// HeadlessLease holds a slot and an isolated incognito BrowserContext on the shared headless Chrome.
// Call Close when done so the BrowserContext is destroyed and the slot is returned to waiting callers.
type HeadlessLease struct {
	ctx         context.Context
	allocCtx    context.Context
	cancelTab   context.CancelFunc
	cancelAlloc context.CancelFunc
	slotFile    *os.File
	wsURL       string
}

// Context returns the isolated incognito chromedp context for this lease.
func (l *HeadlessLease) Context() context.Context { return l.ctx }

// AllocContext returns the remote allocator context on the shared Chrome,
// for callers that need additional isolated sessions (chromedp.WithNewBrowserContext) in the same story.
func (l *HeadlessLease) AllocContext() context.Context { return l.allocCtx }

// WSURL returns the DevTools WebSocket URL of the shared headless Chrome.
func (l *HeadlessLease) WSURL() string { return l.wsURL }

// Close destroys this lease's incognito BrowserContext and releases its concurrency slot.
// The shared headless Chrome process stays alive for subsequent callers.
func (l *HeadlessLease) Close() {
	if l == nil {
		return
	}
	if l.cancelTab != nil {
		l.cancelTab()
	}
	if l.cancelAlloc != nil {
		l.cancelAlloc()
	}
	if l.slotFile != nil {
		flockUnlock(l.slotFile)
		_ = l.slotFile.Close()
		l.slotFile = nil
	}
}

// HeadlessSlots returns how many concurrent headless browser contexts fit on this machine right now,
// using device.Detect() and capped at headlessMaxSlots (always at least 1).
func HeadlessSlots() int {
	p, err := device.Detect()
	if err != nil {
		return 1
	}
	return headlessSlotsFor(p)
}

func headlessSlotsFor(p device.Profile) int {
	n := p.Slots(headlessMemPerSlotGB, headlessCPUsPerSlot)
	if n < 1 {
		return 1
	}
	if n > headlessMaxSlots {
		return headlessMaxSlots
	}
	return n
}

// AcquireHeadless waits for a concurrency slot based on the host's current RAM and CPUs,
// ensures a single shared headless Chrome is running, and returns a fresh isolated BrowserContext.
func AcquireHeadless(ctx context.Context) (*HeadlessLease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	slotFile, err := acquireHeadlessSlot(ctx, headlessPoolDir())
	if err != nil {
		return nil, err
	}

	wsURL, err := ensureSharedHeadless(ctx, headlessPoolDir())
	if err != nil {
		flockUnlock(slotFile)
		_ = slotFile.Close()
		return nil, err
	}

	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(context.Background(), wsURL)
	tabCtx, cancelTab := chromedp.NewContext(allocCtx, chromedp.WithNewBrowserContext())
	if err := chromedp.Run(tabCtx); err != nil {
		cancelTab()
		cancelAlloc()
		flockUnlock(slotFile)
		_ = slotFile.Close()
		return nil, fmt.Errorf("devbrowser: attach shared headless context: %w", err)
	}

	return &HeadlessLease{
		ctx:         tabCtx,
		allocCtx:    allocCtx,
		cancelTab:   cancelTab,
		cancelAlloc: cancelAlloc,
		slotFile:    slotFile,
		wsURL:       wsURL,
	}, nil
}

// StopSharedHeadless terminates the shared headless Chrome started by AcquireHeadless, if running.
func StopSharedHeadless() error {
	dir := headlessPoolDir()
	lockFile, err := openLock(filepath.Join(dir, "chrome.lock"))
	if err != nil {
		return err
	}
	defer func() {
		flockUnlock(lockFile)
		_ = lockFile.Close()
	}()
	if err := flockExclusive(lockFile); err != nil {
		return err
	}
	statePath := filepath.Join(dir, "chrome.json")
	st, err := readHeadlessState(statePath)
	if err != nil {
		return nil
	}
	if st.PID > 0 {
		if proc, err := os.FindProcess(st.PID); err == nil {
			_ = proc.Kill()
		}
	}
	if st.DataDir != "" {
		_ = os.RemoveAll(st.DataDir)
	}
	_ = os.Remove(statePath)
	return nil
}

func headlessPoolDir() string {
	if v := os.Getenv("WEBTYP_CHROME_POOL_DIR"); v != "" {
		_ = os.MkdirAll(v, 0o700)
		return v
	}
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("webtyp-chrome-%d", os.Getuid()))
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

func openLock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

// acquireHeadlessSlot acquires one of the available host slots (0..slots-1) without blocking forever
// when ctx is cancelled. Kernel flock releases the slot automatically if the holder crashes.
func acquireHeadlessSlot(ctx context.Context, dir string) (*os.File, error) {
	for {
		maxSlots := HeadlessSlots()
		for i := 0; i < maxSlots; i++ {
			f, err := openLock(filepath.Join(dir, fmt.Sprintf("slot-%d.lock", i)))
			if err != nil {
				return nil, err
			}
			if flockTryExclusive(f) {
				return f, nil
			}
			_ = f.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(headlessPollInterval):
		}
	}
}

func ensureSharedHeadless(ctx context.Context, dir string) (string, error) {
	lockFile, err := openLock(filepath.Join(dir, "chrome.lock"))
	if err != nil {
		return "", err
	}
	defer func() {
		flockUnlock(lockFile)
		_ = lockFile.Close()
	}()
	if err := flockExclusive(lockFile); err != nil {
		return "", err
	}

	statePath := filepath.Join(dir, "chrome.json")
	if st, err := readHeadlessState(statePath); err == nil && st.Port > 0 {
		ws := probeDevToolsWS(st.Port)
		if ws != "" && sameFlags(st.Flags, sharedHeadlessFlags) {
			return ws, nil
		}
		if ws != "" && st.PID > 0 { // started with other switches: replaced
			if proc, err := os.FindProcess(st.PID); err == nil {
				_ = proc.Kill()
			}
		}
		if st.DataDir != "" {
			_ = os.RemoveAll(st.DataDir)
		}
	}

	port, err := pickFreePort()
	if err != nil {
		return "", err
	}
	dataDir, err := os.MkdirTemp(dir, "profile-")
	if err != nil {
		return "", err
	}

	chromeBin := ResolveChromeExecPath()
	args := append(append([]string(nil), sharedHeadlessFlags...),
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port="+strconv.Itoa(port),
		"--user-data-dir="+dataDir,
		"about:blank",
	)
	cmd := exec.Command(chromeBin, args...)
	cmd.SysProcAttr = detachSysProcAttr()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dataDir)
		return "", fmt.Errorf("devbrowser: start shared headless Chrome (%s): %w", chromeBin, err)
	}

	deadline := time.Now().Add(headlessStartTimeout)
	var wsURL string
	for time.Now().Before(deadline) {
		if ws := probeDevToolsWS(port); ws != "" {
			wsURL = ws
			break
		}
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_ = os.RemoveAll(dataDir)
			return "", ctx.Err()
		case <-time.After(headlessPollInterval):
		}
	}
	if wsURL == "" {
		_ = cmd.Process.Kill()
		_ = os.RemoveAll(dataDir)
		return "", errors.New("devbrowser: shared headless Chrome did not expose DevTools in time")
	}

	st := headlessState{WSURL: wsURL, Port: port, PID: cmd.Process.Pid, DataDir: dataDir, Flags: sharedHeadlessFlags}
	if b, err := json.Marshal(st); err == nil {
		_ = os.WriteFile(statePath, b, 0o600)
	}
	return wsURL, nil
}

func readHeadlessState(path string) (headlessState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return headlessState{}, err
	}
	var st headlessState
	if err := json.Unmarshal(b, &st); err != nil {
		return headlessState{}, err
	}
	return st, nil
}

func probeDevToolsWS(port int) string {
	client := &http.Client{Timeout: 400 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ""
	}
	if !strings.HasPrefix(payload.WebSocketDebuggerURL, "ws://") {
		return ""
	}
	return payload.WebSocketDebuggerURL
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
