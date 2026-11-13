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
package postgres

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadMigrations(t *testing.T) {
	migrations, err := loadMigrations()
	require.NoError(t, err)
	require.NotEmpty(t, migrations, "should have embedded migrations")

	// Verify we have all 35 migrations.
	// Bumped from 11 by 000012_skill_index and 000013_task_idempotency
	// (skills overhaul Phases 4 and 8), then 000014_analytics_views,
	// 000015_rls_infrastructure_tables, 000016_rls_honor_jwt_sub,
	// 000017_graph_rls_honor_jwt, 000018_tool_outcomes_policy_denied,
	// 000019_context_compilation, 000020_tool_exec_admission_decision,
	// 000021_human_request_kind_summary, 000022_human_request_params,
	// 000023_tool_outcomes_admission_decision, 000024_task_attribution,
	// 000025_workflow_checkpoints, 000026_execution_events,
	// 000027_decision_shadow (typed decision layer, pkg/decision),
	// 000028_decision_shadow_error and 000029_decision_shadow_subject, then
	// 000030_message_billing, then the state-machine work's
	// 000031_session_holding, 000032_session_turns, 000033_workspaces,
	// 000034_workspace_rls and 000035_tool_execution_turn.
	assert.Len(t, migrations, 35, "should have 35 migration versions")

	// Verify ordering
	for i := 1; i < len(migrations); i++ {
		assert.Greater(t, migrations[i].Version, migrations[i-1].Version,
			"migrations should be in ascending order")
	}

	// Verify each migration has up SQL
	for _, m := range migrations {
		assert.NotEmpty(t, m.UpSQL, "migration %d should have up SQL", m.Version)
		assert.NotEmpty(t, m.DownSQL, "migration %d should have down SQL", m.Version)
		assert.NotEmpty(t, m.Description, "migration %d should have a description", m.Version)
	}
}

func TestLoadMigrations_SpecificVersions(t *testing.T) {
	migrations, err := loadMigrations()
	require.NoError(t, err)

	versions := make(map[int]Migration)
	for _, m := range migrations {
		versions[m.Version] = m
	}

	// Check specific migrations exist
	tests := []struct {
		version     int
		description string
		upContains  string
	}{
		{1, "initial_schema", "CREATE TABLE IF NOT EXISTS sessions"},
		{2, "fts_indexes", "content_search tsvector"},
		{3, "rls_policies", "ENABLE ROW LEVEL SECURITY"},
		{4, "soft_delete", "purge_soft_deleted"},
		{5, "rls_with_check", "WITH CHECK"},
		{6, "user_id_and_fixes", "ADD COLUMN IF NOT EXISTS user_id"},
		{7, "user_rls_policies", "user_id = current_setting"},
		{8, "tool_exec_snapshot_user_id", "ALTER TABLE tool_executions ADD COLUMN"},
		{9, "session_name", "ADD COLUMN IF NOT EXISTS name"},
		{10, "graph_memory", "graph_entities"},
		{25, "workflow_checkpoints", "CREATE TABLE IF NOT EXISTS workflow_checkpoints"},
		{26, "execution_events", "CREATE TABLE execution_events"},
		{27, "decision_shadow", "CREATE TABLE IF NOT EXISTS decision_shadow"},
		{28, "decision_shadow_error", "ADD COLUMN IF NOT EXISTS error"},
		{29, "decision_shadow_subject", "ADD COLUMN IF NOT EXISTS subject"},
		{30, "message_billing", "cache_create_1h_tokens"},
		{31, "session_holding", "ADD COLUMN IF NOT EXISTS holding"},
		{32, "session_turns", "ADD COLUMN IF NOT EXISTS turns"},
		{33, "workspaces", "CREATE TABLE IF NOT EXISTS loom_workspaces"},
		{34, "workspace_rls", "FORCE ROW LEVEL SECURITY"},
		{35, "tool_execution_turn", "ALTER TABLE tool_executions ADD COLUMN IF NOT EXISTS turn"},
	}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			m, ok := versions[tt.version]
			require.True(t, ok, "migration version %d should exist", tt.version)
			assert.Contains(t, m.UpSQL, tt.upContains,
				"migration %d up SQL should contain expected content", tt.version)
		})
	}
}

// TestLoadMigrations_DuplicateVersionIsAnError: two migration files with one
// version number is what two branches produce when each adds "the next"
// migration. The loader keyed its maps by version, so one file of the pair
// replaced the other and the migrator applied only one of them, with no error.
// Which one depended on the file names.
func TestLoadMigrations_DuplicateVersionIsAnError(t *testing.T) {
	file := func(sql string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(sql)} }
	tests := []struct {
		name    string
		files   fstest.MapFS
		wantErr []string // substrings of the error; nil means no error
		want    []int    // versions loaded when there is no error
	}{
		{
			name: "one file per version loads",
			files: fstest.MapFS{
				"migrations/000001_first.up.sql":    file("SELECT 1"),
				"migrations/000001_first.down.sql":  file("SELECT 1"),
				"migrations/000002_second.up.sql":   file("SELECT 2"),
				"migrations/000002_second.down.sql": file("SELECT 2"),
			},
			want: []int{1, 2},
		},
		{
			name: "two up files share a version",
			files: fstest.MapFS{
				"migrations/000030_message_billing.up.sql":   file("SELECT 1"),
				"migrations/000030_message_billing.down.sql": file("SELECT 1"),
				"migrations/000030_workspaces.up.sql":        file("SELECT 2"),
			},
			wantErr: []string{"version 30", "000030_message_billing.up.sql", "000030_workspaces.up.sql"},
		},
		{
			name: "two down files share a version",
			files: fstest.MapFS{
				"migrations/000030_message_billing.up.sql":   file("SELECT 1"),
				"migrations/000030_message_billing.down.sql": file("SELECT 1"),
				"migrations/000030_workspaces.down.sql":      file("SELECT 2"),
			},
			wantErr: []string{"version 30", "000030_message_billing.down.sql", "000030_workspaces.down.sql"},
		},
		{
			name: "the same version written with a different width",
			files: fstest.MapFS{
				"migrations/000030_a.up.sql": file("SELECT 1"),
				"migrations/30_b.up.sql":     file("SELECT 2"),
			},
			wantErr: []string{"version 30", "000030_a.up.sql", "30_b.up.sql"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			migrations, err := loadMigrationsFrom(tc.files)
			if tc.wantErr == nil {
				require.NoError(t, err, "a clean file set must load")
				var got []int
				for _, m := range migrations {
					got = append(got, m.Version)
				}
				assert.Equal(t, tc.want, got, "the versions loaded")
				return
			}
			require.Error(t, err, "a duplicate version was loaded without an error")
			assert.Nil(t, migrations, "migrations were returned beside the error")
			for _, part := range tc.wantErr {
				assert.Contains(t, err.Error(), part, "the error must name the version and both files")
			}
		})
	}
}
