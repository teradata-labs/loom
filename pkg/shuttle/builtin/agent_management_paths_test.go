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

package builtin

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
	"github.com/teradata-labs/loom/pkg/templates"
)

// weaverFolders are the folders the weaver's file actions work in.
var weaverFolders = []string{"agents", "workflows", "skills"}

// treeOf is every folder, file and link under root: a folder as "<dir>", a
// link as its target, a file as its content.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			out[path] = "<dir>"
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[path] = "<link to " + target + ">"
		default:
			body, err := os.ReadFile(path) // #nosec G304 -- a file this test made
			if err != nil {
				return err
			}
			out[path] = string(body)
		}
		return nil
	}), "list the tree under %s", root)
	return out
}

// A refused call writes nothing: the name of each file the call will write
// is checked before the first write, and before the folder is made.
// apply_template checks workflow_name and each agent name before it writes
// the first agent.
func TestAgentManagementTool_ARefusedCallWritesNothing(t *testing.T) {
	agentConfig := map[string]interface{}{"metadata": map[string]interface{}{"name": "../x", "description": "d"},
		"spec": map[string]interface{}{"system_prompt": "p", "tools": []string{"publish"}}}
	workflowConfig := map[string]interface{}{"metadata": map[string]interface{}{"name": "../x"},
		"spec": map[string]interface{}{"type": "pipeline", "initial_prompt": "x",
			"stages": []interface{}{map[string]interface{}{"agent_id": "agent-one", "prompt_template": "y"}}}}
	skillConfig := map[string]interface{}{
		"metadata": map[string]interface{}{"name": "../x", "description": "d", "domain": "general", "version": "1.0.0"},
		"trigger":  map[string]interface{}{"slash_commands": []string{"/s"}, "keywords": []string{"s"}, "mode": "AUTO", "min_confidence": 0.6},
		"prompt":   map[string]interface{}{"instructions": "body"},
	}
	tests := []struct {
		name string
		// agentOne: the agents folder holds agent-one before the call (a
		// workflow must name an agent that exists).
		agentOne bool
		params   map[string]interface{}
	}{
		{"apply_template with a refused workflow_name", false,
			map[string]interface{}{"action": "apply_template", "name": "research-report", "workflow_name": "../x"}},
		{"apply_template with a refused name for the last agent", false,
			map[string]interface{}{"action": "apply_template", "name": "research-report", "workflow_name": "wf",
				"agent_name_overrides": map[string]interface{}{"2": "../x"}}},
		{"create_agent", false, map[string]interface{}{"action": "create_agent", "config": agentConfig}},
		{"create_workflow", true, map[string]interface{}{"action": "create_workflow", "config": workflowConfig}},
		{"create_skill", false, map[string]interface{}{"action": "create_skill", "config": skillConfig}},
		{"apply_preset", false,
			map[string]interface{}{"action": "apply_preset", "preset": "personal_assistant", "name": "../x", "system_prompt": "p"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("LOOM_DATA_DIR", filepath.Join(root, "data"))
			if tc.agentOne {
				require.NoError(t, os.MkdirAll(config.GetLoomSubDir("agents"), 0o750), "make the agents folder")
				require.NoError(t, os.WriteFile(filepath.Join(config.GetLoomSubDir("agents"), "agent-one.yaml"),
					[]byte("apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: agent-one\nspec:\n  system_prompt: x\n"), 0o600),
					"an agent the workflow names")
			}
			before := treeOf(t, root)

			res, err := NewAgentManagementTool().Execute(session.WithAgentID(context.Background(), "weaver"), tc.params)
			require.NoError(t, err, "the tool answers with a result")
			require.False(t, res.Success, "the call must be refused")
			require.NotNil(t, res.Error, "the refusal has an error")
			assert.Equal(t, "INVALID_PARAMS", res.Error.Code, "the refusal is INVALID_PARAMS: %s", res.Error.Message)
			assert.Equal(t, before, treeOf(t, root), "a refused call makes no file and no folder")
		})
	}
}

// weaverRoot is one root for one case: the weaver's folders under
// root/data, and a folder outside them with a file in it.
type weaverRoot struct {
	root, outside string
	// linksMade: each weaver folder has linked.yaml, a link to the file
	// outside, and dangling.yaml, a link to a file outside that is not
	// there. False where os.Symlink fails (Windows without the privilege).
	linksMade bool
}

// outsideContent is the content of each file outside the weaver's folders.
const outsideContent = "operator original\n"

// newWeaverRoot makes a root for the calling test and points
// LOOM_DATA_DIR at root/data.
func newWeaverRoot(t *testing.T) weaverRoot {
	t.Helper()
	w := weaverRoot{root: t.TempDir(), linksMade: true}
	data := filepath.Join(w.root, "data")
	t.Setenv("LOOM_DATA_DIR", data)
	w.outside = filepath.Join(w.root, "outside")
	require.NoError(t, os.MkdirAll(w.outside, 0o750), "make %s", w.outside)
	victim := filepath.Join(w.outside, "victim.yaml")
	for _, path := range []string{victim, filepath.Join(data, "x.yaml"), filepath.Join(w.root, "x.yaml")} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750), "make the folder of %s", path)
		require.NoError(t, os.WriteFile(path, []byte(outsideContent), 0o600), "write %s", path)
	}
	for _, f := range weaverFolders {
		dir := config.GetLoomSubDir(f)
		require.NoError(t, os.MkdirAll(dir, 0o750), "make %s", dir)
		for link, target := range map[string]string{"linked.yaml": victim, "dangling.yaml": filepath.Join(w.outside, "absent.yaml")} {
			if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
				w.linksMade = false
			}
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(config.GetLoomSubDir("agents"), "agent-one.yaml"),
		[]byte("apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: agent-one\nspec:\n  system_prompt: x\n  tools:\n    builtin: []\n"), 0o600),
		"an agent the workflows name")
	return w
}

// Every weaver file action builds its path from a name, so the name must
// stay inside $LOOM_DATA_DIR/agents, workflows and skills. Each action
// refuses a name that is not one plain file name with INVALID_PARAMS. The
// write actions also refuse a file in a folder that is a link to a file
// outside, or a link that cannot be resolved. On a refusal nothing under
// the root is created, changed or deleted, and no outside file is read
// into the result. Each case has its own root and its own snapshot, so one
// broken guard fails only its own cases.
func TestAgentManagementTool_ANameThatLeavesItsFolderIsRefused(t *testing.T) {
	agentConfig := func(name string) map[string]interface{} {
		return map[string]interface{}{"metadata": map[string]interface{}{"name": name, "description": "d"},
			"spec": map[string]interface{}{"system_prompt": "p", "tools": []string{"publish"}}}
	}
	workflowConfig := func(name string) map[string]interface{} {
		return map[string]interface{}{"metadata": map[string]interface{}{"name": name},
			"spec": map[string]interface{}{"type": "pipeline", "initial_prompt": "x",
				"stages": []interface{}{map[string]interface{}{"agent_id": "agent-one", "prompt_template": "y"}}}}
	}
	skillConfig := func(name string) map[string]interface{} {
		return map[string]interface{}{
			"metadata": map[string]interface{}{"name": name, "description": "d", "domain": "general", "version": "1.0.0"},
			"trigger":  map[string]interface{}{"slash_commands": []string{"/s"}, "keywords": []string{"s"}, "mode": "AUTO", "min_confidence": 0.6},
			"prompt":   map[string]interface{}{"instructions": "body"},
		}
	}
	actions := map[string]func(name string) map[string]interface{}{
		"create_agent":    func(n string) map[string]interface{} { return map[string]interface{}{"config": agentConfig(n)} },
		"create_workflow": func(n string) map[string]interface{} { return map[string]interface{}{"config": workflowConfig(n)} },
		"create_skill":    func(n string) map[string]interface{} { return map[string]interface{}{"config": skillConfig(n)} },
		"update_agent": func(n string) map[string]interface{} {
			return map[string]interface{}{"name": n, "config": agentConfig(n)}
		},
		"update_workflow": func(n string) map[string]interface{} {
			return map[string]interface{}{"name": n, "config": workflowConfig(n)}
		},
		"update_skill": func(n string) map[string]interface{} {
			return map[string]interface{}{"name": n, "config": skillConfig(n)}
		},
		"apply_preset": func(n string) map[string]interface{} {
			return map[string]interface{}{"preset": "personal_assistant", "name": n, "system_prompt": "p"}
		},
		"apply_template": func(n string) map[string]interface{} {
			return map[string]interface{}{"name": "research-report", "workflow_name": n}
		},
	}
	for _, typ := range []string{"agent", "workflow", "skill"} {
		for _, act := range []string{"read", "delete"} {
			typ := typ
			actions[act+"/"+typ] = func(n string) map[string]interface{} { return map[string]interface{}{"type": typ, "name": n} }
		}
	}
	// absolute stands for the absolute path of the file outside, without
	// its suffix. Each case has its own root, so the path is made there.
	const absolute = "absolute"
	names := []string{"../x", "../../x", "a/b", `a\b`, "..", ".", absolute}
	// A write through a link changes or makes the file the link leads to,
	// so the write actions refuse a linked name. read and delete do not
	// (TestAgentManagementTool_ALinkedAgentFileWorksWhereNothingIsWritten).
	linkNames := []string{"linked", "dangling"}
	isLink := func(name string) bool { return name == "linked" || name == "dangling" }

	ctx := session.WithAgentID(context.Background(), "weaver")
	for action, build := range actions {
		actionNames := names
		if !strings.HasPrefix(action, "read/") && !strings.HasPrefix(action, "delete/") {
			actionNames = append(append([]string{}, names...), linkNames...)
		}
		for _, name := range actionNames {
			t.Run(action+"/"+name, func(t *testing.T) {
				w := newWeaverRoot(t)
				if isLink(name) && !w.linksMade {
					t.Skip("symlinks unsupported")
				}
				if name == absolute {
					name = filepath.Join(w.outside, "victim")
				}
				before := treeOf(t, w.root)

				params := build(name)
				params["action"] = strings.Split(action, "/")[0]
				res, err := NewAgentManagementTool().Execute(ctx, params)
				require.NoError(t, err, "the tool answers with a result")
				require.False(t, res.Success, "%s with name %q must be refused", action, name)
				require.NotNil(t, res.Error, "the refusal has an error")
				assert.Equal(t, "INVALID_PARAMS", res.Error.Code, "the refusal is INVALID_PARAMS: %s", res.Error.Message)
				assert.NotContains(t, fmt.Sprintf("%v %s", res.Data, res.Error.Message), strings.TrimSpace(outsideContent), "no outside file is read into the result")
				assert.Equal(t, before, treeOf(t, w.root), "nothing under the root is created, changed or deleted")
			})
		}
	}
}

// The registry loads an agent file that is a link, so the actions that
// write nothing through the link work on it: read, a workflow that names
// the agent, apply_template that reuses it, and delete. delete removes the
// link only; the file it leads to stays, byte for byte.
func TestAgentManagementTool_ALinkedAgentFileWorksWhereNothingIsWritten(t *testing.T) {
	const shared = "apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: shared\nspec:\n  system_prompt: x\n"
	tests := []struct {
		name   string
		params map[string]interface{}
		check  func(t *testing.T, data map[string]interface{}, link string)
	}{
		{"read", map[string]interface{}{"action": "read", "type": "agent", "name": "shared"},
			func(t *testing.T, data map[string]interface{}, _ string) {
				assert.Equal(t, shared, data["content"], "read gives the content of the linked agent")
			}},
		{"create_workflow that names the agent", map[string]interface{}{"action": "create_workflow",
			"config": map[string]interface{}{"metadata": map[string]interface{}{"name": "wf"},
				"spec": map[string]interface{}{"type": "pipeline", "initial_prompt": "x",
					"stages": []interface{}{map[string]interface{}{"agent_id": "shared", "prompt_template": "y"}}}}},
			func(t *testing.T, _ map[string]interface{}, _ string) {
				_, err := os.Stat(filepath.Join(config.GetLoomSubDir("workflows"), "wf.yaml"))
				assert.NoError(t, err, "the workflow that names the linked agent is written")
			}},
		{"apply_template that reuses the agent", map[string]interface{}{"action": "apply_template", "name": "research-report",
			"workflow_name": "wf2", "agent_name_overrides": map[string]interface{}{"0": "shared"}},
			func(t *testing.T, data map[string]interface{}, _ string) {
				assert.Equal(t, []string{"shared"}, data["agents_reused"], "the linked agent is reused, not written")
			}},
		{"delete", map[string]interface{}{"action": "delete", "type": "agent", "name": "shared"},
			func(t *testing.T, _ map[string]interface{}, link string) {
				_, err := os.Lstat(link)
				assert.ErrorIs(t, err, fs.ErrNotExist, "delete removes the link")
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("LOOM_DATA_DIR", filepath.Join(root, "data"))
			agents := config.GetLoomSubDir("agents")
			repo := filepath.Join(root, "repo")
			for _, dir := range []string{agents, repo} {
				require.NoError(t, os.MkdirAll(dir, 0o750), "make %s", dir)
			}
			target := filepath.Join(repo, "shared.yaml")
			require.NoError(t, os.WriteFile(target, []byte(shared), 0o600), "write the file the link leads to")
			link := filepath.Join(agents, "shared.yaml")
			if err := os.Symlink(target, link); err != nil {
				t.Skip("symlinks unsupported")
			}

			res, err := NewAgentManagementTool().Execute(session.WithAgentID(context.Background(), "weaver"), tc.params)
			require.NoError(t, err, "the tool answers with a result")
			require.True(t, res.Success, "%s works on a linked agent file: %+v", tc.name, res.Error)
			data, ok := res.Data.(map[string]interface{})
			require.True(t, ok, "the result has data")
			tc.check(t, data, link)

			body, err := os.ReadFile(target) // #nosec G304 -- a file this test made
			require.NoError(t, err, "the file the link leads to is still there")
			assert.Equal(t, shared, string(body), "the file the link leads to is unchanged")
		})
	}
}

// A workflow field that names an agent with a refused name gets the name
// refusal, INVALID_PARAMS, from each of the reference checks. It does not
// get "non-existent agent" with the advice to create the agent, because
// create_agent refuses the same name. A plain name with no agent file still
// gets that advice.
func TestValidateAgentReferences_ARefusedNameIsInvalidParams(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	fields := []struct {
		field string
		spec  func(agentID string) map[string]interface{}
	}{
		{"agent_ids", func(id string) map[string]interface{} {
			return map[string]interface{}{"agent_ids": []interface{}{id}}
		}},
		{"stage", func(id string) map[string]interface{} {
			return map[string]interface{}{"stages": []interface{}{map[string]interface{}{"agent_id": id}}}
		}},
		{"task", func(id string) map[string]interface{} {
			return map[string]interface{}{"tasks": []interface{}{map[string]interface{}{"agent_id": id}}}
		}},
		{"moderator", func(id string) map[string]interface{} {
			return map[string]interface{}{"moderator_agent_id": id}
		}},
		{"condition", func(id string) map[string]interface{} {
			return map[string]interface{}{"condition_agent_id": id}
		}},
	}
	for _, f := range fields {
		for _, name := range []string{"../x", "a/b", ".."} {
			t.Run(f.field+"/refused/"+name, func(t *testing.T) {
				err := validateAgentReferences(f.spec(name))
				require.NotNil(t, err, "the %s reference %q is refused", f.field, name)
				assert.Equal(t, "INVALID_PARAMS", err.Code, "a refused name is INVALID_PARAMS: %s", err.Message)
				assert.Contains(t, err.Message, errConfigName.Error(), "the message is the name refusal")
				if f.field != "agent_ids" {
					assert.Contains(t, err.Message, f.field, "the message names the field")
				}
				assert.NotContains(t, err.Message, "non-existent", "a refused name is not reported as an agent that is not there")
				assert.NotContains(t, err.Suggestion, "Create agent", "the advice is not to create an agent with a refused name")
			})
		}
		t.Run(f.field+"/absent", func(t *testing.T) {
			err := validateAgentReferences(f.spec("no-such-agent"))
			require.NotNil(t, err, "the %s reference to an agent with no file is an error", f.field)
			if f.field == "agent_ids" {
				assert.Equal(t, "AGENT_NOT_FOUND", err.Code, "agent_ids reports the agent as not found: %s", err.Message)
				return
			}
			assert.Equal(t, "INVALID_AGENT_REFERENCE", err.Code, "a plain name with no file is a reference to an agent that is not there: %s", err.Message)
			assert.Contains(t, err.Suggestion, "Create agent 'no-such-agent' first", "the advice is to create the agent")
		})
	}
}

// A plain name still works, and the folder itself may be a link: the check
// is on the name and on a link inside the folder, not on the folder.
func TestAgentManagementTool_APlainNameWorksInALinkedFolder(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	t.Setenv("LOOM_DATA_DIR", data)
	real := filepath.Join(root, "real-agents")
	require.NoError(t, os.MkdirAll(real, 0o750), "make the real folder")
	require.NoError(t, os.MkdirAll(data, 0o750), "make the data folder")
	if err := os.Symlink(real, config.GetLoomSubDir("agents")); err != nil {
		t.Skip("symlinks unsupported")
	}

	res, err := NewAgentManagementTool().Execute(session.WithAgentID(context.Background(), "weaver"), map[string]interface{}{
		"action": "create_agent",
		"config": map[string]interface{}{"metadata": map[string]interface{}{"name": "plain", "description": "d"},
			"spec": map[string]interface{}{"system_prompt": "p", "tools": []string{"publish"}}},
	})
	require.NoError(t, err, "the tool answers")
	require.True(t, res.Success, "a plain name is created: %+v", res.Error)
	_, err = os.Stat(filepath.Join(real, "plain.yaml"))
	assert.NoError(t, err, "the file is in the folder the link leads to")
}

// windowsDevice reports whether part is a reserved device name on Windows,
// with no extension (CON, PRN, AUX, NUL, COM1-9, LPT1-9, CONIN$, CONOUT$).
func windowsDevice(part string) bool {
	up := strings.ToUpper(part)
	switch up {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(up) == 4 && (strings.HasPrefix(up, "COM") || strings.HasPrefix(up, "LPT")) {
		return up[3] >= '1' && up[3] <= '9'
	}
	return false
}

// windowsIsLocal stands in for filepath.IsLocal on Windows, for one path
// element with no separator (Go 1.26 internal/filepathlite/path_windows.go):
// not empty, not "..", no ":", and not a reserved device name. It lets a
// Unix host run the Windows rule. On a Windows host the same table also runs
// with the real filepath.IsLocal, which checks this stand-in.
func windowsIsLocal(part string) bool {
	return part != "" && part != ".." && !strings.Contains(part, ":") && !windowsDevice(part)
}

// unixIsLocal stands in for filepath.IsLocal on Unix, for one path element
// with no "/": not empty and not "..". On a Unix host the same table also
// runs with the real filepath.IsLocal, which checks this stand-in.
func unixIsLocal(part string) bool {
	return part != "" && part != ".."
}

// The name rule is the same on every OS except for the Windows device names.
// A ":" is allowed, because every workflow-template agent is named
// <template>:<role>; a rule that refuses ":" would refuse apply_template on
// Windows. Each row says what Unix and Windows must do with the name. The
// table runs with a stand-in for each OS rule, so one host pins both, and
// with the real filepath.IsLocal for the OS of the host.
func TestCheckConfigName_TheRuleOnEachOS(t *testing.T) {
	type row struct {
		name          string
		unix, windows bool // true: the name is accepted
	}
	rows := []row{
		{"plain", true, true},
		{"plain.yaml", true, true},
		{"plain.yml", true, true},
		{"with space", true, true},
		{"a..b", true, true},
		{"research-report:researcher", true, true},
		{"a:b:c", true, true},
		{"a:b.yaml", true, true},
		{"C:abs", true, true},

		{"", false, false},
		{".", false, false},
		{"..", false, false},
		{"a/b", false, false},
		{`a\b`, false, false},
		{"../x", false, false},
		{`..\x`, false, false},
		{"/abs", false, false},
		{`C:\abs`, false, false},
		{"a\x00b", false, false},
		{":", false, false},
		{"a:", false, false},
		{":a", false, false},
		{"a::b", false, false},
		{".:a", false, false},
		{"a:.", false, false},
		{"..:a", false, false},
		{"a:..", false, false},

		{"CON", true, false},
		{"nul", true, false},
		{"Aux", true, false},
		{"PRN", true, false},
		{"COM1", true, false},
		{"lpt9", true, false},
		{"CONIN$", true, false},
		{"conout$", true, false},
		{"CON:a", true, false},
		{"a:NUL", true, false},
		{"a:com7:b", true, false},
		{"COM0", true, true},
		{"CONSOLE", true, true},
	}
	for _, tmpl := range templates.ListWorkflowTemplates() {
		for _, spec := range tmpl.Agents {
			rows = append(rows, row{spec.DefaultName, true, true})
		}
	}
	require.Greater(t, len(rows), 50, "the template agent names are in the table")

	hostRule, hostWant := "unix", func(r row) bool { return r.unix }
	if runtime.GOOS == "windows" {
		hostRule, hostWant = "windows", func(r row) bool { return r.windows }
	}
	rules := []struct {
		rule    string
		isLocal func(string) bool
		want    func(row) bool
	}{
		{"unix rule (stand-in)", unixIsLocal, func(r row) bool { return r.unix }},
		{"windows rule (stand-in)", windowsIsLocal, func(r row) bool { return r.windows }},
		{"host rule (filepath.IsLocal, " + hostRule + ")", filepath.IsLocal, hostWant},
	}
	for _, rule := range rules {
		for _, r := range rows {
			t.Run(fmt.Sprintf("%s/%q", rule.rule, r.name), func(t *testing.T) {
				err := checkConfigName(r.name, rule.isLocal)
				if rule.want(r) {
					assert.NoError(t, err, "the name %q is accepted under the %s", r.name, rule.rule)
					return
				}
				require.Error(t, err, "the name %q is refused under the %s", r.name, rule.rule)
				assert.ErrorIs(t, err, errConfigName, "the refusal of %q is the name refusal", r.name)
			})
		}
	}
}

// The refusal says why. A NUL has its own message, not the message of a
// path separator. An absolute name is refused as a name with a separator,
// on Unix and on Windows; there is no other case for it.
func TestCheckConfigName_TheRefusalSaysWhy(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"a\x00b", "has a NUL character"},
		{"\x00", "has a NUL character"},
		{"a/b", "has a path separator"},
		{`a\b`, "has a path separator"},
		{"a/\x00", "has a path separator"},
		{"/abs", "has a path separator"},
		{`C:\abs`, "has a path separator"},
		{`\\server\share\x`, "has a path separator"},
		{"a:", "is not a local file name"},
		{"..:a", "is not a local file name"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%q", tc.name), func(t *testing.T) {
			for rule, isLocal := range map[string]func(string) bool{"unix": unixIsLocal, "windows": windowsIsLocal, "host": filepath.IsLocal} {
				err := checkConfigName(tc.name, isLocal)
				require.ErrorIs(t, err, errConfigName, "the name %q is refused under the %s rule", tc.name, rule)
				assert.Contains(t, err.Error(), tc.want, "the refusal of %q under the %s rule says why", tc.name, rule)
			}
		})
	}
}

// For every name configPath accepts, the file is one file in the folder:
// the folder of the path is the folder, and the file name is the name (with
// .yaml added when the name has no .yaml or .yml suffix) and has no
// separator and no NUL. A refusal is the name refusal with no path. No
// input panics.
func FuzzConfigPath(f *testing.F) {
	for _, seed := range []string{
		"plain", "plain.yaml", "plain.yml", "research-report:researcher", "a:b:c", "with space", "a..b", "...",
		"", ".", "..", "../x", "../../x", "a/b", `a\b`, `..\x`, "/abs", `C:\abs`, `\\server\share\x`, "C:", "C:abs",
		"a\x00b", "\x00", ":", "a:", ":a", "a::b", ".:a", "..:a", "a:..",
		"CON", "nul", "nul.yaml", "COM1", "a:NUL", "CONIN$", "\xff\xfe", "x.", "x ", ".yaml",
	} {
		f.Add(seed)
	}
	// configPath does not look at the file, so the folder need not exist.
	dir := filepath.Join(os.TempDir(), "weaver-fuzz", "agents")
	f.Fuzz(func(t *testing.T, name string) {
		path, err := configPath(dir, name)
		if err != nil {
			require.ErrorIs(t, err, errConfigName, "a refusal of %q is the name refusal", name)
			require.Empty(t, path, "a refusal of %q gives no path", name)
			return
		}
		base := filepath.Base(path)
		require.Equal(t, dir, filepath.Dir(path), "the file of %q is in the folder", name)
		require.NotContains(t, base, "/", "the file name of %q has no separator", name)
		require.NotContains(t, base, `\`, "the file name of %q has no separator", name)
		require.NotContains(t, base, "\x00", "the file name of %q has no NUL", name)
		want := name
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			want += ".yaml"
		}
		require.Equal(t, want, base, "the file name of %q is the name", name)
	})
}

// configPath, with the rule of the host, accepts every workflow-template
// agent name and keeps it as one file in the folder. On the Windows CI lane
// this runs with the Windows rule.
func TestConfigPath_AcceptsEveryTemplateAgentName(t *testing.T) {
	dir := t.TempDir()
	count := 0
	for _, tmpl := range templates.ListWorkflowTemplates() {
		for _, spec := range tmpl.Agents {
			count++
			path, err := configPath(dir, spec.DefaultName)
			require.NoError(t, err, "the template agent name %q is accepted", spec.DefaultName)
			assert.Equal(t, filepath.Join(dir, spec.DefaultName+".yaml"), path, "the file of %q is in the folder", spec.DefaultName)
		}
	}
	assert.Positive(t, count, "the templates have agents")
}

// weaverAgentConfig is a structured agent config with the given name.
func weaverAgentConfig(name string) map[string]interface{} {
	return map[string]interface{}{"metadata": map[string]interface{}{"name": name, "description": "d"},
		"spec": map[string]interface{}{"system_prompt": "p", "tools": []string{"publish"}}}
}

// The name inside a config is the name the registry loads it under, so an
// update refuses a config name that breaks the name rule, although the file
// is named by the name parameter. The stored file stays as it was.
func TestAgentManagementTool_AnUpdateChecksTheNameInsideTheConfig(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	ctx := session.WithAgentID(context.Background(), "weaver")
	tool := NewAgentManagementTool()

	res, err := tool.Execute(ctx, map[string]interface{}{"action": "create_agent", "config": weaverAgentConfig("plain")})
	require.NoError(t, err, "the tool answers")
	require.True(t, res.Success, "the agent is created: %+v", res.Error)
	agentFile := filepath.Join(config.GetLoomSubDir("agents"), "plain.yaml")
	before, err := os.ReadFile(agentFile)
	require.NoError(t, err, "the agent file is there")

	workflow := func(name string) map[string]interface{} {
		return map[string]interface{}{"metadata": map[string]interface{}{"name": name, "description": "d"},
			"spec": map[string]interface{}{"type": "pipeline", "initial_prompt": "go",
				"stages": []interface{}{map[string]interface{}{"agent_id": "plain", "prompt_template": "do"}}}}
	}
	res, err = tool.Execute(ctx, map[string]interface{}{"action": "create_workflow", "config": workflow("flow")})
	require.NoError(t, err, "the tool answers")
	require.True(t, res.Success, "the workflow is created: %+v", res.Error)
	workflowFile := filepath.Join(config.GetLoomSubDir("workflows"), "flow.yaml")
	beforeFlow, err := os.ReadFile(workflowFile)
	require.NoError(t, err, "the workflow file is there")

	for _, tc := range []struct {
		action, name string
		cfg          map[string]interface{}
		file         string
		want         []byte
	}{
		{"update_agent", "plain", weaverAgentConfig("../x"), agentFile, before},
		{"update_agent", "plain", weaverAgentConfig("a/b"), agentFile, before},
		{"update_workflow", "flow", workflow("../x"), workflowFile, beforeFlow},
	} {
		t.Run(tc.action+" "+tc.cfg["metadata"].(map[string]interface{})["name"].(string), func(t *testing.T) {
			res, err := tool.Execute(ctx, map[string]interface{}{"action": tc.action, "name": tc.name, "config": tc.cfg})
			require.NoError(t, err, "the tool answers")
			require.False(t, res.Success, "a config name that breaks the name rule is refused")
			require.NotNil(t, res.Error)
			assert.Equal(t, "INVALID_PARAMS", res.Error.Code)
			assert.Contains(t, res.Error.Message, "metadata.name", "the refusal says which name")
			got, err := os.ReadFile(tc.file)
			require.NoError(t, err)
			assert.Equal(t, string(tc.want), string(got), "the stored file is unchanged")
		})
	}

	// A config name that keeps the rule still updates.
	res, err = tool.Execute(ctx, map[string]interface{}{"action": "update_agent", "name": "plain", "config": weaverAgentConfig("plain")})
	require.NoError(t, err, "the tool answers")
	assert.True(t, res.Success, "a plain config name is updated: %+v", res.Error)
}

// A write goes through a symbolic link that stays inside the folder: only a
// link that leads outside is refused. The file the link leads to takes the
// new content.
func TestAgentManagementTool_AWriteThroughALinkInsideTheFolderWorks(t *testing.T) {
	for _, target := range []string{"real.yaml", filepath.Join("team", "real.yaml")} {
		t.Run(target, func(t *testing.T) {
			t.Setenv("LOOM_DATA_DIR", t.TempDir())
			ctx := session.WithAgentID(context.Background(), "weaver")
			tool := NewAgentManagementTool()
			agents := config.GetLoomSubDir("agents")
			realFile := filepath.Join(agents, target)
			require.NoError(t, os.MkdirAll(filepath.Dir(realFile), 0o750), "make the folder of the real file")
			require.NoError(t, os.WriteFile(realFile, []byte("apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: alias\nspec:\n  system_prompt: old\n"), 0o600))
			if err := os.Symlink(realFile, filepath.Join(agents, "alias.yaml")); err != nil {
				t.Skip("symlinks unsupported")
			}

			cfg := weaverAgentConfig("alias")
			cfg["spec"].(map[string]interface{})["system_prompt"] = "new prompt"
			res, err := tool.Execute(ctx, map[string]interface{}{"action": "update_agent", "name": "alias", "config": cfg})
			require.NoError(t, err, "the tool answers")
			require.True(t, res.Success, "a link that stays inside the folder is written through: %+v", res.Error)
			got, err := os.ReadFile(realFile)
			require.NoError(t, err)
			assert.Contains(t, string(got), "new prompt", "the file the link leads to has the new content")
			info, err := os.Lstat(filepath.Join(agents, "alias.yaml"))
			require.NoError(t, err)
			assert.NotZero(t, info.Mode()&os.ModeSymlink, "the link is still a link")
		})
	}
}

// apply_template refuses a workflow file that is already there before it
// writes any agent, so a refused call leaves the agents folder as it was.
func TestAgentManagementTool_ApplyTemplateRefusesAnExistingWorkflowBeforeItWrites(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	ctx := session.WithAgentID(context.Background(), "weaver")
	tool := NewAgentManagementTool()
	workflows := config.GetLoomSubDir("workflows")
	require.NoError(t, os.MkdirAll(workflows, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(workflows, "wf.yaml"), []byte("kept\n"), 0o600))
	before := treeOf(t, os.Getenv("LOOM_DATA_DIR"))

	res, err := tool.Execute(ctx, map[string]interface{}{"action": "apply_template", "name": "research-report", "workflow_name": "wf"})
	require.NoError(t, err, "the tool answers")
	require.False(t, res.Success, "a workflow file that is there refuses the call")
	require.NotNil(t, res.Error)
	assert.Equal(t, "FILE_EXISTS", res.Error.Code)
	assert.Equal(t, before, treeOf(t, os.Getenv("LOOM_DATA_DIR")), "nothing was written")
}
