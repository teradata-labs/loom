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
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The exported ExecInTx refuses a context that names no user, like the
// internal helper. It does not run fn as a default user, and it does not
// reach the database: the pool here is nil.
func TestExecInTx_RefusesAContextWithoutAUser(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
	}{
		{name: "no user in the context", ctx: context.Background()},
		{name: "an empty user id", ctx: ContextWithUserID(context.Background(), "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ran := false
			var err error
			require.NotPanics(t, func() {
				err = ExecInTx(tt.ctx, nil, func(context.Context, pgx.Tx) error {
					ran = true
					return nil
				})
			}, "ExecInTx went on to the database without a user")
			require.ErrorIs(t, err, ErrNoUserID, "a context without a user must be refused")
			assert.False(t, ran, "fn must not run without a user")
		})
	}
}
