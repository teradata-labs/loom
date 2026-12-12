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
package factory

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/anthropic"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/bedrock"
	"github.com/teradata-labs/loom/pkg/llm/bedrockmantle"
	"github.com/teradata-labs/loom/pkg/llm/chatgpt"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/llm/huggingface"
	"github.com/teradata-labs/loom/pkg/llm/litellm"
	"github.com/teradata-labs/loom/pkg/llm/loadtest"
	"github.com/teradata-labs/loom/pkg/llm/mistral"
	"github.com/teradata-labs/loom/pkg/llm/ollama"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	"github.com/teradata-labs/loom/pkg/llm/vercelgateway"
	"github.com/teradata-labs/loom/pkg/types"
)

// providerType is one row of providerInventory: a type in pkg/llm that
// implements types.LLMProvider, and for each optional reporter either "it
// must implement it" (the empty string) or the reason it does not.
type providerType struct {
	// typ is the pointer type that implements types.LLMProvider.
	typ reflect.Type
	// noMaxTokens is the reason the type does not implement
	// types.MaxTokensReporter. Empty: it must implement it.
	noMaxTokens string
	// noThinking is the reason the type does not implement
	// types.ThinkingSuppressionReporter. Empty: it must implement it.
	noThinking string
}

// The reason a client that never builds a thinking field gives no thinking
// report. The agent records such a client as form=unknown, thinking_off=false
// on the llm.thinking_suppressed event. thinking_off=false is exact, because
// the client never reads the llm.ContextSuppressThinking mark.
const (
	sendsNoThinkingField    = "the client builds no thinking field and never reads the suppression mark, so the mark changes nothing"
	innerGetsNoThinking     = "the client gives its inner OpenAI-shaped client no thinking level, so that client builds no thinking field and the suppression mark changes nothing"
	chatgptSendsNoMaxTokens = "the client sends no max_output_tokens: the ChatGPT account endpoint applies its own output limit, so there is no value to report"
	loadTestSendsNoPrompt   = "the load-test provider simulates a reply and sends no request, so it has no max_tokens and no thinking field"
)

// providerInventory lists every type in pkg/llm and its sub-packages that
// implements types.LLMProvider, wrappers included.
// TestEveryProviderTypeImplementsTheReportersOrIsAStatedException compares it
// with the source of pkg/llm, so a new client fails that test until it is
// listed here: with both reporters, or with the reason it has none.
var providerInventory = []providerType{
	{typ: reflect.TypeOf((*llm.InstrumentedProvider)(nil))},
	{typ: reflect.TypeOf((*anthropic.Client)(nil))},
	{typ: reflect.TypeOf((*openai.Client)(nil))},
	{typ: reflect.TypeOf((*bedrock.SDKClient)(nil))},
	{typ: reflect.TypeOf((*bedrockmantle.Client)(nil))},
	{typ: reflect.TypeOf((*huggingface.Client)(nil))},
	{typ: reflect.TypeOf((*vercelgateway.Client)(nil))},
	{typ: reflect.TypeOf((*bedrock.Client)(nil)), noThinking: sendsNoThinkingField},
	{typ: reflect.TypeOf((*azureopenai.Client)(nil)), noThinking: sendsNoThinkingField},
	{typ: reflect.TypeOf((*gemini.Client)(nil)), noThinking: sendsNoThinkingField},
	{typ: reflect.TypeOf((*ollama.Client)(nil)), noThinking: sendsNoThinkingField},
	{typ: reflect.TypeOf((*litellm.Client)(nil)), noThinking: innerGetsNoThinking},
	{typ: reflect.TypeOf((*mistral.Client)(nil)), noThinking: innerGetsNoThinking},
	{typ: reflect.TypeOf((*chatgpt.Client)(nil)), noMaxTokens: chatgptSendsNoMaxTokens, noThinking: sendsNoThinkingField},
	{typ: reflect.TypeOf((*loadtest.Provider)(nil)), noMaxTokens: loadTestSendsNoPrompt, noThinking: loadTestSendsNoPrompt},
}

// providerTypeName names a provider type as "<import path>.<type name>", the
// form llmProviderTypesInSource returns.
func providerTypeName(typ reflect.Type) string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return typ.PkgPath() + "." + typ.Name()
}

// Every type in pkg/llm that implements types.LLMProvider is in
// providerInventory, and each one implements types.MaxTokensReporter and
// types.ThinkingSuppressionReporter unless the inventory states why it does
// not. Both interfaces are optional and found by a type assertion, so a new
// client that forgets them still compiles: it fails here, because the source
// scan finds it and the inventory does not list it. An exception that has
// gained the reporter fails too, so the list of exceptions stays true.
//
// This test proves that the methods exist. The figures they return are
// checked by TestEveryClientReportsTheMaxTokensItSends,
// TestWrappersForwardTheReportersOfTheClientTheyWrap and the thinking-report
// tests in the anthropic, openai, bedrock and huggingface packages.
func TestEveryProviderTypeImplementsTheReportersOrIsAStatedException(t *testing.T) {
	listed := make([]string, 0, len(providerInventory))
	for _, p := range providerInventory {
		listed = append(listed, providerTypeName(p.typ))
	}
	sort.Strings(listed)
	assert.Equal(t, llmProviderTypesInSource(t), listed,
		"providerInventory must list exactly the types in pkg/llm that implement types.LLMProvider: "+
			"add a new client with both reporters, or with the reason it has none; remove a type that is gone")

	maxTokens := reflect.TypeOf((*types.MaxTokensReporter)(nil)).Elem()
	thinking := reflect.TypeOf((*types.ThinkingSuppressionReporter)(nil)).Elem()
	provider := reflect.TypeOf((*types.LLMProvider)(nil)).Elem()
	for _, p := range providerInventory {
		t.Run(providerTypeName(p.typ), func(t *testing.T) {
			require.True(t, p.typ.Implements(provider), "an inventory row must be a types.LLMProvider")
			if p.noMaxTokens == "" {
				assert.True(t, p.typ.Implements(maxTokens),
					"the type must implement types.MaxTokensReporter, or the inventory must state why it does not")
			} else {
				assert.False(t, p.typ.Implements(maxTokens),
					"the type now implements types.MaxTokensReporter: remove its stated exception (%s)", p.noMaxTokens)
			}
			if p.noThinking == "" {
				assert.True(t, p.typ.Implements(thinking),
					"the type must implement types.ThinkingSuppressionReporter, or the inventory must state why it does not")
			} else {
				assert.False(t, p.typ.Implements(thinking),
					"the type now implements types.ThinkingSuppressionReporter: remove its stated exception (%s)", p.noThinking)
			}
		})
	}
}

// sourceType is what llmProviderTypesInSource knows about one declared type:
// the provider methods declared on it and the types it embeds.
type sourceType struct {
	methods map[string]bool
	embeds  []string // "<import path>.<type name>", or providerInterface
}

// providerInterface stands for an embedded types.LLMProvider or
// types.StreamingLLMProvider (under any import name): the embedding struct
// gets Chat, Name and Model by promotion.
const providerInterface = "\x00provider-interface"

// providerMethods are the methods of types.LLMProvider, with the parameter
// and result counts the scan requires of a declaration.
var providerMethods = map[string][2]int{"Chat": {3, 2}, "Name": {0, 1}, "Model": {0, 1}}

// llmProviderTypesInSource parses the non-test Go files of pkg/llm and its
// sub-packages (the files this platform builds with the fts5 tag) and returns,
// sorted, the name of every declared type that has the three methods of
// types.LLMProvider: declared on the type with the right number of
// parameters and results, or promoted from an embedded field that is another
// such type or the provider interface itself. It reads source and does not
// type-check it, so it does not see methods promoted from a type declared
// outside pkg/llm.
func llmProviderTypesInSource(t *testing.T) []string {
	t.Helper()
	llmPkgPath := reflect.TypeOf(llm.InstrumentedProvider{}).PkgPath()
	root, err := filepath.Abs("..")
	require.NoError(t, err, "the pkg/llm directory must resolve")

	buildCtx := build.Default
	buildCtx.BuildTags = append(append([]string{}, buildCtx.BuildTags...), "fts5")

	declared := map[string]*sourceType{}
	get := func(name string) *sourceType {
		if declared[name] == nil {
			declared[name] = &sourceType{methods: map[string]bool{}}
		}
		return declared[name]
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(file string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return nil
		}
		dir := filepath.Dir(file)
		if ok, matchErr := buildCtx.MatchFile(dir, d.Name()); matchErr != nil || !ok {
			return matchErr
		}
		rel, relErr := filepath.Rel(root, dir)
		if relErr != nil {
			return relErr
		}
		pkgPath := llmPkgPath
		if rel != "." {
			pkgPath = path.Join(llmPkgPath, filepath.ToSlash(rel))
		}
		parsed, parseErr := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			return parseErr
		}
		imports := map[string]string{} // import name -> import path
		for _, imp := range parsed.Imports {
			p, unquoteErr := strconv.Unquote(imp.Path.Value)
			if unquoteErr != nil {
				return unquoteErr
			}
			name := path.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = p
		}
		for _, decl := range parsed.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				want, isProviderMethod := providerMethods[decl.Name.Name]
				if decl.Recv == nil || len(decl.Recv.List) != 1 || !isProviderMethod {
					continue
				}
				if fieldCount(decl.Type.Params) != want[0] || fieldCount(decl.Type.Results) != want[1] {
					continue
				}
				if _, recv := embeddedTypeName(decl.Recv.List[0].Type); recv != "" {
					get(pkgPath + "." + recv).methods[decl.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					ts, isType := spec.(*ast.TypeSpec)
					if !isType {
						continue
					}
					st, isStruct := ts.Type.(*ast.StructType)
					if !isStruct {
						continue
					}
					for _, field := range st.Fields.List {
						if len(field.Names) != 0 {
							continue
						}
						qualifier, name := embeddedTypeName(field.Type)
						switch {
						case name == "LLMProvider" || name == "StreamingLLMProvider":
							get(pkgPath + "." + ts.Name.Name).embeds = append(get(pkgPath+"."+ts.Name.Name).embeds, providerInterface)
						case name != "" && qualifier == "":
							get(pkgPath + "." + ts.Name.Name).embeds = append(get(pkgPath+"."+ts.Name.Name).embeds, pkgPath+"."+name)
						case name != "" && imports[qualifier] != "":
							get(pkgPath + "." + ts.Name.Name).embeds = append(get(pkgPath+"."+ts.Name.Name).embeds, imports[qualifier]+"."+name)
						}
					}
				}
			}
		}
		return nil
	})
	require.NoError(t, err, "the source of pkg/llm must parse")

	// Promote methods through embedded fields until nothing changes.
	for changed := true; changed; {
		changed = false
		for _, st := range declared {
			for _, embedded := range st.embeds {
				promoted := map[string]bool{"Chat": true, "Name": true, "Model": true}
				if embedded != providerInterface {
					inner, known := declared[embedded]
					if !known {
						continue
					}
					promoted = inner.methods
				}
				for m := range promoted {
					if !st.methods[m] {
						st.methods[m] = true
						changed = true
					}
				}
			}
		}
	}

	var found []string
	for name, st := range declared {
		if len(st.methods) == len(providerMethods) {
			found = append(found, name)
		}
	}
	sort.Strings(found)
	return found
}

// fieldCount counts the parameters or results of a field list: a field that
// declares several names counts once for each.
func fieldCount(fields *ast.FieldList) int {
	if fields == nil {
		return 0
	}
	n := 0
	for _, f := range fields.List {
		if len(f.Names) == 0 {
			n++
			continue
		}
		n += len(f.Names)
	}
	return n
}

// embeddedTypeName returns the package qualifier and the type name of a
// receiver or embedded-field type: "T", "*T", "pkg.T", "*pkg.T" and their
// generic forms. The name is empty for any other expression.
func embeddedTypeName(expr ast.Expr) (qualifier, name string) {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return "", e.Name
		case *ast.SelectorExpr:
			if pkg, ok := e.X.(*ast.Ident); ok {
				return pkg.Name, e.Sel.Name
			}
			return "", ""
		default:
			return "", ""
		}
	}
}
