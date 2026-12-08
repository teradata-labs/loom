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
package mcp

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSizedDialog builds the dialog at a realistic terminal size so View
// renders every field.
func newSizedDialog(t *testing.T) *addMCPServerDialogCmp {
	t.Helper()
	d, ok := NewAddMCPServerDialog(nil, nil).(*addMCPServerDialogCmp)
	require.True(t, ok)
	_, _ = d.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
	return d
}

func TestAddServerDialog_EnvValuesNeverRender(t *testing.T) {
	const secret = "s3cr3t-pa55"
	tests := []struct {
		name      string
		env       string
		wantNames []string
		wantEnv   map[string]string
	}{
		{
			name:      "database uri with password",
			env:       "DATABASE_URI=teradata://user:" + secret + "@host/db",
			wantNames: []string{"DATABASE_URI"},
			wantEnv:   map[string]string{"DATABASE_URI": "teradata://user:" + secret + "@host/db"},
		},
		{
			name:      "two variables listed in sorted order",
			env:       "TOKEN=" + secret + ",API_BASE=https://x",
			wantNames: []string{"API_BASE, TOKEN"},
			wantEnv:   map[string]string{"TOKEN": secret, "API_BASE": "https://x"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newSizedDialog(t)
			d.inputs[fieldEnvVars].SetValue(tt.env)

			for _, focused := range []int{fieldEnvVars, fieldName} {
				d.inputs[d.focused].Blur()
				d.focused = focused
				d.inputs[d.focused].Focus()
				view := d.View()
				assert.NotContains(t, view, secret, "secret rendered with focus on field %d", focused)
				for _, n := range tt.wantNames {
					assert.Contains(t, view, n)
				}
				assert.Contains(t, view, "values hidden")
			}

			// Masking is display-only: the request still carries the real value.
			assert.Equal(t, tt.wantEnv, d.buildRequest().Env)
		})
	}
}

func TestEnvVarsLabel(t *testing.T) {
	assert.Equal(t, "Environment Variables (values hidden)", envVarsLabel(nil))
	assert.Equal(t, "Environment Variables (values hidden): A, B",
		envVarsLabel(map[string]string{"B": "2", "A": "1"}))
}
