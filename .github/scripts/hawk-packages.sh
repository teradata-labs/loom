#!/usr/bin/env bash
# Print the import paths of packages with code behind the `hawk` build tag,
# one per line.
#
# Every other CI step and `just test` build with `-tags fts5` only, so they
# compile no file that has `//go:build hawk` and run none of its tests. The
# Linux test job and `just test-hawk` run `go test -tags fts5,hawk` on the
# packages this script prints. A package qualifies when the set of Go files
# it compiles, test files included, differs between `-tags fts5` and
# `-tags fts5,hawk`: a file behind `hawk`, or a stub behind `!hawk`. A new
# hawk-tagged file is picked up without an edit to the workflow.
#
# Usage: .github/scripts/hawk-packages.sh   (run from anywhere in the repo)
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

# "<import path> <file>" for every Go file the package compiles with the
# build tags in $1, including cgo files and in-package and external test
# files.
files_for() {
  go list -e -tags "$1" -f '
{{- range .GoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .CgoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .TestGoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .XTestGoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
' ./...
}

# comm -3 prints the lines that are in one list only; the lines of the second
# list start with a tab.
comm -3 <(files_for fts5 | sort -u) <(files_for fts5,hawk | sort -u) |
  sed 's/^[[:space:]]*//' |
  cut -d' ' -f1 |
  sort -u
