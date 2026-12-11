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
	"fmt"
	"strings"
)

// yoloWithheldKey marks a context on which YOLO mode does not apply.
type yoloWithheldKey struct{}

// WithoutYOLO marks ctx so that a PermissionChecker in YOLO mode still applies
// its rules to the call: disabled_tools, allowed_tools and require_approval,
// as with YOLO off. A host sets it on a call that neither the operator nor a
// model of the operator's agent made. The state-machine engine sets it on
// each tool-state call of a workflow that is not the operator's own
// (orchestration.PatternPolicy.Operator is false, the default).
func WithoutYOLO(ctx context.Context) context.Context {
	return context.WithValue(ctx, yoloWithheldKey{}, true)
}

// yoloWithheld reports whether ctx carries WithoutYOLO.
func yoloWithheld(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	withheld, _ := ctx.Value(yoloWithheldKey{}).(bool)
	return withheld
}

// PermissionChecker checks if a tool can be executed based on configuration.
// Entries in the allow/deny lists match a tool name either exactly or, when the
// entry ends with "*", by prefix. This lets a whole MCP server's tools be
// trusted with a single pattern (e.g. "opendata:*" matches "opendata:query"),
// rather than enumerating every tool name. A bare "*" matches everything.
type PermissionChecker struct {
	requireApproval bool
	yolo            bool
	allowedExact    map[string]bool // tool names always allowed (exact)
	allowedPrefix   []string        // allowed prefixes from "<prefix>*" entries
	disabledExact   map[string]bool // tool names never allowed (exact)
	disabledPrefix  []string        // disabled prefixes from "<prefix>*" entries
	defaultAction   string          // "allow" or "deny" - default action on timeout/no response
	timeoutSeconds  int             // How long to wait for user response
}

// splitPatterns separates a tool-pattern list into exact-match names and
// prefix patterns (from trailing-"*" entries; a bare "*" yields an empty prefix
// that matches everything).
func splitPatterns(list []string) (exact map[string]bool, prefixes []string) {
	exact = make(map[string]bool)
	for _, t := range list {
		if pfx, ok := strings.CutSuffix(t, "*"); ok {
			prefixes = append(prefixes, pfx)
		} else {
			exact[t] = true
		}
	}
	return exact, prefixes
}

// matchPattern reports whether name matches any exact name or prefix pattern.
func matchPattern(name string, exact map[string]bool, prefixes []string) bool {
	if exact[name] {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// PermissionConfig holds permission configuration.
type PermissionConfig struct {
	RequireApproval bool
	YOLO            bool
	AllowedTools    []string
	DisabledTools   []string
	DefaultAction   string // "allow" or "deny"
	TimeoutSeconds  int
}

// NewPermissionChecker creates a new permission checker.
func NewPermissionChecker(config PermissionConfig) *PermissionChecker {
	// Split into exact-match sets and prefix patterns (for "<prefix>*" entries).
	allowedExact, allowedPrefix := splitPatterns(config.AllowedTools)
	disabledExact, disabledPrefix := splitPatterns(config.DisabledTools)

	// Set defaults
	if config.DefaultAction == "" {
		config.DefaultAction = "deny"
	}
	if config.TimeoutSeconds == 0 {
		config.TimeoutSeconds = 300
	}

	return &PermissionChecker{
		requireApproval: config.RequireApproval,
		yolo:            config.YOLO,
		allowedExact:    allowedExact,
		allowedPrefix:   allowedPrefix,
		disabledExact:   disabledExact,
		disabledPrefix:  disabledPrefix,
		defaultAction:   config.DefaultAction,
		timeoutSeconds:  config.TimeoutSeconds,
	}
}

// Advertisable reports whether a tool should be offered to the LLM at all.
//
// A tool the checker would unconditionally refuse — one that is hard-disabled,
// or one that requires approval while no approval mechanism is wired up — is
// hidden from the model. Otherwise the model only discovers it can't use the
// tool by calling it and eating a denial: that wastes a turn and records an
// intentional policy decision as a tool failure in the analytics. Hiding such
// tools costs no capability (they could never have run) and keeps the model's
// tool surface honest.
//
// This mirrors CheckPermission's decision tree but never blocks and has no side
// effects, so it is safe to call once per tool per turn. It is the single place
// to revisit when an interactive approval callback is implemented (at which
// point approval-required tools become advertisable again).
func (pc *PermissionChecker) Advertisable(toolName string) bool {
	// No checker, or YOLO mode: everything is offered.
	if pc == nil || pc.yolo {
		return true
	}
	// Hard-disabled tools (blacklist) are never offered — they can never run.
	if matchPattern(toolName, pc.disabledExact, pc.disabledPrefix) {
		return false
	}
	// Explicitly allow-listed tools are always offered.
	if matchPattern(toolName, pc.allowedExact, pc.allowedPrefix) {
		return true
	}
	// Not allow-listed: offered only when approval isn't required. When approval
	// IS required there is no callback mechanism yet, so a non-allow-listed tool
	// would always be denied unless the default action is "allow"; advertising it
	// otherwise only produces denial noise.
	if !pc.requireApproval {
		return true
	}
	return pc.defaultAction == "allow"
}

// CheckPermission checks if a tool can be executed.
// Returns nil if allowed, error if denied.
func (pc *PermissionChecker) CheckPermission(ctx context.Context, toolName string, params map[string]interface{}) error {
	return pc.checkPermissionNames(ctx, toolName, "", params)
}

// checkPermissionNames applies permissions to the requested tool name and its
// canonical registry name. A disabled match on either name wins over an allow
// match, so an alias cannot bypass an operator deny.
func (pc *PermissionChecker) checkPermissionNames(ctx context.Context, toolName, canonicalToolName string, params map[string]interface{}) error {
	// YOLO mode bypasses all checks, except on a call whose host withheld it
	// (WithoutYOLO).
	if pc.yolo && !yoloWithheld(ctx) {
		return nil
	}

	// Check if tool is disabled (blacklist takes precedence)
	if pc.matchesAny(toolName, canonicalToolName, pc.disabledExact, pc.disabledPrefix) {
		return fmt.Errorf("tool '%s' is disabled by configuration (tools.permissions.disabled_tools)", toolName)
	}

	// Check if tool is in allowed list (whitelist)
	if pc.matchesAny(toolName, canonicalToolName, pc.allowedExact, pc.allowedPrefix) {
		return nil // Always allow whitelisted tools
	}

	// If require_approval is false, allow by default
	if !pc.requireApproval {
		return nil
	}

	// require_approval is true and tool is not in allowed list
	// TODO: Implement actual permission request mechanism (tracked as tech debt)
	// For now, use default action
	if pc.defaultAction == "allow" {
		return nil
	}

	// Default action is "deny" - tool requires approval but callback mechanism not implemented
	return fmt.Errorf("tool '%s' requires user approval (tools.permissions.require_approval=true) but permission request mechanism is not yet implemented. To bypass: set tools.permissions.yolo=true or add '%s' to tools.permissions.allowed_tools", toolName, toolName)
}

func (pc *PermissionChecker) matchesAny(toolName, canonicalToolName string, exact map[string]bool, prefixes []string) bool {
	return matchPattern(toolName, exact, prefixes) || (canonicalToolName != "" && canonicalToolName != toolName && matchPattern(canonicalToolName, exact, prefixes))
}

// mayRequireApproval reports whether the checker is configured for human
// approval (require_approval without yolo). Nil-safe.
func (pc *PermissionChecker) mayRequireApproval() bool {
	return pc != nil && !pc.yolo && pc.requireApproval
}

// IsYOLOMode returns true if YOLO mode is enabled in the configuration. It
// does not know the call: a tool that decides a check of its own on YOLO mode
// uses YOLOFor, so that a host that withheld YOLO (WithoutYOLO) is obeyed.
func (pc *PermissionChecker) IsYOLOMode() bool {
	return pc.yolo
}

// YOLOFor reports whether YOLO mode applies to the call ctx belongs to: it is
// enabled and the host did not withhold it (WithoutYOLO). A tool that skips a
// check of its own in YOLO mode calls it, as manage_skills does for the
// approval of a high-risk skill. A nil checker has no YOLO mode.
func (pc *PermissionChecker) YOLOFor(ctx context.Context) bool {
	return pc != nil && pc.yolo && !yoloWithheld(ctx)
}

// IsToolAllowed returns true if a tool is explicitly allowed (whitelist),
// matching exact names and "<prefix>*" patterns.
func (pc *PermissionChecker) IsToolAllowed(toolName string) bool {
	return matchPattern(toolName, pc.allowedExact, pc.allowedPrefix)
}

// IsToolDisabled returns true if a tool is explicitly disabled (blacklist),
// matching exact names and "<prefix>*" patterns.
func (pc *PermissionChecker) IsToolDisabled(toolName string) bool {
	return matchPattern(toolName, pc.disabledExact, pc.disabledPrefix)
}

// RequiresApproval returns true if user approval is required for tools.
func (pc *PermissionChecker) RequiresApproval() bool {
	return pc.requireApproval
}
