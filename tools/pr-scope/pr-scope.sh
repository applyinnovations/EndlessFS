#!/bin/sh
# Classify whether a pull-request or merge-queue diff requires the Nix PR check task.
#
# Usage:
#   tools/pr-scope/pr-scope.sh [--base <ref>] [--head <ref>] [--repo <dir>] [--result <path>]
#
# Decision written to --result (no trailing newline) and printed to stdout:
#   false  Every changed path between merge-base(<base>, <head>) and <head> is
#          docs-only (**/*.md or docs/**), so heavy Nix checks can fast-skip.
#   true   Any non-docs path changed (including mixed diffs or code renamed into
#          docs), or the diff is uncertain (missing ref/merge-base, multiple
#          merge-bases, git error, empty diff, or quoted/special paths).
#
# Runs identically locally and in CI (docker.io/alpine/git, POSIX sh + git,
# read-only rootfs, no credentials). Unknown options exit 2 so pipeline/script
# skew fails closed instead of skipping checks.
set -eu

usage() {
  echo "usage: $0 [--base <ref>] [--head <ref>] [--repo <dir>] [--result <path>]" >&2
  exit 2
}

base_ref=${PR_SCOPE_BASE_REF:-refs/remotes/origin/ci-base}
head_ref=${PR_SCOPE_HEAD_REF:-HEAD}
repo_dir=.
result_path=""

while [ $# -gt 0 ]; do
  case "$1" in
    --base)
      [ $# -ge 2 ] && [ -n "$2" ] || usage
      base_ref=$2
      shift 2
      ;;
    --head)
      [ $# -ge 2 ] && [ -n "$2" ] || usage
      head_ref=$2
      shift 2
      ;;
    --repo)
      [ $# -ge 2 ] && [ -n "$2" ] || usage
      repo_dir=$2
      shift 2
      ;;
    --result)
      [ $# -ge 2 ] && [ -n "$2" ] || usage
      result_path=$2
      shift 2
      ;;
    *)
      usage
      ;;
  esac
done

emit_decision() {
  decision=$1
  reason=$2
  if [ -n "${result_path}" ]; then
    printf '%s' "${decision}" > "${result_path}"
  fi
  echo "pr-scope: run_checks=${decision} (${reason})"
}

# Read no system/global git config, trust the checkout owned by the clone step,
# never attempt lazy fetches or credential prompts, and force C-quoting for
# control characters / non-ASCII / quotes / backslashes so ambiguous paths fail
# closed instead of spoofing line-delimited output.
g() {
  GIT_CONFIG_NOSYSTEM=1 \
  GIT_CONFIG_GLOBAL=/dev/null \
  GIT_NO_LAZY_FETCH=1 \
  GIT_TERMINAL_PROMPT=0 \
    git -C "${repo_dir}" -c safe.directory='*' -c core.quotePath=true "$@"
}

is_docs_path() {
  path=$1
  case "${path}" in
    ""|.|/*|'"'*|..|../*|*/..|*/../*|*/.|*/./*)
      return 1
      ;;
    docs/?*)
      return 0
      ;;
    *.md)
      case "${path}" in
        .md|*/.md)
          return 1
          ;;
        *)
          return 0
          ;;
      esac
      ;;
    *)
      return 1
      ;;
  esac
}

if ! g rev-parse --git-dir >/dev/null 2>&1; then
  emit_decision true "uncertain diff: '${repo_dir}' is not a readable git repository"
  exit 0
fi

if ! base_sha=$(g rev-parse --verify --quiet "${base_ref}^{commit}" 2>/dev/null); then
  emit_decision true "uncertain diff: base ref '${base_ref}' not found"
  exit 0
fi

if ! head_sha=$(g rev-parse --verify --quiet "${head_ref}^{commit}" 2>/dev/null); then
  emit_decision true "uncertain diff: head ref '${head_ref}' not found"
  exit 0
fi

if ! merge_bases=$(g merge-base --all "${base_sha}" "${head_sha}" 2>/dev/null) || [ -z "${merge_bases}" ]; then
  emit_decision true "uncertain diff: could not determine merge-base between '${base_ref}' and '${head_ref}'"
  exit 0
fi

merge_base=""
merge_base_count=0
old_ifs=${IFS}
IFS='
'
set -f
for sha in ${merge_bases}; do
  [ -n "${sha}" ] || continue
  merge_base_count=$((merge_base_count + 1))
  merge_base=${sha}
done
set +f
IFS=${old_ifs}

if [ "${merge_base_count}" -ne 1 ]; then
  emit_decision true "uncertain diff: expected 1 merge-base, found ${merge_base_count}"
  exit 0
fi

# --no-renames is required for two reasons:
# 1. A partial (blob:none) clone without credentials cannot fetch blobs for
#    content-based rename detection.
# 2. A code file renamed into docs/** or *.md emits both the old code path and
#    the new docs path, guaranteeing checks still run.
if ! changed_paths=$(g diff --no-renames --name-only "${merge_base}" "${head_sha}" 2>/dev/null); then
  emit_decision true "uncertain diff: git diff failed between merge-base and '${head_ref}'"
  exit 0
fi

if [ -z "${changed_paths}" ]; then
  emit_decision true "uncertain diff: no changed paths between merge-base and '${head_ref}'"
  exit 0
fi

changed_count=0
non_docs_path=""
old_ifs=${IFS}
IFS='
'
set -f
for path in ${changed_paths}; do
  [ -n "${path}" ] || continue
  changed_count=$((changed_count + 1))
  if ! is_docs_path "${path}"; then
    non_docs_path=${path}
    break
  fi
done
set +f
IFS=${old_ifs}

if [ -n "${non_docs_path}" ]; then
  emit_decision true "non-docs path changed: ${non_docs_path}"
  exit 0
fi

if [ "${changed_count}" -eq 0 ]; then
  emit_decision true "uncertain diff: parsed 0 changed paths"
  exit 0
fi

emit_decision false "docs-only: ${changed_count} changed path(s) match **/*.md or docs/**"
