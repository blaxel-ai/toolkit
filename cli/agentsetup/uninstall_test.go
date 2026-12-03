package agentsetup

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			target, err := os.Readlink(path)
			files[path] = "link:" + target
			return err
		}
		if !entry.IsDir() {
			data, err := os.ReadFile(path)
			files[path] = string(data)
			return err
		}
		return nil
	}))
	return files
}

func planMCPUninstall(t *testing.T, e MCPEnv) UninstallPlan {
	t.Helper()
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: e.Home, Env: e.Env, MCP: e, SkipSkills: true})
	require.NoError(t, err)
	if n := len(plan.Remove); n > 0 {
		require.Equal(t, holdItem(e.Home), plan.Remove[n-1])
		plan.Remove = plan.Remove[:n-1]
	}
	return plan
}

func holdItem(home string) UninstallItem {
	return UninstallItem{Group: UninstallGroupHold, Path: skillsUpdateStatePath(home), Detail: "off until bl setup"}
}

func runUninstallPlan(t *testing.T, plan UninstallPlan) {
	t.Helper()
	items, err := plan.Run(context.Background())
	require.NoError(t, err)
	for _, item := range items {
		require.NoError(t, item.Err, item.Path)
	}
}

func itemDetails(items []UninstallItem) map[string]string {
	details := map[string]string{}
	for _, item := range items {
		details[item.Path] = item.Detail
	}
	return details
}

func TestUninstallRemovesWhatSetupWroteForEveryAgent(t *testing.T) {
	ids := make([]string, 0, len(MCPTargets))
	for id := range MCPTargets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	other := MCPServer{Name: "other", Command: []string{"/usr/local/bin/other", "serve"}}
	for _, id := range ids {
		target := MCPTargets[id]
		servers := []MCPServer{testResourceServer, testDocsServer}
		expected := "blaxel, blaxel-docs"
		if target.localOnly {
			servers, expected = servers[:1], "blaxel"
		}
		t.Run(id+"/fresh", func(t *testing.T) {
			var commands []fakeCommand
			e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
			result := ConfigureAgentMCP(context.Background(), e, target, servers)
			require.NoError(t, result.Err)
			require.Len(t, result.Added, len(servers))
			plan := planMCPUninstall(t, e)
			assert.Equal(t, map[string]string{target.File(e): expected}, itemDetails(plan.Remove))
			assert.Empty(t, plan.Keep)
			runUninstallPlan(t, plan)
			assert.Nil(t, target.Entry(e, "blaxel"))
			assert.Nil(t, target.Entry(e, "blaxel-docs"))
			assert.Empty(t, planMCPUninstall(t, e).Remove)
		})
		t.Run(id+"/shared", func(t *testing.T) {
			var commands []fakeCommand
			e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
			require.NoError(t, target.write(context.Background(), e, other, false))
			require.NoError(t, ConfigureAgentMCP(context.Background(), e, target, servers).Err)
			runUninstallPlan(t, planMCPUninstall(t, e))
			assert.Nil(t, target.Entry(e, "blaxel"))
			assert.Nil(t, target.Entry(e, "blaxel-docs"))
			assert.NotNil(t, target.Entry(e, "other"), "the agent's other servers stay")
			assert.Empty(t, commands)
		})
		t.Run(id+"/yours", func(t *testing.T) {
			var commands []fakeCommand
			e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
			yours := []MCPServer{{Name: "blaxel", Command: []string{"/usr/local/bin/my-wrapper", "mcp"}}}
			if !target.localOnly {
				yours = append(yours, MCPServer{Name: "blaxel-docs", URL: "https://docs.example.com/mcp"})
			}
			for _, server := range yours {
				require.NoError(t, target.write(context.Background(), e, server, false))
			}
			before := readTestFile(t, target.File(e))
			plan := planMCPUninstall(t, e)
			assert.Empty(t, plan.Remove, "servers with the Blaxel names that setup did not write are kept")
			assert.Len(t, plan.Keep, len(yours))
			runUninstallPlan(t, plan)
			assert.Equal(t, before, readTestFile(t, target.File(e)))
		})
	}
}

func TestUninstallKeepsChangedEntries(t *testing.T) {
	for _, fixture := range []struct{ name, target, config string }{
		{"extra argument", "cursor", `{"mcpServers":{"blaxel":{"command":"/opt/blaxel/bin/bl","args":["mcp","--workspace","prod"]}}}`},
		{"env", "cursor", `{"mcpServers":{"blaxel":{"command":"/opt/blaxel/bin/bl","args":["mcp"],"env":{"BL_WORKSPACE":"prod"}}}}`},
		{"relative command", "cursor", `{"mcpServers":{"blaxel":{"command":"bl","args":["mcp"]}}}`},
		{"other binary", "cursor", `{"mcpServers":{"blaxel":{"command":"/opt/blaxel/bin/blx","args":["mcp"]}}}`},
		{"docs headers", "cursor", `{"mcpServers":{"blaxel-docs":{"url":"https://docs.blaxel.ai/mcp","headers":{"X":"1"}}}}`},
		{"disabled", "opencode", `{"mcp":{"blaxel":{"type":"local","command":["/opt/blaxel/bin/bl","mcp"],"enabled":false}}}`},
		{"hosted with query", "cursor", `{"mcpServers":{"blaxel":{"url":"https://api.blaxel.ai/v0/mcp?workspace=prod"}}}`},
		{"docs on desktop", "claude-desktop", `{"mcpServers":{"blaxel-docs":{"url":"https://docs.blaxel.ai/mcp"}}}`},
		{"TOML extra key", "codex", "[mcp_servers.blaxel]\ncommand = \"/opt/blaxel/bin/bl\"\nargs = [\"mcp\"]\nstartup_timeout_sec = 30\n"},
		{"TOML inline table", "codex", "mcp_servers = { blaxel = { command = \"/opt/blaxel/bin/bl\", args = [\"mcp\"] } }\n"},
		{"TOML inline entry", "codex", "[mcp_servers]\nblaxel = { command = \"/opt/blaxel/bin/bl\", args = [\"mcp\"] }\n"},
		{"TOML dotted keys", "codex", "mcp_servers.blaxel.command = \"/opt/blaxel/bin/bl\"\nmcp_servers.blaxel.args = [\"mcp\"]\n"},
		{"TOML subtable", "codex", "[mcp_servers.blaxel]\ncommand = \"/opt/blaxel/bin/bl\"\nargs = [\"mcp\"]\n\n[mcp_servers.blaxel.env]\n"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var commands []fakeCommand
			e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
			writeTestFile(t, MCPTargets[fixture.target].File(e), fixture.config)
			plan := planMCPUninstall(t, e)
			assert.Empty(t, plan.Remove)
			require.Len(t, plan.Keep, 1)
			assert.Contains(t, plan.Keep[0].Detail, "not what setup writes")
		})
	}
}

func TestUninstallRemovesEarlierBlaxelEntries(t *testing.T) {
	var commands []fakeCommand
	e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
	cursor := MCPTargets["cursor"].File(e)
	writeTestFile(t, cursor, `{"mcpServers":{"blaxel":{"url":"https://api.blaxel.ai/v0/mcp"},"mine":{"url":"https://example.com"}}}`)
	vscode := MCPTargets["vscode"].File(e)
	writeTestFile(t, vscode, `{"servers":{"blaxel":{"type":"stdio","command":"/home/me/.local/bin/blaxel","args":["mcp"]}}}`)
	plan := planMCPUninstall(t, e)
	assert.Equal(t, map[string]string{cursor: "blaxel", vscode: "blaxel"}, itemDetails(plan.Remove))
	runUninstallPlan(t, plan)
	assert.JSONEq(t, `{"mcpServers":{"mine":{"url":"https://example.com"}}}`, readTestFile(t, cursor))
	assert.JSONEq(t, `{"servers":{}}`, readTestFile(t, vscode))
}

func TestUninstallUsesTheClaudeCLI(t *testing.T) {
	var commands []fakeCommand
	e := testMCPEnv(t.TempDir(), map[string]string{"PATH_HAS_claude": "1"}, &commands, "", nil)
	file := MCPTargets["claude-code"].File(e)
	writeTestFile(t, file, `{"numStartups":3,"mcpServers":{`+
		`"blaxel":{"type":"stdio","command":"/opt/blaxel/bin/bl","args":["mcp"],"env":{}},`+
		`"blaxel-docs":{"type":"http","url":"https://docs.blaxel.ai/mcp"}}}`)
	plan := planMCPUninstall(t, e)
	assert.Equal(t, map[string]string{file: "blaxel, blaxel-docs"}, itemDetails(plan.Remove))
	runUninstallPlan(t, plan)
	assert.Equal(t, []fakeCommand{
		{"/usr/bin/claude", []string{"mcp", "remove", "--scope", "user", "blaxel"}},
		{"/usr/bin/claude", []string{"mcp", "remove", "--scope", "user", "blaxel-docs"}},
	}, commands)
}

func TestUninstallRestoresTheCodexConfig(t *testing.T) {
	var commands []fakeCommand
	e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
	file := codexConfigFile(e)
	original := "# my settings\nmodel = \"gpt-5\"\n\n[mcp_servers.other]\nurl = \"https://example.com/mcp\" # mine\n"
	writeTestFile(t, file, original)
	require.NoError(t, ConfigureAgentMCP(context.Background(), e, MCPTargets["codex"], []MCPServer{testResourceServer, testDocsServer}).Err)
	runUninstallPlan(t, planMCPUninstall(t, e))
	assert.Equal(t, original, readTestFile(t, file))

	writeTestFile(t, file, "[mcp_servers.blaxel-docs]\nurl = \"https://docs.blaxel.ai/mcp\"\n\n[profile]\nname = \"me\"\n")
	runUninstallPlan(t, planMCPUninstall(t, e))
	assert.Equal(t, "[profile]\nname = \"me\"\n", readTestFile(t, file))

	github := "# my GitHub server\n[mcp_servers.github]\nurl = \"https://example.com/mcp\"\n"
	writeTestFile(t, file, "model = \"gpt-5\"\n\n[mcp_servers.blaxel]\ncommand = \"/opt/blaxel/bin/bl\"\nargs = [\"mcp\"]\n\n"+github)
	runUninstallPlan(t, planMCPUninstall(t, e))
	assert.Equal(t, "model = \"gpt-5\"\n\n"+github, readTestFile(t, file), "the comment above the next table stays")

	writeTestFile(t, file, "[mcp_servers.blaxel-docs]\nurl = \"https://docs.blaxel.ai/mcp\"\n"+github)
	runUninstallPlan(t, planMCPUninstall(t, e))
	assert.Equal(t, github, readTestFile(t, file))
}

func TestUninstallJSONKeepsOtherSettings(t *testing.T) {
	var commands []fakeCommand
	e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
	file := MCPTargets["gemini-cli"].File(e)
	writeTestFile(t, file, `{"theme":"dark","mcpServers":{}}`)
	require.NoError(t, ConfigureAgentMCP(context.Background(), e, MCPTargets["gemini-cli"], []MCPServer{testResourceServer, testDocsServer}).Err)
	runUninstallPlan(t, planMCPUninstall(t, e))
	assert.JSONEq(t, `{"theme":"dark","mcpServers":{}}`, readTestFile(t, file))

	if runtime.GOOS != "windows" {
		cursor := MCPTargets["cursor"].File(e)
		dotfiles := filepath.Join(t.TempDir(), "mcp.json")
		writeTestFile(t, dotfiles, `{}`)
		require.NoError(t, os.MkdirAll(filepath.Dir(cursor), 0755))
		require.NoError(t, os.Symlink(dotfiles, cursor))
		require.NoError(t, ConfigureAgentMCP(context.Background(), e, MCPTargets["cursor"], []MCPServer{testResourceServer}).Err)
		runUninstallPlan(t, planMCPUninstall(t, e))
		_, err := os.Readlink(cursor)
		require.NoError(t, err)
		assert.JSONEq(t, `{"mcpServers":{}}`, readTestFile(t, dotfiles))
	}
}

func TestUninstallRechecksBeforeRemoving(t *testing.T) {
	var commands []fakeCommand
	e := testMCPEnv(t.TempDir(), map[string]string{}, &commands, "", nil)
	target := MCPTargets["cursor"]
	require.NoError(t, ConfigureAgentMCP(context.Background(), e, target, []MCPServer{testResourceServer}).Err)
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: e.Home, Env: e.Env, MCP: e, SkipSkills: true})
	require.NoError(t, err)
	require.Len(t, plan.Remove, 2)
	changed := `{"mcpServers":{"blaxel":{"command":"/opt/blaxel/bin/bl","args":["mcp","--verbose"]}}}`
	writeTestFile(t, target.File(e), changed)
	items, err := plan.Run(context.Background())
	require.NoError(t, err)
	require.Len(t, items, 1, "nothing was removed, so updates are not held")
	require.ErrorIs(t, items[0].Err, errChangedSincePlan)
	assert.Equal(t, changed, readTestFile(t, target.File(e)))
	assert.False(t, HeldByUninstall(e.Home))
}

func TestUninstallKeepsASkillEditedAfterThePlan(t *testing.T) {
	home := t.TempDir()
	installTestSkills(t, home)
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	edited := filepath.Join(home, ".agents", "skills", "blaxel-cli")
	writeTestFile(t, filepath.Join(edited, "notes.md"), "mine")
	items, err := plan.Run(context.Background())
	require.NoError(t, err)
	for _, item := range items {
		if item.Path == edited {
			require.ErrorIs(t, item.Err, errChangedSincePlan)
		} else {
			require.NoError(t, item.Err, item.Path)
		}
	}
	assert.FileExists(t, filepath.Join(edited, "notes.md"))
	assert.NoDirExists(t, filepath.Join(home, ".agents", "skills", "blaxel-sdk"))
	lock := readTestFile(t, SkillsLockPath(home, noEnv))
	assert.Contains(t, lock, `"blaxel-cli"`, "the kept folder keeps its lock entry")
	assert.NotContains(t, lock, `"blaxel-sdk"`)
}

func installTestSkills(t *testing.T, home string) {
	t.Helper()
	for _, dir := range []string{".claude", ".codex", ".pi/agent"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0755))
	}
	_, err := InstallSkillsArchive(buildSkillsArchive(t, testSkillsEntries()), home, noEnv, detectedSkillsAgents(home, noEnv), time.Now())
	require.NoError(t, err)
}

func TestUninstallRemovesInstalledSkills(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".agents", "skills", "my-skill", "SKILL.md"), skillManifest("my-skill"))
	writeTestFile(t, filepath.Join(home, ".claude", "skills", "mine", "SKILL.md"), skillManifest("mine"))
	writeTestFile(t, SkillsLockPath(home, noEnv), `{"version":3,"skills":{"my-skill":{"source":"me/skills","skillFolderHash":"abc"}},"dismissed":{}}`)
	installTestSkills(t, home)
	before := snapshot(t, home)

	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, MCP: testMCPEnv(home, nil, nil, "", nil), SkipMCP: true})
	require.NoError(t, err)
	assert.Equal(t, before, snapshot(t, home), "planning changes nothing")
	link := "link"
	agents, claude, pi := filepath.Join(home, ".agents"), filepath.Join(home, ".claude", "skills"), filepath.Join(home, ".pi", "agent", "skills")
	assert.Equal(t, map[string]string{
		filepath.Join(claude, "blaxel-cli"):           link,
		filepath.Join(claude, "blaxel-sdk"):           link,
		filepath.Join(pi, "blaxel-cli"):               link,
		filepath.Join(pi, "blaxel-sdk"):               link,
		filepath.Join(agents, "skills", "blaxel-cli"): "",
		filepath.Join(agents, "skills", "blaxel-sdk"): "",
		SkillsLockPath(home, noEnv):                   "entries for blaxel-cli and blaxel-sdk",
		skillsUpdateStatePath(home):                   "off until bl setup",
	}, itemDetails(plan.Remove))
	assert.Empty(t, plan.Keep)

	runUninstallPlan(t, plan)
	assert.ElementsMatch(t, []string{"my-skill"}, dirNames(t, filepath.Join(agents, "skills")))
	assert.ElementsMatch(t, []string{"mine"}, dirNames(t, claude))
	assert.Empty(t, dirNames(t, pi))
	assert.JSONEq(t, `{"version":3,"skills":{"my-skill":{"source":"me/skills","skillFolderHash":"abc"}},"dismissed":{}}`, readTestFile(t, SkillsLockPath(home, noEnv)))
	state, err := ReadSkillsUpdateState(home)
	require.NoError(t, err)
	assert.Equal(t, "disabled by bl uninstall until bl setup", SkillsUpdateDisabled(state, noEnv))

	again, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	assert.Empty(t, again.Remove, "a second uninstall finds nothing")
}

func TestUninstallDeletesTheLockFileItCreated(t *testing.T) {
	home := t.TempDir()
	installTestSkills(t, home)
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	runUninstallPlan(t, plan)
	assert.NoFileExists(t, SkillsLockPath(home, noEnv))
	assert.Empty(t, dirNames(t, filepath.Join(home, ".agents", "skills")))
}

func TestUninstallKeepsEditedAndExternallyManagedSkills(t *testing.T) {
	home := t.TempDir()
	installTestSkills(t, home)
	root := filepath.Join(home, ".agents", "skills")
	writeTestFile(t, filepath.Join(root, "blaxel-sdk", "SKILL.md"), skillManifest("blaxel-sdk")+"My notes.\n")
	external := t.TempDir()
	writeTestFile(t, filepath.Join(external, "SKILL.md"), skillManifest("blaxel-cli")+"External fork.\n")
	require.NoError(t, os.RemoveAll(filepath.Join(root, "blaxel-cli")))
	managedSkillLink(t, external, filepath.Join(root, "blaxel-cli"))
	before := snapshot(t, home)

	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		filepath.Join(root, "blaxel-cli"): "externally managed link",
		filepath.Join(root, "blaxel-sdk"): "changed since it was installed",
	}, itemDetails(plan.Keep))
	assert.Empty(t, plan.Remove, "nothing to remove, so updates stay as they are")
	runUninstallPlan(t, plan)
	assert.Equal(t, before, snapshot(t, home))
	assert.Equal(t, skillManifest("blaxel-cli")+"External fork.\n", readTestFile(t, filepath.Join(external, "SKILL.md")))
}

func TestUninstallSkipsAgentFoldersLinkedToTheSharedOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinked folders")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".agents", "skills")
	require.NoError(t, os.MkdirAll(root, 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude"), 0755))
	require.NoError(t, os.Symlink(root, filepath.Join(home, ".claude", "skills")))
	installTestSkills(t, home)
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	for path := range itemDetails(plan.Remove) {
		assert.False(t, strings.HasPrefix(path, filepath.Join(home, ".claude")), path)
	}
	runUninstallPlan(t, plan)
	_, err = os.Readlink(filepath.Join(home, ".claude", "skills"))
	require.NoError(t, err, "the agent's link to the shared folder stays")
}

func TestUninstallCleansUpAfterADeletedSkill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("dangling links")
	}
	home := t.TempDir()
	installTestSkills(t, home)
	require.NoError(t, os.RemoveAll(filepath.Join(home, ".agents", "skills", "blaxel-sdk")))
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	assert.Contains(t, itemDetails(plan.Remove), filepath.Join(home, ".claude", "skills", "blaxel-sdk"))
	runUninstallPlan(t, plan)
	_, err = os.Lstat(filepath.Join(home, ".claude", "skills", "blaxel-sdk"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestUninstallHoldsUpdatesOnlyWhenItRemovesSomething(t *testing.T) {
	home := t.TempDir()
	plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, MCP: testMCPEnv(home, nil, nil, "", nil)})
	require.NoError(t, err)
	assert.Empty(t, plan.Remove, "a fresh home has nothing to remove")
	runUninstallPlan(t, plan)
	assert.NoDirExists(t, filepath.Join(home, ".blaxel"))

	installTestSkills(t, home)
	enabled := true
	state, err := ReadSkillsUpdateState(home)
	require.NoError(t, err)
	state.AutoUpdate, state.Revision, state.Failure = &enabled, strings.Repeat("a", 40), "network down"
	state.InstalledRevisions, state.SkippedSkills = map[string]string{"blaxel-cli": strings.Repeat("b", 40)}, []string{"blaxel-extra"}
	require.NoError(t, WriteSkillsUpdateState(home, state))
	plan, err = PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	assert.Equal(t, holdItem(home), plan.Remove[len(plan.Remove)-1])
	runUninstallPlan(t, plan)
	held, err := ReadSkillsUpdateState(home)
	require.NoError(t, err)
	state.Uninstalled = true
	assert.Equal(t, state, held, "the uninstall is added and the rest of the state is kept")
	assert.True(t, HeldByUninstall(home))
	assert.Equal(t, "disabled by bl uninstall until bl setup", SkillsUpdateDisabled(held, noEnv))
	plan, err = PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
	require.NoError(t, err)
	assert.Empty(t, plan.Remove)
}

func TestLiftUninstallHoldKeepsTheUsersChoice(t *testing.T) {
	disabled := false
	uninstall := func(t *testing.T, home string) {
		t.Helper()
		plan, err := PlanUninstall(context.Background(), UninstallOptions{Home: home, Env: noEnv, SkipMCP: true})
		require.NoError(t, err)
		runUninstallPlan(t, plan)
		require.True(t, HeldByUninstall(home))
	}
	t.Run("uninstall", func(t *testing.T) {
		home := t.TempDir()
		installTestSkills(t, home)
		uninstall(t, home)
		require.NoError(t, LiftUninstallHold(context.Background(), home))
		state, err := ReadSkillsUpdateState(home)
		require.NoError(t, err)
		assert.Empty(t, SkillsUpdateDisabled(state, noEnv))
		assert.False(t, HeldByUninstall(home))
	})
	t.Run("user before uninstall", func(t *testing.T) {
		home := t.TempDir()
		installTestSkills(t, home)
		require.NoError(t, changeSkillsUpdateState(context.Background(), home, func(state *SkillsUpdateState) { state.AutoUpdate = &disabled }))
		uninstall(t, home)
		require.NoError(t, LiftUninstallHold(context.Background(), home))
		state, err := ReadSkillsUpdateState(home)
		require.NoError(t, err)
		assert.Equal(t, &disabled, state.AutoUpdate, "the user's choice stays")
		assert.False(t, state.Uninstalled)
	})
	t.Run("user after uninstall", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		installTestSkills(t, home)
		uninstall(t, home)
		require.NoError(t, SetSkillsAutoUpdate(context.Background(), false))
		assert.True(t, HeldByUninstall(home), "bl skills autoupdate off keeps the hold")
		require.NoError(t, LiftUninstallHold(context.Background(), home))
		state, err := ReadSkillsUpdateState(home)
		require.NoError(t, err)
		assert.Equal(t, &disabled, state.AutoUpdate, "the user's choice stays")
		assert.False(t, state.Uninstalled)
	})
}
