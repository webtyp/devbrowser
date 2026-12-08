package devbrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"webtyp.com/devbrowser/cdproto/runtime"
	"webtyp.com/devbrowser/chromedp"
)

// A test that opens the camera gets Chrome's test picture with no prompt, on any machine: a screen that takes photos
// is tested end to end without a webcam.
func TestAcquireHeadless_OpensAFakeCameraWithoutAPrompt(t *testing.T) {
	t.Setenv("WEBTYP_CHROME_POOL_DIR", t.TempDir())
	t.Cleanup(func() { _ = StopSharedHeadless() })
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html></html>")) }))
	defer page.Close()

	lease, err := AcquireHeadless(context.Background())
	if err != nil {
		t.Fatalf("AcquireHeadless: %v", err)
	}
	defer lease.Close()

	var tracks float64
	err = chromedp.Run(lease.Context(),
		chromedp.Navigate(page.URL), // https with a self-signed certificate, as an app under test serves
		chromedp.Evaluate(`navigator.mediaDevices.getUserMedia({video: true}).then(s => s.getVideoTracks().length)`, &tracks,
			func(p *runtime.EvaluateParams) *runtime.EvaluateParams { return p.WithAwaitPromise(true) }),
	)
	if err != nil {
		t.Fatalf("the camera must open without a prompt: %v", err)
	}
	if tracks != 1 {
		t.Errorf("the camera gives one video track, got %v", tracks)
	}
}
