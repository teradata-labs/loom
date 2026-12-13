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

package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// UI state scopes used for Loom Desktop's data.
const (
	ScopeProjects     = "projects"
	ScopeIntents      = "intents"
	ScopeWorkspace    = "workspace"
	ScopeKnowledge    = "knowledge"
	ScopeLocalStorage = "desktop.localStorage"
	ScopeDesktopFile  = "desktop.file" // any file this mapping does not know, kept whole
)

// DesktopStoragePrefix is the prefix Loom Desktop gives its localStorage keys.
const DesktopStoragePrefix = "loom-ide-tauri:"

// DesktopState is Loom Desktop's local data mapped onto workspace records and
// UI state. Nothing is dropped: a file this mapping does not know is kept
// whole under ScopeDesktopFile, and every localStorage key under
// ScopeLocalStorage.
type DesktopState struct {
	Records   []*Record
	UIState   []*UIState
	InstallID string
}

// ParseDesktopState maps the contents of Desktop's JSON files (keyed by file
// name: projects.json, intents.json, work.json, experiments.json,
// installation.json, workspace.json, canvas-layout.json) and its webview
// localStorage onto records and UI state.
func ParseDesktopState(files map[string][]byte, localStorage map[string]string) (*DesktopState, error) {
	st := &DesktopState{}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	// experiment -> work item, from the webview's exp-work map. Desktop keeps
	// its localStorage keys under the "loom-ide-tauri:" prefix.
	expWork := map[string]string{}
	for _, key := range []string{"exp-work", DesktopStoragePrefix + "exp-work"} {
		if raw, ok := localStorage[key]; ok {
			_ = json.Unmarshal([]byte(raw), &expWork)
		}
	}

	for _, name := range names {
		data := bytes.TrimSpace(files[name])
		if len(data) == 0 {
			continue
		}
		var err error
		switch name {
		case "projects.json":
			err = st.addContainer(data, "projects", KindProject, "active_project_id", ScopeProjects, nil)
		case "intents.json":
			err = st.addContainer(data, "intents", KindIntent, "active_intent_id", ScopeIntents, nil)
		case "work.json":
			err = st.addList(data, KindWorkItem, nil)
		case "experiments.json":
			err = st.addList(data, KindExperiment, expWork)
		case "installation.json":
			var inst struct {
				InstallID string `json:"install_id"`
			}
			if err = json.Unmarshal(data, &inst); err == nil {
				st.InstallID = inst.InstallID
				st.addUI(ScopeDesktopFile, name, data)
			}
		case "workspace.json":
			var ws map[string]json.RawMessage
			if err = json.Unmarshal(data, &ws); err == nil {
				for k, v := range ws {
					st.addUI(ScopeWorkspace, k, v)
				}
			}
		case "canvas-layout.json":
			if !json.Valid(data) {
				err = fmt.Errorf("not JSON")
			} else {
				st.addUI(ScopeKnowledge, "canvas-layout", data)
			}
		default:
			if json.Valid(data) {
				st.addUI(ScopeDesktopFile, name, data)
			} else {
				st.addUI(ScopeDesktopFile, name, mustJSONString(string(data)))
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalid, name, err)
		}
	}

	keys := make([]string, 0, len(localStorage))
	for k := range localStorage {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st.addUI(ScopeLocalStorage, k, mustJSONString(localStorage[k]))
	}
	return st, nil
}

func (st *DesktopState) addUI(scope, key string, value []byte) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, value); err != nil {
		buf.Reset()
		buf.Write(value)
	}
	st.UIState = append(st.UIState, &UIState{Scope: scope, Key: key, ValueJSON: buf.String()})
}

// addContainer reads {"<active key>": "...", "<list key>": [...], ...}.
// Other top-level fields (such as a file version) are kept as UI state.
func (st *DesktopState) addContainer(data []byte, listKey, kind, activeKey, scope string, link map[string]string) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	for k, v := range obj {
		switch k {
		case listKey:
			if err := st.addList(v, kind, link); err != nil {
				return err
			}
		default:
			if k == activeKey && string(v) == "null" {
				continue
			}
			st.addUI(scope, k, v)
		}
	}
	return nil
}

func (st *DesktopState) addList(data []byte, kind string, expWork map[string]string) error {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	for i, item := range items {
		r, err := recordFromJSON(kind, item)
		if err != nil {
			return fmt.Errorf("%s %d: %w", kind, i, err)
		}
		if kind == KindExperiment {
			r.WorkItemID = expWork[r.ID]
		}
		st.Records = append(st.Records, r)
	}
	return nil
}

// recordFromJSON builds a record from one Desktop entity, lifting its id,
// title, status and relationship fields into columns.
func recordFromJSON(kind string, raw json.RawMessage) (*Record, error) {
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	str := func(k string) string {
		if s, ok := f[k].(string); ok {
			return s
		}
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, err
	}
	r := &Record{Kind: kind, ID: str("id"), DataJSON: buf.String(), Status: str("status")}
	if r.ID == "" {
		return nil, fmt.Errorf("missing id")
	}
	switch kind {
	case KindProject:
		r.Title = str("name")
	case KindIntent:
		r.Title = str("statement")
	case KindWorkItem:
		r.Title = str("title")
		r.IntentID = str("intent_id")
		r.SessionID = str("session_id")
	case KindExperiment:
		r.Title = str("title")
	default:
		r.Title = str("title")
	}
	r.ProjectID = str("project_id")
	return r, nil
}

func mustJSONString(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}
