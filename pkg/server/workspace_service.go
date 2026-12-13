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

package server

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/workspace"
)

// maxImportBytes bounds one ImportDesktopState or ImportMarkdown request.
const maxImportBytes = 256 << 20

// WorkspaceServiceImpl serves WorkspaceService and NotesService over the
// workspace store in the Loom database.
type WorkspaceServiceImpl struct {
	loomv1.UnimplementedWorkspaceServiceServer
	store  workspace.Store
	logger *zap.Logger
}

// NotesServiceImpl serves NotesService; it shares the workspace store.
type NotesServiceImpl struct {
	loomv1.UnimplementedNotesServiceServer
	store  workspace.Store
	logger *zap.Logger
}

// NewWorkspaceServices returns the workspace and notes services over store.
func NewWorkspaceServices(store workspace.Store, logger *zap.Logger) (*WorkspaceServiceImpl, *NotesServiceImpl) {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &WorkspaceServiceImpl{store: store, logger: logger}, &NotesServiceImpl{store: store, logger: logger}
}

func workspaceErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspace.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, workspace.ErrVersionConflict):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, workspace.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func msPtr(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

func recordToProto(r *workspace.Record) *loomv1.WorkspaceRecord {
	if r == nil {
		return nil
	}
	return &loomv1.WorkspaceRecord{
		Kind: r.Kind, Id: r.ID, ProjectId: r.ProjectID, IntentId: r.IntentID, WorkItemId: r.WorkItemID,
		ExperimentId: r.ExperimentID, SessionId: r.SessionID, ExecutionId: r.ExecutionID, Title: r.Title,
		Status: r.Status, DataJson: r.DataJSON, Version: r.Version, Origin: r.Origin,
		CreatedAtMs: ms(r.CreatedAt), UpdatedAtMs: ms(r.UpdatedAt), DeletedAtMs: msPtr(r.DeletedAt),
	}
}

func recordFromProto(p *loomv1.WorkspaceRecord) *workspace.Record {
	if p == nil {
		return nil
	}
	return &workspace.Record{
		Kind: p.GetKind(), ID: p.GetId(), ProjectID: p.GetProjectId(), IntentID: p.GetIntentId(),
		WorkItemID: p.GetWorkItemId(), ExperimentID: p.GetExperimentId(), SessionID: p.GetSessionId(),
		ExecutionID: p.GetExecutionId(), Title: p.GetTitle(), Status: p.GetStatus(), DataJSON: p.GetDataJson(),
	}
}

func uiToProto(u *workspace.UIState) *loomv1.UIStateValue {
	return &loomv1.UIStateValue{Scope: u.Scope, Key: u.Key, ValueJson: u.ValueJSON, UpdatedAtMs: ms(u.UpdatedAt)}
}

func countsToProto(c map[string]int) map[string]int32 {
	out := make(map[string]int32, len(c))
	for k, v := range c {
		out[k] = int32(v) // #nosec G115 -- import counts are far below 2^31
	}
	return out
}

// ─── WorkspaceService ───

func (s *WorkspaceServiceImpl) GetInstallation(ctx context.Context, _ *loomv1.GetInstallationRequest) (*loomv1.GetInstallationResponse, error) {
	inst, err := s.store.Installation(ctx)
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.GetInstallationResponse{Installation: &loomv1.Installation{InstallId: inst.InstallID, CreatedAtMs: ms(inst.CreatedAt)}}, nil
}

func (s *WorkspaceServiceImpl) PutRecord(ctx context.Context, req *loomv1.PutRecordRequest) (*loomv1.PutRecordResponse, error) {
	if req.GetRecord() == nil {
		return nil, status.Error(codes.InvalidArgument, "record is required")
	}
	r, err := s.store.PutRecord(ctx, recordFromProto(req.GetRecord()), req.GetExpectedVersion(), req.GetChangedBy())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.PutRecordResponse{Record: recordToProto(r)}, nil
}

func (s *WorkspaceServiceImpl) GetRecord(ctx context.Context, req *loomv1.GetRecordRequest) (*loomv1.GetRecordResponse, error) {
	r, err := s.store.GetRecord(ctx, req.GetKind(), req.GetId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.GetRecordResponse{Record: recordToProto(r)}, nil
}

func (s *WorkspaceServiceImpl) ListRecords(ctx context.Context, req *loomv1.ListRecordsRequest) (*loomv1.ListRecordsResponse, error) {
	if req.GetKind() != "" && !workspace.ValidKind(req.GetKind()) {
		return nil, status.Errorf(codes.InvalidArgument, "unknown record kind %q", req.GetKind())
	}
	rs, err := s.store.ListRecords(ctx, workspace.RecordFilter{
		Kind: req.GetKind(), ProjectID: req.GetProjectId(), IntentID: req.GetIntentId(), WorkItemID: req.GetWorkItemId(),
		ExperimentID: req.GetExperimentId(), SessionID: req.GetSessionId(), IncludeDeleted: req.GetIncludeDeleted(),
		Limit: int(req.GetLimit()), Offset: int(req.GetOffset()),
	})
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.ListRecordsResponse{Records: make([]*loomv1.WorkspaceRecord, 0, len(rs))}
	for _, r := range rs {
		out.Records = append(out.Records, recordToProto(r))
	}
	return out, nil
}

func (s *WorkspaceServiceImpl) DeleteRecord(ctx context.Context, req *loomv1.DeleteRecordRequest) (*loomv1.DeleteRecordResponse, error) {
	r, err := s.store.DeleteRecord(ctx, req.GetKind(), req.GetId(), req.GetChangedBy())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.DeleteRecordResponse{Record: recordToProto(r)}, nil
}

func (s *WorkspaceServiceImpl) GetRecordHistory(ctx context.Context, req *loomv1.GetRecordHistoryRequest) (*loomv1.GetRecordHistoryResponse, error) {
	vs, err := s.store.RecordHistory(ctx, req.GetKind(), req.GetId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.GetRecordHistoryResponse{Versions: make([]*loomv1.WorkspaceRecordVersion, 0, len(vs))}
	for _, v := range vs {
		out.Versions = append(out.Versions, &loomv1.WorkspaceRecordVersion{
			Kind: v.Kind, Id: v.ID, Version: v.Version, DataJson: v.DataJSON, Deleted: v.Deleted,
			ChangedBy: v.ChangedBy, ChangedAtMs: ms(v.ChangedAt),
		})
	}
	return out, nil
}

func (s *WorkspaceServiceImpl) PutUIState(ctx context.Context, req *loomv1.PutUIStateRequest) (*loomv1.PutUIStateResponse, error) {
	st := req.GetState()
	if st == nil {
		return nil, status.Error(codes.InvalidArgument, "state is required")
	}
	u, err := s.store.PutUIState(ctx, &workspace.UIState{Scope: st.GetScope(), Key: st.GetKey(), ValueJSON: st.GetValueJson()})
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.PutUIStateResponse{State: uiToProto(u)}, nil
}

func (s *WorkspaceServiceImpl) ListUIState(ctx context.Context, req *loomv1.ListUIStateRequest) (*loomv1.ListUIStateResponse, error) {
	us, err := s.store.ListUIState(ctx, req.GetScope())
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.ListUIStateResponse{States: make([]*loomv1.UIStateValue, 0, len(us))}
	for _, u := range us {
		out.States = append(out.States, uiToProto(u))
	}
	return out, nil
}

func (s *WorkspaceServiceImpl) DeleteUIState(ctx context.Context, req *loomv1.DeleteUIStateRequest) (*loomv1.DeleteUIStateResponse, error) {
	if err := s.store.DeleteUIState(ctx, req.GetScope(), req.GetKey()); err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.DeleteUIStateResponse{}, nil
}

func (s *WorkspaceServiceImpl) ImportDesktopState(ctx context.Context, req *loomv1.ImportDesktopStateRequest) (*loomv1.ImportDesktopStateResponse, error) {
	total := 0
	files := make(map[string][]byte, len(req.GetFiles()))
	for name, content := range req.GetFiles() {
		total += len(content)
		files[name] = []byte(content)
	}
	for k, v := range req.GetLocalStorage() {
		total += len(k) + len(v)
	}
	if total > maxImportBytes {
		return nil, status.Errorf(codes.InvalidArgument, "import is %d bytes; the limit is %d", total, maxImportBytes)
	}
	res, err := s.store.ImportDesktopState(ctx, files, req.GetLocalStorage())
	if err != nil {
		return nil, workspaceErr(err)
	}
	s.logger.Info("Imported Loom Desktop state", zap.Any("counts", res.Counts),
		zap.Bool("already_imported", res.AlreadyImported), zap.String("sha256", res.SourceSHA256))
	return &loomv1.ImportDesktopStateResponse{
		Counts: countsToProto(res.Counts), AlreadyImported: res.AlreadyImported, SourceSha256: res.SourceSHA256,
	}, nil
}

// ─── NotesService ───

func noteToProto(n *workspace.Note) *loomv1.Note {
	if n == nil {
		return nil
	}
	return &loomv1.Note{
		Id: n.ID, ProjectId: n.ProjectID, Path: n.Path, Title: n.Title, Version: n.CurrentVersion,
		Markdown: n.Markdown, FrontmatterJson: n.FrontmatterJSON, Author: n.Author, Origin: n.Origin,
		CreatedAtMs: ms(n.CreatedAt), UpdatedAtMs: ms(n.UpdatedAt), DeletedAtMs: msPtr(n.DeletedAt),
	}
}

func notesToProto(ns []*workspace.Note) []*loomv1.Note {
	out := make([]*loomv1.Note, 0, len(ns))
	for _, n := range ns {
		out = append(out, noteToProto(n))
	}
	return out
}

func linksToProto(ls []*workspace.NoteLink) []*loomv1.NoteLink {
	out := make([]*loomv1.NoteLink, 0, len(ls))
	for _, l := range ls {
		out = append(out, &loomv1.NoteLink{SourceNoteId: l.SourceNoteID, TargetName: l.TargetName, Kind: l.Kind, TargetNoteId: l.TargetNoteID})
	}
	return out
}

func (s *NotesServiceImpl) SaveNote(ctx context.Context, req *loomv1.SaveNoteRequest) (*loomv1.SaveNoteResponse, error) {
	n, err := s.store.SaveNote(ctx, workspace.SaveNoteInput{
		NoteID: req.GetId(), ProjectID: req.GetProjectId(), Path: req.GetPath(), Title: req.GetTitle(),
		Markdown: req.GetMarkdown(), Author: req.GetAuthor(), ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.SaveNoteResponse{Note: noteToProto(n)}, nil
}

func (s *NotesServiceImpl) GetNote(ctx context.Context, req *loomv1.GetNoteRequest) (*loomv1.GetNoteResponse, error) {
	var n *workspace.Note
	var err error
	switch {
	case req.GetId() != "":
		n, err = s.store.GetNote(ctx, req.GetId(), req.GetVersion())
	case req.GetPath() != "":
		n, err = s.store.GetNoteByPath(ctx, req.GetProjectId(), req.GetPath())
		if err == nil && req.GetVersion() > 0 {
			n, err = s.store.GetNote(ctx, n.ID, req.GetVersion())
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "id or path is required")
	}
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.GetNoteResponse{Note: noteToProto(n)}, nil
}

func (s *NotesServiceImpl) ListNotes(ctx context.Context, req *loomv1.ListNotesRequest) (*loomv1.ListNotesResponse, error) {
	ns, err := s.store.ListNotes(ctx, req.GetProjectId(), req.GetIncludeDeleted(), int(req.GetLimit()), int(req.GetOffset()))
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.ListNotesResponse{Notes: notesToProto(ns)}, nil
}

func (s *NotesServiceImpl) DeleteNote(ctx context.Context, req *loomv1.DeleteNoteRequest) (*loomv1.DeleteNoteResponse, error) {
	n, err := s.store.DeleteNote(ctx, req.GetId(), req.GetAuthor())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.DeleteNoteResponse{Note: noteToProto(n)}, nil
}

func (s *NotesServiceImpl) RestoreNote(ctx context.Context, req *loomv1.RestoreNoteRequest) (*loomv1.RestoreNoteResponse, error) {
	n, err := s.store.RestoreNote(ctx, req.GetId(), req.GetAuthor())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.RestoreNoteResponse{Note: noteToProto(n)}, nil
}

func (s *NotesServiceImpl) GetNoteHistory(ctx context.Context, req *loomv1.GetNoteHistoryRequest) (*loomv1.GetNoteHistoryResponse, error) {
	vs, err := s.store.NoteHistory(ctx, req.GetId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.GetNoteHistoryResponse{Versions: make([]*loomv1.NoteVersion, 0, len(vs))}
	for _, v := range vs {
		out.Versions = append(out.Versions, &loomv1.NoteVersion{
			NoteId: v.NoteID, Version: v.Version, Markdown: v.Markdown, FrontmatterJson: v.FrontmatterJSON,
			Author: v.Author, CreatedAtMs: ms(v.CreatedAt),
		})
	}
	return out, nil
}

func (s *NotesServiceImpl) SearchNotes(ctx context.Context, req *loomv1.SearchNotesRequest) (*loomv1.SearchNotesResponse, error) {
	ns, err := s.store.SearchNotes(ctx, req.GetQuery(), req.GetProjectId(), int(req.GetLimit()))
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.SearchNotesResponse{Notes: notesToProto(ns)}, nil
}

func (s *NotesServiceImpl) GetNoteLinks(ctx context.Context, req *loomv1.GetNoteLinksRequest) (*loomv1.GetNoteLinksResponse, error) {
	out, back, err := s.store.NoteLinks(ctx, req.GetId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.GetNoteLinksResponse{Outgoing: linksToProto(out), Backlinks: linksToProto(back)}, nil
}

func (s *NotesServiceImpl) AssociateNote(ctx context.Context, req *loomv1.AssociateNoteRequest) (*loomv1.AssociateNoteResponse, error) {
	a := req.GetAssociation()
	if a == nil {
		return nil, status.Error(codes.InvalidArgument, "association is required")
	}
	if err := s.store.Associate(ctx, &workspace.Association{
		NoteID: a.GetNoteId(), EntityType: a.GetEntityType(), EntityID: a.GetEntityId(), CreatedBy: a.GetCreatedBy(),
	}); err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.AssociateNoteResponse{}, nil
}

func (s *NotesServiceImpl) DissociateNote(ctx context.Context, req *loomv1.DissociateNoteRequest) (*loomv1.DissociateNoteResponse, error) {
	if err := s.store.Dissociate(ctx, req.GetNoteId(), req.GetEntityType(), req.GetEntityId()); err != nil {
		return nil, workspaceErr(err)
	}
	return &loomv1.DissociateNoteResponse{}, nil
}

func (s *NotesServiceImpl) ListNoteAssociations(ctx context.Context, req *loomv1.ListNoteAssociationsRequest) (*loomv1.ListNoteAssociationsResponse, error) {
	as, err := s.store.ListAssociations(ctx, req.GetNoteId(), req.GetEntityType(), req.GetEntityId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.ListNoteAssociationsResponse{Associations: make([]*loomv1.NoteAssociation, 0, len(as))}
	for _, a := range as {
		out.Associations = append(out.Associations, &loomv1.NoteAssociation{
			NoteId: a.NoteID, EntityType: a.EntityType, EntityId: a.EntityID, CreatedBy: a.CreatedBy, CreatedAtMs: ms(a.CreatedAt),
		})
	}
	return out, nil
}

func (s *NotesServiceImpl) ImportMarkdown(ctx context.Context, req *loomv1.ImportMarkdownRequest) (*loomv1.ImportMarkdownResponse, error) {
	total := 0
	files := make([]workspace.MarkdownFile, 0, len(req.GetFiles()))
	for _, f := range req.GetFiles() {
		total += len(f.GetPath()) + len(f.GetMarkdown())
		for _, h := range f.GetHistory() {
			total += len(h)
		}
		files = append(files, workspace.MarkdownFile{Path: f.GetPath(), Markdown: f.GetMarkdown(), History: f.GetHistory()})
	}
	if total > maxImportBytes {
		return nil, status.Errorf(codes.InvalidArgument, "import is %d bytes; the limit is %d", total, maxImportBytes)
	}
	res, err := s.store.ImportMarkdown(ctx, req.GetProjectId(), files, req.GetAuthor())
	if err != nil {
		return nil, workspaceErr(err)
	}
	s.logger.Info("Imported Markdown notes", zap.String("project_id", req.GetProjectId()),
		zap.Any("counts", res.Counts), zap.Bool("already_imported", res.AlreadyImported))
	return &loomv1.ImportMarkdownResponse{
		Counts: countsToProto(res.Counts), AlreadyImported: res.AlreadyImported, SourceSha256: res.SourceSHA256,
	}, nil
}

func (s *NotesServiceImpl) ExportMarkdown(ctx context.Context, req *loomv1.ExportMarkdownRequest) (*loomv1.ExportMarkdownResponse, error) {
	files, err := s.store.ExportMarkdown(ctx, req.GetProjectId())
	if err != nil {
		return nil, workspaceErr(err)
	}
	out := &loomv1.ExportMarkdownResponse{Files: make([]*loomv1.MarkdownFile, 0, len(files))}
	for _, f := range files {
		out.Files = append(out.Files, &loomv1.MarkdownFile{Path: f.Path, Markdown: f.Markdown})
	}
	return out, nil
}
