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

package adapter

import (
	"math"
	"strconv"
	"strings"
)

// coerceScalarArgs converts string arguments to the scalar type the tool's
// JSON Schema declares, when the string is an unambiguous spelling of that
// type: "true"/"false" for boolean, a base-10 integer for integer, a decimal
// number for number. Models sometimes quote scalars ({"express":"true"},
// {"max_rows":"10"}); a strict MCP server rejects that with "Invalid type",
// and the agent spends a round trip retrying. Seen with Claude Opus 5.5 on
// Bedrock against the Teradata MCP server: three of seven calls in one turn.
//
// Only a property whose schema names exactly one non-null scalar type is
// touched; anyOf/oneOf, enums of other types and every other value pass
// through unchanged, so the server still decides anything ambiguous. Nested
// objects are walked through their "properties". The input map is not
// modified; the returned names are the coerced argument paths.
func coerceScalarArgs(args map[string]interface{}, schema map[string]interface{}) (map[string]interface{}, []string) {
	props, _ := schema["properties"].(map[string]interface{})
	if len(args) == 0 || len(props) == 0 {
		return args, nil
	}
	var out map[string]interface{}
	var coerced []string
	set := func(k string, v interface{}) {
		if out == nil {
			out = make(map[string]interface{}, len(args))
			for kk, vv := range args {
				out[kk] = vv
			}
		}
		out[k] = v
	}
	for name, value := range args {
		propSchema, _ := props[name].(map[string]interface{})
		if propSchema == nil {
			continue
		}
		switch v := value.(type) {
		case string:
			if cv, ok := coerceString(v, singleScalarType(propSchema)); ok {
				set(name, cv)
				coerced = append(coerced, name)
			}
		case map[string]interface{}:
			if singleScalarType(propSchema) != "object" {
				continue
			}
			if nested, paths := coerceScalarArgs(v, propSchema); len(paths) > 0 {
				set(name, nested)
				for _, p := range paths {
					coerced = append(coerced, name+"."+p)
				}
			}
		}
	}
	if out == nil {
		return args, nil
	}
	return out, coerced
}

// singleScalarType returns the schema's type when it names exactly one type
// other than "null" ("integer", or ["integer","null"]), else "".
func singleScalarType(schema map[string]interface{}) string {
	switch t := schema["type"].(type) {
	case string:
		return t
	case []interface{}:
		var only string
		for _, e := range t {
			s, _ := e.(string)
			if s == "null" {
				continue
			}
			if only != "" || s == "" {
				return ""
			}
			only = s
		}
		return only
	}
	return ""
}

func coerceString(s, typ string) (interface{}, bool) {
	trimmed := strings.TrimSpace(s)
	switch typ {
	case "boolean":
		switch strings.ToLower(trimmed) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	case "integer":
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return n, true
		}
	case "number":
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f, true
		}
	}
	return nil, false
}
