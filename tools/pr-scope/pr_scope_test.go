package prscope_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const defaultBaseRef = "refs/remotes/origin/ci-base"

func scriptPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("pr-scope.sh")
	if err != nil {
		t.Fatalf("resolve pr-scope.sh: %v", err)
	}
	return path
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=EndlessFS Test",
		"GIT_AUTHOR_EMAIL=test@endlessfs.invalid",
		"GIT_COMMITTER_NAME=EndlessFS Test",
		"GIT_COMMITTER_EMAIL=test@endlessfs.invalid",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeRepoFile(t *testing.T, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func initBaseRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, repo, "init", "-b", "main")
	writeRepoFile(t, repo, "README.md", "# EndlessFS\n")
	writeRepoFile(t, repo, "docs/guide.md", "# Guide\n")
	writeRepoFile(t, repo, "cmd/endlessfs/main.go", "package main\nfunc main() {}\n")
	writeRepoFile(t, repo, "internal/sample/sample.go", "package sample\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial")
	baseSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "update-ref", defaultBaseRef, baseSHA)
	return repo
}

func runScope(t *testing.T, repo string, extraArgs ...string) (int, string, string, []byte, bool) {
	t.Helper()
	resultFile := filepath.Join(t.TempDir(), "decision")
	args := []string{scriptPath(t), "--repo", repo, "--result", resultFile}
	args = append(args, extraArgs...)
	cmd := exec.Command("sh", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("run pr-scope.sh: %v", err)
		}
	}
	raw, readErr := os.ReadFile(resultFile)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return exitCode, stdout.String(), stderr.String(), nil, false
		}
		t.Fatalf("read result file: %v", readErr)
	}
	return exitCode, stdout.String(), stderr.String(), raw, true
}

func assertDecision(t *testing.T, repo, want string, extraArgs ...string) {
	t.Helper()
	code, stdout, stderr, raw, exists := runScope(t, repo, extraArgs...)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !exists {
		t.Fatalf("result file was not written; stdout=%q stderr=%q", stdout, stderr)
	}
	if string(raw) != want {
		t.Fatalf("expected exact result %q (no trailing newline), got %q; stdout=%q", want, string(raw), stdout)
	}
	wantPrefix := "pr-scope: run_checks=" + want + " ("
	if !strings.Contains(stdout, wantPrefix) {
		t.Fatalf("expected stdout to contain %q, got %q", wantPrefix, stdout)
	}
}

func TestPRScopeDocsOnlyFastSkip(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, repo string)
	}{
		{
			name: "root markdown edit",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, "README.md", "# EndlessFS\nUpdated docs.\n")
				runGit(t, repo, "add", "README.md")
				runGit(t, repo, "commit", "-m", "docs: update README")
			},
		},
		{
			name: "nested markdown and docs assets",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, ".tekton/README.md", "# Tekton\n")
				writeRepoFile(t, repo, "docs/brand/logo.svg", "<svg/>\n")
				writeRepoFile(t, repo, "docs/nested/notes.txt", "notes\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "docs: add nested markdown and docs assets")
			},
		},
		{
			name: "docs rename and delete within docs",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "mv", "docs/guide.md", "docs/manual.md")
				runGit(t, repo, "rm", "README.md")
				runGit(t, repo, "commit", "-m", "docs: reorganize docs")
			},
		},
		{
			name: "docs-only PR behind main with code changes on main",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "checkout", "-b", "pr-branch")
				writeRepoFile(t, repo, "docs/guide.md", "# Updated Guide\n")
				runGit(t, repo, "add", "docs/guide.md")
				runGit(t, repo, "commit", "-m", "docs: update guide on PR")

				// Advance main with code changes after the PR branch point.
				runGit(t, repo, "checkout", "main")
				writeRepoFile(t, repo, "cmd/endlessfs/main.go", "package main\nfunc main() { println(1) }\n")
				runGit(t, repo, "add", "cmd/endlessfs/main.go")
				runGit(t, repo, "commit", "-m", "feat: update main")
				mainSHA := runGit(t, repo, "rev-parse", "main")
				runGit(t, repo, "update-ref", defaultBaseRef, mainSHA)

				runGit(t, repo, "checkout", "pr-branch")
			},
		},
		{
			name: "merge queue commit for docs-only PR",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "checkout", "-b", "pr-docs")
				writeRepoFile(t, repo, "AGENTS.md", "# Guide\n")
				runGit(t, repo, "add", "AGENTS.md")
				runGit(t, repo, "commit", "-m", "docs: update AGENTS")

				runGit(t, repo, "checkout", "main")
				writeRepoFile(t, repo, "cmd/endlessfs/main.go", "package main\nfunc main() { println(2) }\n")
				runGit(t, repo, "add", "cmd/endlessfs/main.go")
				runGit(t, repo, "commit", "-m", "feat: main advanced")
				mainSHA := runGit(t, repo, "rev-parse", "main")
				runGit(t, repo, "update-ref", defaultBaseRef, mainSHA)

				runGit(t, repo, "checkout", "-b", "gh-readonly-queue/main/pr-1-test")
				runGit(t, repo, "merge", "--no-ff", "pr-docs", "-m", "Merge PR docs")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initBaseRepo(t)
			tc.setup(t, repo)
			assertDecision(t, repo, "false")
		})
	}
}

func TestPRScopeRequiresChecksForNonDocsAndRenames(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, repo string)
	}{
		{
			name: "mixed docs and go code",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, "README.md", "# Updated\n")
				writeRepoFile(t, repo, "cmd/endlessfs/main.go", "package main\nfunc main() { println(3) }\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "feat: code plus docs")
			},
		},
		{
			name: "pipeline or flake change with docs",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, "docs/guide.md", "# Updated\n")
				writeRepoFile(t, repo, ".tekton/endlessfs-ci.yaml", "kind: PipelineRun\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "ci: update tekton pipeline")
			},
		},
		{
			name: "code renamed into docs directory",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "mv", "internal/sample/sample.go", "docs/sample.md")
				runGit(t, repo, "commit", "-m", "refactor: move code into docs")
			},
		},
		{
			name: "code renamed into root markdown",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "mv", "internal/sample/sample.go", "NOTES.md")
				runGit(t, repo, "commit", "-m", "refactor: move code into root markdown")
			},
		},
		{
			name: "docs renamed into code",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "mv", "docs/guide.md", "internal/sample/guide.go")
				runGit(t, repo, "commit", "-m", "refactor: move docs into code")
			},
		},
		{
			name: "lookalike paths outside docs and markdown",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, "docs-extra/info.txt", "not docs/**\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "chore: add docs-extra")
			},
		},
		{
			name: "markdown lookalike mdx",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, "README.mdx", "# Not md\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "chore: add mdx")
			},
		},
		{
			name: "hidden bare .md filename outside docs",
			setup: func(t *testing.T, repo string) {
				writeRepoFile(t, repo, ".md", "hidden\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "chore: add bare .md")
			},
		},
		{
			name: "merge queue commit for mixed PR",
			setup: func(t *testing.T, repo string) {
				runGit(t, repo, "checkout", "-b", "pr-mixed")
				writeRepoFile(t, repo, "README.md", "# Updated\n")
				writeRepoFile(t, repo, "internal/sample/sample.go", "package sample\nvar X = 1\n")
				runGit(t, repo, "add", ".")
				runGit(t, repo, "commit", "-m", "feat: mixed change")

				runGit(t, repo, "checkout", "main")
				runGit(t, repo, "checkout", "-b", "gh-readonly-queue/main/pr-2-test")
				runGit(t, repo, "merge", "--no-ff", "pr-mixed", "-m", "Merge PR mixed")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := initBaseRepo(t)
			tc.setup(t, repo)
			assertDecision(t, repo, "true")
		})
	}
}

func TestPRScopeFailsSafeOnUnavailableOrUncertainDiffs(t *testing.T) {
	t.Run("non-git directory", func(t *testing.T) {
		t.Parallel()
		assertDecision(t, t.TempDir(), "true")
	})

	t.Run("missing base ref", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		runGit(t, repo, "update-ref", "-d", defaultBaseRef)
		writeRepoFile(t, repo, "README.md", "# Docs\n")
		runGit(t, repo, "add", "README.md")
		runGit(t, repo, "commit", "-m", "docs: edit")
		assertDecision(t, repo, "true")
	})

	t.Run("missing head ref", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		assertDecision(t, repo, "true", "--head", "refs/heads/does-not-exist")
	})

	t.Run("empty diff HEAD equals base", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		assertDecision(t, repo, "true")
	})

	t.Run("unrelated histories without merge base", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		runGit(t, repo, "checkout", "--orphan", "orphan-docs")
		runGit(t, repo, "rm", "-rf", ".")
		writeRepoFile(t, repo, "README.md", "# Orphan\n")
		runGit(t, repo, "add", "README.md")
		runGit(t, repo, "commit", "-m", "docs: orphan")
		assertDecision(t, repo, "true")
	})

	t.Run("criss-cross multiple merge bases", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		runGit(t, repo, "checkout", "-b", "branch-a")
		writeRepoFile(t, repo, "docs/a.md", "a\n")
		runGit(t, repo, "add", "docs/a.md")
		runGit(t, repo, "commit", "-m", "docs: a")

		runGit(t, repo, "checkout", "main")
		runGit(t, repo, "checkout", "-b", "branch-b")
		writeRepoFile(t, repo, "docs/b.md", "b\n")
		runGit(t, repo, "add", "docs/b.md")
		runGit(t, repo, "commit", "-m", "docs: b")

		// Cross-merge A into B and B into A to create two distinct merge bases.
		runGit(t, repo, "checkout", "branch-a")
		runGit(t, repo, "merge", "--no-ff", "branch-b", "-m", "merge b into a")
		runGit(t, repo, "checkout", "branch-b")
		runGit(t, repo, "merge", "--no-ff", "branch-a^1", "-m", "merge a1 into b")

		baseSHA := runGit(t, repo, "rev-parse", "branch-b")
		runGit(t, repo, "update-ref", defaultBaseRef, baseSHA)
		runGit(t, repo, "checkout", "branch-a")
		assertDecision(t, repo, "true")
	})

	t.Run("quoted special path fails closed", func(t *testing.T) {
		t.Parallel()
		repo := initBaseRepo(t)
		writeRepoFile(t, repo, "docs/café.md", "unicode\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "docs: non-ascii path")
		assertDecision(t, repo, "true")
	})
}

func TestPRScopeOfflineBloblessPartialClone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  string
		setup func(t *testing.T, origin string) string
	}{
		{
			name: "docs-only blobless clone offline",
			want: "false",
			setup: func(t *testing.T, origin string) string {
				runGit(t, origin, "checkout", "-b", "pr-docs")
				writeRepoFile(t, origin, "docs/guide.md", "# Offline\n")
				runGit(t, origin, "add", "docs/guide.md")
				runGit(t, origin, "commit", "-m", "docs: offline test")
				return runGit(t, origin, "rev-parse", "HEAD")
			},
		},
		{
			name: "code renamed to docs blobless clone offline",
			want: "true",
			setup: func(t *testing.T, origin string) string {
				runGit(t, origin, "checkout", "-b", "pr-rename")
				runGit(t, origin, "mv", "internal/sample/sample.go", "docs/moved.md")
				runGit(t, origin, "commit", "-m", "refactor: rename code to docs")
				return runGit(t, origin, "rev-parse", "HEAD")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			origin := initBaseRepo(t)
			sha := tc.setup(t, origin)
			runGit(t, origin, "checkout", "main")

			cloneDir := filepath.Join(t.TempDir(), "clone")
			if err := os.MkdirAll(cloneDir, 0o755); err != nil {
				t.Fatalf("mkdir clone: %v", err)
			}
			runGit(t, cloneDir, "init")
			runGit(t, cloneDir, "remote", "add", "origin", "file://"+origin)
			runGit(t, cloneDir, "fetch", "--filter=blob:none", "origin", sha, "+refs/heads/main:"+defaultBaseRef)
			runGit(t, cloneDir, "checkout", "--detach", sha)
			// Point origin at a missing path so any lazy fetch fails immediately,
			// matching the credential-free classify step in Tekton.
			runGit(t, cloneDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "offline-missing.git"))

			assertDecision(t, cloneDir, tc.want)
		})
	}
}

func TestPRScopeInvalidArgumentsExit2(t *testing.T) {
	repo := initBaseRepo(t)
	for _, badArgs := range [][]string{
		{"--unknown"},
		{"extra-positional"},
		{"--base"},
		{"--result", ""},
	} {
		code, stdout, stderr, raw, exists := runScope(t, repo, badArgs...)
		if code != 2 {
			t.Errorf("args %v: expected exit 2, got %d (stdout=%q stderr=%q)", badArgs, code, stdout, stderr)
		}
		if exists {
			t.Errorf("args %v: expected no result file written, got %q", badArgs, string(raw))
		}
	}
}
