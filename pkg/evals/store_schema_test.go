// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package evals

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/internal/sqlitedriver"
)

// fileChangeCounter reads the file change counter of a SQLite database file:
// the big-endian 32-bit integer at offset 24 of the header. In rollback-journal
// mode, the mode this store uses, SQLite adds one to it for every transaction
// that changes the file. A file with no header yet counts as 0.
func fileChangeCounter(t *testing.T, path string) uint32 {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test path under t.TempDir()
	require.NoError(t, err)
	if len(data) < 28 {
		return 0
	}
	return binary.BigEndian.Uint32(data[24:28])
}

// schemaNames lists the tables and indexes of a database that the store's DDL
// could have made (SQLite's own objects are left out).
func schemaNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type IN ('table', 'index') AND name NOT LIKE 'sqlite_%'")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

// TestSchemaObjectsMatchDDL keeps schemaObjects equal to what schemaDDL
// creates. initSchema skips the DDL when every name of the list exists, so a
// name missing from the list would let an older file keep an incomplete schema.
func TestSchemaObjectsMatchDDL(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "ddl.db"))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.Exec(schemaDDL)
	require.NoError(t, err)

	assert.ElementsMatch(t, schemaObjects, schemaNames(t, db))
}

// TestNewStore_SchemaInit covers the three states a database file can be in
// when a store opens it. It counts write transactions. The last row shows
// that a complete file is not written; that the store also takes no write
// lock on it is the subject of TestNewStore_ExistingSchemaTakesNoWriteLock.
func TestNewStore_SchemaInit(t *testing.T) {
	tests := []struct {
		name string
		// prepare puts the file in its starting state.
		prepare func(t *testing.T, path string)
		// wantWrites is the number of write transactions NewStore may make.
		wantWrites uint32
	}{
		{
			name:       "new file: the whole schema in one transaction",
			prepare:    func(t *testing.T, path string) {},
			wantWrites: 1,
		},
		{
			name: "file with part of the schema: the rest in one transaction",
			prepare: func(t *testing.T, path string) {
				db, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				_, err = db.Exec("CREATE TABLE ab_test_responses (id INTEGER PRIMARY KEY AUTOINCREMENT, ab_test_id TEXT NOT NULL, provider_name TEXT, response_text TEXT, score REAL, latency_ms INTEGER, cost_usd REAL)")
				require.NoError(t, err)
			},
			wantWrites: 1,
		},
		{
			name: "file with the whole schema: no write",
			prepare: func(t *testing.T, path string) {
				store, err := NewStore(path)
				require.NoError(t, err)
				require.NoError(t, store.Close())
			},
			wantWrites: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			tt.prepare(t, path)
			before := uint32(0)
			if _, err := os.Stat(path); err == nil {
				before = fileChangeCounter(t, path)
			}

			store, err := NewStore(path)
			require.NoError(t, err)
			names := schemaNames(t, store.db)
			require.NoError(t, store.Close())

			assert.ElementsMatch(t, schemaObjects, names)
			assert.Equal(t, tt.wantWrites, fileChangeCounter(t, path)-before,
				"write transactions made by NewStore")
		})
	}
}

// TestNewStore_ExistingSchemaTakesNoWriteLock opens a store while another
// connection holds the write lock of the file. A store whose schema exists
// must only read, so it opens at once. If it asked for the write lock it would
// wait for the whole busy timeout (5 s) before it opened; the bound of 2 s is
// far above a read and far below that wait.
func TestNewStore_ExistingSchemaTakesNoWriteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")

	first, err := NewStore(path)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	writer, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000}))
	require.NoError(t, err)
	defer func() { _ = writer.Close() }()
	conn, err := writer.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	start := time.Now()
	store, err := NewStore(path)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	assert.Less(t, elapsed, 2*time.Second, "the store waited for the write lock")
}

// TestOpenStore_SchemaAppearsWhileWaitingForLock covers a store whose wait for
// the write lock runs out after another connection has created the schema.
// Nothing is left to write, so the store must open.
//
// The holder commits the schema and takes the lock again in one call. If the
// store gets the lock in between, or checks the schema only after the commit,
// it opens as well: the test cannot fail for a store that is right.
func TestOpenStore_SchemaAppearsWhileWaitingForLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "store.db")

	holder, err := sql.Open("sqlite3", sqlitedriver.DSN(path, sqlitedriver.Options{BusyTimeoutMS: 5000}))
	require.NoError(t, err)
	defer func() { _ = holder.Close() }()
	conn, err := holder.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	// The store finds no schema and waits 300 ms for the write lock.
	opened := make(chan error, 1)
	go func() {
		store, err := openStore(path, 300)
		if err == nil {
			err = store.Close()
		}
		opened <- err
	}()

	time.Sleep(100 * time.Millisecond)
	_, err = conn.ExecContext(ctx, schemaDDL+"; COMMIT; BEGIN IMMEDIATE")
	require.NoError(t, err)

	require.NoError(t, <-opened)
}
