package devbrowser

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	wtctx "webtyp.com/context"
	"webtyp.com/devbrowser"
	"webtyp.com/mcp"
)

func TestSessionPool_IsolatesSessionsAndListsWindowTools(t *testing.T) {
	pool := devbrowser.NewSessionPool(devbrowser.PoolDeps{TestMode: true})
	defer pool.CloseAll()

	a := pool.SessionFor("agent-a")
	b := pool.SessionFor("agent-b")
	if a == b {
		t.Fatal("distinct session IDs must receive distinct DevBrowser instances")
	}
	if !a.Headless || !b.Headless {
		t.Fatal("MCP browser sessions must default to headless")
	}
	if pool.SessionFor("") != pool.SessionFor(devbrowser.DefaultSessionID) {
		t.Fatal("empty session ID must map to DefaultSessionID")
	}
	if pool.SessionCount() != 3 {
		t.Fatalf("SessionCount = %d, want 3", pool.SessionCount())
	}

	if err := pool.CloseSession("agent-a"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if pool.SessionCount() != 2 {
		t.Fatalf("SessionCount after CloseSession = %d, want 2", pool.SessionCount())
	}

	names := map[string]bool{}
	for _, tool := range pool.Tools() {
		names[tool.Name] = true
	}
	for _, want := range []string{"browser_navigate", "browser_screenshot", "browser_show_window", "browser_hide_window"} {
		if !names[want] {
			t.Errorf("SessionPool.Tools() missing %s", want)
		}
	}
}

func TestSessionPool_TwoConcurrentHeadlessSessions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/page-a":
			http.SetCookie(w, &http.Cookie{Name: "agent", Value: "alpha", Path: "/"})
			fmt.Fprint(w, `<!doctype html><html><body><h1 id="title">Page A</h1><script>console.log("hello-from-a");</script></body></html>`)
		case "/page-b":
			http.SetCookie(w, &http.Cookie{Name: "agent", Value: "beta", Path: "/"})
			fmt.Fprint(w, `<!doctype html><html><body><h1 id="title">Page B</h1><script>console.log("hello-from-b");</script></body></html>`)
		default:
			fmt.Fprint(w, `<!doctype html><html><body><h1>Home</h1></body></html>`)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := u.Port()

	pool := devbrowser.NewSessionPool(devbrowser.PoolDeps{})
	defer pool.CloseAll()

	tools := map[string]mcp.Tool{}
	for _, tool := range pool.Tools() {
		tools[tool.Name] = tool
	}

	ctxA := wtctx.Background()
	ctxA.Set(mcp.CtxKeySessionID, "session-a")
	ctxB := wtctx.Background()
	ctxB.Set(mcp.CtxKeySessionID, "session-b")

	// Open both sessions on the same port, then navigate to different pages.
	if err := pool.OpenForSession("session-a", port, false, nil); err != nil {
		t.Fatalf("OpenForSession A: %v", err)
	}
	if err := pool.OpenForSession("session-b", port, false, nil); err != nil {
		t.Fatalf("OpenForSession B: %v", err)
	}

	if _, err := tools["browser_navigate"].Execute(ctxA, mcp.Request{
		Params: mcp.CallToolParams{Arguments: fmt.Sprintf(`{"url":"%s/page-a"}`, srv.URL)},
	}); err != nil {
		t.Fatalf("navigate A: %v", err)
	}
	if _, err := tools["browser_navigate"].Execute(ctxB, mcp.Request{
		Params: mcp.CallToolParams{Arguments: fmt.Sprintf(`{"url":"%s/page-b"}`, srv.URL)},
	}); err != nil {
		t.Fatalf("navigate B: %v", err)
	}

	// Emulate mobile ONLY in session A.
	if _, err := tools["browser_emulate_device"].Execute(ctxA, mcp.Request{
		Params: mcp.CallToolParams{Arguments: `{"mode":"mobile"}`},
	}); err != nil {
		t.Fatalf("emulate A: %v", err)
	}

	// Verify session A still sees /page-a, cookie alpha, console hello-from-a, and mobile width.
	resA, err := tools["browser_evaluate_js"].Execute(ctxA, mcp.Request{
		Params: mcp.CallToolParams{Arguments: `{"script":"location.pathname + '|' + document.cookie + '|' + window.innerWidth"}`},
	})
	if err != nil {
		t.Fatalf("eval A: %v", err)
	}
	txtA := resA.Content
	if !strings.Contains(txtA, "/page-a") || !strings.Contains(txtA, "agent=alpha") || strings.Contains(txtA, "agent=beta") {
		t.Fatalf("session A state leaked or drifted: %s", txtA)
	}

	// Verify session B still sees /page-b, cookie beta, and did NOT get session A's cookie or URL.
	resB, err := tools["browser_evaluate_js"].Execute(ctxB, mcp.Request{
		Params: mcp.CallToolParams{Arguments: `{"script":"location.pathname + '|' + document.cookie"}`},
	})
	if err != nil {
		t.Fatalf("eval B: %v", err)
	}
	txtB := resB.Content
	if !strings.Contains(txtB, "/page-b") || !strings.Contains(txtB, "agent=beta") || strings.Contains(txtB, "agent=alpha") {
		t.Fatalf("session B state leaked or drifted: %s", txtB)
	}

	// Verify console isolation.
	consA, err := tools["browser_get_console"].Execute(ctxA, mcp.Request{Params: mcp.CallToolParams{Arguments: `{}`}})
	if err != nil {
		t.Fatalf("console A: %v", err)
	}
	if !strings.Contains(consA.Content, "hello-from-a") || strings.Contains(consA.Content, "hello-from-b") {
		t.Fatalf("session A console leaked: %s", consA.Content)
	}

	consB, err := tools["browser_get_console"].Execute(ctxB, mcp.Request{Params: mcp.CallToolParams{Arguments: `{}`}})
	if err != nil {
		t.Fatalf("console B: %v", err)
	}
	if !strings.Contains(consB.Content, "hello-from-b") || strings.Contains(consB.Content, "hello-from-a") {
		t.Fatalf("session B console leaked: %s", consB.Content)
	}

	// Closing session A must NOT kill session B or the shared headless Chrome.
	if err := pool.CloseSession("session-a"); err != nil {
		t.Fatalf("CloseSession A: %v", err)
	}
	resBAfter, err := tools["browser_evaluate_js"].Execute(ctxB, mcp.Request{
		Params: mcp.CallToolParams{Arguments: `{"script":"document.getElementById('title').textContent"}`},
	})
	if err != nil {
		t.Fatalf("eval B after closing A: %v", err)
	}
	if !strings.Contains(resBAfter.Content, "Page B") {
		t.Fatalf("session B broken after closing A: %s", resBAfter.Content)
	}
}

func TestSessionPool_OpenPortURLDoesNotOverwriteOtherPortTab(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><html><body><h1 id="p">Srv1</h1></body></html>`)
	}))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<!doctype html><html><body><h1 id="p">Srv2:%s</h1></body></html>`, r.URL.Path)
	}))
	defer srv2.Close()

	u1, _ := url.Parse(srv1.URL)
	u2, _ := url.Parse(srv2.URL)

	pool := devbrowser.NewSessionPool(devbrowser.PoolDeps{})
	defer pool.CloseAll()

	// Use an isolated headless session to test OpenPortURL across two ports without popping a GUI window.
	b := pool.SessionFor("human-sim")
	if err := b.OpenPortURL(u1.Port(), false, srv1.URL+"/"); err != nil {
		t.Fatalf("OpenPortURL port1: %v", err)
	}
	if err := b.OpenPortURL(u2.Port(), false, srv2.URL+"/detail"); err != nil {
		t.Fatalf("OpenPortURL port2: %v", err)
	}

	// Active tab (CurrentURL) must be srv2/detail (so browser_show_window opens the active project, not the first one).
	activeURL, err := b.CurrentURL()
	if err != nil {
		t.Fatalf("CurrentURL: %v", err)
	}
	if !strings.Contains(activeURL, ":"+u2.Port()+"/detail") {
		t.Fatalf("CurrentURL = %q, want active tab on port %s/detail", activeURL, u2.Port())
	}
	// Switching back to port1 must still find srv1 intact (not overwritten with srv2).
	if err := b.OpenPort(u1.Port(), false); err != nil {
		t.Fatalf("OpenPort back to port1: %v", err)
	}
	backURL, err := b.CurrentURL()
	if err != nil {
		t.Fatalf("CurrentURL back on port1: %v", err)
	}
	if !strings.Contains(backURL, ":"+u1.Port()) {
		t.Fatalf("port1 tab was overwritten to %q, want port %s", backURL, u1.Port())
	}
	// SaveGeometry on a pool session (DB == nil) must never panic when promoted to visible.
	b.SaveGeometry(100, 50, 1280, 800)
}

func TestSessionPool_HumanWindowsSeparateByDefaultAndTabbedOptIn(t *testing.T) {
	pool := devbrowser.NewSessionPool(devbrowser.PoolDeps{TestMode: true})
	defer pool.CloseAll()

	dirA := t.TempDir()
	dirB := t.TempDir()

	// Default (HumanWindowSeparate): each project port gets its own visible *DevBrowser and profile.
	if err := pool.ShowHumanWindow(devbrowser.HumanWindowRequest{
		Port: "18080", ProfileDir: dirA, Mode: devbrowser.HumanWindowSeparate,
	}); err != nil {
		t.Fatalf("ShowHumanWindow A: %v", err)
	}
	if err := pool.ShowHumanWindow(devbrowser.HumanWindowRequest{
		Port: "18081", ProfileDir: dirB, Mode: devbrowser.HumanWindowSeparate,
	}); err != nil {
		t.Fatalf("ShowHumanWindow B: %v", err)
	}

	bA := pool.HumanBrowserFor("18080", dirA)
	bB := pool.HumanBrowserFor("18081", dirB)
	if bA == bB {
		t.Fatal("default HumanWindowSeparate must create distinct browser windows per project port")
	}
	if bA.ProfileDir == bB.ProfileDir {
		t.Fatalf("distinct projects must not share Chrome profile dir: %q", bA.ProfileDir)
	}

	// Opt-in (--tabs / HumanWindowTabbed): shares one tabbed *DevBrowser.
	if err := pool.ShowHumanWindow(devbrowser.HumanWindowRequest{
		Port: "18082", Mode: devbrowser.HumanWindowTabbed,
	}); err != nil {
		t.Fatalf("ShowHumanWindow tabbed: %v", err)
	}
	if pool.HumanTabbedBrowser() == bA || pool.HumanTabbedBrowser() == bB {
		t.Fatal("tabbed human browser must stay separate from dedicated project windows")
	}
}
