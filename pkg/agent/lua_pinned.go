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

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/luasandbox"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// PinnedScripts is the host-enforced fixed-script mode (W6.4.1). When a profile
// promises that a reviewed script runs, the host pins the exact source each named
// script must have; a changed source, an unpinned name, or inline source (unless
// InlineAllowed) is refused before the engine starts. A nil *PinnedScripts on
// RunLuaToolOptions keeps the generic behavior, so defaults stay compatible.
type PinnedScripts struct {
	// InlineAllowed permits `script` (inline source) alongside the pins. The
	// pilot sets it false so only reviewed scripts run.
	InlineAllowed bool
	// Hashes maps a script name to the lowercase hex SHA-256 of its exact
	// reviewed source.
	Hashes map[string]string
}

var pinnedHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate refuses a malformed pin: an empty name or a hash that is not a
// 64-character lowercase hex SHA-256.
func (p *PinnedScripts) Validate() error {
	if p == nil {
		return nil
	}
	for name, h := range p.Hashes {
		if name == "" {
			return fmt.Errorf("lua pinned scripts: empty script name")
		}
		if !pinnedHashRe.MatchString(h) {
			return fmt.Errorf("lua pinned scripts: %q has a malformed sha256 %q", name, h)
		}
	}
	return nil
}

// SourceHash returns the lowercase hex SHA-256 of a script source, the value a
// pin records.
func SourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// refuseInlineIfPinned refuses inline source when pins are active and inline is
// not allowed. It returns nil when the run may proceed.
func (t *RunLuaTool) refuseInlineIfPinned(span *observability.Span, start time.Time) *shuttle.Result {
	p := t.opts.Pinned
	if p == nil || p.InlineAllowed {
		return nil
	}
	return luaFailure(span, start, ResolvedScript{Name: "inline"}, LuaCodePolicyDenied,
		"this profile promises a reviewed script; inline source is refused",
		"run the pinned script by name", false)
}

// checkPinned enforces the pins on a resolved script: when pins are active, the
// script must be pinned by name and its source must hash to the pinned value.
// Inline source reaching here was explicitly allowed and carries no pin. A
// malformed pin set fails closed. It returns nil when the run may proceed.
func (t *RunLuaTool) checkPinned(span *observability.Span, start time.Time, script ResolvedScript) *shuttle.Result {
	p := t.opts.Pinned
	if p == nil {
		return nil
	}
	if err := p.Validate(); err != nil {
		zap.L().Warn("run_lua: pinned scripts misconfigured; refusing the run", zap.Error(err))
		return luaFailure(span, start, script, LuaCodePolicyDenied, "the pinned-script configuration is invalid", "", false)
	}
	if script.Trust == luasandbox.TrustInline {
		span.SetAttribute("lua.pinned", "inline_allowed")
		return nil
	}
	want, ok := p.Hashes[script.Name]
	if !ok {
		span.SetAttribute("lua.pinned", "not_pinned")
		return luaFailure(span, start, script, LuaCodePolicyDenied,
			fmt.Sprintf("script %q is not a pinned reviewed script", script.Name), "", false)
	}
	if got := SourceHash(script.Source); got != want {
		span.SetAttribute("lua.pinned", "source_changed")
		zap.L().Warn("run_lua: pinned script source differs from the reviewed version",
			zap.String("script", script.Name), zap.String("want", want[:12]), zap.String("got", got[:12]))
		return luaFailure(span, start, script, LuaCodePolicyDenied,
			fmt.Sprintf("the deployed source of %q differs from the reviewed version", script.Name),
			"redeploy the reviewed script or update the pin through review", false)
	}
	span.SetAttribute("lua.pinned", "verified")
	return nil
}
