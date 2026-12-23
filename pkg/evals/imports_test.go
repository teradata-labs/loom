// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package evals

import (
	"go/build"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultBuildDoesNotImportTheJudges pins what a default build (fts5,
// no hawk tag) of this package imports. The eval suite loader needs the
// judge weight rule. When that rule lived in pkg/evals/judges, the loader
// imported that package, and with it pkg/agent: the packages a default build
// of pkg/evals compiles went from 414 to 744. The rule is in the leaf
// package pkg/evals/judgeweight for that reason. Only runner.go, which is
// behind the hawk tag, may import the judges.
func TestDefaultBuildDoesNotImportTheJudges(t *testing.T) {
	t.Parallel()

	ctx := build.Default
	ctx.BuildTags = []string{"fts5"} // the default build: no hawk
	pkg, err := ctx.ImportDir(".", 0)
	require.NoError(t, err, "the package must load with the fts5 tag")
	require.NotEmpty(t, pkg.GoFiles, "the default build must have source files")
	require.NotContains(t, pkg.GoFiles, "runner.go", "runner.go is behind the hawk tag and must not be in the default build")

	const module = "github.com/teradata-labs/loom/"
	for _, heavy := range []string{module + "pkg/evals/judges", module + "pkg/agent"} {
		assert.NotContains(t, pkg.Imports, heavy,
			"a default build of pkg/evals must not import %s; put shared rules in a leaf package such as pkg/evals/judgeweight", heavy)
	}
	assert.Contains(t, pkg.Imports, module+"pkg/evals/judgeweight", "the loader takes the weight rule from the leaf package")
}
