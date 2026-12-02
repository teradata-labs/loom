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
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teradata-labs/loom/pkg/types"
)

// ContextWithUserID returns a new context with the given user ID attached.
// When a user ID is present, execInTx will SET LOCAL app.current_user_id
// within each transaction to activate row-level security policies.
//
// The key lives in pkg/types so the SQLite store (pkg/agent) can read the
// same identity without an import cycle; this delegation keeps the existing
// postgres API stable.
func ContextWithUserID(ctx context.Context, userID string) context.Context {
	return types.ContextWithUserID(ctx, userID)
}

// UserIDFromContext extracts the user ID from the context, if present.
// Returns empty string if no user ID is set.
func UserIDFromContext(ctx context.Context) string {
	return types.UserIDFromContext(ctx)
}

// carriedTxKey is the context key under which SessionStore.WriteAtomically
// carries its transaction to the calls of that store made inside it.
type carriedTxKey struct{}

// carriedTx is a transaction that is open for the duration of a
// WriteAtomically call, with the session store that opened it and the user
// whose row-security context it has. Only that store joins it
// (SessionStore.inTx): the owner is the store, not the pool, so another
// store on the same pool that is handed the context runs a transaction of
// its own.
type carriedTx struct {
	owner  *SessionStore
	tx     pgx.Tx
	userID string
}

// errCarriedTxUser is the refusal of a store call that is made inside a
// WriteAtomically transaction with the context of another user. The
// transaction has the row-security context of the user who opened it.
var errCarriedTxUser = errors.New("the transaction in the context belongs to another user")

// errNoUserID is the refusal of a store call whose context has no user ID.
var errNoUserID = errors.New("user ID is required in context for database operations")

// withCarriedTx returns ctx carrying tx, so that each call of owner with
// that context runs in tx. SessionStore.WriteAtomically calls it.
func withCarriedTx(ctx context.Context, owner *SessionStore, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, carriedTxKey{}, &carriedTx{owner: owner, tx: tx, userID: UserIDFromContext(ctx)})
}

// execInTx executes fn within a database transaction. If a user ID is
// present in the context, it sets the PostgreSQL session variable
// app.current_user_id via SET LOCAL (scoped to the transaction) to
// activate row-level security policies.
//
// Returns an error if no user ID is set in the context (required for
// all tenant-scoped operations).
//
// The transaction is committed if fn returns nil, rolled back otherwise.
//
// It always begins a transaction of its own. It does not join a transaction
// that the context carries (withCarriedTx): that one belongs to the session
// store that opened it, and only that store's calls join it
// (SessionStore.inTx). Every other store of this package calls execInTx, so
// a HITL, event-log or task write made with the context of a
// SessionStore.WriteAtomically call commits or fails on its own. It does not
// see the rows that the carried transaction has not committed, and a
// rollback of the carried transaction does not undo it.
func execInTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return errNoUserID
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Use set_config() instead of SET LOCAL because the SET command does not
	// support bind parameters ($1). set_config(name, value, is_local=true) is
	// equivalent to SET LOCAL and scopes the value to this transaction only.
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.set_config('app.current_user_id', $1, true)", userID); err != nil {
		return fmt.Errorf("failed to set user ID: %w", err)
	}

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// execInTxNoRLS executes fn within a transaction without setting RLS context.
// Use this for operations that should bypass RLS (e.g., schema migrations).
func execInTxNoRLS(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := fn(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}
