package agentsetup

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	skillsInstallOnce  sync.Once
	skillsInstallError error
)

const (
	// skillsRepo is the GitHub repository holding the Blaxel agent skills.
	skillsRepo = "blaxel-ai/agent-skills"
	// SkillsInstallEnv controls skills installation: "false" disables it, "true" forces it.
	SkillsInstallEnv = "BL_INSTALL_SKILLS"
)

// skillsInstallCommand is the command that installs or refreshes the skills.
func skillsInstallCommand() string {
	return "bl skills install"
}

// SkillsInstallDisabled reports whether automatic skills updates should be
// skipped: BL_INSTALL_SKILLS=false always disables them, and CI environments
// are skipped unless BL_INSTALL_SKILLS=true (mirrors install.sh / install.ps1).
// Updates only ever touch skills that are already installed; see
// AutomaticInstallOptedIn for adding them anywhere new.
func SkillsInstallDisabled(env func(string) string) bool {
	return AutomaticInstallDisabled(env, SkillsInstallEnv)
}

// AutomaticInstallOptedIn reports whether the user asked, with setting=true,
// for an automatic run (the installers, bl upgrade, a Homebrew update) to add
// Blaxel to coding agents that do not have it yet. Without it, automatic runs
// only refresh what the user already installed: writing to an agent's
// configuration is opt-in.
func AutomaticInstallOptedIn(env func(string) string, setting string) bool {
	return strings.EqualFold(strings.TrimSpace(env(setting)), "true")
}

// AgentsWithSkills returns the detected agents that already have at least one
// installed Blaxel skill: the only ones an automatic update may write to.
func AgentsWithSkills(home string, env func(string) string) []SkillsAgent {
	skills := InstalledBlaxelSkills(home, env)
	if len(skills) == 0 {
		return nil
	}
	var agents []SkillsAgent
	for _, agent := range detectedSkillsAgents(home, env) {
		for _, skill := range skills {
			if SkillsInstalledFor(agent, home, env, []string{skill}) {
				agents = append(agents, agent)
				break
			}
		}
	}
	return agents
}

func AutomaticInstallDisabled(env func(string) string, setting string) bool {
	switch strings.ToLower(strings.TrimSpace(env(setting))) {
	case "false":
		return true
	case "true":
		return false
	}

	return CIEnvironment(env)
}

func CIEnvironment(env func(string) string) bool {
	for _, name := range []string{"CI", "GITHUB_ACTIONS", "GITLAB_CI", "CIRCLECI", "TRAVIS", "JENKINS_URL", "BUILDKITE"} {
		if env(name) != "" {
			return true
		}
	}
	return false
}

// CodingAgentEnvironment reports whether a coding agent runs this process, from
// the markers agents set in their shells (the same list as install.sh). Nobody
// at such a terminal should be asked a question.
func CodingAgentEnvironment(env func(string) string) bool {
	for _, name := range []string{"CLAUDECODE", "CURSOR_AGENT", "GEMINI_CLI", "CODEX_THREAD_ID", "CODEX_SANDBOX", "OPENCODE", "GOOSE_TERMINAL", "AGENT", "AI_AGENT"} {
		if env(name) != "" {
			return true
		}
	}
	return false
}

func InstallSkillsOnce() error {
	skillsInstallOnce.Do(func() { skillsInstallError = runSkillsInstall() })
	return skillsInstallError
}

func runSkillsInstall() error {
	fmt.Fprintln(os.Stderr, "Installing Blaxel skills for coding agents...")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := installDetectedSkills(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, skillsInstalledMessage(result))
	return nil
}

func skillsInstalledMessage(result SkillsInstallResult) string {
	target := "to ~/.agents/skills"
	if len(result.Agents) > 0 {
		target = "for " + joinSkillsNames(result.Agents)
	}
	var messages []string
	if len(result.Skills) > 0 {
		messages = append(messages, fmt.Sprintf("Blaxel skills installed %s (%s). Restart your coding agent to load them.",
			target, strings.Join(result.Skills, ", ")))
	}
	if len(result.Preserved) > 0 {
		messages = append(messages, "Kept externally managed Blaxel skills ("+strings.Join(result.Preserved, ", ")+"); their contents and upstream update records were left unchanged.")
	}
	if len(result.Repaired) > 0 {
		messages = append(messages, "Automatically linked skill paths to existing copies.")
	}
	for _, backup := range result.Backups {
		messages = append(messages, "Previous copy backed up at "+backup)
	}
	return strings.Join(messages, "\n")
}

func SkillsInstallDetail(result SkillsInstallResult) string {
	detail := strings.Join(result.Skills, ", ")
	if len(result.Preserved) > 0 {
		if detail != "" {
			detail += " · "
		}
		detail += "kept externally managed: " + strings.Join(result.Preserved, ", ")
	}
	if len(result.Repaired) > 0 {
		if detail != "" {
			detail += " · "
		}
		detail += "skill paths auto-fixed"
	}
	return detail
}

func joinSkillsNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
