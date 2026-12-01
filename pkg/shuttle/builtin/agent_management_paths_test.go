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

// filesOutside is every file under root that is not in one of the weaver's
// folders under data, with its content (a link is read as its target).
func filesOutside(t *testing.T, root, data string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		for _, f := range weaverFolders {
			if path == filepath.Join(data, f) {
				return filepath.SkipDir
			}
		}
		if d.IsDir() {
			return nil
		}
		body, err := os.ReadFile(path) // #nosec G304 -- a file this test made
		if err != nil {
			body = []byte("<unreadable: " + err.Error() + ">")
		}
		out[path] = string(body)
		return nil
	}), "list the files outside the weaver's folders")
	return out
}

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

// Every weaver file action builds its path from a name, so the name must
// stay inside $LOOM_DATA_DIR/agents, workflows and skills. Each action
// refuses a name that is not one plain file name with INVALID_PARAMS, and no
// file outside the folders is created, changed, read into the result or
// deleted. A file in a folder that is a link to a file outside is refused
// too.
func TestAgentManagementTool_ANameThatLeavesItsFolderIsRefused(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	t.Setenv("LOOM_DATA_DIR", data)
	outside := filepath.Join(root, "outside")
	for _, dir := range append([]string{outside}, weaverFolders...) {
		if dir != outside {
			dir = config.GetLoomSubDir(dir)
		}
		require.NoError(t, os.MkdirAll(dir, 0o750), "make %s", dir)
	}
	const original = "operator original\n"
	victim := filepath.Join(outside, "victim.yaml")
	for _, path := range []string{victim, filepath.Join(data, "x.yaml"), filepath.Join(root, "x.yaml")} {
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600), "write %s", path)
	}
	// Without the privilege to make a link (Windows), only the linked cases
	// are skipped, as in the package's other link tests.
	linksMade := true
	for _, f := range weaverFolders {
		if err := os.Symlink(victim, filepath.Join(config.GetLoomSubDir(f), "linked.yaml")); err != nil {
			linksMade = false
			t.Logf("link a %s file to a file outside: %v; the linked cases are skipped", f, err)
			break
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(config.GetLoomSubDir("agents"), "agent-one.yaml"),
		[]byte("apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: agent-one\nspec:\n  system_prompt: x\n  tools:\n    builtin: []\n"), 0o600),
		"an agent the workflows name")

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
	names := []string{"../x", "../../x", "a/b", `a\b`, "..", ".", filepath.Join(outside, "victim"), "linked"}

	tool := NewAgentManagementTool()
	ctx := session.WithAgentID(context.Background(), "weaver")
	before := filesOutside(t, root, data)
	for action, build := range actions {
		for _, name := range names {
			t.Run(action+"/"+name, func(t *testing.T) {
				if name == "linked" && !linksMade {
					t.Skip("symlinks unsupported")
				}
				params := build(name)
				params["action"] = strings.Split(action, "/")[0]
				res, err := tool.Execute(ctx, params)
				require.NoError(t, err, "the tool answers with a result")
				require.False(t, res.Success, "%s with name %q must be refused", action, name)
				require.NotNil(t, res.Error, "the refusal has an error")
				if action != "apply_template" || !strings.Contains(res.Error.Message, "template") {
					assert.Equal(t, "INVALID_PARAMS", res.Error.Code, "the refusal is INVALID_PARAMS: %s", res.Error.Message)
				}
				assert.NotContains(t, fmt.Sprintf("%v %s", res.Data, res.Error.Message), strings.TrimSpace(original), "no outside file is read into the result")
				assert.Equal(t, before, filesOutside(t, root, data), "no file outside the weaver's folders is created, changed or deleted")
			})
		}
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
