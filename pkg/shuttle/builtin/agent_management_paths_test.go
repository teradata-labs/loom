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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/config"
	"github.com/teradata-labs/loom/pkg/session"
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

// The reviewer's F43: every weaver file action joined its name into a path
// with no check, so a remote caller of looms serve could write, read or
// delete a .yaml file outside $LOOM_DATA_DIR/agents, workflows and skills
// (update_workflow "../../work/mine" replaced an operator's workflow, which
// looms workflow run then trusted). Each action now refuses a name that is
// not one plain file name with INVALID_PARAMS, and no file outside the
// folders is created, changed, read into the result or deleted. A file in a
// folder that is a link to a file outside is refused too.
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
	for _, f := range weaverFolders {
		require.NoError(t, os.Symlink(victim, filepath.Join(config.GetLoomSubDir(f), "linked.yaml")), "link a %s file to a file outside", f)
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
	require.NoError(t, os.Symlink(real, config.GetLoomSubDir("agents")), "link the agents folder")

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
