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

package server

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/storage/sqlite"
)

func newWorkspaceServices(t *testing.T) (*WorkspaceServiceImpl, *NotesServiceImpl, context.Context) {
	t.Helper()
	db, err := sql.Open("sqlite3", sqlitedriver.DSN(filepath.Join(t.TempDir(), "loom.db"), sqlitedriver.Options{BusyTimeoutMS: 5000, WAL: true, ForeignKeys: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	m, err := sqlite.NewMigrator(db, observability.NewNoOpTracer())
	require.NoError(t, err)
	require.NoError(t, m.MigrateUp(ctx))
	ws, ns := NewWorkspaceServices(sqlite.NewWorkspaceStore(db, nil), nil)
	return ws, ns, ctx
}

func TestWorkspaceService_RecordsAndErrors(t *testing.T) {
	ws, _, ctx := newWorkspaceServices(t)

	put, err := ws.PutRecord(ctx, &loomv1.PutRecordRequest{Record: &loomv1.WorkspaceRecord{
		Kind: "intent", Id: "i1", Title: "Ship", DataJson: `{"id":"i1"}`,
	}, ChangedBy: "user"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, put.GetRecord().GetVersion())
	assert.NotZero(t, put.GetRecord().GetCreatedAtMs())

	_, err = ws.PutRecord(ctx, &loomv1.PutRecordRequest{Record: &loomv1.WorkspaceRecord{
		Kind: "intent", Id: "i1", DataJson: `{"id":"i1","v":2}`,
	}, ExpectedVersion: 7})
	assert.Equal(t, codes.Aborted, status.Code(err))

	_, err = ws.PutRecord(ctx, &loomv1.PutRecordRequest{Record: &loomv1.WorkspaceRecord{Kind: "nope", Id: "x", DataJson: `{}`}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = ws.GetRecord(ctx, &loomv1.GetRecordRequest{Kind: "intent", Id: "missing"})
	assert.Equal(t, codes.NotFound, status.Code(err))
	_, err = ws.ListRecords(ctx, &loomv1.ListRecordsRequest{Kind: "nope"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	del, err := ws.DeleteRecord(ctx, &loomv1.DeleteRecordRequest{Kind: "intent", Id: "i1", ChangedBy: "user"})
	require.NoError(t, err)
	assert.NotZero(t, del.GetRecord().GetDeletedAtMs())
	hist, err := ws.GetRecordHistory(ctx, &loomv1.GetRecordHistoryRequest{Kind: "intent", Id: "i1"})
	require.NoError(t, err)
	assert.Len(t, hist.GetVersions(), 2)

	inst, err := ws.GetInstallation(ctx, &loomv1.GetInstallationRequest{})
	require.NoError(t, err)
	assert.NotEmpty(t, inst.GetInstallation().GetInstallId())
}

func TestWorkspaceService_ImportDesktopState(t *testing.T) {
	ws, _, ctx := newWorkspaceServices(t)
	req := &loomv1.ImportDesktopStateRequest{
		Files: map[string]string{
			"work.json":      `[{"id":"w1","title":"t","status":"active"}]`,
			"workspace.json": `{"root":"C:/Loom"}`,
		},
		LocalStorage: map[string]string{"layers": `["a"]`},
	}
	res, err := ws.ImportDesktopState(ctx, req)
	require.NoError(t, err)
	assert.EqualValues(t, 1, res.GetCounts()["work_item"])
	assert.EqualValues(t, 2, res.GetCounts()["ui_state"])
	again, err := ws.ImportDesktopState(ctx, req)
	require.NoError(t, err)
	assert.True(t, again.GetAlreadyImported())

	_, err = ws.ImportDesktopState(ctx, &loomv1.ImportDesktopStateRequest{Files: map[string]string{"work.json": `{broken`}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestNotesService_SaveLinksHistoryExport(t *testing.T) {
	_, ns, ctx := newWorkspaceServices(t)
	a, err := ns.SaveNote(ctx, &loomv1.SaveNoteRequest{ProjectId: "p", Path: "a", Markdown: "Links to [[b]].", Author: "user"})
	require.NoError(t, err)
	b, err := ns.SaveNote(ctx, &loomv1.SaveNoteRequest{ProjectId: "p", Path: "b", Markdown: "# B\nbody", Author: "agent:guide"})
	require.NoError(t, err)

	links, err := ns.GetNoteLinks(ctx, &loomv1.GetNoteLinksRequest{Id: b.GetNote().GetId()})
	require.NoError(t, err)
	require.Len(t, links.GetBacklinks(), 1)
	assert.Equal(t, a.GetNote().GetId(), links.GetBacklinks()[0].GetSourceNoteId())

	byPath, err := ns.GetNote(ctx, &loomv1.GetNoteRequest{ProjectId: "p", Path: "b.md"})
	require.NoError(t, err)
	assert.Equal(t, "B", byPath.GetNote().GetTitle())
	_, err = ns.GetNote(ctx, &loomv1.GetNoteRequest{})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = ns.SaveNote(ctx, &loomv1.SaveNoteRequest{Id: b.GetNote().GetId(), Markdown: "# B\nedited", ExpectedVersion: 1})
	require.NoError(t, err)
	hist, err := ns.GetNoteHistory(ctx, &loomv1.GetNoteHistoryRequest{Id: b.GetNote().GetId()})
	require.NoError(t, err)
	assert.Len(t, hist.GetVersions(), 2)

	_, err = ns.AssociateNote(ctx, &loomv1.AssociateNoteRequest{Association: &loomv1.NoteAssociation{
		NoteId: b.GetNote().GetId(), EntityType: "session", EntityId: "sess_1",
	}})
	require.NoError(t, err)
	assoc, err := ns.ListNoteAssociations(ctx, &loomv1.ListNoteAssociationsRequest{EntityType: "session", EntityId: "sess_1"})
	require.NoError(t, err)
	require.Len(t, assoc.GetAssociations(), 1)

	found, err := ns.SearchNotes(ctx, &loomv1.SearchNotesRequest{Query: "edited", ProjectId: "p"})
	require.NoError(t, err)
	require.Len(t, found.GetNotes(), 1)

	imp, err := ns.ImportMarkdown(ctx, &loomv1.ImportMarkdownRequest{ProjectId: "q", Files: []*loomv1.MarkdownFile{{Path: "x.md", Markdown: "x", History: []string{"x0"}}}})
	require.NoError(t, err)
	assert.EqualValues(t, 2, imp.GetCounts()["versions"])
	exp, err := ns.ExportMarkdown(ctx, &loomv1.ExportMarkdownRequest{ProjectId: "q"})
	require.NoError(t, err)
	require.Len(t, exp.GetFiles(), 1)
	assert.Equal(t, "x", exp.GetFiles()[0].GetMarkdown())

	_, err = ns.DeleteNote(ctx, &loomv1.DeleteNoteRequest{Id: a.GetNote().GetId()})
	require.NoError(t, err)
	list, err := ns.ListNotes(ctx, &loomv1.ListNotesRequest{ProjectId: "p"})
	require.NoError(t, err)
	assert.Len(t, list.GetNotes(), 1)
	_, err = ns.RestoreNote(ctx, &loomv1.RestoreNoteRequest{Id: a.GetNote().GetId()})
	require.NoError(t, err)
}
