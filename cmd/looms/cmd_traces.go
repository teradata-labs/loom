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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/backend"
	"github.com/teradata-labs/loom/pkg/tracedb"
)

var tracesCmd = &cobra.Command{
	Use:   "traces",
	Short: "Manage traces kept in the Loom database",
}

var tracesImportCmd = &cobra.Command{
	Use:   "import <file>...",
	Short: "Import trace archives (JSONL) or Phoenix databases into the Loom database",
	Long: `Import traces into the Loom database, where GetTrace and the trace
browser read them.

A .jsonl file is a Loom trace archive (one {"trace_id", "session_id", "span"}
object per line); a .db file is an Arize Phoenix SQLite database. Each file
is imported in one transaction and recorded by its SHA-256, so importing the
same file again changes nothing. A span already stored is kept; a copy with
more attributes enriches it, and a copy with other content is recorded in
_merge_superseded_rows instead of overwriting it.

Imported traces need an owner: by default this installation
(install:<install_id>), which callers can read while ownership is not
enforced. Use --owner to give them to a user instead.

Examples:
  looms traces import traces.jsonl
  looms traces import phoenix.db --format phoenix
  looms traces import traces.jsonl --exclude-manifest synthetic.json`,
	Args: cobra.MinimumNArgs(1),
	RunE: runTracesImport,
}

var (
	tracesImportFormat   string
	tracesImportOwner    string
	tracesImportManifest string
)

func init() {
	tracesImportCmd.Flags().StringVar(&tracesImportFormat, "format", "auto", "jsonl, phoenix, or auto (by file extension)")
	tracesImportCmd.Flags().StringVar(&tracesImportOwner, "owner", "", "Owner of the imported traces (default: install:<install_id>)")
	tracesImportCmd.Flags().StringVar(&tracesImportManifest, "exclude-manifest", "",
		"JSON file whose \"trace_ids\" objects (at any depth) list trace IDs never to import, such as known synthetic test traces")
	tracesCmd.AddCommand(tracesImportCmd)
	rootCmd.AddCommand(tracesCmd)
}

// manifestTraceIDs collects the keys of every "trace_ids" object, and the
// strings of every "trace_ids" array, anywhere in a JSON document.
func manifestTraceIDs(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- a manifest the operator names
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	out := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if k == "trace_ids" {
					switch ids := c.(type) {
					case map[string]any:
						for id := range ids {
							out[tracedb.CanonicalTraceID(id)] = true
						}
					case []any:
						for _, id := range ids {
							if s, ok := id.(string); ok {
								out[tracedb.CanonicalTraceID(s)] = true
							}
						}
					}
					continue
				}
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(doc)
	return out, nil
}

func runTracesImport(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	w := cmd.OutOrStdout()
	if !config.singleDatabase() {
		return fmt.Errorf("traces are kept in the SQLite Loom database; this configuration (backend %q, encrypted=%v) has none",
			config.Storage.Backend, config.Storage.SQLite.Encrypt)
	}
	sb, err := backend.NewStorageBackend(ctx, config.BuildProtoStorageConfig(), observability.NewNoOpTracer())
	if err != nil {
		return fmt.Errorf("open the Loom database: %w", err)
	}
	defer func() { _ = sb.Close() }()
	if err := sb.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate the Loom database: %w", err)
	}
	tdp, ok := sb.(backend.TraceDBProvider)
	if !ok || tdp.TraceDB() == nil {
		return fmt.Errorf("this storage backend keeps no traces")
	}
	store := tdp.TraceDB()

	opts := tracedb.ImportOptions{Owner: strings.TrimSpace(tracesImportOwner)}
	if opts.Owner == "" {
		wsp, ok := sb.(backend.WorkspaceStoreProvider)
		if !ok || wsp.WorkspaceStore() == nil {
			return fmt.Errorf("no installation identity to own the traces; pass --owner")
		}
		inst, err := wsp.WorkspaceStore().Installation(ctx)
		if err != nil {
			return err
		}
		opts.Owner = "install:" + inst.InstallID
	}
	if tracesImportManifest != "" {
		if opts.ExcludeTraceIDs, err = manifestTraceIDs(tracesImportManifest); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(w, "Excluding %d trace IDs listed in %s\n", len(opts.ExcludeTraceIDs), tracesImportManifest)
	}

	for _, path := range args {
		format := tracesImportFormat
		if format == "auto" {
			switch strings.ToLower(filepath.Ext(path)) {
			case ".jsonl", ".json", ".ndjson":
				format = "jsonl"
			case ".db", ".sqlite", ".sqlite3":
				format = "phoenix"
			default:
				return fmt.Errorf("%s: cannot tell the format; pass --format jsonl or --format phoenix", path)
			}
		}
		var res *tracedb.ImportResult
		switch format {
		case "jsonl":
			res, err = store.ImportJSONL(ctx, path, opts)
		case "phoenix":
			res, err = store.ImportPhoenix(ctx, path, opts)
		default:
			return fmt.Errorf("unknown format %q", format)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if res.AlreadyImported {
			_, _ = fmt.Fprintf(w, "%s: already imported as %s (nothing changed)\n", path, res.Source)
		}
		_, _ = fmt.Fprintf(w, "%s -> %s\n  owner %s; %d lines; spans: %d inserted, %d already present, %d enriched, %d conflicting (kept, recorded), %d skipped; %d traces touched\n",
			path, res.Source, opts.Owner, res.Lines, res.SpansInserted, res.SpansPresent, res.SpansEnriched, res.SpansConflict,
			res.SpansSkipped, res.Traces)
	}
	return nil
}
