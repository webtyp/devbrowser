package devbrowser

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"webtyp.com/devbrowser/cdproto/cdp"
	"webtyp.com/devbrowser/chromedp"
	"webtyp.com/lang"
)

type Store interface {
	Get(key string) (string, error)
	Set(key, value string) error
}

type UserInterface interface {
	RefreshUI()
	ReturnFocus() error
}

type DevBrowser struct {
	UI             UserInterface
	Width          int    // ej "800" default "1024"
	Height         int    //ej: "600" default "768"
	Position       string //ej: "1930,0" (when you have second monitor) default: "0,0"
	Headless       bool   // true para modo headless (sin UI), false muestra el navegador
	AutoStart      bool   // true if browser should auto-open on startup
	MonitorWidth   int    // Detected monitor availability width
	MonitorHeight  int    // Detected monitor availability height
	SizeConfigured bool   // Track if size was loaded from storage

	// TrustDevCertSPKI is the base64-encoded SHA-256 of a development certificate's
	// SubjectPublicKeyInfo. When set, the launched browser trusts exactly that
	// public key; verification stays on for every other origin.
	//
	// Obtain it from webtyp.com/server/httpd.LocalCertSPKI(). Empty = no pin.
	TrustDevCertSPKI string
	// ResolveTrustDevCertSPKI, when set, is called at each browser launch so a rotated
	// local dev certificate is picked up without restarting the daemon.
	ResolveTrustDevCertSPKI func() (string, error)

	// DevToolsReserved is true when auto-open-devtools-for-tabs was launched
	// for this session (context.go decides this once, at CreateBrowserContext
	// time, based on the window width at launch). Later window growth does not
	// retroactively open or close DevTools, so this flag is a session-long
	// snapshot, not a live query — CDP exposes no way to read DevTools' actual
	// panel bounds.
	DevToolsReserved bool

	ViewportMode   string // Current emulation mode ("mobile", "tablet", "desktop", "off", "")
	ViewportDevice string // Current emulation device name (e.g. "iphone15promax")
	FirstCall      bool   // Internal flag to track if OpenBrowser was called for the first time
	OpenedOnce     bool   // Internal flag to track if browser was actually opened at least once

	LastPort  string
	LastHttps bool
	LastURL   string

	SourceLocator SourceLocator

	selections      selectionHistory  // guarded by Mu
	lastPanelNodeID cdp.BackendNodeID // guarded by Mu; last DevTools panel node captured
	prevPerf        *perfSnapshot     // guarded by Mu; previous browser_get_performance reading
	captureMu       sync.Mutex        // serializes captureSelection

	IsOpenFlag bool // Indica si el navegador está abierto

	// ready is true only AFTER the initial open fully completed (browser
	// allocated + navigated). IsOpenFlag is set optimistically before the async
	// open finishes, so it is NOT a safe signal for issuing chromedp actions:
	// running an action (e.g. Reload) on the context before the first allocation
	// returns makes chromedp allocate a SECOND browser -> double window.
	ready bool

	// pendingReload remembers that a reload was requested while the browser
	// was still opening. Discarding that request left the initial rendered content
	// in an incomplete state until manual reload.
	pendingReload bool

	// guard reloads the page when the dev server cuts one of its resources (load_guard.go).
	guard *loadGuard

	DB Store // Key-value store para configuración y estado

	// chromedp fields
	rootCtx context.Context // browser-owning context from CreateBrowserContext; never overwritten on mainTab promotion
	Ctx     context.Context
	Cancel  context.CancelFunc
	// AllocCancel cancels the exec allocator (the Chrome OS process). Must be
	// called on close, otherwise cancelling only Ctx closes the tab/target but
	// leaves the Chrome window alive -> orphan windows on restart (double window).
	AllocCancel context.CancelFunc

	// extraTabs are the tabs OpenTab added next to the main one (e.g. one per
	// DEV_AUTOLOGIN user). MCP tools act only on Ctx; Reload refreshes them all.
	extraTabs []*browserTab
	mainTab   *browserTab                // the tab of Ctx; set by CreateBrowserContext
	active    atomic.Pointer[browserTab] // the tab the developer has in front (tabs.go)

	ReadyChan chan bool
	ErrChan   chan error
	ExitChan  chan bool

	Log      func(message ...any) // For logging output (Loggable interface)
	lastOpID string

	// Console log capture
	ConsoleLogs []string
	LogsMutex   sync.Mutex

	// Network log capture
	NetworkLogs  []NetworkLogEntry
	NetworkMutex sync.Mutex

	// JS error capture
	JsErrors    []JSError
	ErrorsMutex sync.Mutex

	// Request interception
	InterceptActive bool
	interceptCtx    context.Context // the tab interception runs on; guarded by InterceptMutex
	InterceptedReqs []InterceptedRequest
	InterceptMutex  sync.Mutex

	// Operation busy flag (atomic) to prevent race conditions and UI blocking
	// 0 = idle, 1 = busy
	Busy int32

	TestMode bool // Skip opening browser in tests

	// Cache configuration
	CacheEnabled bool // Disabled by default for development
	// Mu guards the browser state. Never call Logger, Log or UI while holding it: every TUI's logger and UI call
	// back into the browser (GetLastOperationID, IsOpen) and the lock is not reentrant (tests/reentrant_callbacks_test.go).
	Mu sync.Mutex

	ProfileDir            string // "" = throwaway profile
	profileFallbackReason string

	// Shared headless allocator support (used by SessionPool).
	// When Headless is true and sharedAllocWS is non-nil, CreateBrowserContext
	// attaches an isolated BrowserContext on the shared headless Chrome instead
	// of launching a dedicated OS process.
	sharedAllocWS func() (string, error)
	remoteMode    bool
	openStop      chan struct{}
	onManualClose func()
}

// Option configures the DevBrowser
type Option func(*DevBrowser)

// WithCache configures whether the browser cache is enabled
func WithCache(enabled bool) Option {
	return func(b *DevBrowser) {
		b.CacheEnabled = enabled
	}
}

type JSError struct {
	Message      string
	Source       string // File/URL where error occurred
	LineNumber   int
	ColumnNumber int
	StackTrace   string
	Timestamp    time.Time
}

type NetworkLogEntry struct {
	URL       string
	Method    string
	Status    int
	Type      string // xhr, fetch, document, script, image, etc.
	Duration  int64  // milliseconds
	Failed    bool
	ErrorText string
}

/*
devbrowser.New creates a new DevBrowser instance.

	type serverConfig interface {
		GetServerPort() string
	}

	type userInterface interface {
		RefreshUI()
		ReturnFocus() error
	}

	example :  New(userInterface, st, exitChan, WithCache(true))
*/
func New(ui UserInterface, st Store, exitChan chan bool, opts ...Option) *DevBrowser {

	// Initialize clipboard for cross-platform support
	// err := clipboard.Init()
	// if err != nil {
	// 	// Can't log yet, no logger injected
	// }

	browser := &DevBrowser{
		UI:           ui,
		DB:           st,
		Width:        1024, // Default width
		Height:       768,  // Default height
		Position:     "0,0",
		FirstCall:    true,
		ReadyChan:    make(chan bool),
		ErrChan:      make(chan error),
		ExitChan:     exitChan,
		CacheEnabled: false, // Default: Cache disabled for development
		lastOpID:     "browser-status",
	}

	// Apply options
	for _, opt := range opts {
		opt(browser)
	}

	// Load all configuration from store
	browser.LoadConfig()

	//id := atomic.AddInt32(&instanceCounter, 1)
	// Logger not set yet, so we can't log this via b.Logger consistently
	// But let's try just in case it's injected early or for future ref inspection
	// We'll use fmt temporarily for this one-time struct init check if needed,
	// but user dislikes fmt. Let's rely on AutoStart logs primarily.
	// If we really need New log, we might need fmt. But user said no fmt.
	// We'll skip logging in New for now unless critical, but we'll keep the counter.
	// actually, let's just use fmt for the New call since it is before logger init usually
	//fmt.Printf("DEBUG: DevBrowser New Instance #%d created\n", id)

	return browser
}

func (h *DevBrowser) BrowserStartUrlChanged(fieldName string, oldValue, newValue string) error {

	if !h.IsOpenFlag {
		return nil
	}

	return h.RestartBrowser()
}

func (h *DevBrowser) RestartBrowser() error {
	this := errors.New("RestartBrowser")

	h.Mu.Lock()
	port, https := h.LastPort, h.LastHttps
	lastURL := h.LastURL
	h.Mu.Unlock()

	if lastURL == "" && port == "" {
		return nil
	}

	tabs := h.extraTabURLs()
	if err := h.CloseBrowser(); err != nil {
		return errors.Join(this, err)
	}

	if lastURL != "" {
		if err := h.Open(lastURL); err != nil {
			return err
		}
	} else {
		h.OpenBrowser(port, https)
	}
	// The extra tabs (one per DEV_AUTOLOGIN user) come back with the browser.
	var errs []error
	for _, u := range tabs {
		if err := h.OpenTab(u); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(append([]error{this}, errs...)...)
	}
	return nil
}

func (b *DevBrowser) NavigateToURL(url string) error {
	if b.Ctx == nil {
		return errors.New("context not initialized")
	}

	if b.guard != nil {
		b.guard.SetOrigin(url)
	}
	if err := chromedp.Run(b.Ctx, chromedp.Navigate(url)); err != nil {
		return err
	}
	b.Mu.Lock()
	b.LastURL = url
	if mt := b.mainTabLocked(); mt != nil {
		mt.url = url
	}
	b.Mu.Unlock()
	return nil
}

func (b *DevBrowser) CurrentURL() (string, error) {
	ctx := b.toolCtx()
	if ctx == nil {
		return "", errors.New("context not initialized")
	}

	var url string
	if err := chromedp.Run(ctx, chromedp.Location(&url)); err != nil {
		return "", err
	}
	return url, nil
}

func (b *DevBrowser) Reload() error {
	// Gate on `ready`, not IsOpenFlag: during startup the file watcher can fire
	// a reload while the initial open is still allocating the browser. Running
	// chromedp.Run on the not-yet-allocated context would spawn a SECOND Chrome
	// (the about:blank "double window").
	b.Mu.Lock()
	ready := b.ready && b.Ctx != nil && b.IsOpenFlag
	if !ready {
		if b.IsOpenFlag {
			b.pendingReload = true
		}
		b.Mu.Unlock()
		b.Logger(lang.Translate("Reload", "pending:", "the", "browser", "is", "still", "opening").String())
		return nil
	}
	b.Mu.Unlock()

	b.Logger("Reload")
	if err := chromedp.Run(b.Ctx, chromedp.Reload()); err != nil {
		return errors.New("Reload " + err.Error())
	}
	b.reloadExtraTabs()
	return nil
}

func (b *DevBrowser) SetLog(f func(message ...any)) {
	b.Log = f
}

func (b *DevBrowser) GetLog() func(message ...any) {
	return b.Log
}

// GetLastOperationID returns the stable TUI OperationID so BROWSER updates a
// single live line in place during hot-reload cycles.
func (b *DevBrowser) GetLastOperationID() string {
	b.Mu.Lock()
	id := b.lastOpID
	b.Mu.Unlock()
	if id == "" {
		return "browser-status"
	}
	return id
}

// SetLastOperationID overrides the TUI OperationID for BROWSER logs.
func (b *DevBrowser) SetLastOperationID(id string) {
	b.Mu.Lock()
	b.lastOpID = id
	b.Mu.Unlock()
}

func (b *DevBrowser) Logger(messages ...any) {
	if b.Log != nil {
		b.Log(messages...)
	}
}

// SetHeadless configura si el navegador debe ejecutarse en modo headless (sin UI).
// Por defecto es false (muestra la ventana del navegador).
// Debe llamarse antes de OpenBrowser().
func (b *DevBrowser) SetHeadless(headless bool) {
	b.Headless = headless
}

func (b *DevBrowser) SetTestMode(testMode bool) {
	b.TestMode = testMode
}

func (b *DevBrowser) SetSourceLocator(l SourceLocator) {
	b.Mu.Lock()
	b.SourceLocator = l
	b.Mu.Unlock()
}

// monitorBrowserClose monitors the browser context and updates state when browser is closed manually
func (b *DevBrowser) monitorBrowserClose(ctx context.Context) {
	if ctx == nil {
		return
	}

	// Wait for context to be done (browser closed)
	<-ctx.Done()

	// Only handle if this context is STILL the active browser and marked open (manual close by user).
	// Report after releasing the lock: the logger and the UI call back into the browser.
	b.Mu.Lock()
	closedByUser := b.IsOpenFlag && (b.rootCtx == ctx || b.Ctx == ctx)
	if closedByUser {
		b.IsOpenFlag = false
		b.ready = false
		b.rootCtx = nil
		b.Ctx = nil
		b.Cancel = nil
	}
	b.Mu.Unlock()

	if closedByUser {
		b.Logger("Browser closed by user")
		if b.UI != nil {
			b.UI.RefreshUI()
		}
		b.Mu.Lock()
		cb := b.onManualClose
		b.Mu.Unlock()
		if cb != nil {
			cb()
		}
	}
}

func (b *DevBrowser) IsOpen() bool {
	return b.IsOpenFlag
}

func (b *DevBrowser) IsPendingReload() bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	return b.pendingReload
}

func (b *DevBrowser) IsReady() bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	return b.ready
}

func (b *DevBrowser) SetReadyForTest(ready bool) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	b.ready = ready
}

func (b *DevBrowser) ProcessPendingReload() {
	b.Mu.Lock()
	pending := b.pendingReload
	b.pendingReload = false
	b.Mu.Unlock()

	if pending {
		b.Logger(lang.Translate("Applying", "the", "pending", "reload").String())
		if err := b.Reload(); err != nil {
			b.Logger(lang.Translate("Pending", "reload", "failed:", err).String())
		}
	}
}

func (b *DevBrowser) InitializeConsoleCapture() error {
	return b.initializeConsoleCapture()
}

func (b *DevBrowser) InitializeInterceptCapture() {
	b.initializeInterceptCapture()
}
