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

package shuttle

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// WithoutYOLO makes a checker in YOLO mode apply its rules to the call, as
// with YOLO off. Without it, YOLO mode allows every call, as before.
func TestPermissionChecker_WithoutYOLOAppliesTheRules(t *testing.T) {
	t.Parallel()
	pc := NewPermissionChecker(PermissionConfig{
		YOLO:            true,
		RequireApproval: true,
		AllowedTools:    []string{"listed"},
		DisabledTools:   []string{"disabled"},
	})
	withheld := WithoutYOLO(context.Background())
	tests := []struct {
		name    string
		ctx     context.Context
		tool    string
		allowed bool
	}{
		{name: "YOLO allows a disabled tool", ctx: context.Background(), tool: "disabled", allowed: true},
		{name: "YOLO allows a tool that needs approval", ctx: context.Background(), tool: "other", allowed: true},
		{name: "withheld, a disabled tool is refused", ctx: withheld, tool: "disabled"},
		{name: "withheld, a tool that needs approval is refused", ctx: withheld, tool: "other"},
		{name: "withheld, an allowed tool runs", ctx: withheld, tool: "listed", allowed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := pc.CheckPermission(tc.ctx, tc.tool, nil)
			if tc.allowed {
				assert.NoError(t, err, "the call must be allowed")
				return
			}
			assert.Error(t, err, "the call must be refused")
		})
	}
}

// YOLOFor says YOLO mode applies to a call only when it is on and the host
// did not withhold it.
func TestPermissionChecker_YOLOForObeysWithoutYOLO(t *testing.T) {
	t.Parallel()
	on := NewPermissionChecker(PermissionConfig{YOLO: true})
	off := NewPermissionChecker(PermissionConfig{})
	var none *PermissionChecker
	withheld := WithoutYOLO(context.Background())
	assert.True(t, on.YOLOFor(context.Background()), "YOLO on, not withheld")
	assert.False(t, on.YOLOFor(withheld), "YOLO on, withheld by the host")
	assert.False(t, off.YOLOFor(context.Background()), "YOLO off")
	assert.False(t, none.YOLOFor(context.Background()), "a nil checker has no YOLO mode")
}
