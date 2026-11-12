// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package agent

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// taskListRenderBudget bounds the transient-tail task block. 2400 bytes
// (≈600 tokens): room for a few in_progress criteria lines plus a dozen
// pending titles.
const taskListRenderBudget = 2400

const taskListDescription = `Your working checklist for multi-deliverable tasks.

create — at planning time, write one item per deliverable. Put the
deliverable's ACCEPTANCE CRITERIA from the task text into criteria, verbatim
where exactness matters (column semantics, thresholds, formats). Criteria
are write-once: they cannot be edited later, only cancelled with a reason
and re-created — re-read the task text before re-creating.

update — move items: in_progress when you start one, done when its
criteria hold in the built result, cancelled (reason required) when the
task text makes it unnecessary. Keep exactly one item in_progress at a
time. done and cancelled are final. Batch transitions by passing updates
as an array — completing the current item and starting the next is one
call.

For data deliverables fill output_contract — the columns, types, units,
and null semantics the reader of the output will rely on; verify the built
result against it in the final verification item.

The current list is shown to you on every step. The work is complete only
when no item is pending or in_progress.`

// TaskListTool manages the session's checklist (types.TaskList). The list
// lives on the session object, never in Messages, so context relief cannot
// touch it. It is stored with the session row: the tool persists the session
// after each change, and a session store restores the list when it loads the
// session, so a second agent object or a restarted process has the same list.
type TaskListTool struct {
	agent *Agent
}

// NewTaskListTool creates the session-checklist tool.
func NewTaskListTool(a *Agent) *TaskListTool { return &TaskListTool{agent: a} }

// Name returns the tool name.
func (t *TaskListTool) Name() string { return "task_list" }

// Backend returns "" — the tool is backend-independent.
func (t *TaskListTool) Backend() string { return "" }

// Description returns the normative tool description.
func (t *TaskListTool) Description() string { return taskListDescription }

// InputSchema returns the JSON schema for the tool input.
func (t *TaskListTool) InputSchema() *shuttle.JSONSchema {
	return &shuttle.JSONSchema{
		Type: "object",
		Properties: map[string]*shuttle.JSONSchema{
			"action": {Type: "string", Description: "create | update"},
			"items": {
				Type:        "array",
				Description: "(create) one entry per deliverable",
				Items: &shuttle.JSONSchema{
					Type: "object",
					Properties: map[string]*shuttle.JSONSchema{
						"title":           {Type: "string", Description: "the deliverable"},
						"criteria":        {Type: "string", Description: "its acceptance criteria, from the task text"},
						"output_contract": {Type: "string", Description: "for data deliverables: the columns, types, units, and null semantics the reader of this output will rely on"},
					},
					Required: []string{"title"},
				},
			},
			"updates": {
				Type:        "array",
				Description: "(update) transitions applied in order — batch completing the current item and starting the next into one call",
				Items: &shuttle.JSONSchema{
					Type: "object",
					Properties: map[string]*shuttle.JSONSchema{
						"id":      {Type: "integer", Description: "task id"},
						"status":  {Type: "string", Description: "in_progress | done | cancelled"},
						"reason":  {Type: "string", Description: "(cancelled) why the task text makes this unnecessary"},
						"summary": {Type: "string", Description: "(done) completion summary, written for the work that remains: what this delivery established and anything the remaining tasks or the overall delivery will rely on"},
					},
					Required: []string{"id", "status"},
				},
			},
			"id":      {Type: "integer", Description: "(update) task id — single-transition form; prefer updates"},
			"status":  {Type: "string", Description: "(update) in_progress | done | cancelled"},
			"reason":  {Type: "string", Description: "(update, cancelled) why the task text makes this unnecessary"},
			"summary": {Type: "string", Description: "(update, done) completion summary, written for the work that remains: what this delivery established and anything the remaining tasks or the overall delivery will rely on"},
		},
		Required: []string{"action"},
	}
}

func taskListFail(code, msg string) *shuttle.Result {
	return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: code, Message: msg}}
}

// declareIfClosed files a terminal transition with the span fold: the item's
// own in_progress/done turns bracket its transcript span, its title and
// completion summary become the board line. The model is told nothing;
// context work happens at the compile seam (boundary_fold.go).
func (t *TaskListTool) declareIfClosed(sess *Session, sm *SegmentedMemory, id int, status string) {
	if sm == nil || sess.Tasks == nil || (status != "done" && status != "cancelled") {
		return
	}
	it, ok := sess.Tasks.Item(id)
	if !ok {
		return
	}
	line := it.Title
	if status == "cancelled" {
		if it.Reason != "" {
			line += " — " + it.Reason
		}
		sm.DeclareClosedSpan(it.StartTurn, it.EndTurn, line, true)
		return
	}
	if it.Summary != "" {
		line += " — " + it.Summary
	} else if it.Criteria != "" {
		line += " — criteria verified: " + it.Criteria
	}
	sm.DeclareClosedSpan(it.StartTurn, it.EndTurn, line, false)
}

// persist stores the session, and with it the task list, after a change.
// Execute calls it. The list in memory is already changed and the turn's end
// stores the session again, so a failure here is logged and does not fail the
// tool call.
func (t *TaskListTool) persist(ctx context.Context, sess *Session) {
	if err := t.agent.memory.PersistSession(ctx, sess); err != nil {
		zap.L().Error("task_list: the session's task list was not stored",
			zap.String("session_id", sess.ID), zap.Error(err))
	}
}

// Execute serves create and update against the session's checklist.
func (t *TaskListTool) Execute(ctx context.Context, input map[string]interface{}) (*shuttle.Result, error) {
	sessionID := session.SessionIDFromContext(ctx)
	sess, ok := t.agent.memory.GetSession(sessionID)
	if !ok || sess == nil {
		return taskListFail("no_session", "no active session"), nil
	}
	sm, _ := sess.SegmentedMem.(*SegmentedMemory)
	var turn int64
	if sm != nil {
		turn = sm.CurrentTurn()
	}

	action, _ := input["action"].(string)
	switch action {
	case "create":
		raw, _ := input["items"].([]interface{})
		if len(raw) == 0 {
			return taskListFail("invalid_input", "create requires items: [{title, criteria}]"), nil
		}
		items := make([]types.TaskItem, 0, len(raw))
		for _, r := range raw {
			m, _ := r.(map[string]interface{})
			title, _ := m["title"].(string)
			if title == "" {
				// Models routinely send "description" for the item name on
				// their first call; accept it rather than burn a reject.
				title, _ = m["description"].(string)
			}
			criteria, _ := m["criteria"].(string)
			contract, _ := m["output_contract"].(string)
			items = append(items, types.TaskItem{Title: title, Criteria: criteria, Contract: contract})
		}
		if sess.Tasks == nil {
			sess.Tasks = types.NewTaskList()
		}
		ids, err := sess.Tasks.Create(items)
		if err != nil {
			return taskListFail("invalid_input", err.Error()), nil
		}
		t.persist(ctx, sess)
		return &shuttle.Result{Success: true,
			Data: fmt.Sprintf("created %d task(s), ids %v — the list is shown to you on every step", len(ids), ids)}, nil

	case "update":
		if sess.Tasks == nil {
			return taskListFail("no_tasks", "no task list exists — create first"), nil
		}
		// Batch form: updates applied in declared order, each reported on its
		// own line; one failure does not stop the rest.
		if raw, ok := input["updates"].([]interface{}); ok && len(raw) > 0 {
			lines := make([]string, 0, len(raw))
			failed := 0
			for _, r := range raw {
				m, _ := r.(map[string]interface{})
				idF, ok := m["id"].(float64) // JSON numbers arrive as float64
				if !ok {
					lines = append(lines, "FAILED: update missing integer id")
					failed++
					continue
				}
				status, _ := m["status"].(string)
				reason, _ := m["reason"].(string)
				summary, _ := m["summary"].(string)
				if err := sess.Tasks.UpdateWithSummary(int(idF), status, reason, summary, turn); err != nil {
					lines = append(lines, "FAILED #"+fmt.Sprint(int(idF))+": "+err.Error())
					failed++
					continue
				}
				lines = append(lines, fmt.Sprintf("#%d → %s", int(idF), status))
				t.declareIfClosed(sess, sm, int(idF), status)
			}
			if failed < len(raw) {
				t.persist(ctx, sess)
			}
			return &shuttle.Result{Success: failed < len(raw),
				Data: strings.Join(lines, "\n")}, nil
		}
		idF, ok := input["id"].(float64) // JSON numbers arrive as float64
		if !ok {
			return taskListFail("invalid_input", "update requires updates: [{id, status}] or an integer id"), nil
		}
		status, _ := input["status"].(string)
		reason, _ := input["reason"].(string)
		summary, _ := input["summary"].(string)
		if err := sess.Tasks.UpdateWithSummary(int(idF), status, reason, summary, turn); err != nil {
			return taskListFail("invalid_input", err.Error()), nil
		}
		t.declareIfClosed(sess, sm, int(idF), status)
		t.persist(ctx, sess)
		return &shuttle.Result{Success: true, Data: fmt.Sprintf("#%d → %s", int(idF), status)}, nil

	default:
		return taskListFail("invalid_input", "action must be create or update"), nil
	}
}
