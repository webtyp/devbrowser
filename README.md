# devbrowser
<img src="docs/img/badges.svg">
<img src="docs/img/badges.svg">

A lightweight Go library for launching and controlling web browsers programmatically, designed for automation and development tools.

## Usage

The main entry point is the `New` function, which creates a new browser controller:

```go
import "webtyp.com/devbrowser"

type myServerConfig struct{}
func (myServerConfig) GetServerPort() string { return "8080" }

type myUI struct{}
func (myUI) ReturnFocus() {}

func main() {
	exitChan := make(chan bool)
	browser := devbrowser.New(myServerConfig{}, myUI{}, exitChan)
	err := browser.OpenBrowser()
	if err != nil {
		// handle error
	}
	// ... use browser ...
	browser.CloseBrowser()
}
```

## Persistent profile

By default, every session launches Chrome with a throwaway profile. This means that storage like OPFS, IndexedDB, and cookies are lost and reset on each restart, causing initial setup tasks (like copying large AI models to OPFS) to run repeatedly.

You can configure the browser to use a single persistent profile per project by passing `devbrowser.WithProfile(projectRoot)` when constructing the browser:

```go
browser := devbrowser.New(ui, store, exit, devbrowser.WithProfile(projectRoot))
```

This ensures the copy happens exactly once per model version, speeding up subsequent developer sessions. The persistent profile lives under your system's user cache directory (`<os.UserCacheDir()>/webtyp/devbrowser/profiles/<hash>`).

**Resetting:** If you need to clear all state manually, you can simply delete the specific profile directory.

## Public API

- `New(sc serverConfig, ui userInterface, exitChan chan bool, opts ...Option) *DevBrowser`: Create a new DevBrowser instance.
- `WithProfile(root string) Option`: Option to use a persistent Chrome profile, storing OPFS and IndexedDB across sessions for the specific project root.
- `(*DevBrowser) OpenBrowser() error`: Launch a new browser window.
- `(*DevBrowser) CloseBrowser() error`: Close the browser and clean up resources. Safe to call unconditionally (idempotent, returns `nil` if already closed).
- `(*DevBrowser) Reload() error`: Reload the current page in the browser.
- `(*DevBrowser) RestartBrowser() error`: Restart the browser (close and reopen), extra tabs included.
- `(*DevBrowser) OpenTab(url string) error`: Open `url` in a new tab of the open browser (e.g. one per `DEV_AUTOLOGIN` user: `http://user2.localhost:PORT/`). Each tab keeps its own console, network and error logs, and reloads with the main tab on every rebuild.
- `(*DevBrowser) CloseTabs()`: Close every tab `OpenTab` added; the main tab stays.
- **MCP tools follow the tab in front:** when the developer switches tab (or clicks into a page), every tool — console, network, errors, evaluate, click, screenshot, navigate, intercept, selected element — acts on that tab. Device emulation applies to every tab.
- `(*DevBrowser) BrowserStartUrlChanged(fieldName, oldValue, newValue string) error`: Handle changes to the start URL and restart the browser if open.
- `(*DevBrowser) BrowserPositionAndSizeChanged(fieldName, oldValue, newValue string) error`: Change the browser window's position and size, and restart the browser.
- `(*DevBrowser) Name() string` and `(*DevBrowser) Label() string`: For UI integration, returns the component name and label.
- `(*DevBrowser) Execute(progress func(msgs ...any))`: For UI integration, toggles browser open/close and reports progress.

- `TrustDevCertSPKI string` (field): the base64-encoded SHA-256 of a development
  certificate's SubjectPublicKeyInfo. When set, the launched browser trusts
  **exactly that public key**; certificate verification stays on for every other
  origin. Empty means no pin.

	- Obtain it from `webtyp.com/server/httpd.DevCertSPKI()`. Set it before
	  `OpenBrowser()`.
	- It launches Chrome with `--ignore-certificate-errors-spki-list`. That is
	  **not** `--ignore-certificate-errors`: this browser visits arbitrary pages
	  while debugging, and a blanket bypass would also trust a genuinely broken
	  certificate on any site. `--ignore-certificate-errors`,
	  `--allow-insecure-localhost` and `--disable-web-security` are forbidden here
	  and a test fails if any of them appears.
	- Without it, a dev server on HTTPS fails to open with
	  `net::ERR_CERT_AUTHORITY_INVALID`.
	- This is why no certificate authority is installed into the operating
	  system: the tool launches the browser it needs to convince, so it configures
	  it instead. No elevated privileges, identical on Linux, macOS and Windows,
	  and nothing left behind. A phone on the LAN is a different client and cannot
	  be given a flag — it installs the CA served at `/__webtyp/ca` instead.
	- Example:

```go
spki, err := httpd.DevCertSPKI()
if err != nil {
	log.Println("browser will not trust the dev server:", err)
}
db := devbrowser.New(myServerConfig{}, myUI{}, exitChan)
db.TrustDevCertSPKI = spki
err = db.OpenBrowser()
```

- `(*DevBrowser) SetHeadless(headless bool)`: Configure whether the browser runs in headless mode (without a visible UI).
	- Signature: `func (b *DevBrowser) SetHeadless(headless bool)`
	- Default: `false` (shows the browser window). This is convenient for local development and debugging.
	- Tests: the test helper `DefaultTestBrowser()` configures the returned `DevBrowser` with `headless = true` so unit tests run without requiring a graphical display.
	- Notes: Call this before `OpenBrowser()` (or before the browser context is created) to ensure the headless flag is applied when launching Chrome/Chromium.
	- Headed launches suppress Chrome's "controlled by automated test software" infobar by overriding chromedp's default `--enable-automation` (CDP automation is unchanged).
	- Example:

```go
db := devbrowser.New(myServerConfig{}, myUI{}, exitChan)
// run with no UI (useful in CI/tests)
db.SetHeadless(true)
err := db.OpenBrowser()
if err != nil {
		// handle error
}
```

## Profile Cleanup & Idempotent Shutdown

### ProfileCleaner

Chrome automation creates temporary user profile directories (`chromedp-runner*`) on each browser instance launch. If a process exits abruptly without closing the browser, these temporary directories can accumulate over time.

`ProfileCleaner` inspects the temporary profile directory and removes stale profile directories left behind by processes that are no longer running:

```go
cleaner := devbrowser.NewProfileCleaner()
removed, freedBytes, err := cleaner.CleanStale()
if err == nil && removed > 0 {
    fmt.Printf("Cleaned %d stale browser profile(s), freed %d bytes\n", removed, freedBytes)
}
```

Consumers are encouraged to call `CleanStale()` at application startup. `CleanStale()` checks for active process locks (`SingletonLock`) to avoid disturbing live browser instances and respects a configurable grace period for newly initializing profiles.

### Idempotent `CloseBrowser`

`(*DevBrowser) CloseBrowser()` is idempotent and safe to call unconditionally (e.g. in `defer` statements or defensive shutdown paths). If the browser is already closed, it returns `nil` without error.

## Self-healing page load

A dev server that restarts while the page loads (daemon relaunch, rebuild) cuts a resource such as `browser.wasm` and leaves a blank page. `Open` and `NavigateToURL` guard the origin they point at: a transient transport error on one of its resources (`ERR_NETWORK_CHANGED`, `ERR_CONNECTION_REFUSED`, `ERR_CONNECTION_RESET`, `ERR_EMPTY_RESPONSE` and similar) reloads the page after 0.3 s, doubling up to 5 attempts, and the BROWSER line says so. After 10 s without a failure the attempts refill. Policy blocks (`ERR_BLOCKED_BY_CSP`) and navigation cancels are never retried. Source: [load_guard.go](load_guard.go), test: [TestOpen_PageRecoversWhenTheServerCutsAResource](tests/load_guard_test.go).

## Browser engine support

`devbrowser` drives Chromium through CDP. It cannot emulate WebKit/Safari, and
device emulation reproduces viewport metrics — not the iOS rendering environment.
Before reopening that discussion, read
[docs/WEBKIT_PLAN_SUPPORT.md](docs/WEBKIT_PLAN_SUPPORT.md): it covers why CDP and
WebKit are incompatible, how to tell engine differences apart from device and
document ones, which library in the ecosystem owns each fix, and what a real
WebKit backend would cost.

## MCP Tools

The following Model Context Protocol (MCP) tools are available for browser automation:

| Tool | Description |
|---|---|
| `browser_get_console` | Capture console messages from the loaded page |
| `browser_emulate_device` | Emulate a mobile, tablet, or custom device (with real DPR, UA, viewport, and touch emulation) |
| `browser_audit_mobile` | Run mobile compatibility audits (notch safe-areas, DVH/SVH units, auto-zoom, tap sizes) |
| `browser_screenshot` | Take a screenshot of the current page |
| `browser_save_screenshot` | Capture a screenshot and write it as a durable PNG file on disk (with path validation, overwrite prevention, and mutual exclusivity) |
| `browser_get_content` | Get simplified semantic HTML of the page |
| `browser_click_element` | Click on an element specified by a selector |
| `browser_fill_element` | Fill an input field with a value |
| `browser_navigate` | Navigate to a specific URL or relative path |
| `browser_swipe_element` | Perform a swipe gesture on an element |
| `browser_inspect_element` | Get detailed information about a DOM element |
| `browser_get_selected_element` | Get the elements the developer selected (Alt+click on the page, DevTools inspect pointer or Elements panel), newest first, with source locations and a screenshot |
| `browser_get_performance` | Get page performance metrics |
| `browser_get_network_logs` | Get network requests and responses metadata |
| `browser_evaluate_js` | Execute JavaScript in the browser context |
| `browser_get_errors` | Get captured JavaScript errors |
| `browser_get_source` | Get the raw HTML (outerHTML) of the entire page or a specific element by selector |
| `browser_get_styles` | Extract CSS rules from loaded stylesheets, with an optional selector filter |
| `browser_get_storage` | Read localStorage, sessionStorage, or cookies from the current domain |
| `browser_get_asset` | Download the content of a JS or CSS file by URL using the active session |
| `browser_intercept_request` | Capture bodies of requests and responses XHR/fetch calls (CDP Fetch domain) |

- `(*DevBrowser) GetConsoleLogs() ([]string, error)`: Capture console messages from the loaded page.
	- Signature: `func (b *DevBrowser) GetConsoleLogs() ([]string, error)`
	- Behavior: injects a small script into the page that maintains `window.__consoleLogs` and returns its contents as a slice of strings. Captures `console.log`, `console.error`, `console.warn`, and `console.info` messages.
	- Requirements: the browser context must be initialized (`OpenBrowser()` called and context created). Returns an error if the context is not ready or the evaluation fails.
	- Example:

```go
logs, err := db.GetConsoleLogs()
if err != nil {
		// handle error
}
for _, l := range logs {
		fmt.Println(l)
}
```

- `(*DevBrowser) ClearConsoleLogs() error`: Clear the in-page captured console log buffer.
	- Signature: `func (b *DevBrowser) ClearConsoleLogs() error`
	- Behavior: executes a small script that resets `window.__consoleLogs = []` if present.
	- Requirements: the browser context must be initialized. Returns an error if the evaluation fails.
	- Example:

```go
err := db.ClearConsoleLogs()
if err != nil {
		// handle error
}
```

### Device Emulation & Mobile Auditing

`devbrowser` provides robust device emulation to bridge the gap between emulated views and physical devices.

#### Precise Device Emulation & Live Window Auto-fit

The `browser_emulate_device` tool accepts two main arguments:
- `mode`: `"mobile"` (defaults to iPhone 15 Pro Max), `"tablet"` (defaults to iPad Pro), `"desktop"` (pins to `1440x900`), or `"off"` (clears overrides).
- `device`: Optional custom device name (e.g., `"iPhone 14 Pro Max"`, `"Pixel 5"`). This matches the name in lowercase and without spaces/symbols. If a name is unknown, the tool returns an error listing all available device names from the 131-device catalog.

When emulating a specific device from the catalog, `devbrowser` automatically configures:
1. **Device Pixel Ratio (DPR)** (e.g., `3.0` for iPhone 15 Pro Max) for crisp screenshots, `@media` query matching, and correct `srcset` selection.
2. **Real User-Agent (UA) Override** to ensure server-side or client-side UA routing works correctly.
3. **Viewport visible dimensions** (the height takes active browser bars into account).
4. **Touch Emulation** to correctly enable mobile gesture handlers.
5. **Live Window Auto-fit**: If the requested viewport exceeds the current physical window bounds, `devbrowser` resizes the browser window live using CDP `Browser.setWindowBounds` (without restarting Chrome). Position and existing size are preserved as a floor (the window never shrinks automatically). When DevTools is docked on the side (auto-opened for launch widths > 1200px), an estimated reserved width of 420px is included so DevTools does not obscure the emulated viewport.

#### What Cannot Be Emulated (And How to Audit)

Due to protocol limits, certain iOS/Safari behaviors cannot be directly simulated in Chromium:
- `safe-area-inset-*` (notch and home gestural bars) cannot be emulated.
- Dynamic viewport height shrinkage (`100vh` behavior) and Safari-specific fonts/inputs are not available.

To detect these and other common mobile layout defects, use **`browser_audit_mobile`**. It scans the DOM and stylesheets to check for:
- **`viewport-meta`**: Missing `<meta name="viewport">` or missing `viewport-fit=cover`.
- **`vh-units`**: Elements using raw `vh` units instead of dynamic viewports like `dvh` or `svh` (which can overflow or shift layout as browser controls hide).
- **`safe-area`**: Fixed elements at edges lacking safe-area insets.
- **`input-zoom`**: Input/Select fields with font-size `< 16px` (which triggers iOS Safari's annoying layout-shifting zoom on focus).
- **`tap-target`**: Interactive elements smaller than the standard `44x44` px touch target.
- **`fixed-vh`**: Fixed position elements using `vh` heights (the worst layout shifter on scroll).

### Selecting elements for the agent

Alt+click any element in the page to hand it to the agent: the click is kept away from the app
(its own handlers do not fire) and the element gets a numbered blue badge. The DevTools inspect
pointer and the DevTools Elements panel work too.

`browser_get_selected_element` keeps the **last 10 selections** as snapshots taken at selection
time (report, source code locations, cropped screenshot), so a later re-render does not change them.

| Argument | Meaning |
|---|---|
| `count` | 1–10, default 0 (all pending): consume and return the N most recent selections, newest first, clearing their badges |
| `keep` | `true` reads selections without consuming them or removing their badges |
| `clear` | `true` empties the history and removes all badges |

Reading without `keep=true` consumes the returned selections and removes their badges from the page (restarting badge numbering at 1 once all pending selections are consumed). Page reloads also clear the history and restart numbering at 1.
On desktops where Alt+drag moves windows (XFCE, KDE before Plasma 6) the click never reaches the
page; use the DevTools inspect pointer there.

### Saving screenshots directly to disk

The `browser_save_screenshot` tool is designed to produce durable documentation artifacts (such as widget and component reference images) directly on the local filesystem. This tool is isolated to the separate `browser_file` resource type for maximum security and access control.

#### Worked Example: Documenting a Widget Component

1. **Emulate the desired viewport (e.g., desktop):**
   ```json
   {
     "mode": "desktop"
   }
   ```
   *Result:* Sets the emulated device viewport to exactly `1440x900`.

2. **Capture and save a specific component by CSS selector:**
   ```json
   {
     "dir": "./docs/img",
     "name": "badges",
     "selector": ".badge-container",
     "overwrite": true
   }
   ```
   *Result:* Captures only the `.badge-container` element, cleans and resolves the destination directory to an absolute path, creates `docs/img/` if missing, and safely writes the PNG file to `docs/img/badges.png`.

3. **Reference the file in your documentation:**
   ```markdown
   <img src="docs/img/badges.png">
   ```

### Multi-agent headless sessions (`SessionPool`)

`devbrowser.NewSessionPool(PoolDeps)` isolates concurrent MCP clients by `ctx.Value(mcp.CtxKeySessionID)`. Each session gets its own headless incognito `BrowserContext` on one shared headless Chrome process pinned to the local dev certificate (`FlagSPKIList`) — separate tabs, cookies, storage, viewport emulation, and console/network/error buffers, without overwriting the OS clipboard.

- `browser_show_window` promotes **only** the calling agent's session to a visible Chrome window at its current URL and viewport so the developer can watch live and `Alt+click`.
- `browser_hide_window` (or closing the window manually) returns that session to headless mode without affecting other agents.
- `ShowHumanWindow` / `HideHumanWindow` manage a separate visible window for `webtyp dev` that lands on the project's current agent URL and shares `Alt+click` selections on the same port.
