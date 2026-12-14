// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package postgres

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestPostgresProjectSessionsCrossProcess(t *testing.T) {
	if role := os.Getenv("LOOM_PROJECT_TEST_ROLE"); role != "" {
		cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_POSTGRES_URL"))
		require.NoError(t, err)
		cfg.ConnConfig.User = role
		cfg.ConnConfig.Password = rlsAppPassword
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		require.NoError(t, err)
		defer pool.Close()
		store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
		ctx := ContextWithUserID(context.Background(), os.Getenv("LOOM_PROJECT_TEST_OWNER"))
		fmt.Println("ready")
		_, err = bufio.NewReader(os.Stdin).ReadString('\n')
		require.NoError(t, err)
		_, err = store.CreateProjectSession(ctx, agent.ProjectSessionRecord{
			StoreID: os.Getenv("LOOM_PROJECT_TEST_STORE"), ProjectID: os.Getenv("LOOM_PROJECT_TEST_PROJECT"),
			SessionID: os.Getenv("LOOM_PROJECT_TEST_SESSION"), AgentID: "agent",
		})
		switch {
		case err == nil:
			fmt.Println("created")
		case errors.Is(err, agent.ErrProjectSessionConflict):
			fmt.Println("conflict")
		default:
			t.Fatalf("create project session: %v", err)
		}
		return
	}

	admin := projectMigratedAdminPool(t)
	pool := rlsSubjectPool(t, admin)
	store := NewSessionStore(pool, observability.NewNoOpTracer(), nil)
	owner := "owner-" + uuid.NewString()
	ctx := ContextWithUserID(context.Background(), owner)
	id, err := store.ProjectSessionStoreID(ctx)
	require.NoError(t, err)

	for _, matching := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching=%t", matching), func(t *testing.T) {
			project, sessionID := uuid.NewString(), uuid.NewString()
			childID := sessionID
			if !matching {
				childID = uuid.NewString()
			}
			timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(timeout, os.Args[0], "-test.run=^TestPostgresProjectSessionsCrossProcess$")
			cmd.Env = append(os.Environ(),
				"LOOM_PROJECT_TEST_ROLE="+pool.Config().ConnConfig.User,
				"LOOM_PROJECT_TEST_OWNER="+owner,
				"LOOM_PROJECT_TEST_STORE="+id,
				"LOOM_PROJECT_TEST_PROJECT="+project,
				"LOOM_PROJECT_TEST_SESSION="+childID)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			stderr := &bytes.Buffer{}
			cmd.Stderr = stderr
			require.NoError(t, cmd.Start())
			output := bufio.NewReader(stdout)
			line, err := output.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "ready", strings.TrimSpace(line))
			_, err = io.WriteString(stdin, "start\n")
			require.NoError(t, err)
			require.NoError(t, stdin.Close())
			_, createErr := store.CreateProjectSession(ctx, agent.ProjectSessionRecord{
				StoreID: id, ProjectID: project, SessionID: sessionID, AgentID: "agent",
			})
			line, err = output.ReadString('\n')
			require.NoError(t, err)
			require.NoError(t, cmd.Wait(), stderr.String())
			parentOutcome := "created"
			if errors.Is(createErr, agent.ErrProjectSessionConflict) {
				parentOutcome = "conflict"
			} else {
				require.NoError(t, createErr)
			}
			outcomes := []string{parentOutcome, strings.TrimSpace(line)}
			sort.Strings(outcomes)
			if matching {
				require.Equal(t, []string{"created", "created"}, outcomes)
			} else {
				require.Equal(t, []string{"conflict", "created"}, outcomes)
			}
		})
	}
}
