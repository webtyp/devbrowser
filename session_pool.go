package devbrowser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	wtctx "webtyp.com/context"
	"webtyp.com/devbrowser/cdproto/page"
	"webtyp.com/devbrowser/chromedp"
	"webtyp.com/mcp"
)

// DefaultSessionID is used when an MCP caller does not supply an Mcp-Session-Id header.
const DefaultSessionID = "default"

// HumanWindowMode controls whether `webtyp dev` opens a separate visible Chrome
// window per project (default) or shares one tabbed Chrome window (--tabs).
type HumanWindowMode uint8

const (
	// HumanWindowSeparate opens one dedicated visible Chrome window per project.
	HumanWindowSeparate HumanWindowMode = iota
	// HumanWindowTabbed shares one visible Chrome window across projects as tabs (opt-in --tabs).
	HumanWindowTabbed
)

// HumanWindowRequest describes a developer's request to show a project in a visible Chrome window.
type HumanWindowRequest struct {
	Port       string
	HTTPS      bool
	InitialURL string
	ProfileDir string // project root for WithProfile; empty falls back to PoolDeps.RootDir
	Locator    SourceLocator
	Mode       HumanWindowMode
}

// PoolDeps configures a SessionPool.
type PoolDeps struct {
	UI                      UserInterface
	DB                      Store // used only for visible human window preferences; headless agent sessions stay isolated
	ExitChan                chan bool
	TrustDevCertSPKI        string
	ResolveTrustDevCertSPKI func() (string, error)
	Log                     func(message ...any)
	RootDir                 string // optional fallback Chrome profile root for visible human windows
	TestMode                bool   // skip launching real Chrome processes in tests
}

type sessionEntry struct {
	browser    *DevBrowser
	exitChan   chan bool
	lastActive time.Time
}

// SessionPool manages independent browser sessions per MCP client (headless by
// default, sharing one headless Chrome process via isolated BrowserContexts)
// alongside visible browser windows for the human developer (one window per
// project by default, or one tabbed window when HumanWindowTabbed is requested).
type SessionPool struct {
	deps PoolDeps

	mu          sync.Mutex
	sessions    map[string]*sessionEntry
	humanByPort map[string]*DevBrowser // separate visible Chrome window per project port (default)
	humanTabbed *DevBrowser            // shared tabbed visible Chrome window (opt-in --tabs)
	closed      bool

	headlessMu      sync.Mutex
	headlessCmd     *exec.Cmd
	headlessPort    int
	headlessWS      string
	headlessDataDir string
	headlessSPKI    string
}

// NewSessionPool creates a SessionPool with no Chrome launched yet (lazy start).
func NewSessionPool(deps PoolDeps) *SessionPool {
	return &SessionPool{
		deps:        deps,
		sessions:    make(map[string]*sessionEntry),
		humanByPort: make(map[string]*DevBrowser),
	}
}

func normalizeSessionID(sessionID string) string {
	if sessionID == "" {
		return DefaultSessionID
	}
	return sessionID
}

func sessionIDFromCtx(ctx *wtctx.Context) string {
	if ctx == nil {
		return DefaultSessionID
	}
	return normalizeSessionID(ctx.Value(mcp.CtxKeySessionID))
}

// SessionFor returns the isolated *DevBrowser for sessionID, creating it lazily
// in headless mode when absent.
func (p *SessionPool) SessionFor(sessionID string) *DevBrowser {
	sid := normalizeSessionID(sessionID)

	p.mu.Lock()
	defer p.mu.Unlock()

	if e, ok := p.sessions[sid]; ok {
		e.lastActive = time.Now()
		return e.browser
	}

	exitCh := make(chan bool)
	// Headless agent sessions pass nil Store so viewport emulation never overwrites
	// the human developer's .env preferences or collides with another agent.
	b := New(p.deps.UI, nil, exitCh)
	b.SetHeadless(true)
	b.SetTestMode(p.deps.TestMode)
	b.TrustDevCertSPKI = p.deps.TrustDevCertSPKI
	b.ResolveTrustDevCertSPKI = p.deps.ResolveTrustDevCertSPKI
	b.sharedAllocWS = p.ensureSharedHeadlessWS
	if p.deps.Log != nil {
		b.SetLog(p.deps.Log)
	}
	// If the session was promoted to visible and the human closes the window,
	// transparently fall back to headless so subsequent MCP calls keep working.
	b.onManualClose = func() {
		b.Mu.Lock()
		b.Headless = true
		b.Mu.Unlock()
	}

	p.sessions[sid] = &sessionEntry{
		browser:    b,
		exitChan:   exitCh,
		lastActive: time.Now(),
	}
	return b
}

func (p *SessionPool) newVisibleHumanBrowser(profileRoot string) *DevBrowser {
	if profileRoot == "" {
		profileRoot = p.deps.RootDir
	}
	var opts []Option
	if profileRoot != "" {
		opts = append(opts, WithProfile(profileRoot))
	}
	b := New(p.deps.UI, p.deps.DB, p.deps.ExitChan, opts...)
	b.SetHeadless(false)
	b.SetTestMode(p.deps.TestMode)
	b.TrustDevCertSPKI = p.deps.TrustDevCertSPKI
	b.ResolveTrustDevCertSPKI = p.deps.ResolveTrustDevCertSPKI
	if p.deps.Log != nil {
		b.SetLog(p.deps.Log)
	}
	return b
}

// HumanBrowserFor returns the dedicated visible *DevBrowser for port (creating
// it lazily with its own Chrome profile so projects never share tabs or collide).
func (p *SessionPool) HumanBrowserFor(port, profileRoot string) *DevBrowser {
	p.mu.Lock()
	defer p.mu.Unlock()

	if b, ok := p.humanByPort[port]; ok {
		return b
	}
	b := p.newVisibleHumanBrowser(profileRoot)
	p.humanByPort[port] = b
	return b
}

// HumanTabbedBrowser returns the shared tabbed visible *DevBrowser used only
// when the developer explicitly opts into `--tabs` (HumanWindowTabbed).
func (p *SessionPool) HumanTabbedBrowser() *DevBrowser {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.humanTabbed != nil {
		return p.humanTabbed
	}
	p.humanTabbed = p.newVisibleHumanBrowser(p.deps.RootDir)
	return p.humanTabbed
}

// OpenForSession ensures sessionID's browser has a tab open on port (headless
// unless that session was explicitly promoted via ShowWindow).
func (p *SessionPool) OpenForSession(sessionID, port string, https bool, locator SourceLocator) error {
	b := p.SessionFor(sessionID)
	if locator != nil {
		b.SetSourceLocator(locator)
	}
	return b.OpenPort(port, https)
}

// CurrentURLForPort returns the current URL of the most recently active MCP
// session viewing port, or "" when no session is viewing port.
func (p *SessionPool) CurrentURLForPort(port string) string {
	if port == "" {
		return ""
	}
	p.mu.Lock()
	var best *sessionEntry
	for _, e := range p.sessions {
		e.browser.Mu.Lock()
		match := e.browser.LastPort == port || tabPort(e.browser.LastURL) == port
		open := e.browser.IsOpenFlag
		e.browser.Mu.Unlock()
		if !match || !open {
			continue
		}
		if best == nil || e.lastActive.After(best.lastActive) {
			best = e
		}
	}
	p.mu.Unlock()

	if best == nil {
		return ""
	}
	if cur, err := best.browser.CurrentURL(); err == nil && tabPort(cur) == port {
		return cur
	}
	best.browser.Mu.Lock()
	u := best.browser.LastURL
	best.browser.Mu.Unlock()
	if tabPort(u) == port {
		return u
	}
	return ""
}

// HasHumanWindow reports whether a visible human window is currently open for port.
func (p *SessionPool) HasHumanWindow(port string) bool {
	if port == "" {
		return false
	}
	p.mu.Lock()
	dedicated := p.humanByPort[port]
	tabbed := p.humanTabbed
	p.mu.Unlock()

	if dedicated != nil && dedicated.IsOpen() {
		return true
	}
	if tabbed != nil && tabbed.IsOpen() && tabbed.hasTabOnPort(port) {
		return true
	}
	return false
}

// ShowHumanWindow opens or focuses a visible human browser for req.Port.
// By default (HumanWindowSeparate) each project gets its own Chrome window;
// HumanWindowTabbed (--tabs) shares a single tabbed Chrome window.
// Agent headless sessions are left completely untouched.
func (p *SessionPool) ShowHumanWindow(req HumanWindowRequest) error {
	var h *DevBrowser
	if req.Mode == HumanWindowTabbed {
		h = p.HumanTabbedBrowser()
	} else {
		h = p.HumanBrowserFor(req.Port, req.ProfileDir)
	}
	if req.Locator != nil {
		h.SetSourceLocator(req.Locator)
	}
	return h.OpenPortURL(req.Port, req.HTTPS, req.InitialURL)
}

// HideHumanWindow closes the visible human window (or tab in --tabs mode) for
// port, or all visible human windows when port is "". Agent headless sessions
// are untouched.
func (p *SessionPool) HideHumanWindow(port string) error {
	if port == "" {
		p.mu.Lock()
		windows := make([]*DevBrowser, 0, len(p.humanByPort)+1)
		for k, b := range p.humanByPort {
			windows = append(windows, b)
			delete(p.humanByPort, k)
		}
		tabbed := p.humanTabbed
		p.humanTabbed = nil
		p.mu.Unlock()

		var errs []error
		for _, b := range windows {
			if err := b.CloseBrowser(); err != nil {
				errs = append(errs, err)
			}
		}
		if tabbed != nil {
			if err := tabbed.CloseBrowser(); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	p.mu.Lock()
	dedicated := p.humanByPort[port]
	delete(p.humanByPort, port)
	tabbed := p.humanTabbed
	p.mu.Unlock()

	var errs []error
	if dedicated != nil {
		if err := dedicated.CloseBrowser(); err != nil {
			errs = append(errs, err)
		}
	}
	if tabbed != nil {
		if err := tabbed.ClosePort(port); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ShowWindow promotes ONLY sessionID's browser to a visible Chrome window at
// its current URL and viewport emulation. Other sessions stay headless.
func (p *SessionPool) ShowWindow(sessionID string) (string, error) {
	b := p.SessionFor(sessionID)

	b.Mu.Lock()
	open := b.IsOpenFlag
	headless := b.Headless
	lastURL := b.LastURL
	lastPort := b.LastPort
	lastHttps := b.LastHttps
	b.Mu.Unlock()

	if !open && lastURL == "" && lastPort == "" {
		return "", ErrBrowserNotOpen
	}

	targetURL := lastURL
	if open && !b.TestMode {
		if cur, err := b.CurrentURL(); err == nil && cur != "" && cur != "about:blank" {
			targetURL = cur
		}
	}
	if targetURL == "" && lastPort != "" {
		scheme := "http"
		if lastHttps {
			scheme = "https"
		}
		targetURL = scheme + "://localhost:" + lastPort + "/"
	}

	if open && !headless {
		if ctx := b.toolCtx(); ctx != nil && !b.TestMode {
			_ = chromedp.Run(ctx, page.BringToFront())
		}
		return fmt.Sprintf("Browser window is already visible at %s", targetURL), nil
	}

	if open {
		_ = b.CloseBrowser()
	}
	b.Mu.Lock()
	b.Headless = false
	b.LastPort = lastPort
	b.LastHttps = lastHttps
	b.LastURL = targetURL
	b.Mu.Unlock()

	if err := b.Open(targetURL); err != nil {
		// Fall back to headless if launching a visible window fails (e.g. no DISPLAY).
		b.Mu.Lock()
		b.Headless = true
		b.Mu.Unlock()
		return "", err
	}
	return fmt.Sprintf("Browser window opened at %s (visible to developer; call browser_hide_window when done)", targetURL), nil
}

// HideWindow closes sessionID's visible window and returns that session to
// headless mode at its current URL and viewport emulation.
func (p *SessionPool) HideWindow(sessionID string) (string, error) {
	b := p.SessionFor(sessionID)

	b.Mu.Lock()
	open := b.IsOpenFlag
	headless := b.Headless
	lastURL := b.LastURL
	lastPort := b.LastPort
	lastHttps := b.LastHttps
	b.Mu.Unlock()

	if headless {
		return "Browser is already running headless.", nil
	}

	targetURL := lastURL
	if open && !b.TestMode {
		if cur, err := b.CurrentURL(); err == nil && cur != "" && cur != "about:blank" {
			targetURL = cur
		}
	}

	if open {
		_ = b.CloseBrowser()
	}
	b.Mu.Lock()
	b.Headless = true
	b.LastPort = lastPort
	b.LastHttps = lastHttps
	b.LastURL = targetURL
	b.Mu.Unlock()

	if targetURL != "" {
		if err := b.Open(targetURL); err != nil {
			return "", err
		}
	}
	return "Browser returned to headless mode.", nil
}

// ReloadPort quietly reloads every open session and visible human window that
// has a tab on port, without opening new tabs or stealing focus.
func (p *SessionPool) ReloadPort(port string) error {
	var errs []error
	for _, b := range p.allBrowsers() {
		if !b.IsOpen() {
			continue
		}
		if err := b.ReloadPort(port); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ClosePort closes every tab/window belonging to port across all MCP sessions
// and visible human windows.
func (p *SessionPool) ClosePort(port string) error {
	var errs []error
	p.mu.Lock()
	dedicated := p.humanByPort[port]
	delete(p.humanByPort, port)
	tabbed := p.humanTabbed
	sessions := make([]*DevBrowser, 0, len(p.sessions))
	for _, e := range p.sessions {
		sessions = append(sessions, e.browser)
	}
	p.mu.Unlock()

	for _, b := range sessions {
		if !b.IsOpen() {
			continue
		}
		if err := b.ClosePort(port); err != nil {
			errs = append(errs, err)
		}
	}
	if dedicated != nil && dedicated.IsOpen() {
		if err := dedicated.CloseBrowser(); err != nil {
			errs = append(errs, err)
		}
	}
	if tabbed != nil && tabbed.IsOpen() {
		if err := tabbed.ClosePort(port); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CloseSession closes and removes sessionID's browser without affecting any
// other session or killing the shared headless Chrome process.
func (p *SessionPool) CloseSession(sessionID string) error {
	sid := normalizeSessionID(sessionID)

	p.mu.Lock()
	e, ok := p.sessions[sid]
	if ok {
		delete(p.sessions, sid)
	}
	p.mu.Unlock()

	if !ok {
		return nil
	}
	err := e.browser.CloseBrowser()
	close(e.exitChan)
	return err
}

// SessionCount returns the number of active MCP browser sessions.
func (p *SessionPool) SessionCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sessions)
}

// CloseAll closes every MCP session, closes all visible human windows, and
// terminates the pool's shared headless Chrome process.
func (p *SessionPool) CloseAll() error {
	p.mu.Lock()
	p.closed = true
	entries := make([]*sessionEntry, 0, len(p.sessions))
	for _, e := range p.sessions {
		entries = append(entries, e)
	}
	p.sessions = make(map[string]*sessionEntry)
	humanWindows := make([]*DevBrowser, 0, len(p.humanByPort)+1)
	for k, b := range p.humanByPort {
		humanWindows = append(humanWindows, b)
		delete(p.humanByPort, k)
	}
	if p.humanTabbed != nil {
		humanWindows = append(humanWindows, p.humanTabbed)
		p.humanTabbed = nil
	}
	p.mu.Unlock()

	var errs []error
	for _, e := range entries {
		if err := e.browser.CloseBrowser(); err != nil {
			errs = append(errs, err)
		}
		close(e.exitChan)
	}
	for _, h := range humanWindows {
		if err := h.CloseBrowser(); err != nil {
			errs = append(errs, err)
		}
	}
	p.stopSharedHeadless()
	return errors.Join(errs...)
}

func (p *SessionPool) allBrowsers() []*DevBrowser {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*DevBrowser, 0, len(p.sessions)+len(p.humanByPort)+1)
	for _, e := range p.sessions {
		out = append(out, e.browser)
	}
	for _, h := range p.humanByPort {
		out = append(out, h)
	}
	if p.humanTabbed != nil {
		out = append(out, p.humanTabbed)
	}
	return out
}

// Tools implements mcp.ToolProvider, routing every browser_* tool call to the
// caller's isolated session (via ctx.Value(mcp.CtxKeySessionID)) and exposing
// browser_show_window / browser_hide_window.
func (p *SessionPool) Tools() []mcp.Tool {
	// Harvest tool metadata from a template DevBrowser so schemas and descriptions
	// live in one place (DRY).
	tpl := New(nil, nil, nil)
	baseTools := tpl.GetMCPTools()
	tools := make([]mcp.Tool, 0, len(baseTools)+2)

	for _, t := range baseTools {
		toolName := t.Name
		wrapped := t
		wrapped.Execute = func(ctx *wtctx.Context, req mcp.Request) (*mcp.Result, error) {
			sid := sessionIDFromCtx(ctx)
			b := p.SessionFor(sid)

			// If a promoted visible window was closed manually by the human, reopen
			// transparently in headless mode so the agent keeps working seamlessly.
			b.Mu.Lock()
			needsReopen := !b.IsOpenFlag && b.Headless && (b.LastURL != "" || b.LastPort != "")
			reopenURL := b.LastURL
			reopenPort := b.LastPort
			reopenHttps := b.LastHttps
			b.Mu.Unlock()
			if needsReopen {
				if reopenURL != "" {
					_ = b.Open(reopenURL)
				} else if reopenPort != "" {
					_ = b.OpenPort(reopenPort, reopenHttps)
				}
			}

			target := b
			// When a headless agent reads selected elements and has none of its own,
			// read selections the developer Alt+clicked in the visible human window on the same port.
			if toolName == "browser_get_selected_element" {
				target = p.resolveSelectionTarget(b)
			}

			for _, mt := range target.GetMCPTools() {
				if mt.Name == toolName {
					return mt.Execute(ctx, req)
				}
			}
			return nil, fmt.Errorf("unknown browser tool: %s", toolName)
		}
		tools = append(tools, wrapped)
	}

	tools = append(tools,
		mcp.Tool{
			Name:        "browser_show_window",
			Description: "Open a visible Chrome window showing this agent's current page and viewport so the developer can watch live and Alt+click elements. Other agents keep working headless without interruption.",
			Resource:    "browser",
			Action:      'u',
			Execute: func(ctx *wtctx.Context, _ mcp.Request) (*mcp.Result, error) {
				msg, err := p.ShowWindow(sessionIDFromCtx(ctx))
				if err != nil {
					return nil, err
				}
				return mcp.Text(msg), nil
			},
		},
		mcp.Tool{
			Name:        "browser_hide_window",
			Description: "Close this agent's visible Chrome window and return it to headless mode on the same page.",
			Resource:    "browser",
			Action:      'u',
			Execute: func(ctx *wtctx.Context, _ mcp.Request) (*mcp.Result, error) {
				msg, err := p.HideWindow(sessionIDFromCtx(ctx))
				if err != nil {
					return nil, err
				}
				return mcp.Text(msg), nil
			},
		},
	)

	return tools
}

func (p *SessionPool) resolveSelectionTarget(b *DevBrowser) *DevBrowser {
	b.Mu.Lock()
	headless := b.Headless
	hasOwn := b.selections.len() > 0
	port := b.LastPort
	locator := b.SourceLocator
	b.Mu.Unlock()

	if !headless || hasOwn {
		return b
	}

	p.mu.Lock()
	var h *DevBrowser
	if port != "" {
		if dedicated := p.humanByPort[port]; dedicated != nil && dedicated.IsOpen() {
			h = dedicated
		}
	}
	if h == nil && p.humanTabbed != nil && p.humanTabbed.IsOpen() {
		if port == "" || p.humanTabbed.hasTabOnPort(port) {
			h = p.humanTabbed
		}
	}
	p.mu.Unlock()

	if h == nil {
		return b
	}
	if locator != nil {
		h.SetSourceLocator(locator)
	}
	return h
}

func (b *DevBrowser) hasTabOnPort(port string) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if b.mainTab != nil && tabPort(b.mainTab.url) == port {
		return true
	}
	for _, t := range b.extraTabs {
		if tabPort(t.url) == port {
			return true
		}
	}
	return b.LastPort == port
}

func (p *SessionPool) resolveSPKI() string {
	spki := p.deps.TrustDevCertSPKI
	if p.deps.ResolveTrustDevCertSPKI != nil {
		if live, err := p.deps.ResolveTrustDevCertSPKI(); err == nil && live != "" {
			spki = live
		}
	}
	return spki
}

// ensureSharedHeadlessWS ensures the pool's single headless Chrome process is
// alive (with the current dev cert SPKI pin) and returns its DevTools WS URL.
func (p *SessionPool) ensureSharedHeadlessWS() (string, error) {
	p.headlessMu.Lock()
	defer p.headlessMu.Unlock()

	spki := p.resolveSPKI()
	if p.headlessPort > 0 && p.headlessSPKI == spki {
		if ws := probeDevToolsWS(p.headlessPort); ws != "" {
			p.headlessWS = ws
			return ws, nil
		}
	}

	p.stopSharedHeadlessLocked()

	port, err := pickFreePort()
	if err != nil {
		return "", err
	}
	dataDir, err := os.MkdirTemp("", "webtyp-mcp-chrome-*")
	if err != nil {
		return "", err
	}

	args := []string{
		"--headless=new",
		"--window-size=1280,800",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-cache",
		"--disable-gpu-shader-disk-cache",
		"--use-fake-ui-for-media-stream",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--user-data-dir=" + dataDir,
	}
	if spki != "" {
		args = append(args,
			"--"+FlagSPKIList+"="+spki,
			"--"+flagTestType,
		)
	}
	args = append(args, "about:blank")

	chromeBin := ResolveChromeExecPath()
	cmd := exec.Command(chromeBin, args...)
	cmd.SysProcAttr = detachSysProcAttr()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dataDir)
		return "", fmt.Errorf("devbrowser: start session pool Chrome (%s): %w", chromeBin, err)
	}

	deadline := time.Now().Add(headlessStartTimeout)
	var wsURL string
	for time.Now().Before(deadline) {
		if ws := probeDevToolsWS(port); ws != "" {
			wsURL = ws
			break
		}
		time.Sleep(headlessPollInterval)
	}
	if wsURL == "" {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		_ = os.RemoveAll(dataDir)
		return "", errors.New("devbrowser: session pool headless Chrome did not expose DevTools in time")
	}

	p.headlessCmd = cmd
	p.headlessPort = port
	p.headlessWS = wsURL
	p.headlessDataDir = dataDir
	p.headlessSPKI = spki
	return wsURL, nil
}

func (p *SessionPool) stopSharedHeadless() {
	p.headlessMu.Lock()
	defer p.headlessMu.Unlock()
	p.stopSharedHeadlessLocked()
}

func (p *SessionPool) stopSharedHeadlessLocked() {
	if p.headlessCmd != nil && p.headlessCmd.Process != nil {
		_ = p.headlessCmd.Process.Kill()
		_, _ = p.headlessCmd.Process.Wait()
	}
	if p.headlessDataDir != "" {
		_ = os.RemoveAll(p.headlessDataDir)
	}
	p.headlessCmd = nil
	p.headlessPort = 0
	p.headlessWS = ""
	p.headlessDataDir = ""
	p.headlessSPKI = ""
}
