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

package server

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"

	"github.com/teradata-labs/loom/pkg/memory"
)

// Only a store's not-found errors map to NOT_FOUND; another store error is
// not one because its text happens to say "not found".
func TestIsNotFound(t *testing.T) {
	assert.True(t, isNotFound(fmt.Errorf("forget memory m1: %w", memory.ErrNotFound)))
	assert.True(t, isNotFound(fmt.Errorf("scan: %w", sql.ErrNoRows)))
	assert.True(t, isNotFound(fmt.Errorf("scan: %w", pgx.ErrNoRows)))

	assert.False(t, isNotFound(errors.New(`pq: relation "graph_memories" not found`)))
	assert.False(t, isNotFound(errors.New("failed to load extension: module not found")))
}
