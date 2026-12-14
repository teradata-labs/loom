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

//go:build fts5

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// HuggingFace URLs for LongMemEval datasets (not in GitHub repo)
	baseURL = "https://huggingface.co/datasets/xiaowu0162/longmemeval-cleaned/resolve/main"
)

// Dataset files available for download.
var datasetFiles = map[string]string{
	"oracle": "longmemeval_oracle.json",
	"small":  "longmemeval_s_cleaned.json",
	"medium": "longmemeval_m_cleaned.json",
}

// gitCommit is the source revision this binary was built from. Image builds
// set it with -ldflags "-X main.gitCommit=<sha>" (deploy/longmemeval/
// Dockerfile); a plain go build leaves it "unknown".
var gitCommit = "unknown"

var (
	// Global flags
	dataDir string
	verbose bool

	// Run flags
	dataset         string
	output          string
	detailed        string
	concurrency     int
	serverAddr      string
	agentID         string
	agentConfigPath string
	limit           int
	offset          int
	questionTypes   string
	mode            string
	isolate         bool
	useOccurredAt   bool
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "loom-longmemeval",
		Short: "LongMemEval benchmark harness for Loom graph memory",
		Long: `Evaluates Loom's graph memory against the LongMemEval benchmark
(ICLR 2025) which tests long-term memory across 500 questions
covering information extraction, multi-session reasoning,
temporal reasoning, knowledge updates, and abstention.`,
	}

	rootCmd.PersistentFlags().StringVar(&dataDir, "data-dir", "./data/longmemeval", "Directory for dataset files and temp storage")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose logging")

	rootCmd.AddCommand(downloadCmd())
	rootCmd.AddCommand(runCmd())
	rootCmd.AddCommand(scoreCmd())
	rootCmd.AddCommand(infoCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(exitCodeFor(err))
	}
}

func downloadCmd() *cobra.Command {
	var datasets []string

	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download LongMemEval dataset files from Hugging Face",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(datasets) == 0 {
				datasets = []string{"oracle"}
			}

			if err := os.MkdirAll(dataDir, 0o750); err != nil {
				return fmt.Errorf("create data dir: %w", err)
			}

			for _, ds := range datasets {
				filename, ok := datasetFiles[ds]
				if !ok {
					return fmt.Errorf("unknown dataset %q (available: oracle, small, medium)", ds)
				}

				destPath := filepath.Join(dataDir, filename)
				if _, err := os.Stat(destPath); err == nil {
					fmt.Printf("  %s already exists, skipping\n", destPath)
					continue
				}

				url := baseURL + "/" + filename
				fmt.Printf("  Downloading %s -> %s\n", url, destPath)

				if err := downloadFile(url, destPath); err != nil {
					return fmt.Errorf("download %s: %w", ds, err)
				}
				fmt.Printf("  OK\n")
			}

			return nil
		},
	}

	cmd.Flags().StringSliceVar(&datasets, "datasets", []string{"oracle"}, "Datasets to download (oracle, small, medium)")
	return cmd
}

func runCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the LongMemEval benchmark against a Loom server",
		Long: `Connects to a running Loom server via gRPC and runs the benchmark.
The server's agent configuration determines how memory works —
graph memory, context window, LLM provider, etc.

Four benchmark modes:

  multi-session:
    Creates a separate agent session per haystack conversation, ending
    each one before starting the next. Messages are persisted to the DB
    and become FTS5-searchable. The question is asked in a fresh session —
    the agent must use graph_memory + conversation_memory to recall across
    prior sessions. Each session is fed as one blob message.

  conversation:
    Replays every haystack turn, in order, into ONE continuous session —
    user turns as user messages and the pre-written assistant turns
    recorded verbatim (generation-free), never regenerated. Drives the
    memory pipeline as a live chat would: salience accumulates across turns
    and context compression fires as the thread grows. Most faithful
    simulation of real-world Loom usage. Requires server.allow_assistant_override
    (and server.allow_time_override for date anchoring).

  ingest (default):
    Feeds all conversation sessions through the agent in a single session
    via Weave so it builds up memory (graph memory, conversation history,
    etc.), then asks the question in the same session.

  context-stuffing:
    Puts all session history directly into one Weave call as prompt
    context. Baseline comparison — no memory system involved.`,
		RunE: runBenchmark,
	}

	cmd.Flags().StringVar(&serverAddr, "server", "localhost:60051", "Loom gRPC server address")
	cmd.Flags().StringVar(&agentID, "agent", "", "Target agent ID (empty = default agent)")
	cmd.Flags().StringVar(&agentConfigPath, "agent-config", "", "Agent YAML to clone for isolated temp agents (isolate mode); overrides fetching --agent's config from the server")
	cmd.Flags().StringVar(&dataset, "dataset", "", "Path to dataset JSON (auto-detects from data-dir if empty)")
	cmd.Flags().StringVar(&output, "output", "results.jsonl", "Output JSONL file path (LongMemEval-compatible)")
	cmd.Flags().StringVar(&detailed, "detailed", "", "Optional detailed results JSON path")
	cmd.Flags().IntVar(&concurrency, "concurrency", 3, "Number of concurrent entries to process")
	cmd.Flags().IntVar(&limit, "limit", 0, "Max entries to process (0 = all)")
	cmd.Flags().IntVar(&offset, "offset", 0, "Start from entry N (0-indexed)")
	cmd.Flags().StringVar(&questionTypes, "types", "", "Comma-separated question types to include (empty = all)")
	cmd.Flags().StringVar(&mode, "mode", "ingest", "Run mode: ingest (default), multi-session, conversation, or context-stuffing")
	cmd.Flags().BoolVar(&isolate, "isolate", true, "Create a fresh agent per entry for graph memory isolation (default: true)")
	cmd.Flags().BoolVar(&useOccurredAt, "occurred-at", true, "Send haystack/question dates as WeaveRequest.occurred_at so memories anchor at historical dates (requires server.allow_time_override: true)")

	return cmd
}

func scoreCmd() *cobra.Command {
	var resultsPath string
	var datasetPath string
	var scoreConcurrency int

	cmd := &cobra.Command{
		Use:   "score",
		Short: "Score benchmark results using the Loom judge system",
		Long: `Reads detailed results JSON from a previous run and evaluates
each answer's correctness using the Loom JudgeService. Produces
PASS/PARTIAL/FAIL verdicts with scores and explanations.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := newLogger(verbose)
			defer func() { _ = logger.Sync() }()

			// Load results
			data, err := os.ReadFile(resultsPath)
			if err != nil {
				return fmt.Errorf("read results: %w", err)
			}
			var results []EntryResult
			if err := json.Unmarshal(data, &results); err != nil {
				return fmt.Errorf("parse results: %w", err)
			}
			logger.Info("loaded results", zap.Int("count", len(results)))

			// Backfill question text from dataset if available
			if datasetPath == "" {
				datasetPath = resolveDatasetPath(nil)
			}
			BackfillQuestions(results, datasetPath)

			// Connect to judge service
			scorer, err := NewScorer(serverAddr, logger)
			if err != nil {
				return err
			}
			defer func() { _ = scorer.Close() }()

			// Score (with concurrency)
			scored := scorer.ScoreResults(context.Background(), results, scoreConcurrency)

			// Print
			PrintScoredSummary(scored)

			// Write scored results
			scoredPath := resultsPath + ".scored.json"
			f, err := os.Create(scoredPath)
			if err != nil {
				return fmt.Errorf("create scored output: %w", err)
			}
			defer func() { _ = f.Close() }()
			enc := json.NewEncoder(f)
			enc.SetIndent("", "  ")
			if err := enc.Encode(scored); err != nil {
				return fmt.Errorf("write scored output: %w", err)
			}
			logger.Info("wrote scored results", zap.String("path", scoredPath))

			return nil
		},
	}

	cmd.Flags().StringVar(&resultsPath, "results", "", "Path to detailed results JSON from a previous run")
	cmd.Flags().StringVar(&datasetPath, "dataset", "", "Path to dataset JSON for backfilling question text (auto-detected if empty)")
	cmd.Flags().StringVar(&serverAddr, "server", "localhost:60051", "Loom gRPC server address")
	cmd.Flags().IntVar(&scoreConcurrency, "concurrency", 3, "Number of concurrent judge evaluations")
	_ = cmd.MarkFlagRequired("results")
	return cmd
}

// DatasetTypeCount is one question type and how many entries carry it.
type DatasetTypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

// DatasetStats is the machine-readable form of `info`. The AKS slice loop
// (deploy/longmemeval/runner-script.yaml) derives its per-type chunk counts
// from this instead of hardcoding them, so a dataset revision that shifts a
// count cannot silently drive the loop past the last entry (a hard error) or
// stop it early and omit questions from a published number.
//
// QuestionTypes is ordered by QuestionTypes(), so consumers iterate
// deterministically.
type DatasetStats struct {
	Dataset       string             `json:"dataset"`
	Entries       int                `json:"entries"`
	QuestionTypes []DatasetTypeCount `json:"question_types"`
	TotalSessions int                `json:"total_sessions"`
	TotalTurns    int                `json:"total_turns"`
}

// ComputeDatasetStats summarizes a loaded dataset.
func ComputeDatasetStats(path string, entries []Entry) DatasetStats {
	stats := DatasetStats{
		Dataset:       path,
		Entries:       len(entries),
		QuestionTypes: []DatasetTypeCount{},
	}

	typeCounts := make(map[string]int)
	for _, e := range entries {
		typeCounts[e.QuestionType]++
		stats.TotalSessions += len(e.HaystackSessions)
		for _, s := range e.HaystackSessions {
			stats.TotalTurns += len(s)
		}
	}
	for _, t := range QuestionTypes(entries) {
		stats.QuestionTypes = append(stats.QuestionTypes, DatasetTypeCount{Type: t, Count: typeCounts[t]})
	}
	return stats
}

func infoCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "info [dataset-path]",
		Short: "Show dataset statistics",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := resolveDatasetPath(args)
			if path == "" {
				return fmt.Errorf("no dataset found; run 'loom-longmemeval download' first or specify --dataset")
			}

			entries, err := LoadDataset(path)
			if err != nil {
				return err
			}
			stats := ComputeDatasetStats(path, entries)

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(stats)
			}

			fmt.Printf("Dataset:  %s\n", stats.Dataset)
			fmt.Printf("Entries:  %d\n", stats.Entries)
			fmt.Println()

			fmt.Println("Question Types:")
			for _, tc := range stats.QuestionTypes {
				fmt.Printf("  %-30s %d\n", tc.Type, tc.Count)
			}

			fmt.Printf("\nTotal sessions: %d (avg %s/entry)\n",
				stats.TotalSessions, ratio(stats.TotalSessions, stats.Entries))
			fmt.Printf("Total turns:    %d (avg %s/session)\n",
				stats.TotalTurns, ratio(stats.TotalTurns, stats.TotalSessions))

			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit statistics as JSON (used by the AKS slice loop to derive per-type counts)")
	return cmd
}

// ratio formats an average, reporting "n/a" rather than NaN when the
// denominator is zero (an empty or session-less dataset).
func ratio(num, denom int) string {
	if denom == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f", float64(num)/float64(denom))
}

func runBenchmark(cmd *cobra.Command, args []string) error {
	logger := newLogger(verbose)
	defer func() { _ = logger.Sync() }()

	// Refuse a bad flag before the dataset is read, the server is asked and
	// the output files are written: Runner.Run refuses the same value, but by
	// then a run has nothing to write and would replace an earlier results
	// file with an empty one.
	if err := checkConcurrency(concurrency); err != nil {
		return err
	}
	if err := checkMode(RunMode(mode)); err != nil {
		return err
	}

	// Resolve dataset path
	path := dataset
	if path == "" {
		path = resolveDatasetPath(nil)
	}
	if path == "" {
		return fmt.Errorf("no dataset found; run 'loom-longmemeval download' first or specify --dataset")
	}

	// Load dataset
	logger.Info("loading dataset", zap.String("path", path))
	entries, err := LoadDataset(path)
	if err != nil {
		return err
	}
	logger.Info("dataset loaded", zap.Int("entries", len(entries)))

	// Filter by question types
	if questionTypes != "" {
		types := strings.Split(questionTypes, ",")
		entries = FilterByType(entries, types)
		logger.Info("filtered by types", zap.Strings("types", types), zap.Int("remaining", len(entries)))
	}

	// Apply offset and limit
	if offset > 0 {
		if offset >= len(entries) {
			return fmt.Errorf("offset %d >= entry count %d", offset, len(entries))
		}
		entries = entries[offset:]
	}
	if limit > 0 && limit < len(entries) {
		entries = entries[:limit]
	}

	logger.Info("benchmark configuration",
		zap.String("commit", gitCommit),
		zap.String("mode", mode),
		zap.String("server", serverAddr),
		zap.String("agent", agentID),
		zap.Int("entries", len(entries)),
		zap.Int("concurrency", concurrency),
		zap.Bool("isolate", isolate),
		zap.Bool("occurred_at", useOccurredAt),
	)

	// Create runner (connects to running Loom server via gRPC)
	runner, err := NewRunner(RunConfig{
		Mode:            RunMode(mode),
		ServerAddr:      serverAddr,
		AgentID:         agentID,
		AgentConfigPath: agentConfigPath,
		Concurrency:     concurrency,
		Verbose:         verbose,
		Isolate:         isolate,
		UseOccurredAt:   useOccurredAt,
	}, logger)
	if err != nil {
		return err
	}
	defer func() { _ = runner.Close() }()

	// Setup signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Info("received interrupt, finishing current entries...")
		cancel()
	}()

	// Run benchmark and collect results
	resultCh := make(chan EntryResult, len(entries))
	runErrCh := make(chan error, 1)
	startTime := time.Now()

	go func() {
		runErrCh <- runner.Run(ctx, entries, resultCh)
		close(resultCh)
	}()

	var results []EntryResult
	for r := range resultCh {
		results = append(results, r)
	}
	runErr := <-runErrCh
	if runErr != nil {
		logger.Error("runner error", zap.Error(runErr))
	}

	elapsed := time.Since(startTime)
	logger.Info("benchmark completed",
		zap.Duration("elapsed", elapsed),
		zap.Int("results", len(results)),
	)

	// Write output
	if err := WriteJSONL(output, results); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	logger.Info("wrote JSONL output", zap.String("path", output))

	if detailed != "" {
		if err := WriteDetailedResults(detailed, results); err != nil {
			return fmt.Errorf("write detailed: %w", err)
		}
		logger.Info("wrote detailed results", zap.String("path", detailed))
	}

	// Print summary
	summary := Summarize(results, mode, serverAddr)
	PrintSummary(summary)

	// An aborted run (e.g. the server rejects occurred_at) must exit
	// non-zero so callers don't mistake a results file full of failed rows
	// for a completed run. A run whose only failures are transient (server
	// unavailable, deadline, load shedding) exits ExitTransient so the AKS
	// slice loop retries it without charging its deterministic-failure
	// budget. A user interrupt (SIGINT/SIGTERM) still exits cleanly with
	// whatever finished.
	outcome := classifyOutcome(results, runErr)
	var transient *TransientFailureError
	if errors.As(outcome, &transient) {
		logger.Warn("run finished with only transient entry failures",
			zap.Int("failed", transient.Failed),
			zap.Int("results", transient.Total),
			zap.Int("exit_code", ExitTransient))
	}
	if outcome != nil {
		// The results are already written and the cause logged; cobra's
		// usage dump would only bury it.
		cmd.SilenceUsage = true
	}
	return outcome
}

// resolveDatasetPath finds a dataset file, trying args first, then data-dir.
func resolveDatasetPath(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	// Try oracle first, then small, then medium
	for _, ds := range []string{"oracle", "small", "medium"} {
		path := filepath.Join(dataDir, datasetFiles[ds])
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// downloadFile downloads a URL to destPath atomically: the body streams to
// destPath+".tmp", which is renamed onto destPath only after the whole body
// arrived and the file was flushed and closed. On any error the .tmp is
// removed and destPath is left untouched. The download command skips a
// destPath that already exists, so a truncated file written in place (e.g.
// by a connection reset mid-stream) would otherwise be cached forever and
// fail every later load.
func downloadFile(url, destPath string) (err error) {
	resp, err := http.Get(url) // #nosec G107 -- URL is constructed from hardcoded base + known dataset names
	if err != nil {
		return fmt.Errorf("HTTP GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	tmpPath := destPath + ".tmp"
	f, err := os.Create(tmpPath) // truncates a .tmp left by a killed earlier attempt
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close() // no-op error if already closed
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := io.Copy(f, resp.Body)
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	if err = os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, destPath, err)
	}

	fmt.Printf("  Downloaded %d bytes\n", written)
	return nil
}

func newLogger(verbose bool) *zap.Logger {
	level := zapcore.InfoLevel
	if verbose {
		level = zapcore.DebugLevel
	}

	cfg := zap.Config{
		Level:            zap.NewAtomicLevelAt(level),
		Encoding:         "console",
		EncoderConfig:    zap.NewDevelopmentEncoderConfig(),
		OutputPaths:      []string{"stderr"},
		ErrorOutputPaths: []string{"stderr"},
	}

	logger, err := cfg.Build()
	if err != nil {
		// Fallback to nop logger if config fails
		return zap.NewNop()
	}
	return logger
}
