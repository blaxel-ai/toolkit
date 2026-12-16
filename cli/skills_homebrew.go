package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/blaxel-ai/toolkit/cli/agentsetup"
	"github.com/blaxel-ai/toolkit/cli/core"
	"golang.org/x/term"
)

func refreshHomebrewSetup() {
	install := homebrewRefreshFor(os.Args[1:], func() { refreshSetup(setupOptions{}) })
	if install == nil {
		return
	}
	executable, err := os.Executable()
	if err == nil {
		setupHomebrewRefresh(executable, install)
		offerHomebrewSetup(executable)
	}
}

// offerHomebrewSetup asks a new Homebrew user, once, whether to add Blaxel to
// their coding agents. Homebrew cannot ask during brew install (no terminal,
// and a sandbox that keeps the formula out of the home directory), so the
// question comes on the first command the user runs in a terminal. It is never
// asked where nobody can answer: without a terminal, in CI, or when a coding
// agent runs bl. Without an answer nothing is added.
func offerHomebrewSetup(executable string) {
	if !homebrewOfferAllowed(os.Args[1:], os.Getenv, homebrewOfferTerminal(term.IsTerminal)) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	bl, err := agentsetup.BlCommandPath(os.Executable)
	if err != nil {
		return
	}
	options := setupOptions{home: home, env: os.Getenv, out: os.Stderr, mcp: agentsetup.NewMCPEnv(home)}
	options.resourceServer, options.documentsServer = agentsetup.ResourceMCPServer(bl), agentsetup.DocsMCPServer()
	options.installSkills = agentsetup.InstallSkillsForSafely
	askHomebrewSetup(executable, options, os.Stdin, func() bool { return setupLoginState("") != "" })
}

// homebrewOfferTerminal reports whether someone can see and answer the
// question: stdin and stdout are terminals, and so is stderr, where the
// question goes. With stderr redirected (bl get agents 2>log), the command
// would wait for an answer to a question nobody sees.
func homebrewOfferTerminal(isTerminal func(fd int) bool) bool {
	for _, stream := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if !isTerminal(int(stream.Fd())) {
			return false
		}
	}
	return true
}

// homebrewOfferAllowed holds the checks that need no file access: someone at a
// terminal, no CI or coding agent, setup not turned off, and a command that
// can wait for an answer. bl mcp and shell completion talk to programs, bl
// setup and bl skills set up Blaxel themselves, and help and version output
// should not be held up by a question.
func homebrewOfferAllowed(args []string, env func(string) string, interactive bool) bool {
	if !interactive || agentsetup.CIEnvironment(env) || agentsetup.CodingAgentEnvironment(env) {
		return false
	}
	if skills, mcp := automaticSetupOffers(env); !skills && !mcp {
		return false
	}
	if core.IsShellCompletionRequest(args) {
		return false
	}
	for _, arg := range args {
		if arg == "-h" || arg == "--help" || arg == "--version" {
			return false
		}
	}
	names := []string{"mcp", "skills", "setup", "upgrade", "version", "help", "completion"}
	return !slices.Contains(names, core.ResolveStartupCommand(args, names...))
}

// askHomebrewSetup asks once per user, from a Homebrew installation only, and
// only while Blaxel is in none of the detected coding agents: a user who
// already set it up, with bl setup or by hand, is never asked. The question is
// recorded before it is shown, so an interrupted answer is not asked again.
// Enter or y adds the skills and MCP servers to the detected agents; anything
// else, or a closed input, adds nothing.
func askHomebrewSetup(executable string, options setupOptions, in io.Reader, loggedIn func() bool) bool {
	realPath, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return false
	}
	if _, version := agentsetup.HomebrewSkillsLocation(realPath); version == "" {
		return false
	}
	marker := filepath.Join(options.home, ".blaxel", "setup", "homebrew", "offered")
	if _, err := os.Stat(marker); err == nil {
		return false
	}
	agents := agentsetup.DetectedSetupAgents(options.home, options.env)
	if blaxelInAgents(options, agents) {
		// Set up already: nothing to ask, now or later.
		_, _ = claimSkillsInstall(marker)
		return false
	}
	if len(agents) == 0 {
		// Ask once a coding agent is installed.
		return false
	}
	if claimed, err := claimSkillsInstall(marker); err != nil || !claimed {
		return false
	}
	names := make([]string, 0, len(agents))
	for _, agent := range agents {
		names = append(names, agent.Name)
	}
	_, _ = fmt.Fprintf(options.out, "\nBlaxel can add its agent skills and MCP servers to %s.\nAdd them now? [Y/n] ", joinNames(names))
	answer, err := readAnswer(in)
	answer = strings.ToLower(strings.TrimSpace(answer))
	if !(answer == "y" || answer == "yes" || answer == "" && err == nil) {
		_, _ = fmt.Fprintln(options.out, "Nothing was added. Run bl setup any time to add Blaxel to your coding agents.")
		_, _ = fmt.Fprintln(options.out)
		return true
	}
	_, _ = fmt.Fprintln(options.out, "Adding Blaxel to your coding agents...")
	options.adding = true
	options.env = approvedSetupEnv(options.env)
	runSetupRefresh(context.Background(), options)
	if !loggedIn() {
		_, _ = fmt.Fprintln(options.out, "Run bl login so your agents can use your Blaxel workspace.")
	}
	_, _ = fmt.Fprintln(options.out)
	return true
}

// blaxelInAgents reports whether Blaxel skills or MCP servers of any kind are
// already there, the Blaxel plugin's server included.
func blaxelInAgents(options setupOptions, agents []agentsetup.SkillsAgent) bool {
	if len(agentsetup.InstalledBlaxelSkills(options.home, options.env)) > 0 {
		return true
	}
	for _, agent := range agents {
		target, ok := agentsetup.MCPTargets[agent.ID]
		if !ok {
			continue
		}
		for _, server := range []agentsetup.MCPServer{options.resourceServer, options.documentsServer} {
			if target.Entry(options.mcp, server.Name) != nil || server.Plugin && target.PluginServes(options.mcp) {
				return true
			}
		}
	}
	return false
}

// approvedSetupEnv records the user's yes as the setup refresh's opt-ins, and
// keeps a part they turned off with =false off.
func approvedSetupEnv(env func(string) string) func(string) string {
	return func(name string) string {
		if (name == agentsetup.SkillsInstallEnv || name == mcpInstallEnv) && !envDisabled(env, name) {
			return "true"
		}
		return env(name)
	}
}

// readAnswer reads one line a byte at a time, so the command that runs next
// still gets whatever the user typed after it.
func readAnswer(in io.Reader) (string, error) {
	var line []byte
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return string(line), nil
			}
			line = append(line, buf[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}

func joinNames(names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// homebrewRefreshFor returns what the first command on a new Homebrew keg does
// about the refresh: nothing yet (nil) for agent handshakes and shell
// completion, which must never wait for a download, for bl upgrade, and for
// bl skills, which installs skills only and leaves the MCP refresh pending;
// only recording the keg for bl setup, which sets up both itself; otherwise
// the refresh. The command is resolved as cobra will, so a flag
// value or argument such as `bl get mcp` does not count.
func homebrewRefreshFor(args []string, refresh func()) func() {
	if core.IsShellCompletionRequest(args) {
		return nil
	}
	if !slices.ContainsFunc(args, func(arg string) bool { return arg == "mcp" || arg == "skills" || arg == "setup" || arg == "upgrade" }) {
		return refresh
	}
	command := core.ResolveStartupCommand(args, "mcp", "skills", "setup", "upgrade")
	switch {
	case isMCPBridgeArgs([]string{command}) || command == "upgrade" || command == "skills":
		return nil
	case command == "setup":
		return func() {}
	}
	return refresh
}

// isMCPBridgeArgs reports bl mcp, as setup writes it into agent configurations.
func isMCPBridgeArgs(args []string) bool {
	return len(args) > 0 && args[0] == "mcp"
}

// setupHomebrewRefresh records an attempt before installing, so concurrent
// launches and failures cannot repeatedly delay commands. A failed attempt can
// be retried explicitly with bl upgrade or bl setup.
func setupHomebrewRefresh(executable string, install func()) {
	if skills, mcp := automaticSetupOffers(os.Getenv); !skills && !mcp {
		return
	}
	realPath, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return
	}
	_, version := agentsetup.HomebrewSkillsLocation(realPath)
	if version == "" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	marker := filepath.Join(home, ".blaxel", "setup", "homebrew", version)
	claimed, err := claimSkillsInstall(marker)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Could not save Blaxel setup refresh state; retry with bl setup.")
		return
	}
	if claimed {
		install()
	}
}

func claimSkillsInstall(marker string) (bool, error) {
	file, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
			return false, err
		}
		file, err = os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	}
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}
