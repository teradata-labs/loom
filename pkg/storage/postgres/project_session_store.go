// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/teradata-labs/loom/pkg/agent"
)

func (s *SessionStore) ProjectSessionStoreID(ctx context.Context) (string, error) {
	var id string
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT store_id FROM project_session_store WHERE singleton = TRUE").Scan(&id)
	})
	return id, err
}

// ProjectTurnOpeningMessageID includes folded rows, which are absent from L1.
func (s *SessionStore) ProjectTurnOpeningMessageID(ctx context.Context, sessionID string, turn int64) (string, error) {
	var id int64
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT m.id FROM messages m
			JOIN sessions s ON s.id = m.session_id AND s.user_id = m.user_id
			WHERE s.id = $1 AND s.user_id = $2 AND s.deleted_at IS NULL
				AND m.deleted_at IS NULL AND m.turn = $3 AND m.role = 'user'
			ORDER BY m.id LIMIT 1`, sessionID, UserIDFromContext(ctx), turn).Scan(&id)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", agent.ErrSessionNotFound
	}
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(id, 10), nil
}

func (s *SessionStore) FindProjectSession(ctx context.Context, sessionID string) (*agent.ProjectSessionRecord, error) {
	var record *agent.ProjectSessionRecord
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var installed bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('project_session_store') IS NOT NULL").Scan(&installed); err != nil {
			return err
		}
		if !installed {
			return nil
		}
		var storeID string
		if err := tx.QueryRow(ctx, "SELECT store_id FROM project_session_store WHERE singleton = TRUE").Scan(&storeID); err != nil {
			return err
		}
		var err error
		record, err = loadProjectSession(ctx, tx, UserIDFromContext(ctx), sessionID)
		if errors.Is(err, agent.ErrProjectSessionNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		record.StoreID = storeID
		return nil
	})
	return record, err
}

func checkProjectStore(ctx context.Context, tx pgx.Tx, expected string) error {
	var actual string
	if err := tx.QueryRow(ctx, "SELECT store_id FROM project_session_store WHERE singleton = TRUE").Scan(&actual); err != nil {
		return err
	}
	if actual != expected {
		return agent.ErrProjectSessionStoreMismatch
	}
	return nil
}

func loadProjectSession(ctx context.Context, tx pgx.Tx, owner, sessionID string) (*agent.ProjectSessionRecord, error) {
	var r agent.ProjectSessionRecord
	var parent *string
	err := tx.QueryRow(ctx, `SELECT id, project_id, parent_session_id, project_create_name, project_create_agent_id
		FROM sessions WHERE id = $1 AND user_id = $2 AND project_id IS NOT NULL AND deleted_at IS NULL`, sessionID, owner).
		Scan(&r.SessionID, &r.ProjectID, &parent, &r.Name, &r.AgentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, agent.ErrProjectSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	if parent != nil {
		r.ParentSessionID = *parent
	}
	return &r, nil
}

func (s *SessionStore) GetProjectSession(ctx context.Context, storeID, sessionID string) (*agent.ProjectSessionRecord, error) {
	var r *agent.ProjectSessionRecord
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkProjectStore(ctx, tx, storeID); err != nil {
			return err
		}
		var err error
		r, err = loadProjectSession(ctx, tx, UserIDFromContext(ctx), sessionID)
		if err == nil {
			r.StoreID = storeID
		}
		return err
	})
	return r, err
}

func (s *SessionStore) CreateProjectSession(ctx context.Context, r agent.ProjectSessionRecord) (*agent.ProjectSessionRecord, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	var result *agent.ProjectSessionRecord
	err := execInTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkProjectStore(ctx, tx, r.StoreID); err != nil {
			return err
		}
		owner := UserIDFromContext(ctx)
		// Serialize both root creation and retries across server processes.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "project:"+owner+":"+r.ProjectID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "session:"+r.SessionID); err != nil {
			return err
		}
		existing, err := loadProjectSession(ctx, tx, owner, r.SessionID)
		if err == nil {
			existing.StoreID = r.StoreID
			if *existing != r {
				return agent.ErrProjectSessionConflict
			}
			result = existing
			return nil
		}
		if !errors.Is(err, agent.ErrProjectSessionNotFound) {
			return err
		}
		var parent interface{}
		if r.ParentSessionID != "" {
			p, err := loadProjectSession(ctx, tx, owner, r.ParentSessionID)
			if err != nil {
				return err
			}
			if p.ProjectID != r.ProjectID {
				return agent.ErrProjectSessionConflict
			}
			parent = r.ParentSessionID
		} else {
			var exists bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sessions
				WHERE user_id = $1 AND project_id = $2 AND parent_session_id IS NULL)`, owner, r.ProjectID).Scan(&exists)
			if err != nil {
				return err
			}
			if exists {
				return agent.ErrProjectSessionConflict
			}
		}
		now := time.Now()
		_, err = tx.Exec(ctx, `INSERT INTO sessions
			(id, name, agent_id, user_id, parent_session_id, context_json, created_at, updated_at,
			 project_id, project_create_name, project_create_agent_id)
			VALUES ($1, $2, $3, $4, $5, '{}', $6, $6, $7, $2, $3)`,
			r.SessionID, r.Name, r.AgentID, owner, parent, now, r.ProjectID)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return agent.ErrProjectSessionConflict
			}
			return fmt.Errorf("insert project session: %w", err)
		}
		result = &r
		return nil
	})
	return result, err
}
