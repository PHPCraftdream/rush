package prompt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// These tests pin the #342 cacheprefix ordering guarantee: the volatile
// <env> block (cwd, git flag, platform, date, git status) must render as
// the LAST section of the coder prompt, so two prompts for the same project
// differ only in a trailing suffix and share a long common byte prefix —
// the property provider prompt caches need.
//
// Static-byte estimate (from checked-in fixtures, not real session data):
// testdata/coder_unscoped_prompt.golden is 5105 bytes; measured offsets: the
// reordered <env> block starts at byte 5027, so the new static prefix is
// ~5027 bytes (~98.5%) and the volatile env region ~78 bytes (~1.5%). In the
// pre-change fixture the same <env> block started at byte 3791 (~74% static
// prefix); `</env>` started at byte 3862 and is 7 bytes, so the old env
// region is 78 bytes (3791–3869) and only ~1236 bytes of otherwise-static
// content sat below the volatile block.

// cacheprefixPrompt renders the real embedded coder.md.tpl with the given
// volatile inputs pinned, against one shared store (same project: same
// context discovery, same skills, same config generation).
func cacheprefixPrompt(t *testing.T, store *config.ConfigStore, workingDir, date, platform string) string {
	t.Helper()
	parsed, err := time.Parse("1/2/2006", date)
	require.NoError(t, err)
	p, err := CoderPrompt(
		WithTimeFunc(func() time.Time { return parsed }),
		WithPlatform(platform),
		WithWorkingDir(workingDir),
	)
	require.NoError(t, err)
	got, err := p.Build(context.Background(), "smart-provider", "smart-model", store, store.Config(), false)
	require.NoError(t, err)
	return got
}

// commonPrefixLen returns the length of the longest shared byte prefix.
func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// seedGitRepo turns the store's (temp) working directory into an isolated
// local git repo with one committed seed file: network-free, throwaway
// identity, test temp data only. GIT_CONFIG_GLOBAL points at a throwaway
// path under the (about-to-be-initialized) repo and GIT_CONFIG_NOSYSTEM=1
// BEFORE any git command, so every git subprocess — including prompt
// getGitStatus's, which inherits the process env — neither reads nor writes
// the operator's real global/system Git config; t.Setenv restores both at
// test end. init runs with --template= so no user template hooks/config are
// copied. core.excludesFile is pinned to an empty file inside the repo's
// own .git via REPOSITORY-LOCAL config, so ignore settings can never hide
// the untracked status marker.
func seedGitRepo(t *testing.T, store *config.ConfigStore) {
	t.Helper()
	wd := store.WorkingDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(wd, ".git", "cacheprefix-throwaway-config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Pin the repository explicitly inside the temp dir: an inherited
	// GIT_DIR, GIT_INDEX_FILE or GIT_WORK_TREE (set by hooks or a parent
	// git process) must never redirect these commands to a real checkout.
	t.Setenv("GIT_DIR", filepath.Join(wd, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(wd, ".git", "index"))
	t.Setenv("GIT_WORK_TREE", wd)
	gitIn(t, wd, "init", "--template=", "-q")
	excludes := filepath.Join(wd, ".git", "cacheprefix-empty-excludes")
	require.NoError(t, os.WriteFile(excludes, nil, 0o644))
	gitIn(t, wd, "config", "core.excludesFile", excludes)
	require.NoError(t, os.WriteFile(filepath.Join(wd, "seed.txt"), []byte("seed\n"), 0o644))
	gitIn(t, wd, "add", "seed.txt")
	gitIn(t, wd, "commit", "-q", "-m", "cacheprefix seed commit")
}

// TestBuild_SameProjectDifferentVolatileInputs_CommonPrefixAndEnvLast is the
// requested table regression test: two same-project prompts whose volatile
// env inputs differ must share a common byte prefix of at least 90% of the
// shorter prompt, and the <env> block must be the last section. The table
// covers every volatile field: date, cwd, platform, GitStatus (via an
// isolated temp repo: clean tree vs an untracked marker file), and a
// combined row varying all of them at once. Each row carries p1/p2 marker
// pairs for its varied field(s); both markers are asserted exactly once,
// inside the trailing env block of their own prompt.
func TestBuild_SameProjectDifferentVolatileInputs_CommonPrefixAndEnvLast(t *testing.T) {
	cases := []struct {
		name         string
		p1wd         string
		p1date       string
		p1plat       string
		p2wd         string
		p2date       string
		p2plat       string
		p1Marker     string
		p2Marker     string
		p1PlatMarker string
		p2PlatMarker string
		withGit      bool
		dirtySecond  bool
	}{
		{
			name:         "different date",
			p1wd:         "/same/project",
			p1date:       "1/2/2026",
			p1plat:       "linux",
			p2wd:         "/same/project",
			p2date:       "3/4/2026",
			p2plat:       "linux",
			p1Marker:     "Date: 1/2/2026",
			p2Marker:     "Date: 3/4/2026",
			p1PlatMarker: "Platform: linux",
			p2PlatMarker: "Platform: linux",
		},
		{
			name:         "different working directory",
			p1wd:         "/same/project-a",
			p1date:       "1/2/2026",
			p1plat:       "linux",
			p2wd:         "/same/project-b",
			p2date:       "1/2/2026",
			p2plat:       "linux",
			p1Marker:     "Cwd: /same/project-a",
			p2Marker:     "Cwd: /same/project-b",
			p1PlatMarker: "Platform: linux",
			p2PlatMarker: "Platform: linux",
		},
		{
			name:         "different platform",
			p1wd:         "/same/project",
			p1date:       "1/2/2026",
			p1plat:       "linux",
			p2wd:         "/same/project",
			p2date:       "1/2/2026",
			p2plat:       "windows",
			p1Marker:     "Platform: linux",
			p2Marker:     "Platform: windows",
			p1PlatMarker: "Platform: linux",
			p2PlatMarker: "Platform: windows",
		},
		{
			name:         "different git status",
			p1wd:         "/same/project",
			p1date:       "1/2/2026",
			p1plat:       "linux",
			p2wd:         "/same/project",
			p2date:       "1/2/2026",
			p2plat:       "linux",
			p1Marker:     "Status: clean",
			p2Marker:     "untracked_marker.txt",
			p1PlatMarker: "Platform: linux",
			p2PlatMarker: "Platform: linux",
			withGit:      true,
			dirtySecond:  true,
		},
		{
			name:         "cwd date platform and git status all differ",
			p1wd:         "/same/project-a",
			p1date:       "1/2/2026",
			p1plat:       "linux",
			p2wd:         "/same/project-b",
			p2date:       "3/4/2026",
			p2plat:       "windows",
			p1Marker:     "Status: clean",
			p2Marker:     "untracked_marker.txt",
			p1PlatMarker: "Platform: linux",
			p2PlatMarker: "Platform: windows",
			withGit:      true,
			dirtySecond:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh store per row: same-project WITHIN the row (both
			// renders share one store, context discovery, skills and config
			// generation), while git rows get their own isolated temp repo
			// that cannot leak into other rows.
			store := testConfigStore(t)
			if tc.withGit {
				seedGitRepo(t, store)
			}

			got1 := cacheprefixPrompt(t, store, tc.p1wd, tc.p1date, tc.p1plat)
			if tc.withGit {
				require.Contains(t, got1, "Git: yes",
					"git rows must render with the repo detected")
				require.Contains(t, got1, tc.p1Marker,
					"git rows must render the clean status in the first prompt")
			}
			if tc.dirtySecond {
				require.NoError(t, os.WriteFile(
					filepath.Join(store.WorkingDir(), "untracked_marker.txt"),
					[]byte("x\n"), 0o644))
			}
			got2 := cacheprefixPrompt(t, store, tc.p2wd, tc.p2date, tc.p2plat)
			if tc.dirtySecond {
				require.Contains(t, got2, tc.p2Marker,
					"git rows must render the untracked marker in the second prompt")
			}

			// The env block must be the LAST section of each prompt: it
			// closes the render and sits after every static section.
			for i, got := range []string{got1, got2} {
				envIdx := strings.LastIndex(got, "<env>")
				require.Greater(t, envIdx, -1, "prompt %d must contain the env block", i)
				require.True(t, strings.HasPrefix(got[envIdx:], "<env>\n"),
					"prompt %d env block must start at the last <env> occurrence", i)
				require.True(t, strings.HasSuffix(strings.TrimRight(got, "\n"), "</env>"),
					"prompt %d: nothing may follow the env block but its closing tag", i)
				for _, static := range []string{"</rules>", "<available_skills>", "# Project-Specific Context", "# User context"} {
					if idx := strings.Index(got, static); idx >= 0 {
						require.Less(t, idx, envIdx,
							"prompt %d: static section %q must render before the env block", i, static)
					}
				}
			}

			// The common prefix must reach at least the opening <env> of
			// EACH prompt: all static bytes and the env opener are common.
			// (A volatile marker may itself straddle the first differing
			// byte — e.g. both prompts share the "Cwd: " prefix — so its
			// starting index can legitimately be BEFORE common; markers
			// are therefore checked for presence, distinctness and env-
			// block position (vs envIdx), never against common.)
			common := commonPrefixLen(got1, got2)
			for i, got := range []string{got1, got2} {
				envIdx := strings.LastIndex(got, "<env>")
				require.GreaterOrEqual(t, common, envIdx,
					"prompt %d: the common byte prefix must reach at least the opening <env> (got common=%d, env at %d)", i, common, envIdx)
			}
			shorter := len(got1)
			if len(got2) < shorter {
				shorter = len(got2)
			}
			require.True(t, common*10 >= shorter*9,
				"same-project prompts with different volatile inputs must share >=90%% of the shorter prompt as a common byte prefix (got common=%d of shorter=%d)", common, shorter)
			// The primary (varied-field) marker pair must always differ;
			// the platform pair occurs exactly once per prompt inside the
			// trailing env block on EVERY row, but must differ within the
			// pair only on rows that actually vary the platform (p1plat !=
			// p2plat, i.e. the dedicated and combined rows).
			require.NotEqual(t, tc.p1Marker, tc.p2Marker,
				"the row's primary volatile markers must differ")
			markerPairs := [][2]string{{tc.p1Marker, tc.p2Marker}, {tc.p1PlatMarker, tc.p2PlatMarker}}
			for pairIdx, pair := range markerPairs {
				for i, got := range []string{got1, got2} {
					marker := pair[0]
					if i == 1 {
						marker = pair[1]
					}
					require.Equal(t, 1, strings.Count(got, marker),
						"prompt %d must contain its volatile marker exactly once", i)
					require.GreaterOrEqual(t, strings.Index(got, marker), strings.LastIndex(got, "<env>"),
						"prompt %d: its volatile marker must render inside the trailing env block", i)
				}
				if pairIdx == 0 || tc.p1plat != tc.p2plat {
					require.NotEqual(t, pair[0], pair[1],
						"this row's p1/p2 markers must differ within the pair")
				}
			}
			if tc.p1plat != tc.p2plat {
				require.NotEqual(t, tc.p1plat, tc.p2plat,
					"platform-varying rows must set explicitly different platform values")
			}
			require.NotEqual(t, got1, got2,
				"the two prompts must differ (their volatile inputs differ)")
		})
	}
}

// TestBuild_IdenticalVolatileInputs_ByteIdentical pins the other half of the
// cache contract: two same-project prompts whose volatile inputs are
// IDENTICAL must be byte-identical for their whole length — env last means
// the identical env no longer has to match around a mid-prompt block.
func TestBuild_IdenticalVolatileInputs_ByteIdentical(t *testing.T) {
	store := testConfigStore(t)

	got1 := cacheprefixPrompt(t, store, "/same/project", "1/2/2026", "linux")
	got2 := cacheprefixPrompt(t, store, "/same/project", "1/2/2026", "linux")
	require.Equal(t, got1, got2,
		"same project, identical volatile inputs: prompts must be byte-identical")
}

// gitIn runs a local, network-free git command inside dir with throwaway
// author identity (test temp data only; never touches any real repository
// or remote).
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := platform.Command(context.Background(), "git", append([]string{
		"-c", "user.email=cacheprefix-test@example.invalid",
		"-c", "user.name=cacheprefix-test",
		"-c", "commit.gpgsign=false",
	}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, out)
}
