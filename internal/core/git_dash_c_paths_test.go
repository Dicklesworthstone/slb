package core

import (
	"path/filepath"
	"testing"
)

// #36: a relative path in `git -C <dir> ...` is resolved by Git in <dir>, not
// in the caller's directory. A rule written for the file Git actually writes
// must match wherever the session's working directory is, and a rule written
// for the caller-relative reading must keep matching.
func TestGitDashCRelativePathsResolveInTheDashCDirectoryIssue36(t *testing.T) {
	e := NewPatternEngine()
	if err := e.AddPattern(RiskTierCaution, `--output=/r/repo/c01\.patch`, "repo patch", "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, cmd, cwd string
	}{
		{"absolute -C from a subdirectory", "git -C /r/repo diff --output=./c01.patch HEAD~1", "/r/repo/sub"},
		{"absolute -C from elsewhere", "git -C /r/repo diff --output=./c01.patch HEAD~1", "/tmp"},
		{"relative -C", "git -C .. diff --output=./c01.patch HEAD~1", "/r/repo/sub"},
		{"chained -C", "git -C /r -C repo diff --output=./c01.patch HEAD~1", "/elsewhere"},
		{"absolute -C restarts the chain", "git -C /x -C /r/repo diff --output=./c01.patch HEAD~1", "/elsewhere"},
		{"no-pager between options", "git --no-pager -C /r/repo diff --output=./c01.patch", "/r/repo/sub"},
		{"compound command", "cd /tmp && git -C /r/repo diff --output=./c01.patch", "/r/repo/sub"},
		{"from the -C directory itself", "git -C /r/repo diff --output=./c01.patch HEAD~1", "/r/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := e.ClassifyCommand(tc.cmd, tc.cwd)
			if result.Tier != RiskTierCaution || !result.NeedsApproval {
				t.Fatalf("%q in %s: tier %q pattern %q, want caution", tc.cmd, tc.cwd, result.Tier, result.MatchedPattern)
			}
		})
	}
}

func TestGitDashCKeepsTheCallerRelativeReadingIssue36(t *testing.T) {
	e := NewPatternEngine()
	if err := e.AddPattern(RiskTierCaution, `--output=/r/repo/sub/c01\.patch`, "caller-relative", "test"); err != nil {
		t.Fatal(err)
	}
	result := e.ClassifyCommand("git -C /r/repo diff --output=./c01.patch HEAD~1", "/r/repo/sub")
	if result.Tier != RiskTierCaution {
		t.Fatalf("tier %q pattern %q: the caller-relative reading must still be checked", result.Tier, result.MatchedPattern)
	}
}

func TestGitDashCDirectoryIsFoldedStaticallyIssue36(t *testing.T) {
	for _, tc := range []struct {
		tokens []string
		dir    string
		ok     bool
	}{
		{[]string{"git", "-C", "/r/repo", "diff"}, "/r/repo", true},
		{[]string{"git", "-C", "a", "-C", "b", "status"}, filepath.Join("a", "b"), true},
		{[]string{"git", "-C", "a", "-C", "/abs", "status"}, "/abs", true},
		{[]string{"git", "-C", "", "status"}, "", false},
		{[]string{"git", "-C", "$REPO", "status"}, "", false},
		{[]string{"git", "--git-dir=/x/.git", "-C", "/r", "log"}, "/r", true},
		{[]string{"git", "-c", "core.pager=cat", "-C", "/r", "log"}, "/r", true},
		{[]string{"git", "diff", "-C", "/not/global"}, "", false},
		{[]string{"git", "--unknown", "-C", "/r", "log"}, "", false},
		{[]string{"ls", "-C", "/r"}, "", false},
	} {
		dir, ok := gitDashCDirectory(tc.tokens)
		if dir != tc.dir || ok != tc.ok {
			t.Errorf("gitDashCDirectory(%q) = %q, %v; want %q, %v", tc.tokens, dir, ok, tc.dir, tc.ok)
		}
	}
}
