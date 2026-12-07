// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
)

func loadOTLPTestConfig(t *testing.T, extra string) *Config {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	cfgPath := filepath.Join(t.TempDir(), "looms.yaml")
	// A provider that needs no credentials, so Validate reaches the observability checks.
	yaml := "llm:\n  provider: ollama\n  ollama_endpoint: http://127.0.0.1:11434\n  ollama_model: llama3\n" +
		"observability:\n  enabled: true\n  mode: otel\n  otlp_endpoint: http://127.0.0.1:6006/v1/traces\n" + extra
	require.NoError(t, os.WriteFile(cfgPath, []byte(yaml), 0o600))
	cfg, err := LoadConfig(cfgPath)
	require.NoError(t, err)
	return cfg
}

func TestLoadConfig_OTLPRecordEvalRuns(t *testing.T) {
	t.Run("default off", func(t *testing.T) {
		cfg := loadOTLPTestConfig(t, "")
		assert.False(t, cfg.Observability.OTLPRecordEvalRuns)
	})
	t.Run("sqlite record validates", func(t *testing.T) {
		cfg := loadOTLPTestConfig(t, "  otlp_record_eval_runs: true\n  storage_type: sqlite\n  sqlite_path: ./observability.db\n")
		assert.True(t, cfg.Observability.OTLPRecordEvalRuns)
		require.NoError(t, cfg.Validate())
	})
	t.Run("requires sqlite storage", func(t *testing.T) {
		for extra, missing := range map[string]string{
			"  otlp_record_eval_runs: true\n":                         "storage_type",
			"  otlp_record_eval_runs: true\n  storage_type: memory\n": "storage_type",
			"  otlp_record_eval_runs: true\n  storage_type: sqlite\n": "sqlite_path",
		} {
			cfg := loadOTLPTestConfig(t, extra)
			err := cfg.Validate()
			require.Error(t, err, extra)
			assert.Contains(t, err.Error(), "otlp_record_eval_runs", extra)
			assert.Contains(t, err.Error(), missing, "the error names the missing key")
		}
	})
}

// shutdownOTLP closes a tracer whose OTLP endpoint is not running: export
// fails, the recorder still closes.
func shutdownOTLP(t *testing.T, tr *observability.OTelTracer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tr.Shutdown(ctx)
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func assertRecorded(t *testing.T, dbPath, wantSessionID string) {
	t.Helper()
	db := openTestDB(t, dbPath)
	var rows int
	var sessionID, status string
	require.NoError(t, db.QueryRow(`SELECT count(*), max(session_id) FROM eval_runs`).Scan(&rows, &sessionID))
	assert.Equal(t, 1, rows, "the span is recorded in the configured sqlite_path")
	assert.Equal(t, wantSessionID, sessionID)
	require.NoError(t, db.QueryRow(`SELECT status FROM evals`).Scan(&status))
	assert.Equal(t, "completed", status, "Shutdown closes the recorder")
}

func TestNewOTLPTracer_RecordsEvalRuns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "observability.db")
	tr, err := newOTLPTracer(ObservabilityConfig{
		OTLPEndpoint:       "http://127.0.0.1:6006/v1/traces",
		OTLPInsecure:       true,
		OTLPRecordEvalRuns: true,
		StorageType:        "sqlite",
		SQLitePath:         dbPath,
	}, "looms", "test", serveEmbeddedFlushInterval, zap.NewNop())
	require.NoError(t, err)

	_, span := tr.StartSpan(context.Background(), "agent.chat")
	span.SetAttribute("session.id", "smoke-1")
	tr.EndSpan(span)
	shutdownOTLP(t, tr)

	assertRecorded(t, dbPath, "smoke-1")
}

func TestNewOTLPTracer_WithoutKeyWritesNoSQLite(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "observability.db")
	// Embedded storage settings alone do not turn the record on.
	tr, err := newOTLPTracer(ObservabilityConfig{
		OTLPEndpoint: "http://127.0.0.1:6006/v1/traces",
		OTLPInsecure: true,
		StorageType:  "sqlite",
		SQLitePath:   dbPath,
	}, "looms", "test", serveEmbeddedFlushInterval, zap.NewNop())
	require.NoError(t, err)

	_, span := tr.StartSpan(context.Background(), "agent.chat")
	tr.EndSpan(span)
	shutdownOTLP(t, tr)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "mode: otel without otlp_record_eval_runs writes no SQLite file")
}

func TestNewOTLPTracer_ClosesRecorderWhenTracerFails(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("LOOM_OTLP_ENDPOINT", "")
	dbPath := filepath.Join(t.TempDir(), "observability.db")
	_, err := newOTLPTracer(ObservabilityConfig{
		OTLPRecordEvalRuns: true,
		StorageType:        "sqlite",
		SQLitePath:         dbPath,
	}, "looms", "test", serveEmbeddedFlushInterval, zap.NewNop())
	require.Error(t, err, "no endpoint")
	// The recorder opened the file; it must be closed so it can be removed.
	require.NoError(t, os.Remove(dbPath))
}

// TestWorkflowRuntime_HonorsOTLPRecordEvalRuns builds the looms workflow
// tracer from config and checks it records eval_runs while exporting.
func TestWorkflowRuntime_HonorsOTLPRecordEvalRuns(t *testing.T) {
	isolateWorkflowStorage(t)
	dbPath := filepath.Join(t.TempDir(), "observability.db")
	config.Observability = ObservabilityConfig{
		Enabled:            true,
		Mode:               "otel",
		OTLPEndpoint:       "http://127.0.0.1:6006/v1/traces",
		OTLPInsecure:       true,
		OTLPRecordEvalRuns: true,
		StorageType:        "sqlite",
		SQLitePath:         dbPath,
	}

	rt, err := newWorkflowRuntime()
	require.NoError(t, err)
	tr, ok := rt.tracer.(*observability.OTelTracer)
	require.True(t, ok, "mode: otel builds the OTel tracer, got %T", rt.tracer)
	_, span := tr.StartSpan(context.Background(), "workflow.stage")
	span.SetAttribute("session.id", "wf-1")
	tr.EndSpan(span)
	rt.Close() // runs the tracer's Shutdown, which closes the recorder

	assertRecorded(t, dbPath, "wf-1")
}

// TestOTLPTracerCallSites checks that looms serve and looms workflow build
// the OTLP tracer only through newOTLPTracer, so both honor every setting it
// applies (otlp_record_eval_runs included).
func TestOTLPTracerCallSites(t *testing.T) {
	for _, file := range []string{"cmd_serve.go", "cmd_workflow.go"} {
		t.Run(file, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
			require.NoError(t, err)
			var viaHelper, direct int
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					if fn.Name == "newOTLPTracer" {
						viaHelper++
					}
				case *ast.SelectorExpr:
					if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "observability" && fn.Sel.Name == "NewOTelTracer" {
						direct++
					}
				}
				return true
			})
			assert.Equal(t, 1, viaHelper, "%s calls newOTLPTracer once", file)
			assert.Zero(t, direct, "%s must not call observability.NewOTelTracer directly", file)
		})
	}
}
