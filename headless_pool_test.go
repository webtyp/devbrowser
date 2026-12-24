package devbrowser

import (
	"context"
	"testing"

	"webtyp.com/devbrowser/chromedp"
	"webtyp.com/device"
)

func TestHeadlessSlotsFor_DynamicUpToCap(t *testing.T) {
	cases := []struct {
		name    string
		profile device.Profile
		want    int
	}{
		{name: "minimal", profile: device.Profile{Cores: 2, AvailableMemoryGB: 1.0}, want: 1},
		{name: "medium_host", profile: device.Profile{Cores: 16, AvailableMemoryGB: 6.0}, want: 8},
		{name: "large_host_capped", profile: device.Profile{Cores: 64, AvailableMemoryGB: 64.0}, want: headlessMaxSlots},
		{name: "low_ram_clamps_to_1", profile: device.Profile{Cores: 16, AvailableMemoryGB: 0.2}, want: 1},
	}
	for _, tc := range cases {
		if got := headlessSlotsFor(tc.profile); got != tc.want {
			t.Errorf("%s: headlessSlotsFor(%+v) = %d, want %d", tc.name, tc.profile, got, tc.want)
		}
	}
}

func TestAcquireHeadless_ReusesSingleChromeWithIsolatedContexts(t *testing.T) {
	t.Setenv("WEBTYP_CHROME_POOL_DIR", t.TempDir())
	t.Cleanup(func() { _ = StopSharedHeadless() })

	ctx := context.Background()
	l1, err := AcquireHeadless(ctx)
	if err != nil {
		t.Fatalf("first AcquireHeadless: %v", err)
	}
	defer l1.Close()

	l2, err := AcquireHeadless(ctx)
	if err != nil {
		t.Fatalf("second AcquireHeadless: %v", err)
	}
	defer l2.Close()

	if l1.WSURL() != l2.WSURL() {
		t.Fatalf("expected same shared Chrome WSURL, got %q vs %q", l1.WSURL(), l2.WSURL())
	}

	// Verify both contexts are isolated (setting a global in l1 does not leak to l2).
	if err := chromedp.Run(l1.Context(), chromedp.Evaluate(`window.__iso = "from-l1"`, nil)); err != nil {
		t.Fatalf("eval l1: %v", err)
	}
	var seen string
	if err := chromedp.Run(l2.Context(), chromedp.Evaluate(`window.__iso || ""`, &seen)); err != nil {
		t.Fatalf("eval l2: %v", err)
	}
	if seen != "" {
		t.Fatalf("expected isolated browser context in l2, got %q", seen)
	}
}
