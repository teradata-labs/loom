#!/usr/bin/env bash
# hawk-packages-test.sh — Tests .github/scripts/hawk-packages.sh.
#
# The CI step "Run hawk-tagged tests with race detection" and `just
# test-hawk` run `go test` on whatever that script prints. A wrong list is a
# quiet failure: too few packages and hawk-tagged tests do not run, every
# package and the step repeats the whole suite. So the script is tested, in
# the style of deploy/longmemeval/*-test.sh.
#
# Covers:
#   1. the printed packages are exactly the packages that hold a Go file
#      with a build constraint that names `hawk` (found here with grep, not
#      with `go list`)
#   2. a failing `go list -tags fts5` fails the script: non-zero exit, a
#      message on stderr, nothing on stdout
#   3. the same for a failing `go list -tags fts5,hawk`. Before the script
#      checked this, it printed every package of the other list and exited 0
#   4. a `go list` that exits 0 and prints nothing fails the script
#
# Needs go and git. Usage:
#   bash .github/scripts/hawk-packages-test.sh

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
UNDER_TEST="${SCRIPT_DIR}/hawk-packages.sh"

for tool in go git; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "FAIL: ${tool} is required"; exit 1; }
done
REAL_GO="$(command -v go)"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }
ok() { echo "  ok: $*"; }

cd "${REPO_ROOT}"

# --- 1. the real list ---------------------------------------------------
echo "1. the printed packages are the packages with hawk-tagged files"
if "${UNDER_TEST}" >"${TMP_DIR}/real.out" 2>"${TMP_DIR}/real.err"; then
    ok "exit 0"
else
    fail "hawk-packages.sh exited $? on this repository: $(cat "${TMP_DIR}/real.err")"
fi
module="$(${REAL_GO} list -m)"
# The directories of tracked Go files whose //go:build line names hawk,
# as import paths. third_party is vendored code outside the module's own
# packages and has no such file.
git grep -l -E '^//go:build .*hawk' -- '*.go' |
    xargs -n1 dirname | sort -u | sed "s|^|${module}/|" >"${TMP_DIR}/want.out"
if [[ ! -s "${TMP_DIR}/want.out" ]]; then
    fail "found no Go file with a hawk build constraint; this test has nothing to compare"
elif diff -u "${TMP_DIR}/want.out" "${TMP_DIR}/real.out" >"${TMP_DIR}/diff.out"; then
    ok "$(wc -l <"${TMP_DIR}/real.out" | tr -d ' ') packages, the same as the grep of //go:build lines"
else
    fail "the list differs from the packages that hold hawk-tagged files (- expected, + printed):"
    cat "${TMP_DIR}/diff.out"
fi

# --- a go that can be made to fail ---------------------------------------
# FAKE_GO_FAIL_TAGS: `go list -tags <that value>` exits 3 with a message.
# FAKE_GO_EMPTY_TAGS: `go list -tags <that value>` exits 0 and prints nothing.
# Every other call goes to the real go.
mkdir -p "${TMP_DIR}/bin"
cat >"${TMP_DIR}/bin/go" <<FAKE
#!/usr/bin/env bash
tags=""
prev=""
for arg in "\$@"; do
    if [[ "\${prev}" == "-tags" ]]; then tags="\${arg}"; fi
    prev="\${arg}"
done
if [[ "\${1:-}" == "list" && -n "\${tags}" ]]; then
    if [[ "\${tags}" == "\${FAKE_GO_FAIL_TAGS:-}" ]]; then
        echo "fake go: list -tags \${tags} failed" >&2
        exit 3
    fi
    if [[ "\${tags}" == "\${FAKE_GO_EMPTY_TAGS:-}" ]]; then
        exit 0
    fi
fi
exec "${REAL_GO}" "\$@"
FAKE
chmod +x "${TMP_DIR}/bin/go"

# expect_failure <case> <env assignment> <text the message must contain>
expect_failure() {
    local name=$1 assignment=$2 want=$3 rc=0
    env "${assignment}" PATH="${TMP_DIR}/bin:${PATH}" "${UNDER_TEST}" \
        >"${TMP_DIR}/case.out" 2>"${TMP_DIR}/case.err" || rc=$?
    if [[ "${rc}" -eq 0 ]]; then
        fail "${name}: exit 0; the script must fail. It printed $(wc -l <"${TMP_DIR}/case.out" | tr -d ' ') packages"
    else
        ok "${name}: exit ${rc}"
    fi
    if [[ -s "${TMP_DIR}/case.out" ]]; then
        fail "${name}: stdout must be empty, so a caller gets no package list; got $(wc -l <"${TMP_DIR}/case.out" | tr -d ' ') lines"
    else
        ok "${name}: nothing on stdout"
    fi
    if grep -q -- "${want}" "${TMP_DIR}/case.err"; then
        ok "${name}: stderr says: ${want}"
    else
        fail "${name}: stderr must contain '${want}'; got: $(cat "${TMP_DIR}/case.err")"
    fi
}

echo "2. a failing go list -tags fts5 fails the script"
expect_failure "fts5 list fails" "FAKE_GO_FAIL_TAGS=fts5" "hawk-packages.sh: go list -tags fts5 ./... failed"

echo "3. a failing go list -tags fts5,hawk fails the script"
expect_failure "hawk list fails" "FAKE_GO_FAIL_TAGS=fts5,hawk" "hawk-packages.sh: go list -tags fts5,hawk ./... failed"

echo "4. a go list that prints nothing fails the script"
expect_failure "fts5 list is empty" "FAKE_GO_EMPTY_TAGS=fts5" "hawk-packages.sh: go list -tags fts5 ./... printed no files"
expect_failure "hawk list is empty" "FAKE_GO_EMPTY_TAGS=fts5,hawk" "hawk-packages.sh: go list -tags fts5,hawk ./... printed no files"

echo
if [[ "${failures}" -gt 0 ]]; then
    echo "FAILED: ${failures} check(s)"
    exit 1
fi
echo "PASSED"
