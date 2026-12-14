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
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	loomconfig "github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

// singleDatabase reports whether every SQLite-backed store shares the main
// database file (loom.db). That is the case on the SQLite backend unless the
// file is encrypted: the tool registry, scheduler and observability stores
// open the file without the SQLCipher key, so an encrypted install keeps
// them in their own files.
func (c *Config) singleDatabase() bool {
	b := c.Storage.Backend
	return (b == "" || b == "sqlite") && c.resolveStoragePath() != "" && !c.Storage.SQLite.Encrypt
}

// storePath returns the file a secondary SQLite store uses: the main
// database when singleDatabase, otherwise its own legacy file.
func (c *Config) storePath(legacy string) string {
	if c.singleDatabase() {
		return c.resolveStoragePath()
	}
	return legacy
}

// legacyStoreSources lists the database files older Loom versions kept beside
// loom.db. On a single-database install they are folded into loom.db.
func (c *Config) legacyStoreSources() []sqlite.LegacySource {
	mainPath := c.resolveStoragePath()
	// The config's data dir, not the environment's: a test or embedded
	// config pointing at a temporary directory must never reach ~/.loom.
	dataDir := c.DataDir
	if dataDir == "" {
		dataDir = loomconfig.GetLoomDataDir()
	}
	cands := []sqlite.LegacySource{
		{Label: "hitl.db", Path: filepath.Join(dataDir, "hitl.db")},
		{Label: "scheduler.db", Path: filepath.Join(dataDir, "scheduler.db")},
		{Label: "scheduler.db", Path: c.Scheduler.DBPath},
		{Label: "loom.db.tools", Path: mainPath + ".tools"},
		{Label: "tools.db", Path: filepath.Join(dataDir, "tools.db")},
		{Label: "observability.db", Path: filepath.Join(dataDir, "observability.db")},
		{Label: "observability.db", Path: c.Observability.SQLitePath},
	}
	seen := map[string]bool{}
	var out []sqlite.LegacySource
	for _, s := range cands {
		if s.Path == "" {
			continue
		}
		key := pathKey(s.Path)
		if seen[key] || key == pathKey(mainPath) {
			continue
		}
		seen[key] = true
		out = append(out, s)
	}
	return out
}

func pathKey(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		p = strings.ToLower(p)
	}
	return p
}

// consolidateLegacyStores folds the legacy database files into loom.db and
// writes a report to w. It does nothing unless singleDatabase.
func (c *Config) consolidateLegacyStores(ctx context.Context, w io.Writer, opts sqlite.ConsolidateOptions) ([]sqlite.SourceConsolidation, error) {
	if !c.singleDatabase() {
		return nil, nil
	}
	mainPath := c.resolveStoragePath()
	res, err := sqlite.ConsolidateLegacy(ctx, mainPath, c.legacyStoreSources(), opts)
	for _, r := range res {
		if opts.DryRun {
			_, _ = fmt.Fprintf(w, "  would fold %s into %s\n", r.Source.Path, mainPath)
			continue
		}
		names := make([]string, 0, len(r.Tables))
		for t := range r.Tables {
			names = append(names, t)
		}
		sort.Strings(names)
		_, _ = fmt.Fprintf(w, "  %s -> %s\n", r.Source.Path, mainPath)
		for _, t := range names {
			tc := r.Tables[t]
			_, _ = fmt.Fprintf(w, "    %-28s rows %d: copied %d, already present %d, kept as superseded %d\n",
				t, tc.Rows, tc.Inserted, tc.Identical, tc.Superseded)
		}
		switch {
		case r.Removed:
			_, _ = fmt.Fprintf(w, "    verified; legacy file removed\n")
		case r.RemoveErr != nil:
			_, _ = fmt.Fprintf(w, "    verified; legacy file NOT removed: %v\n", r.RemoveErr)
		default:
			_, _ = fmt.Fprintf(w, "    verified; legacy file kept (--keep-legacy)\n")
		}
	}
	return res, err
}

// hitlSQLitePath is the SQLite file holding HITL requests, for serve and the
// hitl CLI alike: loom.db on a single-database install, else hitl.db.
func (c *Config) hitlSQLitePath() string {
	return c.storePath(filepath.Join(loomconfig.GetLoomDataDir(), "hitl.db"))
}
