// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestWebBrowseAnchorLiveScreenshot creates one billable browser. TestMain
// clears provider credentials, so only an explicit test key enables this.
func TestWebBrowseAnchorLiveScreenshot(t *testing.T) {
	key := os.Getenv("LOOM_TEST_ANCHOR_API_KEY")
	if key == "" || testing.Short() {
		t.Skip("requires LOOM_TEST_ANCHOR_API_KEY and a live Anchor account")
	}
	t.Setenv(AnchorAPIKeyEnv, key)
	t.Setenv("LOOM_WEB_BROWSE_ANCHOR_ENDPOINT", DefaultAnchorEndpoint)
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	t.Setenv(WebBrowseMaxScreenshotsEnv, "1")
	ctx, id := sessionCtx(t)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tool := NewWebBrowseTool()
	run := func(action string) map[string]any {
		t.Helper()
		result, err := tool.Execute(ctx, map[string]any{"action": action})
		require.NoError(t, err)
		if !result.Success {
			t.Fatalf("%s failed: %s", action, result.Error.Code)
		}
		return result.Data.(map[string]any)
	}
	run("start")
	s, ok := lookupBrowseSession(id)
	require.True(t, ok)
	defer func() {
		if _, open := lookupBrowseSession(id); open {
			c, stop := context.WithTimeout(context.Background(), WebBrowseCleanupTimeout)
			defer stop()
			if err := newAnchorBrowserProvider().End(c, s.id); err != nil && !errors.Is(err, ErrBrowserSessionGone) {
				t.Error("could not end test browser")
			}
		}
	}()
	// Use a deterministic fixture in the real browser, not a third-party page.
	_, err := newAnchorBrowserProvider().runOnPage(ctx, s.id, `await page.setContent(
	  '<body style="background:#00ff00"><h1>Loom fixture</h1><input value="visible-field">' +
	  '<input type="hidden" value="hidden-test"><input autocomplete="cc-number" value="masked-test"></body>');
	  return true;`)
	require.NoError(t, err)
	data, err := json.Marshal(run("content"))
	require.NoError(t, err)
	require.Contains(t, string(data), "Loom fixture")
	require.Contains(t, string(data), "visible-field")
	require.NotContains(t, string(data), "hidden-test")
	require.NotContains(t, string(data), "masked-test")
	first := run("screenshot")["path"].(string)
	last := run("screenshot")["path"].(string)
	require.NoFileExists(t, first)
	f, err := os.Open(last) // #nosec G304 -- generated under the test's private data directory
	require.NoError(t, err)
	img, err := png.Decode(f)
	require.NoError(t, f.Close())
	require.NoError(t, err)
	require.False(t, img.Bounds().Empty())
	r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/2).RGBA()
	require.True(t, g > r && g > b, "expected the fixture's green background")
	t.Logf("decoded PNG: %v", img.Bounds().Size())
	run("end")
	NewWebBrowseCleanupHook(nil, nil)(ctx, id)
	require.NoFileExists(t, last)
}
