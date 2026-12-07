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

// insideContent is the content of inside.yaml, a file in each weaver folder
// that a planted link can lead to.
const insideContent = "inside original\n"

// weaverWorkflowConfig is a structured workflow config with the given name.
// It names agent-one, which newWeaverRoot makes.
func weaverWorkflowConfig(name string) map[string]interface{} {
	return map[string]interface{}{"metadata": map[string]interface{}{"name": name},
		"spec": map[string]interface{}{"type": "pipeline", "initial_prompt": "x",
			"stages": []interface{}{map[string]interface{}{"agent_id": "agent-one", "prompt_template": "y"}}}}
}

// weaverSkillConfig is a structured skill config with the given name.
func weaverSkillConfig(name string) map[string]interface{} {
	return map[string]interface{}{
		"metadata": map[string]interface{}{"name": name, "description": "d", "domain": "general", "version": "1.0.0"},
		"trigger":  map[string]interface{}{"slash_commands": []string{"/s"}, "keywords": []string{"s"}, "mode": "AUTO", "min_confidence": 0.6},
		"prompt":   map[string]interface{}{"instructions": "body"},
	}
}

// weaverWrite is one write action on the file target.yaml of one folder.
type weaverWrite struct {
	action string
	folder string
	// update: the action changes a file that is there, so the file is
	// made before the call.
	update bool
	params map[string]interface{}
}

// weaverWrites is every write action of agent_management, each on the file
// target.yaml of its folder.
func weaverWrites() []weaverWrite {
	return []weaverWrite{
		{"create_agent", "agents", false, map[string]interface{}{"config": weaverAgentConfig("target")}},
		{"update_agent", "agents", true, map[string]interface{}{"name": "target", "config": weaverAgentConfig("target")}},
		{"apply_preset", "agents", false, map[string]interface{}{"preset": "personal_assistant", "name": "target", "system_prompt": "p"}},
		{"create_workflow", "workflows", false, map[string]interface{}{"config": weaverWorkflowConfig("target")}},
		{"update_workflow", "workflows", true, map[string]interface{}{"name": "target", "config": weaverWorkflowConfig("target")}},
		{"apply_template", "workflows", false, map[string]interface{}{"name": "research-report", "workflow_name": "target"}},
		{"create_skill", "skills", false, map[string]interface{}{"config": weaverSkillConfig("target")}},
		{"update_skill", "skills", true, map[string]interface{}{"name": "target", "config": weaverSkillConfig("target")}},
	}
}

// outsideTree is every folder, file and link under the root of w that is not
// one of the weaver's folders or in one of them.
func outsideTree(t *testing.T, w weaverRoot) map[string]string {
	t.Helper()
	out := treeOf(t, w.root)
	for path := range out {
		for _, f := range weaverFolders {
			dir := config.GetLoomSubDir(f)
			if path == dir || strings.HasPrefix(path, dir+string(filepath.Separator)) {
				delete(out, path)
			}
		}
	}
	return out
}

// execWeaver runs one agent_management call as the weaver.
func execWeaver(t *testing.T, tool *AgentManagementTool, action string, params map[string]interface{}) (success bool, code, message string) {
	t.Helper()
	call := map[string]interface{}{"action": action}
	for k, v := range params {
		call[k] = v
	}
	res, err := tool.Execute(session.WithAgentID(context.Background(), "weaver"), call)
	require.NoError(t, err, "the tool answers with a result")
	require.NotNil(t, res, "the tool answers with a result")
	if res.Error != nil {
		return res.Success, res.Error.Code, res.Error.Message
	}
	return res.Success, "", ""
}

// A write action checks the name and the file, and then writes. A local
// process that can write to the folder can put a symbolic link at the path
// after the checks. The write must not follow such a link out of the
// folder. (A hard link is a limit the write does not cover; see
// configFile.writeOn.)
//
// Each case passes every check with no link at the path. The link is put
// there by beforeWrite, immediately before the write. A link that leaves the
// folder makes the write fail with WRITE_ERROR, and nothing outside the
// weaver's folders is made or changed. A relative link that stays in the
// folder is followed, so the write changes a file in the folder. An absolute
// link is refused also when it leads into the folder, because the write does
// not follow an absolute link.
func TestAgentManagementTool_ALinkPutAtThePathAfterTheChecksDoesNotMoveTheWriteOutside(t *testing.T) {
	links := []struct {
		name string
		// target is what the link leads to, for a link in dir.
		target func(w weaverRoot, dir string) string
		// inside: the write goes to inside.yaml in the folder.
		inside bool
	}{
		{"a link to a file outside", func(w weaverRoot, _ string) string { return filepath.Join(w.outside, "victim.yaml") }, false},
		{"a relative link to a file outside", func(weaverRoot, string) string { return filepath.Join("..", "..", "outside", "victim.yaml") }, false},
		{"a link to a file outside that is not there", func(w weaverRoot, _ string) string { return filepath.Join(w.outside, "absent.yaml") }, false},
		{"a relative link to a file outside that is not there", func(weaverRoot, string) string { return filepath.Join("..", "..", "outside", "absent.yaml") }, false},
		{"a link to a folder outside", func(w weaverRoot, _ string) string { return w.outside }, false},
		{"an absolute link to a file in the folder", func(_ weaverRoot, dir string) string { return filepath.Join(dir, "inside.yaml") }, false},
		{"a relative link to a file in the folder", func(weaverRoot, string) string { return "inside.yaml" }, true},
	}
	for _, wr := range weaverWrites() {
		for _, link := range links {
			t.Run(wr.action+"/"+link.name, func(t *testing.T) {
				w := newWeaverRoot(t)
				if !w.linksMade {
					t.Skip("symlinks unsupported")
				}
				dir := config.GetLoomSubDir(wr.folder)
				path := filepath.Join(dir, "target.yaml")
				inside := filepath.Join(dir, "inside.yaml")
				require.NoError(t, os.WriteFile(inside, []byte(insideContent), 0o600), "a file in the folder")
				if wr.update {
					require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600), "the file the update changes")
				}
				target := link.target(w, dir)
				before := outsideTree(t, w)

				tool := NewAgentManagementTool()
				planted := 0
				tool.beforeWrite = func(p string) {
					if p != path {
						return
					}
					planted++
					if wr.update {
						require.NoError(t, os.Remove(path), "take the checked file away")
					}
					require.NoError(t, os.Symlink(target, path), "put a link at the checked path")
				}
				success, code, message := execWeaver(t, tool, wr.action, wr.params)

				require.Equal(t, 1, planted, "the link is put at the path once, after the checks")
				assert.Equal(t, before, outsideTree(t, w), "nothing outside the weaver's folders is made or changed")
				info, err := os.Lstat(path)
				require.NoError(t, err, "the link is still at the path")
				assert.NotZero(t, info.Mode()&os.ModeSymlink, "the write does not replace the link")
				body, err := os.ReadFile(inside) // #nosec G304 -- a file this test made
				require.NoError(t, err, "the file in the folder is still there")
				if link.inside {
					assert.True(t, success, "a relative link that stays in the folder is followed: %s %s", code, message)
					assert.NotEqual(t, insideContent, string(body), "the file in the folder takes the new content")
					return
				}
				assert.False(t, success, "the write through the link is refused")
				assert.Equal(t, "WRITE_ERROR", code, "the refusal is a write error: %s", message)
				assert.Equal(t, insideContent, string(body), "the file in the folder is unchanged")
			})
		}
	}
}

// A link that is in the folder before the call is handled as before: an
// update goes through a link that leads to a file in the folder, by an
// absolute or a relative target, also in a subfolder. The file the link
// leads to takes the new content and the link stays a link.
func TestAgentManagementTool_AnUpdateThroughALinkInTheFolderWorksForEachTarget(t *testing.T) {
	targets := []struct {
		name string
		// link is the target of the link, for the real file real in dir.
		real string
		link func(dir, real string) string
	}{
		{"an absolute target", "real.yaml", func(dir, real string) string { return filepath.Join(dir, real) }},
		{"a relative target", "real.yaml", func(_, real string) string { return real }},
		{"an absolute target in a subfolder", filepath.Join("team", "real.yaml"), func(dir, real string) string { return filepath.Join(dir, real) }},
		{"a relative target in a subfolder", filepath.Join("team", "real.yaml"), func(_, real string) string { return real }},
		{"a link to a link", "real.yaml", func(string, string) string { return "second.yaml" }},
	}
	for _, wr := range weaverWrites() {
		if !wr.update {
			continue
		}
		for _, target := range targets {
			t.Run(wr.action+"/"+target.name, func(t *testing.T) {
				w := newWeaverRoot(t)
				if !w.linksMade {
					t.Skip("symlinks unsupported")
				}
				dir := config.GetLoomSubDir(wr.folder)
				realFile := filepath.Join(dir, target.real)
				require.NoError(t, os.MkdirAll(filepath.Dir(realFile), 0o750), "make the folder of the real file")
				require.NoError(t, os.WriteFile(realFile, []byte("old\n"), 0o600), "the file the link leads to")
				require.NoError(t, os.Symlink(realFile, filepath.Join(dir, "second.yaml")), "a second link to the real file")
				link := filepath.Join(dir, "target.yaml")
				require.NoError(t, os.Symlink(target.link(dir, target.real), link), "the link the update names")
				before := outsideTree(t, w)

				success, code, message := execWeaver(t, NewAgentManagementTool(), wr.action, wr.params)
				require.True(t, success, "a link that stays in the folder is written through: %s %s", code, message)
				body, err := os.ReadFile(realFile) // #nosec G304 -- a file this test made
				require.NoError(t, err, "the file the link leads to is there")
				assert.NotEqual(t, "old\n", string(body), "the file the link leads to takes the new content")
				info, err := os.Lstat(link)
				require.NoError(t, err, "the link is there")
				assert.NotZero(t, info.Mode()&os.ModeSymlink, "the link is still a link")
				assert.Equal(t, before, outsideTree(t, w), "nothing outside the weaver's folders is made or changed")
			})
		}
	}
}

// A link in the folder that cannot be resolved is refused before the write,
// also when it leads to a name in the folder: a write through it would make
// a file the caller did not name. Nothing is made.
func TestAgentManagementTool_ALinkInTheFolderToAFileThatIsNotThereIsRefused(t *testing.T) {
	for _, wr := range weaverWrites() {
		t.Run(wr.action, func(t *testing.T) {
			w := newWeaverRoot(t)
			if !w.linksMade {
				t.Skip("symlinks unsupported")
			}
			dir := config.GetLoomSubDir(wr.folder)
			require.NoError(t, os.Symlink("absent.yaml", filepath.Join(dir, "target.yaml")), "a link to a name in the folder with no file")
			before := treeOf(t, w.root)

			success, code, message := execWeaver(t, NewAgentManagementTool(), wr.action, wr.params)
			assert.False(t, success, "a link that cannot be resolved is refused")
			assert.Equal(t, "INVALID_PARAMS", code, "the refusal is INVALID_PARAMS: %s", message)
			assert.Equal(t, before, treeOf(t, w.root), "nothing under the root is made or changed")
		})
	}
}

// A write makes its folder when the folder is not there, and writes one
// file in it: a plain name, a name with a suffix, and a workflow-template
// name with ":". On Unix the folder is 0750 and the file is 0600.
func TestAgentManagementTool_AWriteMakesTheFolderAndOneFileInIt(t *testing.T) {
	const agentOne = "apiVersion: loom/v1\nkind: Agent\nmetadata:\n  name: agent-one\nspec:\n  system_prompt: x\n  tools:\n    builtin: []\n"
	tests := []struct {
		name   string
		action string
		params map[string]interface{}
		// agentOne: the agents folder holds agent-one before the call (a
		// workflow must name an agent that exists).
		agentOne bool
		// files are the files the call makes, as <folder>/<file>.
		files []string
	}{
		{"create_agent with a plain name", "create_agent", map[string]interface{}{"config": weaverAgentConfig("plain")}, false,
			[]string{"agents/plain.yaml"}},
		{"apply_preset with a plain name", "apply_preset", map[string]interface{}{"preset": "personal_assistant", "name": "plain", "system_prompt": "p"}, false,
			[]string{"agents/plain.yaml"}},
		{"apply_preset with a .yml name", "apply_preset", map[string]interface{}{"preset": "personal_assistant", "name": "plain.yml", "system_prompt": "p"}, false,
			[]string{"agents/plain.yml"}},
		{"apply_preset with a template name", "apply_preset",
			map[string]interface{}{"preset": "personal_assistant", "name": "research-report:researcher", "system_prompt": "p"}, false,
			[]string{"agents/research-report:researcher.yaml"}},
		{"create_workflow with a plain name", "create_workflow", map[string]interface{}{"config": weaverWorkflowConfig("plain")}, true,
			[]string{"workflows/plain.yaml"}},
		{"create_skill with a plain name", "create_skill", map[string]interface{}{"config": weaverSkillConfig("plain")}, false,
			[]string{"skills/plain.yaml"}},
		{"apply_template with the template names", "apply_template", map[string]interface{}{"name": "research-report", "workflow_name": "plain"}, false,
			[]string{"agents/research-report:researcher.yaml", "agents/research-report:writer.yaml", "agents/research-report:dashboard.yaml", "workflows/plain.yaml"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data := filepath.Join(t.TempDir(), "data")
			t.Setenv("LOOM_DATA_DIR", data)
			want := map[string]bool{}
			if tc.agentOne {
				require.NoError(t, os.MkdirAll(config.GetLoomSubDir("agents"), 0o750), "make the agents folder")
				require.NoError(t, os.WriteFile(filepath.Join(config.GetLoomSubDir("agents"), "agent-one.yaml"), []byte(agentOne), 0o600),
					"an agent the workflow names")
				want[filepath.Join(config.GetLoomSubDir("agents"), "agent-one.yaml")] = true
			}
			folders := map[string]bool{}
			for _, f := range tc.files {
				folder, file, _ := strings.Cut(f, "/")
				folders[folder] = true
				want[filepath.Join(config.GetLoomSubDir(folder), file)] = true
			}
			for folder := range folders {
				if tc.agentOne && folder == "agents" {
					continue
				}
				_, err := os.Lstat(config.GetLoomSubDir(folder))
				require.ErrorIs(t, err, fs.ErrNotExist, "the %s folder is not there before the call", folder)
			}

			success, code, message := execWeaver(t, NewAgentManagementTool(), tc.action, tc.params)
			require.True(t, success, "%s works: %s %s", tc.action, code, message)

			for path := range want {
				body, err := os.ReadFile(path) // #nosec G304 -- a file this test names
				require.NoError(t, err, "the file %s is made", path)
				assert.NotEmpty(t, body, "the file %s has content", path)
			}
			if runtime.GOOS == "windows" {
				// On NTFS a file with ":" in its name is a stream of
				// another file, so the listing and the modes below
				// are for Unix.
				return
			}
			got := map[string]bool{}
			for path, content := range treeOf(t, data) {
				if content != "<dir>" {
					got[path] = true
				}
			}
			assert.Equal(t, want, got, "the call makes its files, each one file in its folder, and no other file")
			for folder := range folders {
				info, err := os.Stat(config.GetLoomSubDir(folder))
				require.NoError(t, err, "the %s folder is made", folder)
				if !tc.agentOne || folder != "agents" {
					assert.Equal(t, fs.FileMode(0o750), info.Mode().Perm(), "the %s folder is 0750", folder)
				}
			}
			for path := range want {
				if strings.HasSuffix(path, "agent-one.yaml") {
					continue
				}
				info, err := os.Stat(path)
				require.NoError(t, err, "the file %s is made", path)
				assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm(), "the file %s is 0600", path)
			}
		})
	}
}

// apply_template writes its agents and then its workflow. A write that is
// refused part way stops the call with the result of that write. The agents
// written before it stay, the workflow is not written, and nothing outside
// the weaver's folders is made or changed. A second call reuses the agents
// that are there. The agents have plain names here, so that the writes go
// through the os.Root on every OS.
func TestAgentManagementTool_ApplyTemplateStopsAtAWriteThatIsRefused(t *testing.T) {
	w := newWeaverRoot(t)
	if !w.linksMade {
		t.Skip("symlinks unsupported")
	}
	agents := config.GetLoomSubDir("agents")
	second := filepath.Join(agents, "second.yaml")
	before := outsideTree(t, w)
	params := map[string]interface{}{"name": "research-report", "workflow_name": "flow",
		"agent_name_overrides": map[string]interface{}{"0": "first", "1": "second", "2": "third"}}

	tool := NewAgentManagementTool()
	tool.beforeWrite = func(p string) {
		if p == second {
			require.NoError(t, os.Symlink(filepath.Join(w.outside, "absent.yaml"), second), "put a link at the path of the second agent")
		}
	}
	success, code, message := execWeaver(t, tool, "apply_template", params)
	assert.False(t, success, "the call stops at the refused write")
	assert.Equal(t, "WRITE_ERROR", code, "the result is the result of the refused write: %s", message)
	assert.Equal(t, before, outsideTree(t, w), "nothing outside the weaver's folders is made or changed")
	_, err := os.Stat(filepath.Join(agents, "first.yaml"))
	assert.NoError(t, err, "the agent written before the refused write stays")
	_, err = os.Lstat(filepath.Join(agents, "third.yaml"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the agent after the refused write is not written")
	_, err = os.Lstat(filepath.Join(config.GetLoomSubDir("workflows"), "flow.yaml"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the workflow is not written")

	// The link is taken away. A second call reuses the first agent and
	// writes the rest.
	require.NoError(t, os.Remove(second), "take the link away")
	res, err := NewAgentManagementTool().Execute(session.WithAgentID(context.Background(), "weaver"),
		map[string]interface{}{"action": "apply_template", "name": "research-report", "workflow_name": "flow",
			"agent_name_overrides": params["agent_name_overrides"]})
	require.NoError(t, err, "the tool answers with a result")
	require.True(t, res.Success, "the second call works: %+v", res.Error)
	data, ok := res.Data.(map[string]interface{})
	require.True(t, ok, "the result has data")
	assert.Equal(t, []string{"first"}, data["agents_reused"], "the agent that was written is reused")
	assert.Equal(t, []string{"second", "third"}, data["agents_created"], "the other agents are written")
	_, err = os.Stat(filepath.Join(config.GetLoomSubDir("workflows"), "flow.yaml"))
	assert.NoError(t, err, "the workflow is written")
	assert.Equal(t, before, outsideTree(t, w), "nothing outside the weaver's folders is made or changed")
}

// On Windows an os.Root refuses a file name with ":", and every
// workflow-template agent name has one, so there the write of such a file
// does not go through an os.Root. Each row says what Unix and Windows must
// do with the file name. The host row checks rootOpensName against a real
// os.Root on the host, so the Windows CI lane checks the Windows rule.
func TestRootOpensName_TheRuleOnEachOS(t *testing.T) {
	type row struct {
		file          string
		unix, windows bool // true: an os.Root opens the file
	}
	rows := []row{
		{"plain.yaml", true, true},
		{"plain.yml", true, true},
		{"with space.yaml", true, true},
		{"a..b.yaml", true, true},
		{"research-report:researcher.yaml", true, false},
		{"a:b:c.yaml", true, false},
		{"C:abs.yaml", true, false},
	}
	for _, tmpl := range templates.ListWorkflowTemplates() {
		for _, spec := range tmpl.Agents {
			rows = append(rows, row{spec.DefaultName + ".yaml", true, !strings.Contains(spec.DefaultName, ":")})
		}
	}
	for _, r := range rows {
		t.Run(r.file, func(t *testing.T) {
			for _, goos := range []string{"linux", "darwin"} {
				assert.Equal(t, r.unix, rootOpensName(goos, r.file), "the rule for %q on %s", r.file, goos)
			}
			assert.Equal(t, r.windows, rootOpensName("windows", r.file), "the rule for %q on windows", r.file)

			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err, "open a root on a new folder")
			t.Cleanup(func() { assert.NoError(t, root.Close(), "close the root") })
			werr := root.WriteFile(r.file, []byte("x\n"), 0o600)
			assert.Equal(t, rootOpensName(runtime.GOOS, r.file), werr == nil,
				"the rule for %q on this host (%s) agrees with os.Root: %v", r.file, runtime.GOOS, werr)
		})
	}
}

// With the Windows rule, a file with ":" in its name is written at its path
// with no os.Root, so apply_template still writes its agents there. Every
// other file still goes through the os.Root: a link put at its path after
// the check does not move the write outside the folder.
func TestConfigFile_WriteOnWithTheWindowsRule(t *testing.T) {
	t.Run("a name with a colon is written at its path", func(t *testing.T) {
		dir := t.TempDir()
		file, err := configWriteFile(dir, "research-report:researcher")
		require.NoError(t, err, "the template agent name is accepted")
		require.NoError(t, file.writeOn("windows", []byte("content\n")), "the file is written")
		body, err := os.ReadFile(file.path)
		require.NoError(t, err, "the file is at its path")
		assert.Equal(t, "content\n", string(body), "the file has the content")
	})
	t.Run("a plain name is written through the root", func(t *testing.T) {
		w := newWeaverRoot(t)
		if !w.linksMade {
			t.Skip("symlinks unsupported")
		}
		dir := config.GetLoomSubDir("agents")
		file, err := configWriteFile(dir, "target")
		require.NoError(t, err, "the plain name is accepted")
		before := outsideTree(t, w)
		require.NoError(t, os.Symlink(filepath.Join(w.outside, "absent.yaml"), file.path), "put a link at the checked path")
		assert.Error(t, file.writeOn("windows", []byte("content\n")), "the write through the link is refused")
		assert.Equal(t, before, outsideTree(t, w), "nothing outside the weaver's folders is made or changed")
	})
}

// The os.Root of a write needs read permission on the folder. A folder the
// server can write to but cannot read refuses the write with WRITE_ERROR,
// and no file is made in it.
func TestAgentManagementTool_AFolderThatCannotBeReadRefusesTheWrite(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permission bits and a user they apply to")
	}
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	agents := config.GetLoomSubDir("agents")
	require.NoError(t, os.Mkdir(agents, 0o300), "make a folder with write and search permission and no read permission")
	t.Cleanup(func() {
		// #nosec G302 -- a test folder; the mode lets the test clean up.
		assert.NoError(t, os.Chmod(agents, 0o700), "let the test remove the folder")
	})

	success, code, message := execWeaver(t, NewAgentManagementTool(), "create_agent", map[string]interface{}{"config": weaverAgentConfig("plain")})
	assert.False(t, success, "the write is refused")
	assert.Equal(t, "WRITE_ERROR", code, "the refusal is a write error: %s", message)
	_, err := os.Lstat(filepath.Join(agents, "plain.yaml"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "no file is made in the folder")
}
