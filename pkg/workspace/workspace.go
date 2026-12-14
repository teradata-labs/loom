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

// Package workspace holds the client-facing workspace data Loom keeps in its
// one database: projects, intents, work items and experiments (as versioned
// records), client UI state, the installation identity, and notes. The
// backend owns this data; clients such as Loom Desktop reach it only through
// WorkspaceService and NotesService.
package workspace

import (
	"context"
	"errors"
	"time"
)

// Record kinds.
const (
	KindProject       = "project"
	KindIntent        = "intent"
	KindWorkItem      = "work_item"
	KindAttentionItem = "attention_item"
	KindExperiment    = "experiment"
)

// Kinds lists every record kind the store accepts.
var Kinds = []string{KindProject, KindIntent, KindWorkItem, KindAttentionItem, KindExperiment}

// ValidKind reports whether kind is a record kind the store accepts.
func ValidKind(kind string) bool {
	for _, k := range Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// Errors returned by stores.
var (
	ErrNotFound        = errors.New("not found")
	ErrVersionConflict = errors.New("version conflict")
	ErrInvalid         = errors.New("invalid argument")
)

// Record is one workspace entity. Data is the entity as the client defines it
// (a JSON object); the relationship fields are kept as columns so they can be
// queried and kept consistent.
type Record struct {
	Kind         string
	ID           string
	ProjectID    string
	IntentID     string
	WorkItemID   string
	ExperimentID string
	SessionID    string
	ExecutionID  string
	Title        string
	Status       string
	DataJSON     string
	Version      int64
	Origin       string // live, import:<sha256>, archive:<name>
	CreatedAt    time.Time
	UpdatedAt    time.Time
	DeletedAt    *time.Time
}

// RecordVersion is one entry of a record's history.
type RecordVersion struct {
	Kind      string
	ID        string
	Version   int64
	DataJSON  string
	Deleted   bool
	ChangedBy string
	ChangedAt time.Time
}

// RecordFilter selects records. Empty fields match anything.
type RecordFilter struct {
	Kind           string
	ProjectID      string
	IntentID       string
	WorkItemID     string
	ExperimentID   string
	SessionID      string
	IncludeDeleted bool
	Limit          int
	Offset         int
}

// UIState is one client state value.
type UIState struct {
	Scope     string
	Key       string
	ValueJSON string
	UpdatedAt time.Time
}

// Installation is this Loom installation's identity.
type Installation struct {
	InstallID string
	CreatedAt time.Time
}

// Note is a Markdown document with its current version.
type Note struct {
	ID              string
	ProjectID       string
	Path            string
	Title           string
	CurrentVersion  int64
	Markdown        string
	FrontmatterJSON string
	Author          string // author of the current version
	Origin          string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	DeletedAt       *time.Time
}

// NoteVersion is one saved version of a note.
type NoteVersion struct {
	NoteID          string
	Version         int64
	Markdown        string
	FrontmatterJSON string
	Author          string
	CreatedAt       time.Time
}

// NoteLink is a link in a note's current version.
type NoteLink struct {
	SourceNoteID string
	TargetName   string
	Kind         string // wikilink, embed, tag
	TargetNoteID string // empty when the target does not resolve to a note
}

// Association ties a note to another Loom entity.
type Association struct {
	NoteID     string
	EntityType string // project, agent, session, experiment, trace, memory, task, work_item, intent
	EntityID   string
	CreatedBy  string
	CreatedAt  time.Time
}

// SaveNoteInput creates a note or appends a version to it. Give NoteID to
// update a known note; otherwise (ProjectID, Path) identifies it and a missing
// note is created. ExpectedVersion > 0 makes the save fail with
// ErrVersionConflict unless that is the current version.
type SaveNoteInput struct {
	NoteID          string
	ProjectID       string
	Path            string
	Title           string // optional; derived from frontmatter, first heading or path
	Markdown        string
	Author          string
	ExpectedVersion int64
	Origin          string
}

// MarkdownFile is one file of an Obsidian-style vault. History holds earlier
// contents, oldest first, imported as earlier versions.
type MarkdownFile struct {
	Path     string
	Markdown string
	History  []string
}

// ImportResult counts what an import did.
type ImportResult struct {
	Counts          map[string]int // per kind or table
	AlreadyImported bool           // this exact source was imported before; nothing changed
	SourceSHA256    string
}

// Store is the workspace and notes store.
type Store interface {
	Installation(ctx context.Context) (*Installation, error)

	PutRecord(ctx context.Context, r *Record, expectedVersion int64, changedBy string) (*Record, error)
	GetRecord(ctx context.Context, kind, id string) (*Record, error)
	ListRecords(ctx context.Context, f RecordFilter) ([]*Record, error)
	DeleteRecord(ctx context.Context, kind, id, changedBy string) (*Record, error)
	RecordHistory(ctx context.Context, kind, id string) ([]*RecordVersion, error)

	PutUIState(ctx context.Context, s *UIState) (*UIState, error)
	ListUIState(ctx context.Context, scope string) ([]*UIState, error)
	DeleteUIState(ctx context.Context, scope, key string) error

	ImportDesktopState(ctx context.Context, files map[string][]byte, localStorage map[string]string) (*ImportResult, error)

	SaveNote(ctx context.Context, in SaveNoteInput) (*Note, error)
	GetNote(ctx context.Context, id string, version int64) (*Note, error)
	GetNoteByPath(ctx context.Context, projectID, path string) (*Note, error)
	ListNotes(ctx context.Context, projectID string, includeDeleted bool, limit, offset int) ([]*Note, error)
	DeleteNote(ctx context.Context, id, author string) (*Note, error)
	RestoreNote(ctx context.Context, id, author string) (*Note, error)
	NoteHistory(ctx context.Context, id string) ([]*NoteVersion, error)
	SearchNotes(ctx context.Context, query, projectID string, limit int) ([]*Note, error)
	NoteLinks(ctx context.Context, id string) (outgoing, backlinks []*NoteLink, err error)
	Associate(ctx context.Context, a *Association) error
	Dissociate(ctx context.Context, noteID, entityType, entityID string) error
	ListAssociations(ctx context.Context, noteID, entityType, entityID string) ([]*Association, error)
	ImportMarkdown(ctx context.Context, projectID string, files []MarkdownFile, author string) (*ImportResult, error)
	ExportMarkdown(ctx context.Context, projectID string) ([]MarkdownFile, error)
}
