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

package orchestration

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// The lookup fixture, walked.
//
// testdata/machines/lookup.yaml is a tool state bound to a plain tool: the
// tool returns rows and no signal word. The state routes on its status
// (`route_on: status`), takes typed arguments with a binding, and keeps its
// output in a run variable that the next state reads. loopyaml_test.go proves the file loads
// as its table says; these tests walk it on both routes with a scripted
// ToolExecutor, and resume it from a park on another orchestrator to show
// that the variable is in the checkpoint.

// lookupPattern loads the fixture as a run with the id runID.
func lookupPattern(t *testing.T, runID string) *loomv1.WorkflowPattern {
	t.Helper()
	pattern, err := LoadWorkflowFromYAML(filepath.Join("testdata", "machines", "lookup.yaml"))
	require.NoError(t, err, "lookup fixture must load")
	pattern.WorkflowId = runID
	return pattern
}

// lookupRows is what the fixture's query returns: rows, and no signal word.
const lookupRows = "id,total\n1,9.5\n2,20"

// lookupFound is what the fixture's find-customer answers: the word of its
// route, and the customer and the region as run variables.
const lookupFound = `{"signal": "found", "vars": {"customer_id": "42", "region": "emea"}}`

// lookupTools scripts the fixture's tools. find-customer answers found.
// query-orders does query. review-orders stops on a word its route does not
// name for its first reviews calls, and says "reviewed" after.
func lookupTools(found string, query toolFunc, stops int) *routeTools {
	reviews := 0
	return newRouteTools(map[string]toolFunc{
		"find-customer": says(found),
		"query-orders":  query,
		"review-orders": func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
			reviews++
			if reviews <= stops {
				return &shuttle.Result{Success: true, Data: "the totals need a person\nneeds-person"}, nil
			}
			return &shuttle.Result{Success: true, Data: "the totals are right\nreviewed"}, nil
		},
		"report-failure": says("reported"),
	})
}

// TestLookupFixture_RowsTakeOkAndTheNextStateReadsThem walks the `ok` route.
// The query gets its typed arguments, its rows are kept in the variable
// `orders`, and REVIEW gets them. REVIEW then stops on a word nothing routes,
// and the run parks. A second orchestrator, which holds nothing of the first
// run, resumes the park from its checkpoint: REVIEW runs again and gets the
// rows, so the variable was in the checkpoint.
func TestLookupFixture_RowsTakeOkAndTheNextStateReadsThem(t *testing.T) {
	t.Parallel()
	tools := lookupTools(lookupFound, says(lookupRows), 1)
	_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), lookupPattern(t, "lookup-ok"))

	require.Len(t, tools.calls["query-orders"], 1, "the query ran once")
	assert.Equal(t, map[string]interface{}{
		"sql":    "select id, total from orders where customer_id = ? and region = ?",
		"params": []interface{}{42.0, "emea"},
		"limit":  50.0,
		ParamDir: "", ParamState: "LOOKUP", ParamSignal: "", ParamMessage: "", ParamRun: "lookup-ok",
	}, tools.calls["query-orders"][0], "the query gets its arguments with their types")

	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "REVIEW stops on a word nothing routes, and the run parks")
	ckpt := parked.Checkpoint
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_UNROUTABLE, ckpt.GetSuspendReason(), "the park is an unrouted word")
	assert.Equal(t, []string{"REVIEW"}, ckpt.GetStatePath(), "the run stands at REVIEW")
	assert.Equal(t, lookupRows, ckpt.GetVars()["orders"], "the checkpoint has the variable")
	lookup := resultOf(t, ckpt.GetAllResults(), "LOOKUP")
	assert.Equal(t, okRoute, lookup.GetMetadata()[reservedRouteKey], "rows took the ok route")
	assert.Equal(t, "orders", lookup.GetMetadata()[outputVarKey], "LOOKUP's result names the variable")
	require.Len(t, tools.calls["review-orders"], 1, "REVIEW ran once")
	assert.Equal(t, lookupRows, tools.calls["review-orders"][0]["orders"], "REVIEW reads the variable")
	assert.Equal(t, 42.0, tools.calls["review-orders"][0]["customer"], "REVIEW reads the customer as a number")
	assert.Equal(t, lookupRows, tools.calls["review-orders"][0][ParamMessage], "REVIEW is entered with the whole output")

	// Another orchestrator, as a resume in another process.
	later := lookupTools(lookupFound, func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return nil, errors.New("the query must not run again")
	}, 0)
	result, err := routeOrchestrator(t, later).ResumeWorkflow(context.Background(), lookupPattern(t, "lookup-ok"), ckpt, approve())
	require.NoError(t, err, "the resumed run ends")
	assert.Equal(t, "DONE", result.GetMetadata()["terminal_state"], "the resumed run ends at DONE")
	assert.Empty(t, later.calls["query-orders"], "the query does not run again")
	require.Len(t, later.calls["review-orders"], 1, "REVIEW runs again")
	assert.Equal(t, lookupRows, later.calls["review-orders"][0]["orders"], "REVIEW reads the variable from the checkpoint")
	assert.Equal(t, 42.0, later.calls["review-orders"][0]["customer"], "and the customer")
}

// TestLookupFixture_AFailedQueryTakesError walks the `error` route: the query
// fails, REPORT is entered with the error text, and no variable is written.
func TestLookupFixture_AFailedQueryTakesError(t *testing.T) {
	t.Parallel()
	tools := lookupTools(lookupFound, func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
		return &shuttle.Result{Success: false, Error: &shuttle.Error{Code: "QUERY_FAILED", Message: "the warehouse is down"}}, nil
	}, 0)
	result, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), lookupPattern(t, "lookup-error"))
	require.NoError(t, err, "the run ends")
	assert.Equal(t, "FAILED", result.GetMetadata()["terminal_state"], "the run ends where the error route leads")

	const text = `state "LOOKUP" tool "query-orders" reported failure: the warehouse is down`
	lookup := resultOf(t, result.GetAgentResults(), "LOOKUP")
	assert.Equal(t, errorRoute, lookup.GetMetadata()[reservedRouteKey], "the failure took the error route")
	assert.Equal(t, "true", lookup.GetMetadata()[callFailedKey], "LOOKUP's result marks a failed call")
	assert.Equal(t, text, lookup.GetOutput(), "LOOKUP's output is the error text")
	require.Len(t, tools.calls["report-failure"], 1, "REPORT ran once")
	assert.Equal(t, text, tools.calls["report-failure"][0]["reason"], "REPORT gets the error text")
	assert.Empty(t, tools.calls["review-orders"], "REVIEW did not run")
	assert.NotContains(t, varsOf(t, result.GetMetadata()["vars"]), "orders", "a failed call wrote no variable")
}

// TestLookupFixture_AMissingBindParameterStopsTheQuery: the fixture gives the
// query its two bind parameters as bindings. When the run has no `region`,
// the query is not called, and the state stops with the argument and the
// variable in its error. It takes neither route. A `{region}` in a string
// would have reached the query as that text.
func TestLookupFixture_AMissingBindParameterStopsTheQuery(t *testing.T) {
	t.Parallel()
	tools := lookupTools(`{"signal": "found", "vars": {"customer_id": "42"}}`, says(lookupRows), 0)
	_, err := routeOrchestrator(t, tools).ExecutePattern(context.Background(), lookupPattern(t, "lookup-no-region"))
	var parked *WorkflowSuspended
	require.ErrorAs(t, err, &parked, "the run parks at the query")
	assert.Equal(t, loomv1.SuspendReason_SUSPEND_REASON_ERROR, parked.Checkpoint.GetSuspendReason(), "the park is a step that could not run")
	assert.Equal(t, []string{"LOOKUP"}, parked.Checkpoint.GetStatePath(), "the run stands at LOOKUP")
	assert.Equal(t, `state "LOOKUP" tool "query-orders": argument args.params[1]: the run has no variable "region"`,
		parked.Checkpoint.GetError(), "the error names the argument and the variable")
	assert.Empty(t, tools.calls["query-orders"], "the query is not called")
	assert.Empty(t, tools.calls["review-orders"], "the ok route did not run")
	assert.Empty(t, tools.calls["report-failure"], "the error route did not run")
}
