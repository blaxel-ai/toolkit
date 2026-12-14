package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blaxel-ai/toolkit/cli/agentsetup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setUpForUninstall(t *testing.T) (uninstallOptions, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	for _, dir := range []string{".claude", ".cursor"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0755))
	}
	_, err := agentsetup.InstallSkillsArchive(buildSkillsArchive(t, testSkillsEntries()), home, noEnv,
		agentsetup.DetectedSetupAgents(home, noEnv), time.Now())
	require.NoError(t, err)
	var commands []fakeCommand
	mcp := testMCPEnv(home, map[string]string{}, &commands, "", nil)
	writeTestFile(t, filepath.Join(home, ".cursor", "mcp.json"), `{"mcpServers":{"mine":{"url":"https://example.com/mcp"}}}`)
	servers := []agentsetup.MCPServer{agentsetup.ResourceMCPServer("/opt/blaxel/bin/bl"), agentsetup.DocsMCPServer()}
	for _, id := range []string{"claude-code", "cursor"} {
		require.NoError(t, agentsetup.ConfigureAgentMCP(context.Background(), mcp, agentsetup.MCPTargets[id], servers).Err)
	}
	var out bytes.Buffer
	return uninstallOptions{home: home, env: noEnv, mcp: mcp, out: &out, in: strings.NewReader("")}, &out
}

func homeFiles(t *testing.T, home string) []string {
	t.Helper()
	var files []string
	require.NoError(t, filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			files = append(files, strings.TrimPrefix(path, home))
		}
		return err
	}))
	return files
}

func TestUninstallOnAFreshHomeHasNothingToRemove(t *testing.T) {
	home := t.TempDir()
	var out bytes.Buffer
	var commands []fakeCommand
	options := uninstallOptions{home: home, env: noEnv, mcp: testMCPEnv(home, map[string]string{}, &commands, "", nil), out: &out, in: strings.NewReader("")}
	require.NoError(t, runUninstall(context.Background(), options), "nothing to remove needs neither a terminal nor --yes")
	assert.Empty(t, homeFiles(t, home))
	assert.False(t, agentsetup.HeldByUninstall(home))
	text := out.String()
	assert.Contains(t, text, "Nothing to remove")
	assert.Contains(t, text, "To remove the bl CLI as well: "+uninstallDocsURL)
	assert.NotContains(t, text, "Restart")
}

func TestUninstallDryRunChangesNothing(t *testing.T) {
	options, out := setUpForUninstall(t)
	options.dryRun = true
	before := homeFiles(t, options.home)
	claudeJSON := readTestFile(t, filepath.Join(options.home, ".claude.json"))
	require.NoError(t, runUninstall(context.Background(), options))
	assert.Equal(t, before, homeFiles(t, options.home))
	assert.Equal(t, claudeJSON, readTestFile(t, filepath.Join(options.home, ".claude.json")))
	text := out.String()
	for _, expected := range []string{
		"bl uninstall removes:",
		"  Skills\n    " + filepath.Join("~", ".claude", "skills", "blaxel-cli") + "  ",
		"    " + filepath.Join("~", ".agents", "skills", "blaxel-cli") + "\n",
		"    " + filepath.Join("~", ".agents", ".skill-lock.json") + "  entries for blaxel-cli and blaxel-sdk\n",
		"  MCP servers\n    " + filepath.Join("~", ".claude.json") + "  blaxel, blaxel-docs\n    " + filepath.Join("~", ".cursor", "mcp.json") + "  blaxel, blaxel-docs\n" +
			"  Automatic updates\n    " + filepath.Join("~", ".blaxel", "skills", "state.json") + "  off until bl setup\n",
		"Dry run: nothing was removed.",
		"To remove the bl CLI as well: " + uninstallDocsURL + "\n",
	} {
		assert.Contains(t, text, expected)
	}
	assert.NotContains(t, text, "bl upgrade adds")
}

func TestUninstallWithoutATerminalNeedsYes(t *testing.T) {
	options, out := setUpForUninstall(t)
	before := homeFiles(t, options.home)
	require.ErrorIs(t, runUninstall(context.Background(), options), errUninstallIncomplete)
	assert.Equal(t, before, homeFiles(t, options.home))
	assert.Contains(t, out.String(), "bl uninstall removes:")
	assert.Contains(t, out.String(), "Nothing was removed. To remove these, run: bl uninstall --yes")
	assert.NotContains(t, out.String(), "[y/N]")
}

func TestUninstallAsksInATerminal(t *testing.T) {
	options, out := setUpForUninstall(t)
	options.interactive = true
	before := homeFiles(t, options.home)
	options.in = strings.NewReader("n\n")
	require.NoError(t, runUninstall(context.Background(), options))
	assert.Equal(t, before, homeFiles(t, options.home))
	assert.Contains(t, out.String(), "Remove these? [y/N] Nothing was removed.")

	out.Reset()
	options.in = strings.NewReader("y\n")
	require.NoError(t, runUninstall(context.Background(), options))
	assert.Contains(t, out.String(), "Removed:")
	assert.NoDirExists(t, filepath.Join(options.home, ".agents", "skills", "blaxel-cli"))
}

func TestUninstallYesRemovesEverythingSetupWrote(t *testing.T) {
	options, out := setUpForUninstall(t)
	options.yes = true
	require.NoError(t, runUninstall(context.Background(), options))
	home := options.home
	assert.Equal(t, []string{
		filepath.Join(string(filepath.Separator)+".blaxel", "skills", "state.json"),
		filepath.Join(string(filepath.Separator)+".blaxel", "skills", "update.lock"),
		string(filepath.Separator) + ".claude.json",
		filepath.Join(string(filepath.Separator)+".cursor", "mcp.json"),
	}, homeFiles(t, home))
	assert.JSONEq(t, `{"mcpServers":{"mine":{"url":"https://example.com/mcp"}}}`, readTestFile(t, filepath.Join(home, ".cursor", "mcp.json")))
	assert.JSONEq(t, `{"mcpServers":{}}`, readTestFile(t, filepath.Join(home, ".claude.json")))
	text := out.String()
	assert.Contains(t, text, "Removed:\n  Skills\n")
	assert.Contains(t, text, "Restart your coding agents")
	assert.Contains(t, text, "CLI upgrades leave them out until you run bl setup, which adds them back.")
	assert.NotContains(t, text, "Not removed")
	assert.True(t, agentsetup.HeldByUninstall(home))

	out.Reset()
	require.NoError(t, runUninstall(context.Background(), options))
	assert.Contains(t, out.String(), "Nothing to remove")
	assert.Contains(t, out.String(), "To remove the bl CLI as well:")
}

func TestUninstallSkipFlags(t *testing.T) {
	options, out := setUpForUninstall(t)
	options.yes, options.skipSkills = true, true
	require.NoError(t, runUninstall(context.Background(), options))
	assert.DirExists(t, filepath.Join(options.home, ".agents", "skills", "blaxel-cli"))
	assert.Nil(t, agentsetup.MCPTargets["claude-code"].Entry(options.mcp, "blaxel"))
	assert.True(t, agentsetup.HeldByUninstall(options.home))
	assert.Contains(t, out.String(), "CLI upgrades leave them out until you run bl setup")

	options, out = setUpForUninstall(t)
	options.yes, options.skipMCP = true, true
	require.NoError(t, runUninstall(context.Background(), options))
	assert.NoDirExists(t, filepath.Join(options.home, ".agents", "skills", "blaxel-cli"))
	assert.NotNil(t, agentsetup.MCPTargets["claude-code"].Entry(options.mcp, "blaxel"))
	assert.True(t, agentsetup.HeldByUninstall(options.home))
	assert.Contains(t, out.String(), "CLI upgrades leave them out until you run bl setup")
}

func TestUninstallKeepsSkillsAndMCPOffUntilSetup(t *testing.T) {
	options, _ := setUpForUninstall(t)
	options.yes = true
	require.NoError(t, runUninstall(context.Background(), options))
	home := options.home
	cursorFile, claudeFile := filepath.Join(home, ".cursor", "mcp.json"), filepath.Join(home, ".claude.json")
	cursor, claude := readTestFile(t, cursorFile), readTestFile(t, claudeFile)
	require.True(t, agentsetup.HeldByUninstall(home))

	recorder := &setupRecorder{}
	refresh := testSetupOptions(t, home, map[string]string{mcpInstallEnv: "true", agentsetup.SkillsInstallEnv: "true"}, recorder)
	runSetupRefresh(context.Background(), refresh)
	assert.Empty(t, recorder.skillsAgents)
	assert.Equal(t, cursor, readTestFile(t, cursorFile))
	assert.Equal(t, claude, readTestFile(t, claudeFile))
	assert.Contains(t, recorder.text(t), "skills skipped; MCP skipped")

	skipped := testSetupOptions(t, home, map[string]string{}, &setupRecorder{})
	skipped.skipMCP, skipped.skipSkills = true, true
	require.NoError(t, runSetup(context.Background(), skipped))
	assert.True(t, agentsetup.HeldByUninstall(home), "a setup that adds nothing keeps the hold")

	failing := testSetupOptions(t, home, map[string]string{}, &setupRecorder{})
	failing.installSkills = func(context.Context, []agentsetup.SkillsAgent) (agentsetup.SkillsInstallResult, error) {
		return agentsetup.SkillsInstallResult{}, errors.New("archive unavailable")
	}
	require.Error(t, runSetup(context.Background(), failing))
	assert.True(t, agentsetup.HeldByUninstall(home), "a failed install keeps the hold")

	recorder = &setupRecorder{}
	setup := testSetupOptions(t, home, map[string]string{}, recorder)
	require.NoError(t, runSetup(context.Background(), setup))
	assert.NotEmpty(t, recorder.skillsAgents)
	assert.NotNil(t, agentsetup.MCPTargets["cursor"].Entry(setup.mcp, "blaxel"))
	assert.NotNil(t, agentsetup.MCPTargets["cursor"].Entry(setup.mcp, "mine"))
	assert.NotNil(t, agentsetup.MCPTargets["claude-code"].Entry(setup.mcp, "blaxel-docs"))
	assert.False(t, agentsetup.HeldByUninstall(home))
	state, err := agentsetup.ReadSkillsUpdateState(home)
	require.NoError(t, err)
	assert.Empty(t, agentsetup.SkillsUpdateDisabled(state, noEnv))
}

func TestUninstallKeepsSkillsOffWithTheUsersUpdatesChoice(t *testing.T) {
	disabled := false
	for _, before := range []bool{true, false} {
		name := "autoupdate off after uninstall"
		if before {
			name = "autoupdate off before uninstall"
		}
		t.Run(name, func(t *testing.T) {
			options, _ := setUpForUninstall(t)
			home := options.home
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			if before {
				require.NoError(t, agentsetup.SetSkillsAutoUpdate(context.Background(), false))
			}
			options.yes = true
			require.NoError(t, runUninstall(context.Background(), options))
			if !before {
				require.NoError(t, agentsetup.SetSkillsAutoUpdate(context.Background(), false))
			}
			require.True(t, agentsetup.HeldByUninstall(home))

			recorder := &setupRecorder{}
			runSetupRefresh(context.Background(), testSetupOptions(t, home, map[string]string{agentsetup.SkillsInstallEnv: "true"}, recorder))
			assert.Empty(t, recorder.skillsAgents)

			recorder = &setupRecorder{}
			require.NoError(t, runSetup(context.Background(), testSetupOptions(t, home, map[string]string{}, recorder)))
			assert.NotEmpty(t, recorder.skillsAgents)
			assert.False(t, agentsetup.HeldByUninstall(home))
			state, err := agentsetup.ReadSkillsUpdateState(home)
			require.NoError(t, err)
			assert.Equal(t, &disabled, state.AutoUpdate, "the user's choice stays")
		})
	}
}

func TestSetupKeepsTheUsersSkillsUpdatesChoice(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude"), 0755))
	disabled := false
	require.NoError(t, agentsetup.WriteSkillsUpdateState(home, agentsetup.SkillsUpdateState{AutoUpdate: &disabled}))
	recorder := &setupRecorder{}
	require.NoError(t, runSetup(context.Background(), testSetupOptions(t, home, map[string]string{}, recorder)))
	assert.NotEmpty(t, recorder.skillsAgents, "setup still installs the skills")
	state, err := agentsetup.ReadSkillsUpdateState(home)
	require.NoError(t, err)
	assert.Equal(t, agentsetup.SkillsUpdateState{AutoUpdate: &disabled}, state)
}

func TestUninstallSkipsStartupWork(t *testing.T) {
	assert.Nil(t, homebrewRefreshFor([]string{"uninstall"}, func() {}), "no refresh right before removing")
	assert.Nil(t, homebrewRefreshFor([]string{"--skip-version-warning", "uninstall", "--yes"}, func() {}))
}
