// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package evals

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Store manages persistent storage of eval results
type Store struct {
	db *sql.DB
}

// defaultBusyTimeoutMS is how long a connection of the store waits for a lock
// another connection holds before it fails with "database is locked".
const defaultBusyTimeoutMS = 5000

// NewStore creates a new eval store
// Use ":memory:" for in-memory database (useful for testing)
func NewStore(dbPath string) (*Store, error) {
	return openStore(dbPath, defaultBusyTimeoutMS)
}

// openStore is NewStore with the lock wait as an argument, so that a test can
// reach the end of the wait in milliseconds.
func openStore(dbPath string, busyTimeoutMS int) (*Store, error) {
	// busy_timeout rides in the DSN so every pooled connection waits on lock
	// contention instead of failing instantly with SQLITE_BUSY.
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(dbPath, sqlitedriver.Options{BusyTimeoutMS: busyTimeoutMS}))
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	store := &Store{db: db}

	// Initialize schema
	if err := store.initSchema(); err != nil {
		// #nosec G104 -- best-effort cleanup on initialization failure
		_ = db.Close()
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	return store, nil
}

// Close closes the database connection
func (s *Store) Close() error {
	return s.db.Close()
}

// schemaDDL creates every table and index of the store. Each statement is
// idempotent, so running it on a database that already has part of the schema
// adds what is missing.
const schemaDDL = `
	CREATE TABLE IF NOT EXISTS eval_results (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		suite_name TEXT NOT NULL,
		agent_id TEXT NOT NULL,
		run_at TIMESTAMP NOT NULL,
		passed BOOLEAN NOT NULL,
		failure_reason TEXT,

		-- Overall metrics
		total_tests INTEGER NOT NULL,
		passed_tests INTEGER NOT NULL,
		failed_tests INTEGER NOT NULL,
		accuracy REAL NOT NULL,
		total_cost_usd REAL NOT NULL,
		total_latency_ms INTEGER NOT NULL,
		total_tool_calls INTEGER NOT NULL,
		custom_metrics TEXT, -- JSON

		-- Full result as JSON (for detailed analysis)
		result_json TEXT NOT NULL,

		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_eval_suite_name ON eval_results(suite_name);
	CREATE INDEX IF NOT EXISTS idx_eval_agent_id ON eval_results(agent_id);
	CREATE INDEX IF NOT EXISTS idx_eval_run_at ON eval_results(run_at);

	CREATE TABLE IF NOT EXISTS test_case_results (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		eval_result_id INTEGER NOT NULL,
		test_name TEXT NOT NULL,
		passed BOOLEAN NOT NULL,
		failure_reason TEXT,
		actual_output TEXT,
		tools_used TEXT, -- JSON array
		cost_usd REAL NOT NULL,
		latency_ms INTEGER NOT NULL,
		golden_similarity REAL,
		golden_matched BOOLEAN,

		FOREIGN KEY (eval_result_id) REFERENCES eval_results(id) ON DELETE CASCADE
	);

	CREATE INDEX IF NOT EXISTS idx_test_eval_result_id ON test_case_results(eval_result_id);
	CREATE INDEX IF NOT EXISTS idx_test_name ON test_case_results(test_name);

	CREATE TABLE IF NOT EXISTS ab_test_results (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		ab_test_id      TEXT NOT NULL,
		session_id      TEXT,
		prompt          TEXT,
		mode            TEXT,
		run_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
		winner_provider TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_ab_test_id ON ab_test_results(ab_test_id);
	CREATE INDEX IF NOT EXISTS idx_ab_session ON ab_test_results(session_id);

	CREATE TABLE IF NOT EXISTS ab_test_responses (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		ab_test_id    TEXT NOT NULL,
		provider_name TEXT,
		response_text TEXT,
		score         REAL,
		latency_ms    INTEGER,
		cost_usd      REAL
	);

	CREATE INDEX IF NOT EXISTS idx_ab_resp_test_id ON ab_test_responses(ab_test_id);
`

// schemaObjects names every table and index that schemaDDL creates.
// TestSchemaObjectsMatchDDL fails when the two differ.
var schemaObjects = []string{
	"eval_results",
	"idx_eval_suite_name",
	"idx_eval_agent_id",
	"idx_eval_run_at",
	"test_case_results",
	"idx_test_eval_result_id",
	"idx_test_name",
	"ab_test_results",
	"idx_ab_test_id",
	"idx_ab_session",
	"ab_test_responses",
	"idx_ab_resp_test_id",
}

// initSchema creates the tables and indexes the store needs.
//
// A database that already has all of them is only read: no write lock is
// taken, so the store opens on a read-only file and while another connection
// is writing. Otherwise the whole schema is created in one transaction that
// takes the write lock first (BEGIN IMMEDIATE). Several stores that open one
// new file at the same time then wait for the lock once each, and one whose
// wait runs out still opens when the schema is there by then. Statement by
// statement, the first open made one write transaction per statement and each
// store waited once per statement; on a slow disk a store could wait longer
// than the busy timeout and fail with "database is locked".
func (s *Store) initSchema() error {
	ctx := context.Background()

	// One connection for the check and the transaction: BEGIN and COMMIT
	// must reach the same connection of the pool.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	present, err := schemaPresent(ctx, conn)
	if err != nil {
		return err
	}
	if present {
		return nil
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		// The wait for the write lock ran out. If another store created
		// the schema in the meantime there is nothing left to write.
		if present, checkErr := schemaPresent(ctx, conn); checkErr == nil && present {
			return nil
		}
		return err
	}
	if _, err := conn.ExecContext(ctx, schemaDDL); err != nil {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		return err
	}
	return nil
}

// schemaPresent reports whether the database has every object in
// schemaObjects. It only reads.
func schemaPresent(ctx context.Context, conn *sql.Conn) (bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type IN ('table', 'index')")
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	have := make(map[string]struct{})
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		have[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, name := range schemaObjects {
		if _, ok := have[name]; !ok {
			return false, nil
		}
	}
	return true, nil
}

// Save saves an eval result to the database
func (s *Store) Save(ctx context.Context, result *loomv1.EvalResult) (int64, error) {
	// Serialize custom metrics
	customMetricsJSON, err := json.Marshal(result.Overall.CustomMetrics)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal custom metrics: %w", err)
	}

	// Serialize full result
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return 0, fmt.Errorf("failed to marshal result: %w", err)
	}

	// Start transaction
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Insert eval result
	insertResult := `
		INSERT INTO eval_results (
			suite_name, agent_id, run_at, passed, failure_reason,
			total_tests, passed_tests, failed_tests, accuracy,
			total_cost_usd, total_latency_ms, total_tool_calls,
			custom_metrics, result_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	res, err := tx.ExecContext(ctx, insertResult,
		result.SuiteName,
		result.AgentId,
		result.RunAt.AsTime().UTC(), // Store in UTC for consistent comparisons
		result.Passed,
		result.FailureReason,
		result.Overall.TotalTests,
		result.Overall.PassedTests,
		result.Overall.FailedTests,
		result.Overall.Accuracy,
		result.Overall.TotalCostUsd,
		result.Overall.TotalLatencyMs,
		result.Overall.TotalToolCalls,
		string(customMetricsJSON),
		string(resultJSON),
	)
	if err != nil {
		return 0, fmt.Errorf("failed to insert eval result: %w", err)
	}

	evalResultID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("failed to get last insert ID: %w", err)
	}

	// Insert test case results
	insertTestCase := `
		INSERT INTO test_case_results (
			eval_result_id, test_name, passed, failure_reason,
			actual_output, tools_used, cost_usd, latency_ms,
			golden_similarity, golden_matched
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	for _, testResult := range result.TestResults {
		toolsJSON, err := json.Marshal(testResult.ToolsUsed)
		if err != nil {
			return 0, fmt.Errorf("failed to marshal tools: %w", err)
		}

		var goldenSimilarity *float64
		var goldenMatched *bool
		if testResult.GoldenResult != nil {
			goldenSimilarity = &testResult.GoldenResult.SimilarityScore
			goldenMatched = &testResult.GoldenResult.Matched
		}

		_, err = tx.ExecContext(ctx, insertTestCase,
			evalResultID,
			testResult.TestName,
			testResult.Passed,
			testResult.FailureReason,
			testResult.ActualOutput,
			string(toolsJSON),
			testResult.CostUsd,
			testResult.LatencyMs,
			goldenSimilarity,
			goldenMatched,
		)
		if err != nil {
			return 0, fmt.Errorf("failed to insert test case result: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return evalResultID, nil
}

// Get retrieves an eval result by ID
func (s *Store) Get(ctx context.Context, id int64) (*loomv1.EvalResult, error) {
	query := `SELECT result_json FROM eval_results WHERE id = ?`

	var resultJSON string
	err := s.db.QueryRowContext(ctx, query, id).Scan(&resultJSON)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("eval result not found: %d", id)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query eval result: %w", err)
	}

	var result loomv1.EvalResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal result: %w", err)
	}

	return &result, nil
}

// ListBySuite lists all eval results for a suite
func (s *Store) ListBySuite(ctx context.Context, suiteName string, limit int) ([]*loomv1.EvalResult, error) {
	query := `
		SELECT result_json
		FROM eval_results
		WHERE suite_name = ?
		ORDER BY run_at DESC
		LIMIT ?
	`

	rows, err := s.db.QueryContext(ctx, query, suiteName, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query eval results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []*loomv1.EvalResult
	for rows.Next() {
		var resultJSON string
		if err := rows.Scan(&resultJSON); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		var result loomv1.EvalResult
		if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
			return nil, fmt.Errorf("failed to unmarshal result: %w", err)
		}

		results = append(results, &result)
	}

	return results, rows.Err()
}

// ListByAgent lists all eval results for an agent
func (s *Store) ListByAgent(ctx context.Context, agentID string, limit int) ([]*loomv1.EvalResult, error) {
	query := `
		SELECT result_json
		FROM eval_results
		WHERE agent_id = ?
		ORDER BY run_at DESC
		LIMIT ?
	`

	rows, err := s.db.QueryContext(ctx, query, agentID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query eval results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []*loomv1.EvalResult
	for rows.Next() {
		var resultJSON string
		if err := rows.Scan(&resultJSON); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		var result loomv1.EvalResult
		if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
			return nil, fmt.Errorf("failed to unmarshal result: %w", err)
		}

		results = append(results, &result)
	}

	return results, rows.Err()
}

// GetLatest gets the most recent eval result for a suite
func (s *Store) GetLatest(ctx context.Context, suiteName string) (*loomv1.EvalResult, error) {
	query := `
		SELECT result_json
		FROM eval_results
		WHERE suite_name = ?
		ORDER BY run_at DESC
		LIMIT 1
	`

	var resultJSON string
	err := s.db.QueryRowContext(ctx, query, suiteName).Scan(&resultJSON)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("no results found for suite: %s", suiteName)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query eval result: %w", err)
	}

	var result loomv1.EvalResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal result: %w", err)
	}

	return &result, nil
}

// GetSummary gets a summary of all eval results
func (s *Store) GetSummary(ctx context.Context) (*EvalSummary, error) {
	query := `
		SELECT
			COUNT(*) as total_runs,
			SUM(CASE WHEN passed = 1 THEN 1 ELSE 0 END) as passed_runs,
			AVG(accuracy) as avg_accuracy,
			SUM(total_cost_usd) as total_cost,
			COUNT(DISTINCT suite_name) as total_suites,
			COUNT(DISTINCT agent_id) as total_agents
		FROM eval_results
	`

	var summary EvalSummary
	err := s.db.QueryRowContext(ctx, query).Scan(
		&summary.TotalRuns,
		&summary.PassedRuns,
		&summary.AvgAccuracy,
		&summary.TotalCost,
		&summary.TotalSuites,
		&summary.TotalAgents,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query summary: %w", err)
	}

	return &summary, nil
}

// GetTrends gets accuracy trends over time for a suite
func (s *Store) GetTrends(ctx context.Context, suiteName string, days int) ([]*TrendPoint, error) {
	query := `
		SELECT
			DATE(run_at) as date,
			AVG(accuracy) as avg_accuracy,
			AVG(total_cost_usd) as avg_cost,
			COUNT(*) as runs
		FROM eval_results
		WHERE suite_name = ?
			AND run_at >= datetime('now', '-' || ? || ' days')
		GROUP BY DATE(run_at)
		ORDER BY date ASC
	`

	rows, err := s.db.QueryContext(ctx, query, suiteName, days)
	if err != nil {
		return nil, fmt.Errorf("failed to query trends: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var trends []*TrendPoint
	for rows.Next() {
		var trend TrendPoint
		var dateStr string
		err := rows.Scan(&dateStr, &trend.AvgAccuracy, &trend.AvgCost, &trend.Runs)
		if err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		trend.Date, _ = time.Parse("2006-01-02", dateStr)
		trends = append(trends, &trend)
	}

	return trends, rows.Err()
}

// DeleteOlderThan deletes eval results older than the specified time
func (s *Store) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	// Convert to UTC to ensure consistent comparison with stored timestamps
	query := `DELETE FROM eval_results WHERE run_at < ?`
	result, err := s.db.ExecContext(ctx, query, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("failed to delete old results: %w", err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return count, nil
}

// EvalSummary represents a summary of eval results
type EvalSummary struct {
	TotalRuns   int
	PassedRuns  int
	AvgAccuracy float64
	TotalCost   float64
	TotalSuites int
	TotalAgents int
}

// TrendPoint represents a point in an accuracy trend
type TrendPoint struct {
	Date        time.Time
	AvgAccuracy float64
	AvgCost     float64
	Runs        int
}

// Compare compares two eval results and returns a comparison
func (s *Store) Compare(ctx context.Context, baselineID, candidateID int64) (*Comparison, error) {
	baseline, err := s.Get(ctx, baselineID)
	if err != nil {
		return nil, fmt.Errorf("failed to get baseline: %w", err)
	}

	candidate, err := s.Get(ctx, candidateID)
	if err != nil {
		return nil, fmt.Errorf("failed to get candidate: %w", err)
	}

	return &Comparison{
		Baseline:        baseline,
		Candidate:       candidate,
		AccuracyDelta:   candidate.Overall.Accuracy - baseline.Overall.Accuracy,
		CostDelta:       candidate.Overall.TotalCostUsd - baseline.Overall.TotalCostUsd,
		LatencyDelta:    candidate.Overall.TotalLatencyMs - baseline.Overall.TotalLatencyMs,
		PassedTestDelta: candidate.Overall.PassedTests - baseline.Overall.PassedTests,
	}, nil
}

// Comparison represents a comparison between two eval results
type Comparison struct {
	Baseline        *loomv1.EvalResult
	Candidate       *loomv1.EvalResult
	AccuracyDelta   float64
	CostDelta       float64
	LatencyDelta    int64
	PassedTestDelta int32
}

// ABTestResult holds the data for one A/B test run.
type ABTestResult struct {
	ABTestID       string
	SessionID      string
	Prompt         string
	Mode           string
	WinnerProvider string
	Responses      []ABTestResponse
}

// ABTestResponse holds one provider's response in an A/B test.
type ABTestResponse struct {
	ProviderName string
	ResponseText string
	Score        float64
	LatencyMs    int64
	CostUSD      float64
}

// SaveABTest persists an A/B test result and its per-provider responses.
func (s *Store) SaveABTest(ctx context.Context, result ABTestResult) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO ab_test_results (ab_test_id, session_id, prompt, mode, winner_provider)
		VALUES (?, ?, ?, ?, ?)`,
		result.ABTestID, result.SessionID, result.Prompt, result.Mode, result.WinnerProvider,
	)
	if err != nil {
		return fmt.Errorf("insert ab_test_results: %w", err)
	}

	for _, r := range result.Responses {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO ab_test_responses (ab_test_id, provider_name, response_text, score, latency_ms, cost_usd)
			VALUES (?, ?, ?, ?, ?, ?)`,
			result.ABTestID, r.ProviderName, r.ResponseText, r.Score, r.LatencyMs, r.CostUSD,
		)
		if err != nil {
			return fmt.Errorf("insert ab_test_responses: %w", err)
		}
	}

	return tx.Commit()
}

// GetABTest retrieves an A/B test result by its ID.
func (s *Store) GetABTest(ctx context.Context, abTestID string) (*ABTestResult, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT ab_test_id, session_id, prompt, mode, winner_provider
		FROM ab_test_results WHERE ab_test_id = ?`, abTestID)
	result := &ABTestResult{}
	if err := row.Scan(&result.ABTestID, &result.SessionID, &result.Prompt, &result.Mode, &result.WinnerProvider); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("ab test %q not found", abTestID)
		}
		return nil, fmt.Errorf("query ab_test_results: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT provider_name, response_text, score, latency_ms, cost_usd
		FROM ab_test_responses WHERE ab_test_id = ?`, abTestID)
	if err != nil {
		return nil, fmt.Errorf("query ab_test_responses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r ABTestResponse
		if err := rows.Scan(&r.ProviderName, &r.ResponseText, &r.Score, &r.LatencyMs, &r.CostUSD); err != nil {
			return nil, fmt.Errorf("scan ab_test_response: %w", err)
		}
		result.Responses = append(result.Responses, r)
	}
	return result, rows.Err()
}

// ListABTests returns recent A/B test results, optionally filtered by session.
func (s *Store) ListABTests(ctx context.Context, sessionID string, limit int) ([]ABTestResult, error) {
	query := `SELECT ab_test_id, session_id, prompt, mode, winner_provider
			  FROM ab_test_results`
	args := []any{}
	if sessionID != "" {
		query += ` WHERE session_id = ?`
		args = append(args, sessionID)
	}
	query += ` ORDER BY run_at DESC`
	if limit > 0 {
		query += fmt.Sprintf(` LIMIT %d`, limit) // #nosec G202 -- integer value, not SQL injectable
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list ab tests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var results []ABTestResult
	for rows.Next() {
		var r ABTestResult
		if err := rows.Scan(&r.ABTestID, &r.SessionID, &r.Prompt, &r.Mode, &r.WinnerProvider); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// CreateMockResult creates a mock eval result for testing
func CreateMockResult(suiteName, agentID string, passed bool) *loomv1.EvalResult {
	return CreateMockResultWithTime(suiteName, agentID, passed, time.Now())
}

// CreateMockResultWithTime creates a mock eval result with a specific timestamp
func CreateMockResultWithTime(suiteName, agentID string, passed bool, runAt time.Time) *loomv1.EvalResult {
	return &loomv1.EvalResult{
		SuiteName: suiteName,
		AgentId:   agentID,
		RunAt:     timestamppb.New(runAt),
		Passed:    passed,
		Overall: &loomv1.EvalMetrics{
			TotalTests:     5,
			PassedTests:    4,
			FailedTests:    1,
			Accuracy:       0.8,
			TotalCostUsd:   0.50,
			TotalLatencyMs: 5000,
			TotalToolCalls: 10,
			CustomMetrics: map[string]float64{
				"cost_efficiency": 800.0,
			},
		},
		TestResults: []*loomv1.TestCaseResult{
			{
				TestName:     "test1",
				Passed:       true,
				ActualOutput: "output1",
				ToolsUsed:    []string{"tool1"},
				CostUsd:      0.10,
				LatencyMs:    1000,
			},
		},
	}
}
