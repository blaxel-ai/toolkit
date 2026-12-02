package agentsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// MCPServer is a Blaxel MCP server that setup adds to coding agents: a hosted
// server at url, or a local command the agent starts.
type MCPServer struct {
	Name    string
	URL     string
	Command []string
	// Plugin reports whether the Blaxel agent plugin already provides this server.
	Plugin bool
}

func (s MCPServer) local() bool { return len(s.Command) > 0 }

const DocsMCPURL = "https://docs.blaxel.ai/mcp"

// ResourceMCPServer manages workspace resources through bl mcp, which signs
// in with the bl login: agents need no sign-in of their own, and no token is
// stored in their configuration.
func ResourceMCPServer(bl string) MCPServer {
	return MCPServer{Name: "blaxel", Command: []string{bl, "mcp"}, Plugin: true}
}

func DocsMCPServer() MCPServer {
	return MCPServer{Name: "blaxel-docs", URL: DocsMCPURL}
}

// isHostedResourceMCPURL recognizes the hosted server that setup added to
// agents before bl mcp, which it now replaces.
func isHostedResourceMCPURL(value string) bool {
	value = strings.TrimSuffix(strings.TrimSpace(value), "/")
	return value == "https://api.blaxel.ai/v0/mcp" || value == "https://api.blaxel.dev/v0/mcp"
}

// BlCommandPath is the bl binary agents start for bl mcp. It is absolute,
// because desktop apps do not get the shell's PATH, and survives upgrades:
// Homebrew's bin link rather than the versioned keg.
func BlCommandPath(executable func() (string, error)) (string, error) {
	path, err := executable()
	if err != nil || path == "" {
		return "", errors.New("cannot locate the bl executable; run setup from an installed bl or blaxel binary")
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if prefix, _ := HomebrewSkillsLocation(resolved); prefix != "" {
			return filepath.Join(prefix, "bin", "bl"), nil
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("cannot resolve the absolute bl executable path: %w", err)
	}
	return absolute, nil
}

// HomebrewSkillsLocation recognizes the resolved keg path without invoking brew
// on every command. It supports custom prefixes and both binary aliases.
func HomebrewSkillsLocation(executable string) (prefix, version string) {
	executable = filepath.Clean(executable)
	if !filepath.IsAbs(executable) || (filepath.Base(executable) != "blaxel" && filepath.Base(executable) != "bl") {
		return "", ""
	}
	bin := filepath.Dir(executable)
	keg := filepath.Dir(bin)
	rack := filepath.Dir(keg)
	cellar := filepath.Dir(rack)
	if filepath.Base(bin) != "bin" || filepath.Base(rack) != "blaxel" || filepath.Base(cellar) != "Cellar" {
		return "", ""
	}
	return filepath.Dir(cellar), filepath.Base(keg)
}

// MCPEnv is everything MCP configuration needs from the machine, so tests can
// point it at a temporary home and fake agent CLIs.
type MCPEnv struct {
	Home, Config string
	Env          func(string) string
	LookPath     func(string) (string, error)
	Run          func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Exists reports whether a file exists, to notice a bl that moved.
	Exists func(string) bool
}

func NewMCPEnv(home string) MCPEnv {
	paths := NewSkillsAgentPaths(home, os.Getenv)
	return MCPEnv{
		Home: home, Config: paths.config, Env: os.Getenv, LookPath: exec.LookPath,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdin = nil
			cmd.WaitDelay = time.Second
			return cmd.CombinedOutput()
		},
		Exists: func(path string) bool { _, err := os.Stat(path); return err == nil },
	}
}

func (e MCPEnv) envOr(key, fallback string) string {
	if value := strings.TrimSpace(e.Env(key)); value != "" {
		return value
	}
	return fallback
}

func (e MCPEnv) paths() SkillsAgentPaths {
	return SkillsAgentPaths{home: e.Home, config: e.Config, env: e.Env}
}

// MCPEntryState compares a configured server with the one setup writes.
type MCPEntryState int

const (
	mcpEntryAbsent   MCPEntryState = iota
	MCPEntryCurrent                // what setup writes, or the same server
	MCPEntryOutdated               // one setup wrote before, which it replaces
	MCPEntryCustom                 // someone else's entry, left alone
)

// ClassifyMCPEntry decides what setup does with an existing entry. Only
// exact minimal known shapes are repairable; this is not proof of ownership.
// Custom arguments, env, headers, unknown keys and disabled entries stay intact.
func ClassifyMCPEntry(e MCPEnv, server MCPServer, entry map[string]any) MCPEntryState {
	if entry == nil {
		return mcpEntryAbsent
	}
	if !server.local() {
		return MCPEntryCurrent
	}
	// Never re-enable a disabled server or overwrite customization.
	if disabled, _ := entry["disabled"].(bool); disabled {
		return MCPEntryCustom
	}
	if enabled, ok := entry["enabled"]; ok && enabled != true {
		return MCPEntryCustom
	}
	if command, args := EntryCommand(entry); command != "" {
		if !blCommand(command) || len(args) != 1 || args[0] != "mcp" {
			return MCPEntryCustom
		}
		for key, value := range entry {
			switch key {
			case "command", "args", "enabled":
			case "env":
				// claude mcp add writes an empty one: not a customization.
				if env, ok := value.(map[string]any); !ok || len(env) > 0 {
					return MCPEntryCustom
				}
			case "type":
				if value != "stdio" && value != "local" {
					return MCPEntryCustom
				}
			default:
				return MCPEntryCustom
			}
		}
		if filepath.IsAbs(command) && e.Exists != nil && !e.Exists(command) {
			return MCPEntryOutdated
		}
		return MCPEntryCurrent
	}
	hosted := false
	for key, value := range entry {
		switch key {
		case "url", "httpUrl", "serverUrl":
			text, _ := value.(string)
			if !isHostedResourceMCPURL(text) {
				return MCPEntryCustom
			}
			hosted = true
		case "type":
			if value != "http" && value != "remote" && value != "streamable-http" {
				return MCPEntryCustom
			}
		case "enabled":
		default:
			return MCPEntryCustom
		}
	}
	if !hosted {
		return MCPEntryCustom
	}
	return MCPEntryOutdated
}

// EntryCommand reads a local server's command and arguments, in the common
// form ("command" and "args") or OpenCode's (one "command" list).
func EntryCommand(entry map[string]any) (string, []string) {
	var parts []string
	switch command := entry["command"].(type) {
	case string:
		parts = append(parts, command)
	case []any:
		for _, part := range command {
			text, _ := part.(string)
			parts = append(parts, text)
		}
	}
	if args, ok := entry["args"].([]any); ok {
		for _, arg := range args {
			text, _ := arg.(string)
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return parts[0], parts[1:]
}

// blCommand reports a command that runs the bl or blaxel binary.
func blCommand(command string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/"))), ".exe")
	return name == "bl" || name == "blaxel"
}

// MCPTarget knows how to add an MCP server to one coding agent.
type MCPTarget struct {
	// File is the configuration file setup edits, shown in messages.
	File func(MCPEnv) string
	// Entry returns the configured server with that name, or nil.
	Entry func(e MCPEnv, name string) map[string]any
	// write adds the server, replacing the existing entry when replace is set.
	write func(ctx context.Context, e MCPEnv, server MCPServer, replace bool) error
	// remove deletes the entry with that name, for bl uninstall.
	remove    func(ctx context.Context, e MCPEnv, name string) error
	removable func(e MCPEnv, name string) bool
	// hasPlugin reports whether the Blaxel plugin is installed in this agent,
	// and pluginDirs where its files are.
	hasPlugin  func(MCPEnv) bool
	pluginDirs func(MCPEnv) []string
	// localOnly targets run local servers only, so they get bl mcp alone.
	localOnly bool
}

// PluginServes reports whether the installed Blaxel plugin supplies the blaxel
// server itself. Setup then adds none, because the agent would have two. A
// plugin without an MCP server (skills only) leaves that to setup.
func (t MCPTarget) PluginServes(e MCPEnv) bool {
	if t.hasPlugin == nil || !t.hasPlugin(e) {
		return false
	}
	dirs := t.pluginDirs(e)
	if len(dirs) == 0 {
		return true // installed, but its files cannot be found
	}
	for _, dir := range dirs {
		for _, name := range []string{".mcp.json", "mcp.json"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var config struct {
				Servers map[string]json.RawMessage `json:"mcpServers"`
			}
			if err != nil || json.Unmarshal(data, &config) != nil || config.Servers["blaxel"] != nil {
				return true
			}
		}
	}
	return false
}

// Takes reports whether the target can run the server.
func (t MCPTarget) Takes(server MCPServer) bool { return server.local() || !t.localOnly }

func (t MCPTarget) removes(e MCPEnv, name string) bool {
	return t.removable == nil || t.removable(e, name)
}

type mcpChange int

const (
	mcpUnchanged mcpChange = iota
	mcpAdded
	mcpReplaced
)

// addMCPServer adds the server unless an entry is already there, and
// replaces only an outdated entry setup wrote before.
func addMCPServer(ctx context.Context, e MCPEnv, target MCPTarget, server MCPServer) (mcpChange, error) {
	switch ClassifyMCPEntry(e, server, target.Entry(e, server.Name)) {
	case MCPEntryCurrent, MCPEntryCustom:
		return mcpUnchanged, nil
	case MCPEntryOutdated:
		if err := target.write(ctx, e, server, true); err != nil {
			if errors.Is(err, errMCPServerExists) {
				return mcpUnchanged, nil // a layout setup cannot rewrite is left as it is
			}
			return mcpUnchanged, err
		}
		return mcpReplaced, nil
	}
	file := target.File(e)
	_, err := os.Lstat(file)
	isNew := errors.Is(err, os.ErrNotExist)
	if err := target.write(ctx, e, server, false); err != nil {
		if errors.Is(err, errMCPServerExists) {
			return mcpUnchanged, nil
		}
		return mcpUnchanged, err
	}
	// bl uninstall deletes an emptied file only when setup created it. Without
	// this record the file is kept, so a failure to save it is harmless.
	if _, err := os.Lstat(file); isNew && err == nil {
		_ = setMCPConfigCreated(e.Home, file, true)
	}
	return mcpAdded, nil
}

type MCPAgentResult struct {
	Added, Updated, Existing, Plugin []string
	Err                              error
}

func ConfigureAgentMCP(ctx context.Context, env MCPEnv, target MCPTarget, servers []MCPServer) MCPAgentResult {
	result := MCPAgentResult{}
	plugin := target.PluginServes(env)
	for _, server := range servers {
		if !target.Takes(server) {
			continue
		}
		if server.Plugin && plugin {
			result.Plugin = append(result.Plugin, server.Name)
			continue
		}
		change, err := addMCPServer(ctx, env, target, server)
		if err != nil {
			result.Err = err
			return result
		}
		switch change {
		case mcpAdded:
			result.Added = append(result.Added, server.Name)
		case mcpReplaced:
			result.Updated = append(result.Updated, server.Name)
		default:
			result.Existing = append(result.Existing, server.Name)
		}
	}
	return result
}

// Short describes what changed, for a progress row.
func (r MCPAgentResult) Short() string {
	var parts []string
	if len(r.Added) > 0 {
		parts = append(parts, "added "+joinSkillsNames(r.Added))
	}
	if len(r.Updated) > 0 {
		parts = append(parts, "switched "+joinSkillsNames(r.Updated)+" to bl mcp")
	}
	if len(r.Existing) > 0 {
		parts = append(parts, joinSkillsNames(r.Existing)+" already set up")
	}
	if len(r.Plugin) > 0 {
		parts = append(parts, joinSkillsNames(r.Plugin)+" from the Blaxel plugin")
	}
	return strings.Join(parts, " · ")
}

// Servers names the MCP servers the agent now has, for the final screen.
func (r MCPAgentResult) Servers() []string {
	var names []string
	for _, name := range slices.Concat(r.Added, r.Updated, r.Existing) {
		names = append(names, MCPLabel(name))
	}
	for _, name := range r.Plugin {
		names = append(names, MCPLabel(name)+PluginLabelSuffix)
	}
	return names
}

// PluginLabelSuffix tells that the Blaxel plugin supplies a server, which setup
// leaves as it is.
const PluginLabelSuffix = " (Blaxel plugin)"

// MCPLabel names an MCP server briefly: Blaxel MCP, docs MCP.
func MCPLabel(name string) string {
	switch name {
	case "blaxel":
		return "Blaxel MCP"
	case "blaxel-docs":
		return "docs MCP"
	}
	return name + " MCP"
}

// errMCPServerExists is returned by agent CLIs that already have the server.
var errMCPServerExists = errors.New("the server is already configured")

// jsonServerTarget keeps servers under container in a JSON configuration file.
func jsonServerTarget(file func(MCPEnv) string, container string, entry func(MCPServer) any) MCPTarget {
	return MCPTarget{File: file,
		Entry: func(e MCPEnv, name string) map[string]any { return jsonConfigEntry(file(e), container, name) },
		write: func(_ context.Context, e MCPEnv, server MCPServer, replace bool) error {
			_, err := upsertJSONConfig(file(e), container, server.Name, entry(server), replace)
			return err
		},
		remove: func(_ context.Context, e MCPEnv, name string) error {
			return removeJSONConfigEntry(e.Home, file(e), container, name)
		},
	}
}

// commandOrURL writes a local server in the common form, and a hosted one
// with the agent's URL key.
func commandOrURL(urlKey string) func(MCPServer) any {
	return func(s MCPServer) any {
		if s.local() {
			return localServerEntry{Command: s.Command[0], Args: s.Command[1:]}
		}
		return map[string]string{urlKey: s.URL}
	}
}

// localServerEntry is the common JSON form of a local server, command first.
type localServerEntry struct {
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
}

// MCPTargets maps agent IDs to their MCP configuration. Agents without an
// entry receive the skills only.
var MCPTargets = map[string]MCPTarget{
	"claude-code": {
		File: claudeConfigFile,
		Entry: func(e MCPEnv, name string) map[string]any {
			return jsonConfigEntry(claudeConfigFile(e), "mcpServers", name)
		},
		write:     writeClaudeMCPServer,
		remove:    removeClaudeMCPServer,
		hasPlugin: func(e MCPEnv) bool { return len(installedClaudePlugins(e)) > 0 },
		pluginDirs: func(e MCPEnv) []string {
			var dirs []string
			for _, raw := range installedClaudePlugins(e) {
				var installs []struct {
					InstallPath string `json:"installPath"`
				}
				_ = json.Unmarshal(raw, &installs)
				for _, install := range installs {
					if install.InstallPath != "" {
						dirs = append(dirs, install.InstallPath)
					}
				}
			}
			return dirs
		},
	},
	"codex": {
		File: codexConfigFile,
		Entry: func(e MCPEnv, name string) map[string]any {
			var config struct {
				MCPServers map[string]map[string]any `toml:"mcp_servers"`
			}
			if _, err := toml.DecodeFile(codexConfigFile(e), &config); err != nil {
				return nil
			}
			return config.MCPServers[name]
		},
		write: func(_ context.Context, e MCPEnv, server MCPServer, replace bool) error {
			if replace {
				return replaceCodexMCPServer(codexConfigFile(e), server)
			}
			_, err := appendCodexMCPServer(codexConfigFile(e), server)
			return err
		},
		remove: func(_ context.Context, e MCPEnv, name string) error {
			return removeCodexMCPServer(e.Home, codexConfigFile(e), name)
		},
		removable: func(e MCPEnv, name string) bool {
			data, err := os.ReadFile(codexConfigFile(e))
			if err != nil {
				return false
			}
			_, err = codexConfigWithout(data, name)
			return err == nil
		},
		hasPlugin: func(e MCPEnv) bool {
			var config struct {
				Plugins map[string]struct {
					Enabled *bool `toml:"enabled"`
				} `toml:"plugins"`
			}
			if _, err := toml.DecodeFile(codexConfigFile(e), &config); err != nil {
				return false
			}
			for id, plugin := range config.Plugins {
				if strings.HasPrefix(id, "blaxel@") && (plugin.Enabled == nil || *plugin.Enabled) {
					return true
				}
			}
			return false
		},
		pluginDirs: func(e MCPEnv) []string {
			dirs, _ := filepath.Glob(filepath.Join(filepath.Dir(codexConfigFile(e)), "plugins", "cache", "*", "blaxel", "*"))
			return dirs
		},
	},
	"cursor": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".cursor", "mcp.json") },
		"mcpServers", commandOrURL("url")),
	"gemini-cli": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".gemini", "settings.json") },
		"mcpServers", commandOrURL("httpUrl")),
	"opencode": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Config, "opencode", "opencode.json") },
		"mcp", func(s MCPServer) any {
			if s.local() {
				return map[string]any{"type": "local", "command": s.Command, "enabled": true}
			}
			return map[string]any{"type": "remote", "url": s.URL, "enabled": true}
		}),
	"github-copilot": copilotMCPTarget(),
	"vscode": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(vscodeUserDir(e.paths()), "mcp.json") },
		"servers", func(s MCPServer) any {
			if s.local() {
				return localServerEntry{Type: "stdio", Command: s.Command[0], Args: s.Command[1:]}
			}
			return map[string]string{"type": "http", "url": s.URL}
		}),
	"amp":   jsonServerTarget(ampConfigFile, "amp.mcpServers", commandOrURL("url")),
	"goose": gooseMCPTarget(),
	"kiro-cli": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".kiro", "settings", "mcp.json") },
		"mcpServers", commandOrURL("url")),
	"qwen-code": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".qwen", "settings.json") },
		"mcpServers", commandOrURL("httpUrl")),
	"cline":    clineMCPTarget(),
	"continue": continueMCPTarget(),
	"junie": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".junie", "mcp", "mcp.json") },
		"mcpServers", commandOrURL("url")),
	"augment": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".augment", "settings.json") },
		"mcpServers", typedCommandOrURL("", "http")),
	"openhands": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".openhands", "mcp.json") },
		"mcpServers", commandOrURL("url")),
	"crush":    crushMCPTarget(),
	"openclaw": openclawMCPTarget(),
	"windsurf": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Home, ".codeium", "windsurf", "mcp_config.json") },
		"mcpServers", commandOrURL("serverUrl")),
	"devin": jsonServerTarget(func(e MCPEnv) string { return filepath.Join(e.Config, "devin", "mcp_config.json") },
		"mcpServers", commandOrURL("serverUrl")),
	// Claude Desktop's configuration file runs local servers only; hosted
	// ones are connectors, added in the app.
	"claude-desktop": func() MCPTarget {
		target := jsonServerTarget(func(e MCPEnv) string {
			return filepath.Join(ClaudeDesktopDir(e.paths()), "claude_desktop_config.json")
		}, "mcpServers", commandOrURL("url"))
		target.localOnly = true
		return target
	}(),
}

// installedClaudePlugins returns the installed Blaxel plugins, by plugin id.
func installedClaudePlugins(e MCPEnv) map[string]json.RawMessage {
	data, err := os.ReadFile(filepath.Join(claudeConfigDir(e), "plugins", "installed_plugins.json"))
	if err != nil {
		return nil
	}
	var installed struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	_ = json.Unmarshal(data, &installed)
	for id := range installed.Plugins {
		if !strings.HasPrefix(id, "blaxel@") {
			delete(installed.Plugins, id)
		}
	}
	return installed.Plugins
}

func claudeConfigDir(e MCPEnv) string {
	return e.envOr("CLAUDE_CONFIG_DIR", filepath.Join(e.Home, ".claude"))
}

// Claude Code keeps user-scoped MCP servers in .claude.json: in the home
// directory by default, or inside CLAUDE_CONFIG_DIR when that is set.
func claudeConfigFile(e MCPEnv) string {
	if dir := strings.TrimSpace(e.Env("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, ".claude.json")
	}
	return filepath.Join(e.Home, ".claude.json")
}

func codexConfigFile(e MCPEnv) string {
	return filepath.Join(e.envOr("CODEX_HOME", filepath.Join(e.Home, ".codex")), "config.toml")
}

// writeClaudeMCPServer prefers the claude CLI, which owns .claude.json, and
// edits the file directly only when the CLI cannot be found. A file it cannot
// read (such as one with comments) is left to the CLI.
func writeClaudeMCPServer(ctx context.Context, e MCPEnv, server MCPServer, replace bool) error {
	file := claudeConfigFile(e)
	_, _, readErr := readJSONConfig(file)
	claude, err := claudeCommand(e)
	if err != nil {
		if readErr != nil {
			return readErr
		}
		var entry any = map[string]string{"type": "http", "url": server.URL}
		if server.local() {
			entry = localServerEntry{Type: "stdio", Command: server.Command[0], Args: server.Command[1:]}
		}
		_, err := upsertJSONConfig(file, "mcpServers", server.Name, entry, replace)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var previous map[string]any
	if replace {
		previous = jsonConfigEntry(file, "mcpServers", server.Name)
		if previous == nil || readErr != nil {
			return errors.New("cannot safely back up the existing Claude MCP entry")
		}
		if _, err = e.Run(ctx, claude, "mcp", "remove", "--scope", "user", server.Name); err != nil {
			return fmt.Errorf("claude mcp remove: %w", err)
		}
	}
	args := []string{"mcp", "add", "--scope", "user", "--transport", "http", server.Name, server.URL}
	if server.local() {
		args = append([]string{"mcp", "add", "--scope", "user", server.Name, "--"}, server.Command...)
	}
	output, err := e.Run(ctx, claude, args...)
	if err != nil {
		if previous != nil {
			if _, restoreErr := upsertJSONConfig(file, "mcpServers", server.Name, previous, true); restoreErr != nil {
				return fmt.Errorf("claude mcp add failed (%w); restoring the old entry also failed: %v", err, restoreErr)
			}
		}
		if strings.Contains(string(output), "already exists") {
			return errMCPServerExists
		}
		return fmt.Errorf("claude mcp add: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// claudeCommand finds the claude CLI on the PATH or where its installer puts it.
func claudeCommand(e MCPEnv) (string, error) {
	claude, err := e.LookPath("claude")
	if err == nil {
		return claude, nil
	}
	// Only fixed home locations: never run a binary from a directory an
	// environment variable such as CLAUDE_CONFIG_DIR selects.
	for _, candidate := range []string{filepath.Join(e.Home, ".local", "bin", "claude"), filepath.Join(e.Home, ".claude", "local", "claude")} {
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", err
}

// removeClaudeMCPServer removes a user-scoped server the way setup adds it:
// with the claude CLI when there is one, else in .claude.json directly.
func removeClaudeMCPServer(ctx context.Context, e MCPEnv, name string) error {
	claude, err := claudeCommand(e)
	if err != nil {
		return removeJSONConfigEntry(e.Home, claudeConfigFile(e), "mcpServers", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if output, err := e.Run(ctx, claude, "mcp", "remove", "--scope", "user", name); err != nil {
		return fmt.Errorf("claude mcp remove: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// codexSetupComment ends the header of each table setup writes, so a person or
// agent reading config.toml finds how to remove it. Uninstall matches the
// table by its values, so the comment does not need to be there.
const codexSetupComment = " # Added by bl setup. Remove with: bl uninstall"

// codexServerTable is the [mcp_servers.NAME] table setup writes.
func codexServerTable(server MCPServer) (string, error) {
	if !server.local() {
		return fmt.Sprintf("[mcp_servers.%s]%s\nurl = %s\n", server.Name, codexSetupComment, tomlString(server.URL)), nil
	}
	args, err := json.Marshal(server.Command[1:])
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("[mcp_servers.%s]%s\ncommand = %s\nargs = %s\n", server.Name, codexSetupComment, tomlString(server.Command[0]), args), nil
}

// tomlString quotes a string as a TOML basic string. JSON string escapes are
// valid TOML, so Windows paths keep their backslashes.
func tomlString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// appendCodexMCPServer appends an [mcp_servers.NAME] table, which keeps the
// user's comments and formatting. `codex mcp add` is not used because it
// starts an interactive OAuth sign-in for servers that support it.
func appendCodexMCPServer(file string, server MCPServer) (bool, error) {
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	var config struct {
		MCPServers map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(data), &config); err != nil {
		return false, fmt.Errorf("not valid TOML: %w", err)
	}
	if _, exists := config.MCPServers[server.Name]; exists {
		return false, nil
	}
	// TOML forbids adding tables to an inline table, and Codex refuses to start
	// with such a file, although the Go parser accepts it.
	if codexInlineMCPServers.Match(topLevelTOML(data)) {
		return false, errors.New("mcp_servers is an inline table, which cannot be extended")
	}
	table, err := codexServerTable(server)
	if err != nil {
		return false, err
	}
	var updated bytes.Buffer
	updated.Write(data)
	if len(data) > 0 {
		if !bytes.HasSuffix(data, []byte("\n")) {
			updated.WriteByte('\n')
		}
		updated.WriteByte('\n')
	}
	updated.WriteString(table)
	// An inline mcp_servers table, for example, cannot be extended this way.
	if _, err := toml.Decode(updated.String(), &config); err != nil {
		return false, fmt.Errorf("cannot add an [mcp_servers.%s] table: %w", server.Name, err)
	}
	return true, writeConfigFile(file, updated.Bytes())
}

// replaceCodexMCPServer rewrites the body of an existing [mcp_servers.NAME]
// table and keeps every other line of the file as it was.
func replaceCodexMCPServer(file string, server MCPServer) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	lines := strings.SplitAfter(string(data), "\n")
	start, end := codexServerTableLines(lines, server.Name)
	if start < 0 {
		// An inline table or dotted keys: not a layout to rewrite line by line.
		return errMCPServerExists
	}
	table, err := codexServerTable(server)
	if err != nil {
		return err
	}
	// Keep the blank lines that separated the table from the next one.
	trailing := ""
	for i := end - 1; i > start && strings.TrimSpace(lines[i]) == ""; i-- {
		trailing += lines[i]
	}
	updated := strings.Join(lines[:start], "") + table + trailing + strings.Join(lines[end:], "")
	var config struct {
		MCPServers map[string]map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(updated, &config); err != nil {
		return fmt.Errorf("cannot replace the [mcp_servers.%s] table: %w", server.Name, err)
	}
	if _, ok := config.MCPServers[server.Name]["command"]; server.local() && !ok {
		return fmt.Errorf("cannot replace the [mcp_servers.%s] table", server.Name)
	}
	return writeConfigFile(file, []byte(updated))
}

// codexServerTableLines finds the lines of the [mcp_servers.NAME] table: from
// its header to the next table header or the end of the file. start is -1
// when the server is not written as such a table.
func codexServerTableLines(lines []string, name string) (start, end int) {
	header := regexp.MustCompile(`^[ \t]*\[[ \t]*mcp_servers[ \t]*\.[ \t]*("?)` + regexp.QuoteMeta(name) + `("?)[ \t]*\][ \t]*(#.*)?$`)
	start = -1
	for i, line := range lines {
		if start < 0 {
			if header.MatchString(strings.TrimRight(line, "\r\n")) {
				start = i
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			return start, i
		}
	}
	return start, len(lines)
}

// removeCodexMCPServer deletes the [mcp_servers.NAME] table and keeps every
// other line of the file as it was. A table at the end also loses the blank
// line setup added before it.
func removeCodexMCPServer(home, file, name string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	updated, err := codexConfigWithout(data, name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(updated) == "" {
		return removeMCPConfigFile(home, file, []byte(updated))
	}
	return writeConfigFile(file, []byte(updated))
}

func codexConfigWithout(data []byte, name string) (string, error) {
	lines := strings.SplitAfter(string(data), "\n")
	start, end := codexServerTableLines(lines, name)
	if start < 0 {
		return "", fmt.Errorf("%s is not an [mcp_servers.%s] table; remove it yourself", name, name)
	}
	if end == len(lines) {
		for start > 0 && strings.TrimSpace(lines[start-1]) == "" {
			start--
		}
	}
	updated := strings.Join(lines[:start], "") + strings.Join(lines[end:], "")
	var config struct {
		MCPServers map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(updated, &config); err != nil {
		return "", fmt.Errorf("cannot remove the [mcp_servers.%s] table: %w", name, err)
	}
	if _, ok := config.MCPServers[name]; ok {
		return "", fmt.Errorf("cannot remove the [mcp_servers.%s] table: more of it is set elsewhere", name)
	}
	return updated, nil
}

var codexInlineMCPServers = regexp.MustCompile(`(?m)^[ \t]*(mcp_servers|"mcp_servers"|'mcp_servers')[ \t]*=`)

// topLevelTOML returns the lines before the first table header, where a
// top-level key such as mcp_servers can be assigned directly.
func topLevelTOML(data []byte) []byte {
	for offset := 0; offset < len(data); {
		end := bytes.IndexByte(data[offset:], '\n')
		if end < 0 {
			end = len(data) - offset
		}
		if bytes.HasPrefix(bytes.TrimSpace(data[offset:offset+end]), []byte("[")) {
			return data[:offset]
		}
		offset += end + 1
	}
	return data
}

// jsonConfigEntry returns container.name from a JSON configuration file, or
// nil when it is missing or the file cannot be read.
func jsonConfigEntry(file, container, name string) map[string]any {
	_, members, err := readJSONConfig(file)
	if err != nil {
		return nil
	}
	index := findJSONMember(members, container)
	if index < 0 {
		return nil
	}
	servers, err := parseJSONObject(members[index].value)
	if err != nil {
		return nil
	}
	if found := findJSONMember(servers, name); found >= 0 {
		var entry map[string]any
		if json.Unmarshal(servers[found].value, &entry) == nil && entry != nil {
			return entry
		}
		return map[string]any{}
	}
	return nil
}

// jsonMember is one member of a JSON object. Values are kept verbatim so
// numbers, nested key order and unknown settings survive an edit.
type jsonMember struct {
	key   string
	value json.RawMessage
}

func parseJSONObject(data []byte) ([]jsonMember, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	var members []jsonMember
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("expected an object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		members = append(members, jsonMember{key, value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("unexpected content after the JSON object")
	}
	return members, nil
}

func encodeJSONObject(members []jsonMember) ([]byte, error) {
	var compact bytes.Buffer
	compact.WriteByte('{')
	for i, member := range members {
		if i > 0 {
			compact.WriteByte(',')
		}
		key, err := json.Marshal(member.key)
		if err != nil {
			return nil, err
		}
		compact.Write(key)
		compact.WriteByte(':')
		compact.Write(member.value)
	}
	compact.WriteByte('}')
	var indented bytes.Buffer
	if err := json.Indent(&indented, compact.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	indented.WriteByte('\n')
	return indented.Bytes(), nil
}

func findJSONMember(members []jsonMember, key string) int {
	for i, member := range members {
		if member.key == key {
			return i
		}
	}
	return -1
}

func readJSONConfig(file string) ([]byte, []jsonMember, error) {
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	members, err := parseJSONObject(data)
	if err != nil {
		// Comments (JSONC) or invalid JSON: leave the file to the user.
		return nil, nil, fmt.Errorf("not plain JSON: %w", err)
	}
	return data, members, nil
}

// upsertJSONConfig adds container.name = entry to a JSON configuration file.
// An existing entry is kept, unless replace is set. It returns whether the
// file changed.
func upsertJSONConfig(file, container, name string, entry any, replace bool) (bool, error) {
	_, members, err := readJSONConfig(file)
	if err != nil {
		return false, err
	}
	updated, changed, err := mergeJSONServer(members, container, name, entry, replace)
	if err != nil || !changed {
		return false, err
	}
	return true, writeConfigFile(file, updated)
}

// removeJSONConfigEntry deletes container.name from a JSON configuration
// file, and the file itself when setup created it and nothing but empty
// objects is left in it.
func removeJSONConfigEntry(home, file, container, name string) error {
	_, members, err := readJSONConfig(file)
	if err != nil {
		return err
	}
	members, removed, err := removeJSONServer(members, container, name)
	if err != nil || !removed {
		return err
	}
	return writeJSONConfig(home, file, members)
}

// removeJSONServer deletes container.name and reports whether it was there.
// The container stays, even when empty.
func removeJSONServer(members []jsonMember, container, name string) ([]jsonMember, bool, error) {
	index := findJSONMember(members, container)
	if index < 0 {
		return members, false, nil
	}
	servers, err := parseJSONObject(members[index].value)
	if err != nil {
		return nil, false, fmt.Errorf("%q is not a JSON object: %w", container, err)
	}
	existing := findJSONMember(servers, name)
	if existing < 0 {
		return members, false, nil
	}
	encoded, err := encodeJSONObject(slices.Delete(servers, existing, existing+1))
	if err != nil {
		return nil, false, err
	}
	members[index].value = encoded
	return members, true, nil
}

// writeJSONConfig writes the configuration members, or deletes the file when
// setup created it and they hold nothing but empty objects.
func writeJSONConfig(home, file string, members []jsonMember) error {
	data, err := encodeJSONObject(members)
	if err != nil {
		return err
	}
	if emptyJSONObject(data) {
		return removeMCPConfigFile(home, file, data)
	}
	return writeConfigFile(file, data)
}

// emptyJSONObject reports an object holding nothing but empty objects.
func emptyJSONObject(data []byte) bool {
	members, err := parseJSONObject(data)
	if err != nil {
		return false
	}
	for _, member := range members {
		if !emptyJSONObject(member.value) {
			return false
		}
	}
	return true
}

// removeConfigFile deletes a configuration file left empty. A symlinked file
// (for example one managed in a dotfiles repository) keeps its link and gets
// the empty contents instead.
func removeConfigFile(file string, empty []byte) error {
	if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
		return os.Remove(file)
	}
	return writeConfigFile(file, empty)
}

// removeMCPConfigFile deletes an agent configuration file left empty, and its
// record, when setup created it. A file that was there before setup is the
// user's: it keeps the empty contents.
func removeMCPConfigFile(home, file string, empty []byte) error {
	if !mcpConfigCreated(home, file) {
		return writeConfigFile(file, empty)
	}
	if err := removeConfigFile(file, empty); err != nil {
		return err
	}
	return setMCPConfigCreated(home, file, false)
}

func mergeJSONServer(members []jsonMember, container, name string, entry any, replace bool) ([]byte, bool, error) {
	var servers []jsonMember
	var err error
	index := findJSONMember(members, container)
	if index >= 0 {
		if servers, err = parseJSONObject(members[index].value); err != nil {
			return nil, false, fmt.Errorf("%q is not a JSON object: %w", container, err)
		}
	}
	existing := findJSONMember(servers, name)
	if existing >= 0 && !replace {
		return nil, false, nil
	}
	var value bytes.Buffer
	encoder := json.NewEncoder(&value)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(entry); err != nil {
		return nil, false, err
	}
	if existing >= 0 {
		// In place, so the servers keep their order.
		servers[existing].value = bytes.TrimSpace(value.Bytes())
	} else {
		servers = append(servers, jsonMember{name, bytes.TrimSpace(value.Bytes())})
	}
	encodedServers, err := encodeJSONObject(servers)
	if err != nil {
		return nil, false, err
	}
	if index >= 0 {
		members[index].value = encodedServers
	} else {
		members = append(members, jsonMember{container, encodedServers})
	}
	updated, err := encodeJSONObject(members)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// writeConfigFile replaces a configuration file atomically, keeping its mode.
// A symlinked file (for example one managed in a dotfiles repository) is
// updated at its target, so the link survives.
func writeConfigFile(file string, data []byte) error {
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		file = resolved
	}
	mode := os.FileMode(0600)
	if info, err := os.Stat(file); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".blaxel-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), file)
}
