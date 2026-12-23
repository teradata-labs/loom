// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/teradata-labs/loom/pkg/shelljail"
)

// TestMain isolates the builtin tool tests from the ambient environment.
//
// The web search tool reads provider API keys from environment variables and
// force-selects Tavily whenever TAVILY_API_KEY is present (see web_search.go).
// If a developer runs the suite with any of these keys exported, tests that
// assert "no API key" behavior or pin a specific provider would silently change
// outcome — for example TestWebSearchTool_DefaultProvider_NoAPIKey would attempt
// a live Tavily request and dereference a nil error. Clearing the keys once,
// here, keeps every test in the package deterministic regardless of who runs it.
//
// It also points the loom data directory at a temporary folder, for the same
// reason: see below.
func TestMain(m *testing.M) {
	// The jailed shell_execute tests re-execute this binary as the jail.
	shelljail.Main()

	for _, key := range []string{
		"TAVILY_API_KEY",
		"BRAVE_API_KEY",
		"BRAVE_SEARCH_API_KEY",
		"SERPAPI_KEY",
		"SERPAPI_API_KEY",
		WebSearchOnlyProviderEnv,
	} {
		_ = os.Unsetenv(key)
	}

	// The loom data directory of every test in the package is a temporary
	// folder. Without this, a tool that is given no directory uses the
	// default, ~/.loom: shell_execute then checks that folder and runs its
	// commands in it, so the tests depended on the data of whoever ran them
	// (and failed where the folder cannot be read). A test that needs a
	// directory of its own still sets one with t.Setenv.
	dataDir, err := os.MkdirTemp("", "loom-builtin-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create a temporary loom data directory: %v\n", err)
		os.Exit(1)
	}
	// The resolved path, as the TestMains of pkg/shelljail and pkg/agent set
	// it: on macOS the temporary folder is under /var, a link to
	// /private/var. shell_execute resolves both sides before it compares
	// them, so the tests pass without this; it keeps what a test reads from
	// the variable equal to what the tool reports.
	if resolved, err := filepath.EvalSymlinks(dataDir); err == nil {
		dataDir = resolved
	}
	_ = os.Setenv("LOOM_DATA_DIR", dataDir)
	_ = os.Unsetenv("LOOM_SANDBOX_DIR")

	code := m.Run()
	_ = os.RemoveAll(dataDir)
	os.Exit(code)
}
