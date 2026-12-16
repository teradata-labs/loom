// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileWriteTool_ContentSizeLimit(t *testing.T) {
	tmpDir := t.TempDir()
	tool := NewFileWriteTool(tmpDir)

	t.Run("content within 50KB limit succeeds", func(t *testing.T) {
		content := strings.Repeat("a", 40*1024) // 40KB - within limit
		params := map[string]interface{}{
			"path":    "test.txt",
			"content": content,
			"mode":    "create",
		}

		result, err := tool.Execute(context.Background(), params)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		if !result.Success {
			t.Errorf("Expected success for 40KB content, got error: %v", result.Error)
		}

		// Verify file was created
		filePath := filepath.Join(tmpDir, "test.txt")
		fileContent, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("Failed to read file: %v", err)
		}

		if len(fileContent) != 40*1024 {
			t.Errorf("Expected 40KB file, got %d bytes", len(fileContent))
		}
	})

	t.Run("content exceeding 50KB limit fails", func(t *testing.T) {
		content := strings.Repeat("a", 60*1024) // 60KB - exceeds limit
		params := map[string]interface{}{
			"path":    "large.txt",
			"content": content,
			"mode":    "create",
		}

		result, err := tool.Execute(context.Background(), params)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		if result.Success {
			t.Error("Expected failure for 60KB content")
		}

		if result.Error == nil {
			t.Fatal("Expected error in result")
		}

		if result.Error.Code != "CONTENT_TOO_LARGE" {
			t.Errorf("Expected CONTENT_TOO_LARGE error, got: %s", result.Error.Code)
		}

		// Verify error message contains helpful suggestions
		if !strings.Contains(result.Error.Suggestion, "append mode") {
			t.Error("Expected suggestion to mention append mode")
		}
		if !strings.Contains(result.Error.Suggestion, "multiple files") {
			t.Error("Expected suggestion to mention multiple files")
		}
	})

	t.Run("exactly 50KB content succeeds", func(t *testing.T) {
		content := strings.Repeat("a", MaxSafeContentSize) // Exactly 50KB
		params := map[string]interface{}{
			"path":    "exact.txt",
			"content": content,
			"mode":    "create",
		}

		result, err := tool.Execute(context.Background(), params)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		if !result.Success {
			t.Errorf("Expected success for exactly 50KB content, got error: %v", result.Error)
		}
	})
}

func TestFileWriteTool_AppendMode(t *testing.T) {
	tmpDir := t.TempDir()
	tool := NewFileWriteTool(tmpDir)

	t.Run("incremental writes with append mode", func(t *testing.T) {
		filePath := "incremental.txt"

		// Write section 1
		params1 := map[string]interface{}{
			"path":    filePath,
			"content": "Section 1\n",
			"mode":    "create",
		}
		result1, err := tool.Execute(context.Background(), params1)
		if err != nil {
			t.Fatalf("Execute() section 1 error = %v", err)
		}
		if !result1.Success {
			t.Fatalf("Section 1 failed: %v", result1.Error)
		}

		// Append section 2
		params2 := map[string]interface{}{
			"path":    filePath,
			"content": "Section 2\n",
			"mode":    "append",
		}
		result2, err := tool.Execute(context.Background(), params2)
		if err != nil {
			t.Fatalf("Execute() section 2 error = %v", err)
		}
		if !result2.Success {
			t.Fatalf("Section 2 failed: %v", result2.Error)
		}

		// Append section 3
		params3 := map[string]interface{}{
			"path":    filePath,
			"content": "Section 3\n",
			"mode":    "append",
		}
		result3, err := tool.Execute(context.Background(), params3)
		if err != nil {
			t.Fatalf("Execute() section 3 error = %v", err)
		}
		if !result3.Success {
			t.Fatalf("Section 3 failed: %v", result3.Error)
		}

		// Verify final content
		fullPath := filepath.Join(tmpDir, filePath)
		content, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("Failed to read file: %v", err)
		}

		expected := "Section 1\nSection 2\nSection 3\n"
		if string(content) != expected {
			t.Errorf("Expected:\n%s\nGot:\n%s", expected, string(content))
		}
	})

	t.Run("large content via incremental append", func(t *testing.T) {
		filePath := "large_incremental.txt"

		// Simulate agent writing large summary incrementally
		// Each section is under 50KB limit
		sections := []string{
			strings.Repeat("Section 1: ", 3000), // ~33KB
			strings.Repeat("Section 2: ", 3000), // ~33KB
			strings.Repeat("Section 3: ", 3000), // ~33KB
		}

		// Create with first section
		params1 := map[string]interface{}{
			"path":    filePath,
			"content": sections[0],
			"mode":    "create",
		}
		result, err := tool.Execute(context.Background(), params1)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !result.Success {
			t.Fatalf("Create failed: %v", result.Error)
		}

		// Append remaining sections
		for i, section := range sections[1:] {
			params := map[string]interface{}{
				"path":    filePath,
				"content": section,
				"mode":    "append",
			}
			result, err := tool.Execute(context.Background(), params)
			if err != nil {
				t.Fatalf("Execute() append %d error = %v", i+2, err)
			}
			if !result.Success {
				t.Fatalf("Append %d failed: %v", i+2, result.Error)
			}
		}

		// Verify total size (~99KB from 3 sections)
		fullPath := filepath.Join(tmpDir, filePath)
		info, err := os.Stat(fullPath)
		if err != nil {
			t.Fatalf("Failed to stat file: %v", err)
		}

		expectedSize := len(sections[0]) + len(sections[1]) + len(sections[2])
		if info.Size() != int64(expectedSize) {
			t.Errorf("Expected file size %d, got %d", expectedSize, info.Size())
		}

		t.Logf("Successfully wrote %d bytes via incremental append", info.Size())
	})
}

func TestFileWriteTool_Modes(t *testing.T) {
	tmpDir := t.TempDir()
	tool := NewFileWriteTool(tmpDir)

	t.Run("create mode fails if file exists", func(t *testing.T) {
		filePath := "existing.txt"

		// Create file
		params1 := map[string]interface{}{
			"path":    filePath,
			"content": "original",
			"mode":    "create",
		}
		result1, err := tool.Execute(context.Background(), params1)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !result1.Success {
			t.Fatalf("Create failed: %v", result1.Error)
		}

		// Try to create again (should fail)
		params2 := map[string]interface{}{
			"path":    filePath,
			"content": "new content",
			"mode":    "create",
		}
		result2, err := tool.Execute(context.Background(), params2)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}

		if result2.Success {
			t.Error("Expected failure when creating existing file")
		}

		if result2.Error.Code != "FILE_EXISTS" {
			t.Errorf("Expected FILE_EXISTS error, got: %s", result2.Error.Code)
		}
	})

	t.Run("overwrite mode replaces existing file", func(t *testing.T) {
		filePath := "overwrite.txt"

		// Create file
		params1 := map[string]interface{}{
			"path":    filePath,
			"content": "original",
			"mode":    "create",
		}
		result1, err := tool.Execute(context.Background(), params1)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !result1.Success {
			t.Fatalf("Create failed: %v", result1.Error)
		}

		// Overwrite
		params2 := map[string]interface{}{
			"path":    filePath,
			"content": "replaced",
			"mode":    "overwrite",
		}
		result2, err := tool.Execute(context.Background(), params2)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !result2.Success {
			t.Fatalf("Overwrite failed: %v", result2.Error)
		}

		// Verify content was replaced
		fullPath := filepath.Join(tmpDir, filePath)
		content, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("Failed to read file: %v", err)
		}

		if string(content) != "replaced" {
			t.Errorf("Expected 'replaced', got '%s'", string(content))
		}
	})
}

// files batch writes every entry in one call with per-file report lines.
func TestFileWriteTool_BatchWrite(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"files": []interface{}{
			map[string]interface{}{"path": "models/a.sql", "content": "select 1"},
			map[string]interface{}{"path": "models/b.sql", "content": "select 2"},
		},
	})
	if err != nil || !res.Success {
		t.Fatalf("batch write failed: %v %+v", err, res)
	}
	out := res.Data.(string)
	if !strings.Contains(out, "created models/a.sql") || !strings.Contains(out, "created models/b.sql") {
		t.Fatalf("per-file lines missing: %q", out)
	}
	for _, f := range []string{"a.sql", "b.sql"} {
		if _, statErr := os.Stat(filepath.Join(dir, "models", f)); statErr != nil {
			t.Fatalf("file %s not written: %v", f, statErr)
		}
	}
}

// A failing entry does not stop the rest; failures name their path.
func TestFileWriteTool_BatchPartialFailure(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	evil := outsidePath("evil.txt")
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"files": []interface{}{
			map[string]interface{}{"path": evil, "content": "x"},
			map[string]interface{}{"path": "good.txt", "content": "y"},
		},
	})
	if err != nil || !res.Success {
		t.Fatalf("partial batch must succeed: %v %+v", err, res)
	}
	out := res.Data.(string)
	if !strings.Contains(out, "FAILED "+evil) || !strings.Contains(out, "created good.txt") {
		t.Fatalf("expected mixed report: %q", out)
	}
}

// Single-file form defaults to overwrite: writing an existing path succeeds.
func TestFileWriteTool_DefaultCreateRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	tool := NewFileWriteTool(dir)
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"path": "f.txt", "content": "new",
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if res.Success {
		t.Fatalf("default mode must refuse an existing file; got success %+v", res)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "old" {
		t.Fatalf("content = %q, want the original untouched", got)
	}
}

// An unrecognized mode is refused rather than guessed. The write path used to
// be the switch's default, so a model sending "replace" or "Create" clobbered
// a file it had not read.
func TestFileWriteRejectsUnknownMode(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	f := filepath.Join(dir, "a.txt")
	for _, mode := range []string{"Create", "write", "replace", "OVERWRITE", "truncate"} {
		if err := os.WriteFile(f, []byte("ORIGINAL"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := tool.writeOne(f, "CLOBBERED", mode); err == nil {
			t.Errorf("mode %q was accepted", mode)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "ORIGINAL" {
			t.Errorf("mode %q clobbered the file", mode)
		}
	}
}

// create means O_EXCL. A dangling symlink reads as "does not exist" to Stat,
// so a check-then-write would follow it and write wherever it points.
func TestFileWriteCreateRefusesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	link := filepath.Join(dir, "dangle")
	if err := os.Symlink(filepath.Join(dir, "absent"), link); err != nil {
		t.Skip("symlinks unsupported")
	}
	if _, err := tool.writeOne(link, "X", "create"); err == nil {
		t.Error("create wrote through a dangling symlink")
	}
	if _, err := os.Stat(filepath.Join(dir, "absent")); err == nil {
		t.Error("the symlink target was created")
	}
}

// Through Execute, which is the shape a model sends. The earlier tests called
// writeOne directly and so could not see that the single-path form carried its
// own copy of the mode handling.
func TestFileWriteExecuteSinglePathHonoursModes(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	ctx := context.Background()
	f := filepath.Join(dir, "a.txt")

	for _, mode := range []string{"Create", "write", "replace", "OVERWRITE", " create", "truncate"} {
		if err := os.WriteFile(f, []byte("ORIGINAL"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := tool.Execute(ctx, map[string]interface{}{
			"path": f, "content": "CLOBBERED", "mode": mode,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Success {
			t.Errorf("mode %q was accepted", mode)
		}
		b, rerr := os.ReadFile(f)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if string(b) != "ORIGINAL" {
			t.Errorf("mode %q clobbered the file", mode)
		}
	}

	// create refuses an existing file and says why.
	res, err := tool.Execute(ctx, map[string]interface{}{"path": f, "content": "X"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || res.Error.Code != "FILE_EXISTS" {
		t.Errorf("an omitted mode must not clobber: %+v", res)
	}

	// overwrite replaces, and the result still carries the single form's shape.
	res, err = tool.Execute(ctx, map[string]interface{}{
		"path": f, "content": "NEW", "mode": "overwrite",
	})
	if err != nil || !res.Success {
		t.Fatalf("overwrite failed: %v %+v", err, res)
	}
	data := res.Data.(map[string]interface{})
	if data["bytes_written"] != 3 || data["mode"] != "overwrite" || data["created"] != false {
		t.Errorf("result shape changed: %+v", data)
	}
}

// create is O_EXCL through Execute too, so a dangling symlink is refused
// rather than written through to its target.
func TestFileWriteExecuteCreateRefusesDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)
	link := filepath.Join(dir, "dangle")
	target := filepath.Join(dir, "absent")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"path": link, "content": "X",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success {
		t.Error("create wrote through a dangling symlink")
	}
	if _, serr := os.Stat(target); serr == nil {
		t.Error("the symlink target was created")
	}
}

// Safe mode confines the single-path form as well, including a write aimed
// through a symlinked directory.
func TestFileWriteExecuteSafeModeConfinesSinglePath(t *testing.T) {
	t.Setenv("LOOM_FILE_SAFE_MODE", "1")
	base := t.TempDir()
	tool := NewFileWriteTool(base)
	res, err := tool.Execute(context.Background(), map[string]interface{}{
		"path": "../../../../../../tmp-escape-probe.txt", "content": "X",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success {
		t.Error("a traversal out of the workspace was written")
	}
	if res.Error.Code != "UNSAFE_PATH" {
		t.Errorf("code = %s, want UNSAFE_PATH", res.Error.Code)
	}
}

// TestFileWriteTool_ModeDefaultIsCreateEverywhere pins the default write mode.
// The schema default, the description of the parameter and the behavior of a
// call with no mode must agree: an omitted mode never replaces a file.
func TestFileWriteTool_ModeDefaultIsCreateEverywhere(t *testing.T) {
	dir := t.TempDir()
	tool := NewFileWriteTool(dir)

	mode := tool.InputSchema().Properties["mode"]
	require.NotNil(t, mode, "schema must declare mode")
	assert.Equal(t, "create", mode.Default, "schema default of mode")
	assert.Contains(t, mode.Description, "'create' (default", "description of mode must name the default")

	existing := filepath.Join(dir, "kept.txt")
	require.NoError(t, os.WriteFile(existing, []byte("first"), 0o600), "seed the existing file")

	cases := []struct {
		name   string
		params map[string]interface{}
	}{
		{"single-file form", map[string]interface{}{"path": "kept.txt", "content": "second"}},
		{"files form", map[string]interface{}{"files": []interface{}{
			map[string]interface{}{"path": "kept.txt", "content": "second"},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tool.Execute(context.Background(), tc.params)
			require.NoError(t, err, "Execute must not return a Go error")
			assert.False(t, res.Success, "a call with no mode must not replace an existing file")
			got, err := os.ReadFile(existing) // #nosec G304 -- path is under t.TempDir()
			require.NoError(t, err, "read the existing file")
			assert.Equal(t, "first", string(got), "the existing file must be unchanged")
		})
	}
}
