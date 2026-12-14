// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestChatGPTStatusDoesNotExposeCredentials(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	cmd := newChatGPTCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Credentials present: false") {
		t.Fatal(out.String())
	}
	if strings.Contains(out.String(), "access_token") {
		t.Fatal("status exposed credential record")
	}
}
