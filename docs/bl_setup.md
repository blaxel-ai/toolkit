---
title: "bl setup"
slug: bl_setup
---
## bl setup

Set up Blaxel for your coding agents and log in

### Synopsis

Set up everything Blaxel needs on this machine, then log in.

When logging in without a specified workspace, if your account has no
workspaces, setup opens the Console so you can create or join one, and waits
up to five minutes for it to become available.

For the coding agents found on this machine (Claude Code, Codex, Cursor, ...),
setup can install the Blaxel agent skills and add two MCP servers: blaxel, to
manage your workspace resources, and blaxel-docs, to search the Blaxel
documentation. It then logs you in to Blaxel in your browser. The agents use
that login through bl mcp, so they need no sign-in of their own.

Changing a coding agent's configuration needs your approval. In a terminal,
setup first asks how to set up Blaxel. Quick install, the default, adds
everything it lists. Custom install goes through one step per group (coding
agents, Blaxel, this machine) with a checkbox on each line, all checked: Space
unchecks the line under the cursor (or checks it again), Enter goes to the next
step and installs on the last one, Esc goes back. An unchecked agent gets
nothing new. Unchecked Agent skills installs no skills; checked, it writes them
to ~/.agents/skills, which several agents read, and refreshes them in the
agents that already have them. Esc on the first screen quits and changes
nothing.
Where the terminal cannot show that screen, setup asks "Add Blaxel to your
coding agents? [Y/n]" instead: Enter or y adds them, n leaves them alone.

Without a terminal the answer is no: setup adds nothing to coding agents
unless you ask for it with --yes, with --agent for the agents you name, or
with BL_INSTALL_SKILLS=true or BL_INSTALL_MCP=true. The --yes an installer
passes on its own does not count. Without a terminal, setup also skips the
browser login, so run bl login afterwards.

The usage and error reports toggle controls the saved tracking preference.
New setup plans keep reports selected by default; an existing saved choice is
retained. Anonymous usage capture is disabled in CI, by any nonempty
DO_NOT_TRACK, or by BL_INSTALL_TRACKING=false. Error reports keep the SDK's
existing DO_NOT_TRACK semantics.

Events, properties and opt-outs: https://docs.blaxel.ai/Security/Data-collection-and-privacy

Setup only adds what is missing, and it is safe to run again after
installing another agent. MCP server entries you configured yourself are left
unchanged; the hosted blaxel server added by earlier versions is switched to
bl mcp. A blaxel server that the Blaxel plugin provides is left to the plugin.

```
bl setup [flags]
```

### Examples

```
  # See what setup found, then answer Y or n
  bl setup

  # Add Blaxel to the detected coding agents without asking (scripts, CI)
  bl setup --yes

  # Set up only Claude Code and Codex, without logging in
  bl setup --agent claude-code,codex --skip-login
```

### Options

```
      --agent strings   Coding agents to set up instead of the detected ones (for example claude-code,codex)
  -h, --help            help for setup
      --skip-login      Do not log in to Blaxel
      --skip-mcp        Do not add the Blaxel MCP servers
      --skip-skills     Do not install the Blaxel agent skills
  -y, --yes             Answer yes without asking: add Blaxel to the detected coding agents
```

### Options inherited from parent commands

```
  -o, --output string          Output format. One of: pretty,yaml,json,table
      --skip-version-warning   Skip version warning
  -u, --utc                    Enable UTC timezone
  -v, --verbose                Enable verbose output
  -w, --workspace string       Specify the workspace name
```

### SEE ALSO

* [bl](bl.md)	 - Blaxel CLI - manage and deploy AI agents, sandboxes, and resources

