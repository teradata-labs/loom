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
	"github.com/teradata-labs/loom/pkg/types"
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

Imported traces need an owner, the importing user: by default the local
user every caller is when authentication is off (default-user). With
authentication on, pass --owner with the user ID that should read them.

Examples:
  looms traces import traces.jsonl
  looms traces import phoenix.db --format phoenix
  looms traces import traces.jsonl --exclude-manifest synthetic.json`,
	Args: cobra.MinimumNArgs(1),
	RunE: runTracesImport,
}

var tracesSetOwnerCmd = &cobra.Command{
	Use:   "set-owner --from <owner> --to <owner>",
	Short: "Give every trace of one owner to another",
	Long: `Give every trace owned by --from (with its spans and import records)
to --to, in one transaction. For example, to hand imported traces to the
user who should read them once authentication is turned on.`,
	Args: cobra.NoArgs,
	RunE: runTracesSetOwner,
}

var (
	tracesSetOwnerFrom string
	tracesSetOwnerTo   string
)

var (
	tracesImportFormat   string
	tracesImportOwner    string
	tracesImportManifest string
)

func init() {
	tracesImportCmd.Flags().StringVar(&tracesImportFormat, "format", "auto", "jsonl, phoenix, or auto (by file extension)")
	tracesImportCmd.Flags().StringVar(&tracesImportOwner, "owner", types.DefaultUserID, "User who owns the imported traces")
	tracesImportCmd.Flags().StringVar(&tracesImportManifest, "exclude-manifest", "",
		"JSON file whose \"trace_ids\" objects (at any depth) list trace IDs never to import, such as known synthetic test traces")
	tracesSetOwnerCmd.Flags().StringVar(&tracesSetOwnerFrom, "from", "", "Current owner (required)")
	tracesSetOwnerCmd.Flags().StringVar(&tracesSetOwnerTo, "to", "", "New owner (required)")
	_ = tracesSetOwnerCmd.MarkFlagRequired("from")
	_ = tracesSetOwnerCmd.MarkFlagRequired("to")
	tracesCmd.AddCommand(tracesImportCmd, tracesSetOwnerCmd)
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

// openTraceDB opens the Loom database's trace store, migrated.
func openTraceDB(ctx context.Context) (backend.StorageBackend, tracedb.Store, error) {
	if !config.singleDatabase() {
		return nil, nil, fmt.Errorf("traces are kept in the SQLite Loom database; this configuration (backend %q, encrypted=%v) has none",
			config.Storage.Backend, config.Storage.SQLite.Encrypt)
	}
	sb, err := backend.NewStorageBackend(ctx, config.BuildProtoStorageConfig(), observability.NewNoOpTracer())
	if err != nil {
		return nil, nil, fmt.Errorf("open the Loom database: %w", err)
	}
	if err := sb.Migrate(ctx); err != nil {
		_ = sb.Close()
		return nil, nil, fmt.Errorf("migrate the Loom database: %w", err)
	}
	tdp, ok := sb.(backend.TraceDBProvider)
	if !ok || tdp.TraceDB() == nil {
		_ = sb.Close()
		return nil, nil, fmt.Errorf("this storage backend keeps no traces")
	}
	return sb, tdp.TraceDB(), nil
}

func runTracesSetOwner(cmd *cobra.Command, _ []string) error {
	ctx := context.Background()
	sb, store, err := openTraceDB(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sb.Close() }()
	traces, spans, err := store.SetOwner(ctx, tracesSetOwnerFrom, tracesSetOwnerTo)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Moved %d traces (%d spans) from %s to %s\n", traces, spans, tracesSetOwnerFrom, tracesSetOwnerTo)
	return nil
}

func runTracesImport(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	w := cmd.OutOrStdout()
	sb, store, err := openTraceDB(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sb.Close() }()

	opts := tracedb.ImportOptions{Owner: strings.TrimSpace(tracesImportOwner)}
	if opts.Owner == "" {
		return fmt.Errorf("--owner must name the user who owns the imported traces")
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
		if format == "phoenix" {
			_, _ = fmt.Fprintf(w, "  evaluations added: %d trace annotations, %d session annotations, %d span costs, %d sessions; %d skipped\n",
				res.Annotations, res.SessionAnnotations, res.SpanCosts, res.Sessions, res.EvaluationsSkipped)
		}
	}
	return nil
}
