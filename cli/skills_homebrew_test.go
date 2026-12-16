package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/blaxel-ai/toolkit/cli/agentsetup"
	"github.com/stretchr/testify/require"
)

func isolatedSkillsHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(agentsetup.SkillsInstallEnv, "true")
	return home
}

func createSkillsKeg(t *testing.T, prefix, version string) string {
	t.Helper()
	binary := filepath.Join(prefix, "Cellar", "blaxel", version, "bin", "blaxel")
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0755))
	require.NoError(t, os.WriteFile(binary, []byte("binary fixture"), 0755))
	return binary
}

func TestSetupHomebrewSkillsOncePerVersion(t *testing.T) {
	home := isolatedSkillsHome(t)
	prefix := t.TempDir()
	binary := createSkillsKeg(t, prefix, "1.2.3")
	link := filepath.Join(prefix, "bl")
	createSkillsSymlink(t, binary, link)
	calls := 0
	install := func() { calls++ }
	setupHomebrewRefresh(link, install)
	setupHomebrewRefresh(link, install)
	require.Equal(t, 1, calls)
	require.FileExists(t, filepath.Join(home, ".blaxel", "setup", "homebrew", "1.2.3"))
	next := createSkillsKeg(t, prefix, "1.2.4")
	require.NoError(t, os.Remove(link))
	createSkillsSymlink(t, next, link)
	setupHomebrewRefresh(link, install)
	setupHomebrewRefresh(link, install)
	require.Equal(t, 2, calls)
	require.FileExists(t, filepath.Join(home, ".blaxel", "setup", "homebrew", "1.2.4"))
}

func TestSetupHomebrewSkillsDisabledDoesNotConsumeAttempt(t *testing.T) {
	for _, mode := range []string{"disabled", "ci"} {
		t.Run(mode, func(t *testing.T) {
			home := isolatedSkillsHome(t)
			binary := createSkillsKeg(t, t.TempDir(), "1.2.3")
			if mode == "disabled" {
				t.Setenv(agentsetup.SkillsInstallEnv, "false")
				t.Setenv(mcpInstallEnv, "false")
			} else {
				t.Setenv(agentsetup.SkillsInstallEnv, "")
				t.Setenv("CI", "true")
			}
			calls := 0
			setupHomebrewRefresh(binary, func() { calls++ })
			require.Zero(t, calls)
			require.NoDirExists(t, filepath.Join(home, ".blaxel"))
			t.Setenv(agentsetup.SkillsInstallEnv, "true")
			t.Setenv(mcpInstallEnv, "true")
			setupHomebrewRefresh(binary, func() { calls++ })
			require.Equal(t, 1, calls)
		})
	}
}

func TestSetupHomebrewSkillsFailedAttemptIsNotRepeated(t *testing.T) {
	home := isolatedSkillsHome(t)
	binary := createSkillsKeg(t, t.TempDir(), "1.2.3")
	calls := 0
	// The callback cannot return errors: a failed installer simply returns.
	failedInstall := func() {
		calls++
		require.FileExists(t, filepath.Join(home, ".blaxel", "setup", "homebrew", "1.2.3"))
	}
	setupHomebrewRefresh(binary, failedInstall)
	setupHomebrewRefresh(binary, failedInstall)
	require.Equal(t, 1, calls)
}

func TestSetupHomebrewSkillsStateFailureSkipsInstall(t *testing.T) {
	home := isolatedSkillsHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".blaxel"), []byte("not a directory"), 0600))
	binary := createSkillsKeg(t, t.TempDir(), "1.2.3")
	calls := 0
	setupHomebrewRefresh(binary, func() { calls++ })
	require.Zero(t, calls)
}

func TestSetupHomebrewSkillsIgnoresOtherInstallations(t *testing.T) {
	home := isolatedSkillsHome(t)
	binary := filepath.Join(t.TempDir(), "blaxel")
	require.NoError(t, os.WriteFile(binary, nil, 0755))
	setupHomebrewRefresh(binary, func() { t.Fatal("installer called for non-Homebrew binary") })
	setupHomebrewRefresh(binary+"-missing", func() { t.Fatal("installer called for missing binary") })
	require.NoDirExists(t, filepath.Join(home, ".blaxel"))
}

func TestClaimSkillsInstallConcurrent(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "nested", "state", "1.2.3")
	var claims atomic.Int32
	var wg sync.WaitGroup
	errors := make(chan error, 32)
	start := make(chan struct{})
	for i := 0; i < cap(errors); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claimed, err := claimSkillsInstall(marker)
			if err != nil {
				errors <- err
			}
			if claimed {
				claims.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, claims.Load())
	require.FileExists(t, marker)
}

func createSkillsSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" {
		t.Skipf("symlinks require Windows privileges: %v", err)
	}
	require.NoError(t, err)
}

func TestHomebrewRefreshFor(t *testing.T) {
	refreshed := 0
	refresh := func() { refreshed++ }
	// bl skills installs skills only, so the MCP refresh stays pending too.
	for _, args := range [][]string{{"mcp"}, {"--workspace", "w", "mcp"}, {"upgrade"}, {"__complete", "get", ""}, {"skills", "install"}} {
		require.Nil(t, homebrewRefreshFor(args, refresh), args)
	}
	// bl setup sets up skills and MCP by itself: record the keg only.
	for _, args := range [][]string{{"setup"}, {"-w", "mcp", "setup", "--yes"}} {
		install := homebrewRefreshFor(args, refresh)
		require.NotNil(t, install, args)
		install()
	}
	require.Zero(t, refreshed)
	// A flag value or argument naming those commands is not the command.
	for _, args := range [][]string{{"get", "mcp"}, {"-w", "upgrade", "get", "agents"}, {"new", "mcp"}, {"get", "agents"}} {
		install := homebrewRefreshFor(args, refresh)
		require.NotNil(t, install, args)
		install()
	}
	require.Equal(t, 4, refreshed)
}

// newHomebrewOffer is a Homebrew keg, a home with Codex and Cursor, and setup
// options that record what would be installed.
func newHomebrewOffer(t *testing.T) (string, string, setupOptions, *setupRecorder) {
	t.Helper()
	home := t.TempDir()
	for _, dir := range []string{".codex", ".cursor"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0755))
	}
	binary := createSkillsKeg(t, t.TempDir(), "1.2.3")
	recorder := &setupRecorder{}
	options := testSetupOptions(t, home, map[string]string{}, recorder)
	return home, binary, options, recorder
}

func offerMarker(home string) string {
	return filepath.Join(home, ".blaxel", "setup", "homebrew", "offered")
}

func TestHomebrewOfferAllowedOnlyForSomeoneAtATerminal(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	require.True(t, homebrewOfferAllowed([]string{"get", "agents"}, noEnv, true))
	require.True(t, homebrewOfferAllowed([]string{"get", "mcp"}, noEnv, true), "an argument is not the command")
	require.True(t, homebrewOfferAllowed(nil, noEnv, true))
	require.False(t, homebrewOfferAllowed([]string{"get", "agents"}, noEnv, false), "no terminal")
	for _, values := range []map[string]string{
		{"CI": "true"},
		{"CLAUDECODE": "1"},
		{"CURSOR_AGENT": "1"},
		{"CODEX_SANDBOX": "seatbelt"},
		{"BL_INSTALL_SETUP": "false"},
		{agentsetup.SkillsInstallEnv: "false", mcpInstallEnv: "false"},
	} {
		require.False(t, homebrewOfferAllowed([]string{"get", "agents"}, env(values), true), values)
	}
	for _, args := range [][]string{{"mcp"}, {"-w", "w", "mcp"}, {"setup"}, {"skills", "install"}, {"upgrade"}, {"version"}, {"help"},
		{"completion", "zsh"}, {"__complete", "get", ""}, {"--help"}, {"get", "-h"}, {"--version"}} {
		require.False(t, homebrewOfferAllowed(args, noEnv, true), args)
	}
}

func TestAskHomebrewSetupYesByDefault(t *testing.T) {
	home, binary, options, recorder := newHomebrewOffer(t)
	require.True(t, askHomebrewSetup(binary, options, strings.NewReader("\n"), func() bool { return false }))
	text := recorder.text(t)
	require.Contains(t, text, "Blaxel can add its agent skills and MCP servers to Codex and Cursor.")
	require.Contains(t, text, "[Y/n]")
	require.Contains(t, text, "Blaxel added to your coding agents: 2 skills installed; MCP 4 added")
	require.Contains(t, text, "Run bl login")
	require.Len(t, recorder.skillsAgents, 1)
	for _, agent := range []string{"codex", "cursor"} {
		require.NotNil(t, agentsetup.MCPTargets[agent].Entry(options.mcp, "blaxel"), agent)
		require.NotNil(t, agentsetup.MCPTargets[agent].Entry(options.mcp, "blaxel-docs"), agent)
	}
	require.FileExists(t, offerMarker(home))
	// Asked once.
	require.False(t, askHomebrewSetup(binary, options, strings.NewReader("\n"), func() bool { return false }))
}

func TestAskHomebrewSetupNoAddsNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "no\n", "", "whatever\n"} {
		t.Run(answer, func(t *testing.T) {
			home, binary, options, recorder := newHomebrewOffer(t)
			require.True(t, askHomebrewSetup(binary, options, strings.NewReader(answer), func() bool { return true }))
			require.Contains(t, recorder.text(t), "Nothing was added. Run bl setup")
			require.Empty(t, recorder.skillsAgents)
			for _, agent := range []string{"codex", "cursor"} {
				require.Nil(t, agentsetup.MCPTargets[agent].Entry(options.mcp, "blaxel"), agent)
			}
			require.NoDirExists(t, filepath.Join(home, ".agents"))
			require.FileExists(t, offerMarker(home), "a no is not asked again")
			require.False(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
			require.Empty(t, recorder.skillsAgents)
		})
	}
}

func TestAskHomebrewSetupKeepsWhatFollowsTheAnswer(t *testing.T) {
	_, binary, options, _ := newHomebrewOffer(t)
	in := strings.NewReader("n\nnext input\n")
	askHomebrewSetup(binary, options, in, func() bool { return true })
	rest, err := io.ReadAll(in)
	require.NoError(t, err)
	require.Equal(t, "next input\n", string(rest))
}

func TestAskHomebrewSetupHonorsAPartTurnedOff(t *testing.T) {
	_, binary, options, recorder := newHomebrewOffer(t)
	options.env = func(key string) string {
		if key == mcpInstallEnv {
			return "false"
		}
		return ""
	}
	require.True(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.Len(t, recorder.skillsAgents, 1)
	require.Nil(t, agentsetup.MCPTargets["codex"].Entry(options.mcp, "blaxel"))
	require.NotContains(t, recorder.text(t), "Run bl login")
}

func TestAskHomebrewSetupSkipsUsersWhoAlreadyHaveBlaxel(t *testing.T) {
	home, binary, options, recorder := newHomebrewOffer(t)
	writeTestFile(t, filepath.Join(home, ".cursor", "mcp.json"), hostedCursorConfig)
	require.False(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.Empty(t, recorder.text(t))
	require.FileExists(t, offerMarker(home), "never asked later either")
}

func TestAskHomebrewSetupWaitsForACodingAgent(t *testing.T) {
	home := t.TempDir()
	binary := createSkillsKeg(t, t.TempDir(), "1.2.3")
	recorder := &setupRecorder{}
	options := testSetupOptions(t, home, map[string]string{}, recorder)
	require.False(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.NoFileExists(t, offerMarker(home), "asked once an agent is installed")
	require.NoDirExists(t, filepath.Join(home, ".agents"))
}

func TestAskHomebrewSetupOnlyFromHomebrew(t *testing.T) {
	home, _, options, recorder := newHomebrewOffer(t)
	binary := filepath.Join(t.TempDir(), "bin", "bl")
	writeTestFile(t, binary, "binary fixture")
	require.False(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.Empty(t, recorder.text(t))
	require.NoFileExists(t, offerMarker(home))
}

func TestHomebrewOfferNeedsTheQuestionOnATerminal(t *testing.T) {
	only := func(streams ...*os.File) func(int) bool {
		return func(fd int) bool {
			return slices.ContainsFunc(streams, func(stream *os.File) bool { return int(stream.Fd()) == fd })
		}
	}
	require.True(t, homebrewOfferTerminal(only(os.Stdin, os.Stdout, os.Stderr)))
	require.False(t, homebrewOfferTerminal(only(os.Stdin, os.Stdout)), "stderr redirected: the question would be invisible")
	require.False(t, homebrewOfferTerminal(only(os.Stdout, os.Stderr)))
	require.False(t, homebrewOfferTerminal(only(os.Stdin, os.Stderr)))
}

// A saved autoupdate off stops automatic updates, not an install the user
// approves, and the preference stays saved.
func TestAskHomebrewSetupInstallsSkillsDespiteAutoupdateOff(t *testing.T) {
	home, binary, options, recorder := newHomebrewOffer(t)
	off := false
	require.NoError(t, agentsetup.WriteSkillsUpdateState(home, agentsetup.SkillsUpdateState{AutoUpdate: &off}))
	require.True(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.Len(t, recorder.skillsAgents, 1)
	state, err := agentsetup.ReadSkillsUpdateState(home)
	require.NoError(t, err)
	require.NotNil(t, state.AutoUpdate)
	require.False(t, *state.AutoUpdate)

	// An automatic refresh still respects it.
	recorder.skillsAgents = nil
	runSetupRefresh(context.Background(), options)
	require.Empty(t, recorder.skillsAgents)
}

func TestAskHomebrewSetupSkipsAgentsWithTheBlaxelPlugin(t *testing.T) {
	home, binary, options, recorder := newHomebrewOffer(t)
	plugin := filepath.Join(home, "plugin", "blaxel")
	writeTestFile(t, filepath.Join(home, ".claude", "plugins", "installed_plugins.json"),
		`{"plugins":{"blaxel@blaxel":[{"installPath":`+strconv.Quote(plugin)+`}]}}`)
	writeTestFile(t, filepath.Join(plugin, ".mcp.json"), `{"mcpServers":{"blaxel":{"url":"https://api.blaxel.ai/v0/mcp"}}}`)
	require.False(t, askHomebrewSetup(binary, options, strings.NewReader("y\n"), func() bool { return true }))
	require.Empty(t, recorder.text(t))
	require.Nil(t, agentsetup.MCPTargets["claude-code"].Entry(options.mcp, "blaxel-docs"))
	require.FileExists(t, offerMarker(home))
}
