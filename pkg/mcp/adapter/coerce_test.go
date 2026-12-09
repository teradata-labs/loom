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

package adapter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Teradata MCP server's execute_query schema, trimmed to the fields the
// failing demo-rehearsal calls used.
var executeQuerySchema = map[string]interface{}{
	"type": "object",
	"properties": map[string]interface{}{
		"sql":      map[string]interface{}{"type": "string"},
		"express":  map[string]interface{}{"type": "boolean"},
		"max_rows": map[string]interface{}{"type": "integer"},
		"ratio":    map[string]interface{}{"type": "number"},
		"limit":    map[string]interface{}{"type": []interface{}{"integer", "null"}},
		"either":   map[string]interface{}{"type": []interface{}{"integer", "string"}},
		"mode":     map[string]interface{}{"enum": []interface{}{"a", "b"}},
		"opts": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"dry_run": map[string]interface{}{"type": "boolean"},
			},
		},
	},
}

func TestCoerceScalarArgs(t *testing.T) {
	tests := []struct {
		name        string
		args        map[string]interface{}
		want        map[string]interface{}
		wantCoerced []string
	}{
		{
			name:        "demo rehearsal call: quoted boolean and integer",
			args:        map[string]interface{}{"sql": "SELECT 1", "express": "true", "max_rows": "10"},
			want:        map[string]interface{}{"sql": "SELECT 1", "express": true, "max_rows": int64(10)},
			wantCoerced: []string{"express", "max_rows"},
		},
		{
			name:        "case and whitespace in a boolean",
			args:        map[string]interface{}{"express": " FALSE "},
			want:        map[string]interface{}{"express": false},
			wantCoerced: []string{"express"},
		},
		{
			name:        "number and nullable integer",
			args:        map[string]interface{}{"ratio": "0.25", "limit": "5"},
			want:        map[string]interface{}{"ratio": 0.25, "limit": int64(5)},
			wantCoerced: []string{"limit", "ratio"},
		},
		{
			name:        "nested object property",
			args:        map[string]interface{}{"opts": map[string]interface{}{"dry_run": "true"}},
			want:        map[string]interface{}{"opts": map[string]interface{}{"dry_run": true}},
			wantCoerced: []string{"opts.dry_run"},
		},
		{
			name: "already typed values are untouched",
			args: map[string]interface{}{"express": true, "max_rows": float64(10)},
			want: map[string]interface{}{"express": true, "max_rows": float64(10)},
		},
		{
			name: "ambiguous strings are left for the server",
			args: map[string]interface{}{"express": "yes", "max_rows": "10.5", "ratio": "Inf", "limit": "ten"},
			want: map[string]interface{}{"express": "yes", "max_rows": "10.5", "ratio": "Inf", "limit": "ten"},
		},
		{
			name: "union types and untyped enums are not coerced",
			args: map[string]interface{}{"either": "7", "mode": "a"},
			want: map[string]interface{}{"either": "7", "mode": "a"},
		},
		{
			name: "a string property stays a string",
			args: map[string]interface{}{"sql": "true"},
			want: map[string]interface{}{"sql": "true"},
		},
		{
			name: "unknown property passes through",
			args: map[string]interface{}{"extra": "true"},
			want: map[string]interface{}{"extra": "true"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := copyMap(tt.args)
			got, coerced := coerceScalarArgs(tt.args, executeQuerySchema)
			assert.Equal(t, tt.want, got)
			assert.ElementsMatch(t, tt.wantCoerced, coerced)
			assert.Equal(t, before, tt.args, "the input map must not be modified")
		})
	}
}

func TestCoerceScalarArgs_NoSchema(t *testing.T) {
	args := map[string]interface{}{"express": "true"}
	got, coerced := coerceScalarArgs(args, nil)
	assert.Equal(t, args, got)
	assert.Empty(t, coerced)
}

func FuzzCoerceScalarArgs(f *testing.F) {
	for _, s := range []string{"true", "10", "-3", "0.5", "1e3", "NaN", "", " false ", "9223372036854775808"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		args := map[string]interface{}{"express": s, "max_rows": s, "ratio": s, "sql": s}
		got, _ := coerceScalarArgs(args, executeQuerySchema)
		assert.Equal(t, s, got["sql"], "a string property is never changed")
		switch v := got["express"].(type) {
		case bool, string:
		default:
			t.Fatalf("express became %T", v)
		}
		switch v := got["max_rows"].(type) {
		case int64, string:
		default:
			t.Fatalf("max_rows became %T", v)
		}
		switch v := got["ratio"].(type) {
		case float64, string:
		default:
			t.Fatalf("ratio became %T", v)
		}
	})
}

func copyMap(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if inner, ok := v.(map[string]interface{}); ok {
			v = copyMap(inner)
		}
		out[k] = v
	}
	return out
}

// Through Execute: the server receives typed values, and a strict schema
// check (the client validates arguments against the tool's schema) passes.
// Without coercion this call fails with "express: Invalid type. Expected:
// boolean, given: string", as it did in the demo rehearsal.
func TestExecute_CoercesQuotedScalars(t *testing.T) {
	schema := map[string]interface{}{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []interface{}{"database"},
		"properties": map[string]interface{}{
			"database": map[string]interface{}{"type": "string"},
			"express":  map[string]interface{}{"type": "boolean"},
			"max_rows": map[string]interface{}{"type": "integer"},
		},
	}
	ft := newWaitTransportWithSchema(schema, successResult("ok"))
	a := waitAdapter(t, ft)

	callerParams := map[string]interface{}{"database": "data_scientist", "express": "true", "max_rows": "10"}
	res, err := a.Execute(context.Background(), callerParams)
	require.NoError(t, err)
	require.True(t, res.Success)

	wire := ft.lastCallParams()
	assert.Equal(t, true, wire["express"])
	assert.EqualValues(t, 10, wire["max_rows"])
	assert.Equal(t, "data_scientist", wire["database"])
	assert.Equal(t, "true", callerParams["express"], "the model's params map is not modified")
}
