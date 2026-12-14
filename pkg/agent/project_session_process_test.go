// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/observability"
)

func TestSQLiteProjectSessionsCrossProcess(t *testing.T) {
	if path := os.Getenv("LOOM_PROJECT_TEST_DB"); path != "" {
		store, err := NewSessionStore(path, observability.NewNoOpTracer())
		require.NoError(t, err)
		defer store.Close()
		fmt.Println("ready")
		_, err = bufio.NewReader(os.Stdin).ReadString('\n')
		require.NoError(t, err)
		_, err = store.CreateProjectSession(context.Background(), ProjectSessionRecord{
			StoreID: os.Getenv("LOOM_PROJECT_TEST_STORE"), ProjectID: os.Getenv("LOOM_PROJECT_TEST_PROJECT"),
			SessionID: os.Getenv("LOOM_PROJECT_TEST_SESSION"), AgentID: "agent",
		})
		switch {
		case err == nil:
			fmt.Println("created")
		case errors.Is(err, ErrProjectSessionConflict):
			fmt.Println("conflict")
		default:
			t.Fatalf("create project session: %v", err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSessionStore(path, observability.NewNoOpTracer())
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.InitializeProjectSessions(context.Background()))
	id, err := store.ProjectSessionStoreID(context.Background())
	require.NoError(t, err)
	require.NoError(t, store.Close())

	for _, matching := range []bool{true, false} {
		t.Run(fmt.Sprintf("matching=%t", matching), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			type process struct {
				cmd   *exec.Cmd
				input io.WriteCloser
				out   *bufio.Reader
				err   *bytes.Buffer
			}
			children := make([]process, 2)
			for i := range children {
				sessionID := "same-root"
				if !matching {
					sessionID = fmt.Sprintf("root-%d", i)
				}
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLiteProjectSessionsCrossProcess$")
				cmd.Env = append(os.Environ(),
					"LOOM_PROJECT_TEST_DB="+path,
					"LOOM_PROJECT_TEST_STORE="+id,
					fmt.Sprintf("LOOM_PROJECT_TEST_PROJECT=project-%t", matching),
					"LOOM_PROJECT_TEST_SESSION="+sessionID)
				stdin, err := cmd.StdinPipe()
				require.NoError(t, err)
				stdout, err := cmd.StdoutPipe()
				require.NoError(t, err)
				stderr := &bytes.Buffer{}
				cmd.Stderr = stderr
				require.NoError(t, cmd.Start())
				children[i] = process{cmd, stdin, bufio.NewReader(stdout), stderr}
			}
			for _, child := range children {
				line, err := child.out.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, "ready", strings.TrimSpace(line))
			}
			for _, child := range children {
				_, err := io.WriteString(child.input, "start\n")
				require.NoError(t, err)
				require.NoError(t, child.input.Close())
			}
			outcomes := make([]string, 0, len(children))
			for _, child := range children {
				line, err := child.out.ReadString('\n')
				require.NoError(t, err)
				outcomes = append(outcomes, strings.TrimSpace(line))
				require.NoError(t, child.cmd.Wait(), child.err.String())
			}
			sort.Strings(outcomes)
			if matching {
				require.Equal(t, []string{"created", "created"}, outcomes)
			} else {
				require.Equal(t, []string{"conflict", "created"}, outcomes)
			}
		})
	}
}
