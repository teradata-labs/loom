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

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# files_for <tags> <out file> writes "<import path> <file>", sorted, for
# every Go file the package compiles with the build tags, including cgo
# files and in-package and external test files.
#
# A failing `go list` stops the script with a message and no package list.
# It runs as a plain command, not inside a process substitution, because
# `set -e` and `pipefail` do not see a failure there: the script then
# printed every package of the other list and exited 0. There is no `-e`,
# so a package that does not load is an error and not a shorter list. An
# empty list is an error too.
files_for() {
  local tags=$1 out=$2
  if ! go list -tags "$tags" -f '
{{- range .GoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .CgoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .TestGoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
{{- range .XTestGoFiles}}{{$.ImportPath}} {{.}}{{"\n"}}{{end -}}
' ./... >"$out.raw"; then
    echo "hawk-packages.sh: go list -tags $tags ./... failed; no package list is printed" >&2
    exit 1
  fi
  if [ ! -s "$out.raw" ]; then
    echo "hawk-packages.sh: go list -tags $tags ./... printed no files; no package list is printed" >&2
    exit 1
  fi
  sort -u "$out.raw" >"$out"
}

files_for fts5 "$tmp/fts5"
files_for fts5,hawk "$tmp/hawk"

# comm -3 prints the lines that are in one list only; the lines of the second
# list start with a tab.
comm -3 "$tmp/fts5" "$tmp/hawk" |
  sed 's/^[[:space:]]*//' |
  cut -d' ' -f1 |
  sort -u
