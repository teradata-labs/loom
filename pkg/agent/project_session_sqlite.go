// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// InitializeProjectSessions installs the project-session schema explicitly.
// Normal session-store startup does not enable the provisional feature.
func (s *SessionStore) InitializeProjectSessions(ctx context.Context) error {
	tx, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer tx.Close()
	if _, err := tx.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer tx.ExecContext(context.Background(), "ROLLBACK")

	for _, column := range []struct{ name, definition string }{
		{"project_id", "TEXT"},
		{"project_create_name", "TEXT"},
		{"project_create_agent_id", "TEXT"},
	} {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = ?", column.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE sessions ADD COLUMN "+column.name+" "+column.definition); err != nil {
				return err
			}
		}
	}
	const schema = `
	CREATE TABLE IF NOT EXISTS project_session_store (
		singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
		store_id TEXT NOT NULL
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_project_sessions_root
		ON sessions(user_id, project_id) WHERE project_id IS NOT NULL AND parent_session_id IS NULL;
	CREATE TRIGGER IF NOT EXISTS project_session_parent_immutable
	BEFORE UPDATE OF parent_session_id ON sessions
	WHEN OLD.project_id IS NOT NULL AND OLD.parent_session_id IS NOT NEW.parent_session_id
	BEGIN
		SELECT RAISE(ABORT, 'project session parent is immutable');
	END;
	CREATE TRIGGER IF NOT EXISTS project_session_delete_protection
	BEFORE DELETE ON sessions WHEN OLD.project_id IS NOT NULL
	BEGIN
		SELECT RAISE(ABORT, 'project sessions cannot be deleted');
	END;`
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		"INSERT OR IGNORE INTO project_session_store(singleton, store_id) VALUES (1, ?)", uuid.NewString())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "COMMIT")
	return err
}

func (s *SessionStore) ProjectSessionStoreID(ctx context.Context) (string, error) {
	var id string
	if err := s.db.QueryRowContext(ctx, "SELECT store_id FROM project_session_store WHERE singleton = 1").Scan(&id); err != nil {
		return "", fmt.Errorf("load project session store ID: %w", err)
	}
	return id, nil
}

// ProjectTurnOpeningMessageID includes folded rows, which are absent from L1.
func (s *SessionStore) ProjectTurnOpeningMessageID(ctx context.Context, sessionID string, turn int64) (string, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT m.id FROM messages m
		JOIN sessions s ON s.id = m.session_id
		WHERE s.id = ? AND s.user_id = ? AND m.turn = ? AND m.role = 'user'
		ORDER BY m.id LIMIT 1`, sessionID, storeUserID(ctx), turn).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSessionNotFound
	}
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(id, 10), nil
}

func (s *SessionStore) FindProjectSession(ctx context.Context, sessionID string) (*ProjectSessionRecord, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var installed int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'project_session_store'`).Scan(&installed); err != nil {
		return nil, err
	}
	if installed == 0 {
		return nil, nil
	}
	var storeID string
	if err := tx.QueryRowContext(ctx, "SELECT store_id FROM project_session_store WHERE singleton = 1").Scan(&storeID); err != nil {
		return nil, err
	}
	r, err := sqliteProjectSession(ctx, tx, storeUserID(ctx), sessionID)
	if errors.Is(err, ErrProjectSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.StoreID = storeID
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r, nil
}

type projectSessionSQLiteQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func sqliteProjectSession(ctx context.Context, tx projectSessionSQLiteQueryer, owner, sessionID string) (*ProjectSessionRecord, error) {
	var r ProjectSessionRecord
	var parent sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, parent_session_id, project_create_name, project_create_agent_id
		FROM sessions WHERE id = ? AND user_id = ? AND project_id IS NOT NULL`, sessionID, owner).
		Scan(&r.SessionID, &r.ProjectID, &parent, &r.Name, &r.AgentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	r.ParentSessionID = parent.String
	return &r, nil
}

func sqliteCheckProjectStore(ctx context.Context, tx projectSessionSQLiteQueryer, expected string) error {
	var actual string
	if err := tx.QueryRowContext(ctx, "SELECT store_id FROM project_session_store WHERE singleton = 1").Scan(&actual); err != nil {
		return err
	}
	if actual != expected {
		return ErrProjectSessionStoreMismatch
	}
	return nil
}

func (s *SessionStore) GetProjectSession(ctx context.Context, storeID, sessionID string) (*ProjectSessionRecord, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := sqliteCheckProjectStore(ctx, tx, storeID); err != nil {
		return nil, err
	}
	r, err := sqliteProjectSession(ctx, tx, storeUserID(ctx), sessionID)
	if err != nil {
		return nil, err
	}
	r.StoreID = storeID
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *SessionStore) CreateProjectSession(ctx context.Context, r ProjectSessionRecord) (*ProjectSessionRecord, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Close()
	if _, err := tx.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, fmt.Errorf("begin project session transaction: %w", err)
	}
	defer tx.ExecContext(context.Background(), "ROLLBACK")
	if err := sqliteCheckProjectStore(ctx, tx, r.StoreID); err != nil {
		return nil, err
	}
	owner := storeUserID(ctx)
	existing, err := sqliteProjectSession(ctx, tx, owner, r.SessionID)
	if err == nil {
		existing.StoreID = r.StoreID
		if *existing != r {
			return nil, ErrProjectSessionConflict
		}
		if _, err := tx.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, err
		}
		return existing, nil
	}
	if !errors.Is(err, ErrProjectSessionNotFound) {
		return nil, err
	}
	var exists int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", r.SessionID).Scan(&exists)
	if err == nil {
		return nil, ErrProjectSessionConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var parent interface{}
	if r.ParentSessionID != "" {
		p, err := sqliteProjectSession(ctx, tx, owner, r.ParentSessionID)
		if err != nil {
			return nil, err
		}
		if p.ProjectID != r.ProjectID {
			return nil, ErrProjectSessionConflict
		}
		parent = r.ParentSessionID
	} else {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions
			WHERE user_id = ? AND project_id = ? AND parent_session_id IS NULL`, owner, r.ProjectID).Scan(&count); err != nil {
			return nil, err
		}
		if count != 0 {
			return nil, ErrProjectSessionConflict
		}
	}
	now := time.Now()
	_, err = tx.ExecContext(ctx, `INSERT INTO sessions
		(id, name, agent_id, parent_session_id, context_json, created_at, updated_at, user_id, incarnation,
		 project_id, project_create_name, project_create_agent_id)
		VALUES (?, ?, ?, ?, '{}', ?, ?, ?, ?, ?, ?, ?)`,
		r.SessionID, r.Name, r.AgentID, parent, now.Unix(), now.Unix(), owner, now.UnixNano(), r.ProjectID, r.Name, r.AgentID)
	if err != nil {
		return nil, fmt.Errorf("insert project session: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	return &r, nil
}
