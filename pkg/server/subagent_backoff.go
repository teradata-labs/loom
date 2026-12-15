// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"errors"
	"time"

	"github.com/teradata-labs/loom/pkg/agent"
)

// subAgentBackoffPolicy sets how long a workflow sub-agent waits after a failed
// batch before it looks at its queue again. Zero fields take the defaults.
type subAgentBackoffPolicy struct {
	initial time.Duration // wait after the first failure; doubles per failure
	max     time.Duration // cap for the doubling
	parked  time.Duration // minimum wait while a parked turn owns the session
}

const (
	defaultSubAgentBackoffInitial = 5 * time.Second
	defaultSubAgentBackoffMax     = time.Minute
	// A parked session refuses every batch until a human decides, which
	// usually takes far longer than an LLM outage.
	defaultSubAgentBackoffParked = 30 * time.Second
)

// after returns the wait after the given number of consecutive failures
// (1 for the first). With the defaults a message's three attempts span about
// 15 seconds (5s, then 10s) instead of the next monitor tick.
func (p subAgentBackoffPolicy) after(failures int, err error) time.Duration {
	initial, maxWait, parked := p.initial, p.max, p.parked
	if initial <= 0 {
		initial = defaultSubAgentBackoffInitial
	}
	if maxWait <= 0 {
		maxWait = defaultSubAgentBackoffMax
	}
	if parked <= 0 {
		parked = defaultSubAgentBackoffParked
	}

	wait := initial
	for i := 1; i < failures && wait < maxWait; i++ {
		wait *= 2
	}
	wait = min(wait, maxWait)

	var sessionParked *agent.SessionParkedError
	if errors.As(err, &sessionParked) {
		wait = max(wait, parked)
	}
	return wait
}
