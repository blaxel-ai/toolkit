package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/sdk-go/option"
	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var GITHUB_RELEASES_URL = "https://api.github.com/repos/blaxel-ai/toolkit/releases"
var UPDATE_CLI_DOC_URL = "https://docs.blaxel.ai/cli-reference/introduction#update"

// ANSI color codes
const (
	colorYellow = "\033[33m"
	colorCyan   = "\033[36m"
	colorGreen  = "\033[32m"
	colorBold   = "\033[1m"
	colorReset  = "\033[0m"
)

// Simple command registry
var commandRegistry = make(map[string]func() *cobra.Command)

// RegisterCommand allows commands to register themselves
func RegisterCommand(name string, cmdFunc func() *cobra.Command) {
	commandRegistry[name] = cmdFunc
}

// GetCommand returns a registered command
func GetCommand(name string) *cobra.Command {
	if cmdFunc, exists := commandRegistry[name]; exists {
		return cmdFunc()
	}
	return &cobra.Command{Use: name, Short: fmt.Sprintf("%s (not implemented)", name)}
}

type versionCache struct {
	Version   string    `json:"version"`
	LastCheck time.Time `json:"last_check"`
}

func getVersionCachePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".blaxel", "version")
}

func readVersionCache() (versionCache, error) {
	var cache versionCache
	path := getVersionCachePath()
	if path == "" {
		return cache, fmt.Errorf("could not determine cache path")
	}

	// Create directory if it doesn't exist
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return cache, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cache, nil
		}
		return cache, err
	}

	if err := json.Unmarshal(data, &cache); err != nil {
		return cache, err
	}

	return cache, nil
}

func writeVersionCache(cache versionCache) error {
	path := getVersionCachePath()
	if path == "" {
		return fmt.Errorf("could not determine cache path")
	}

	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0644)
}

func notifyNewVersionAvailable(latestVersion, currentVersion string) {
	fmt.Fprintf(os.Stderr, "%s⚠️  A new version of Blaxel CLI is available: %s%s%s%s (current: %s%s%s)\n%sYou can update by running: %sbl upgrade%s\n%sOr follow the instructions at %s%s%s\n\n%s",
		colorYellow, colorBold+colorGreen, latestVersion, colorReset, colorYellow, colorBold, currentVersion, colorReset+colorYellow,
		colorYellow, colorBold+colorGreen, colorReset+colorYellow,
		colorYellow, colorCyan, UPDATE_CLI_DOC_URL, colorReset+colorYellow, colorReset)
}

func checkForUpdates(currentVersion string) {
	if currentVersion == "dev" {
		return
	}
	if strings.Contains(currentVersion, "-SNAPSHOT") {
		return
	}

	// Skip update check for pre-release versions
	cleanCurrentVersion := strings.Split(currentVersion, "-SNAPSHOT")[0]
	if semVer, err := semver.NewVersion(cleanCurrentVersion); err == nil {
		if semVer.Prerelease() != "" {
			return // Skip check for pre-release versions like 1.2.3-rc1, 1.2.3-alpha, etc.
		}
	}

	// Read from cache
	cache, err := readVersionCache()
	if err == nil && cache.Version != "" && time.Since(cache.LastCheck) < 6*time.Hour {
		if isNewerVersion(cache.Version, currentVersion) {
			notifyNewVersionAvailable(cache.Version, currentVersion)
		}
		return
	}

	// If cache is invalid or expired, fetch from GitHub
	resp, err := http.Get(GITHUB_RELEASES_URL)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}

	var releases []struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return
	}

	// Filter releases to only include stable versions (N.N.N format)
	var stableVersions []*semver.Version
	for _, release := range releases {
		version := strings.TrimPrefix(release.TagName, "v")

		// Parse with semver to validate format
		semVer, err := semver.NewVersion(version)
		if err != nil {
			continue // Skip invalid versions
		}

		// Only include versions without pre-release identifiers (N.N.N format only)
		if semVer.Prerelease() == "" {
			stableVersions = append(stableVersions, semVer)
		}
	}

	// Find the highest version among stable versions
	if len(stableVersions) == 0 {
		return // No stable versions found
	}

	var latestVersion *semver.Version
	for _, version := range stableVersions {
		if latestVersion == nil || version.GreaterThan(latestVersion) {
			latestVersion = version
		}
	}

	latestVersionString := latestVersion.String()

	// Update cache
	cache = versionCache{
		Version:   latestVersionString,
		LastCheck: time.Now(),
	}
	_ = writeVersionCache(cache)

	if strings.Contains(currentVersion, "-SNAPSHOT") {
		currentVersion = strings.Split(currentVersion, "-SNAPSHOT")[0]
	}
	if isNewerVersion(latestVersionString, currentVersion) {
		notifyNewVersionAvailable(latestVersionString, currentVersion)
	}
}

// isNewerVersion returns true if latestVersion is newer than currentVersion using semver
func isNewerVersion(latestVersion, currentVersion string) bool {
	latest, err1 := semver.NewVersion(latestVersion)
	current, err2 := semver.NewVersion(currentVersion)
	if err1 != nil || err2 != nil {
		// fallback to string compare if semver parsing fails
		return latestVersion != currentVersion
	}
	return latest.GreaterThan(current)
}

var envFiles []string
var config Config
var workspace string
var outputFormat string
var client *blaxel.Client
var verbose bool
var version string

// commit can be set at build time via ldflags: -ldflags "-X github.com/blaxel-ai/toolkit/cli/core.commit=abc1234"
var commit string
var date string
var utc bool
var skipVersionWarning bool
var commandSecrets []string
var rootCmd = &cobra.Command{
	Use:   "bl",
	Short: "Blaxel CLI - manage and deploy AI agents, sandboxes, and resources",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// Command paths contain only registered command names, never user args.
		SetSentryTag("command.class", cmd.CommandPath())

		// bl mcp speaks JSON-RPC on stdout to a coding agent: nothing else may
		// print there. It reads the login itself, for every request.
		if IsMCPBridgeCommand(cmd) {
			return nil
		}

		// Skip version warning for specific commands/conditions
		shouldSkipWarning := skipVersionWarning || cmd.Name() == "setup" ||
			cmd.Name() == "__complete" ||
			cmd.Name() == "completion" ||
			cmd.Name() == "token" ||
			cmd.Name() == "upgrade" ||
			(cmd.Name() == "workspaces" && cmd.Flag("current") != nil && cmd.Flag("current").Changed) ||
			outputFormat == "json" ||
			outputFormat == "yaml"

		if !shouldSkipWarning {
			checkForUpdates(version)
		}

		// Load .env file for all commands except serve, deploy, run, and apply cause they use envFiles.
		// setup and upgrade configure this machine, not a project, so a project's
		// .env must not steer them (for example CLAUDE_CONFIG_DIR).
		excludedCommands := map[string]bool{
			"serve":   true,
			"deploy":  true,
			"run":     true,
			"apply":   true,
			"setup":   true,
			"upgrade": true,
		}
		if !excludedCommands[cmd.Name()] {
			if err := godotenv.Load(); err != nil {
				// Only log error if .env file exists but can't be loaded
				if !os.IsNotExist(err) {
					fmt.Printf("Warning: Could not load .env file: %v\n", err)
				}
			}
		}

		// Flags are parsed by now: make the resolved workspace (flag > BL_WORKSPACE
		// > context) authoritative for the whole process and re-initialize the
		// environment from it. Without this, a -w override keeps the current
		// context's env, and SDK client constructors that re-derive the workspace
		// from BL_WORKSPACE/context send requests to the wrong environment
		// domain (ENG-4262). InitializeEnvironment ends by applying the BL_* URL
		// overrides, preserving the previous behavior here.
		if workspace != "" {
			_ = os.Setenv("BL_WORKSPACE", workspace)
		}
		blaxel.InitializeEnvironment(workspace)

		// Skip config reading for deploy and push commands as they handle their own config logic
		if cmd.Name() != "deploy" && cmd.Name() != "push" {
			readConfigToml("", true)
		}

		// Check if workspace is required but not available
		// Commands that don't require a workspace
		workspaceExemptCommands := map[string]bool{
			"login":            true,
			"logout":           true,
			"setup":            true,
			"version":          true,
			"whoami":           true,
			"upgrade":          true,
			"workspaces":       true,
			"workspace":        true,
			"ws":               true,
			"completion":       true,
			"__complete":       true,
			"help":             true,
			"new":              true,
			"docs":             true,
			"create-sandbox":   true,
			"create-job":       true,
			"create-mcp":       true,
			"create-agent-app": true,
		}

		// Check if command or its parent is exempt (for subcommands like "completion zsh")
		isExempt := workspaceExemptCommands[cmd.Name()]
		if !isExempt && cmd.Parent() != nil {
			isExempt = workspaceExemptCommands[cmd.Parent().Name()]
		}

		if !isExempt {
			// Check if BL_WORKSPACE is set or if there are workspaces in config
			if workspace == "" {
				cfg, _ := blaxel.LoadConfig()
				if len(cfg.Workspaces) == 0 {
					PrintError("Login required", fmt.Errorf("no workspace configured. Please run 'bl login' first to authenticate"))
					Exit(1)
				}
			}

			// Skip credential warning when using environment-based authentication
			if os.Getenv("BL_API_KEY") == "" && os.Getenv("BL_CLIENT_CREDENTIALS") == "" {
				credentials, _ := blaxel.LoadCredentials(workspace)
				if !credentials.IsValid() && workspace != "" {
					PrintWarning(fmt.Sprintf("Invalid credentials for workspace '%s'\n", workspace))
					PrintWarning(fmt.Sprintf("Please run 'bl login %s' to refresh your credentials.\n", workspace))
				}
			}
		}

		// Get OS/arch and commit info for User-Agent
		osArch := goruntime.GOOS + "/" + goruntime.GOARCH
		commitHash := "unknown"

		// Check if commit was injected at build time via ldflags
		if commit != "" {
			if len(commit) > 7 {
				commitHash = commit[:7]
			} else {
				commitHash = commit
			}
		}

		userAgent := fmt.Sprintf("blaxel/cli/golang/%s (%s) blaxel/%s", version, osArch, commitHash)

		// Build client options
		opts := []option.RequestOption{
			option.WithHeader("User-Agent", userAgent),
			option.WithMiddleware(RespectRetrySignals),
		}

		if workspace != "" {
			opts = append(opts, option.WithWorkspace(workspace))
		}

		opts = append(opts, rotationSafeClientOptions(workspace)...)
		c, err := blaxel.NewClientFromConfig(workspace, opts...)
		if err != nil {
			return fmt.Errorf("failed to create client: %w", err)
		}
		client = c

		// Resolve and store the authentication source so that error messages
		// can tell the user where their credentials came from.
		SetAuthSource(ResolveAuthSource(workspace))

		// Register SDK CLI commands
		ctx := context.Background()
		RegisterResourceOperations(ctx)

		return nil
	},
}

// Register global flags before startup hooks inspect the command line.
func init() {
	rootCmd.PersistentFlags().StringVarP(&workspace, "workspace", "w", "", "Specify the workspace name")
	rootCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "", "Output format. One of: pretty,yaml,json,table")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose output")
	rootCmd.PersistentFlags().BoolVarP(&utc, "utc", "u", false, "Enable UTC timezone")
	rootCmd.PersistentFlags().BoolVarP(&skipVersionWarning, "skip-version-warning", "", false, "Skip version warning")
}

// IsShellCompletionRequest resolves the shell's internal completion commands
// using the same global flag definitions as normal CLI execution. Find reads
// flag metadata without parsing values or changing the active configuration.
func IsShellCompletionRequest(args []string) bool {
	if !slices.Contains(args, "__complete") && !slices.Contains(args, "__completeNoDesc") {
		return false
	}
	command := ResolveStartupCommand(args, "__complete", "__completeNoDesc")
	return command == "__complete" || command == "__completeNoDesc"
}

// ResolveStartupCommand returns which of names args invoke, reading the
// global flags as normal execution does, without running anything.
func ResolveStartupCommand(args []string, names ...string) string {
	resolver := &cobra.Command{Use: "bl", Version: "startup", DisableSuggestions: true}
	resolver.PersistentFlags().AddFlagSet(rootCmd.PersistentFlags())
	resolver.InitDefaultHelpFlag()
	resolver.InitDefaultVersionFlag()
	for _, name := range names {
		resolver.AddCommand(&cobra.Command{Use: name, Args: cobra.ArbitraryArgs})
	}
	command, _, err := resolver.Find(args)
	if err != nil {
		return ""
	}
	return command.Name()
}

// completeWorkspaceNames returns a list of workspace names from the local config for shell completion
func completeWorkspaceNames(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	// Load config from ~/.blaxel/config.yaml
	config, err := blaxel.LoadConfig()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	var names []string
	for _, ws := range config.Workspaces {
		if ws.Name != "" {
			if toComplete == "" || strings.HasPrefix(ws.Name, toComplete) {
				names = append(names, ws.Name)
			}
		}
	}

	return names, cobra.ShellCompDirectiveNoFileComp
}

func Execute(releaseVersion string, releaseCommit string, releaseDate string) error {
	if version == "" {
		version = releaseVersion
	}
	if commit == "" {
		commit = releaseCommit
	}
	if date == "" {
		date = releaseDate
	}
	rootCmd.Version = version
	// Define --version before parsing, as cobra only does it after finding the
	// command: otherwise bl --version -o json reads -o as the flag's value.
	rootCmd.InitDefaultVersionFlag()
	if versionFlag := rootCmd.Flags().Lookup("version"); versionFlag != nil {
		versionFlag.Usage = "Print the version (bl -v does the same)"
	}
	if args := os.Args[1:]; isRootVersionShorthand(args) {
		rootCmd.SetArgs(versionShorthandArgs(args))
	}

	// Prompt for tracking consent if not already configured
	promptForTracking()

	// Register workspace flag completion
	_ = rootCmd.RegisterFlagCompletionFunc("workspace", completeWorkspaceNames)

	// Add all registered commands to the root command
	for _, cmdFunc := range commandRegistry {
		cmd := cmdFunc()
		if cmd != nil {
			rootCmd.AddCommand(cmd)
		}
	}

	if workspace == "" {
		// Check for BL_WORKSPACE environment variable first
		if envWorkspace := os.Getenv("BL_WORKSPACE"); envWorkspace != "" {
			workspace = envWorkspace
		} else {
			ctx, _ := blaxel.CurrentContext()
			workspace = ctx.Workspace
		}
	}
	blaxel.InitializeEnvironment(workspace)

	SetSentryTag("version", version)
	SetSentryTag("commit", commit)
	SetSentryTag("command.class", "bl command-resolution")

	// Track CLI installation (fires once per new version)
	TrackCLIInstalled(version)

	return rootCmd.Execute()
}

func CheckForUpdates(currentVersion string) {
	checkForUpdates(currentVersion)
}

func LoadCommandSecrets(commandSecrets []string) {
	SetCommandSecrets(commandSecrets)
	loadCommandSecrets()
}

func SetCommandSecrets(secrets []string) {
	commandSecrets = secrets
}

func ReadSecrets(folder string, envFiles []string) {
	setEnvFiles(envFiles)
	readSecrets(folder)
}

func setEnvFiles(files []string) {
	envFiles = files
}

func ReadConfigToml(folder string, setDefaultType bool) {
	readConfigToml(folder, setDefaultType)
}

// ReadConfigTomlFile is ReadConfigToml for a config file other than blaxel.toml.
// It also returns the parse error, which ReadConfigToml leaves as a warning.
func ReadConfigTomlFile(folder, file string, setDefaultType bool) error {
	return readConfigTomlFile(folder, file, setDefaultType)
}

func GetConfig() Config {
	return config
}

// ResetConfig resets the config to its zero value (useful for testing)
func ResetConfig() {
	config = Config{}
}

// SetConfigType sets the config type
func SetConfigType(t string) {
	config.Type = t
}

// SetConfigImage sets the config image field
func SetConfigImage(image string) {
	config.Image = image
}

// GetClient returns the current client
func GetClient() *blaxel.Client {
	return client
}

// SetClient sets the client (useful for testing)
func SetClient(c *blaxel.Client) {
	client = c
}

// GetWorkspace returns the current workspace
func GetWorkspace() string {
	return workspace
}

// SetWorkspace sets the current workspace
func SetWorkspace(ws string) {
	workspace = ws
}

// GetOutputFormat returns the current output format
func GetOutputFormat() string {
	return outputFormat
}

func GetEnvFiles() []string {
	return envFiles
}

func GetCommandSecrets() []string {
	return commandSecrets
}

func GetVersion() string {
	return version
}

func GetCommit() string {
	return commit
}

func GetDate() string {
	return date
}

func GetVerbose() bool {
	return verbose
}

var interactiveMode bool

func SetInteractiveMode(interactive bool) {
	interactiveMode = interactive
}

func IsInteractiveMode() bool {
	return interactiveMode
}

// IsCIEnvironment returns true when running in a known CI environment.
// It checks common CI environment variables used by providers like GitHub and GitLab.
func IsCIEnvironment() bool {
	if os.Getenv("CI") == "true" || os.Getenv("CI") == "1" {
		return true
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" || os.Getenv("GITLAB_CI") == "true" {
		return true
	}
	if os.Getenv("BUILDKITE") == "true" || os.Getenv("CIRCLECI") == "true" || os.Getenv("TRAVIS") == "true" {
		return true
	}
	if os.Getenv("JENKINS_URL") != "" || os.Getenv("TEAMCITY_VERSION") != "" {
		return true
	}
	return false
}

// IsTerminalInteractive returns true if both stdin and stdout are terminals (TTY).
func IsTerminalInteractive() bool {
	return term.IsTerminal(int(os.Stdout.Fd())) && term.IsTerminal(int(os.Stdin.Fd()))
}

// promptForTracking prompts the user for tracking consent if not already configured.
// Only prompts in interactive mode and not in CI environments.
func promptForTracking() {
	// Skip if tracking is already configured
	if blaxel.IsTrackingConfigured() {
		return
	}

	if isTrackingPromptCommandExempt(os.Args) {
		return
	}

	// Skip in CI environments
	if IsCIEnvironment() {
		return
	}

	// Skip if not in interactive mode
	if !IsTerminalInteractive() {
		return
	}

	// Prompt user for tracking consent
	fmt.Println()
	fmt.Println("Events, properties and opt-outs: " + UsageDisclosureURL)
	fmt.Print("Enable usage and error reports? [y/N] ")

	var response string
	_, _ = fmt.Scanln(&response)

	// Default to false (N) - tracking is opt-in
	enabled := false
	response = strings.ToLower(strings.TrimSpace(response))
	if response == "y" || response == "yes" {
		enabled = true
	}

	blaxel.SetTracking(enabled)

	if enabled {
		fmt.Println("✓ Tracking enabled. Thank you for helping improve Blaxel!")
	} else {
		fmt.Println("✓ Tracking disabled.")
	}
	fmt.Println()
}

func isTrackingPromptCommandExempt(args []string) bool {
	if isInstallTrackingCommandExempt(args) {
		return true
	}
	if len(args) <= 1 {
		return false
	}
	// bl setup asks about error reports itself; bl mcp has no terminal;
	// automatic upgrade refresh never asks.
	command := ResolveStartupCommand(args[1:], "completion", "__complete", "__completeNoDesc", "version", "setup", "mcp", "upgrade")
	return command != "" && command != "bl"
}

// isInstallTrackingCommandExempt reports latency-sensitive, side-effect-free
// commands that must not wait on the telemetry flush at exit.
func isInstallTrackingCommandExempt(args []string) bool {
	if len(args) <= 1 {
		return false
	}

	cmd := args[1]
	return cmd == "completion" || cmd == "__complete" || cmd == "version" || cmd == "--version" ||
		isRootVersionShorthand(args[1:])
}

// isRootVersionShorthand reports bl -v with no command. -v is the --verbose
// shorthand for every command, but bl alone has nothing to be verbose about,
// so there it prints the version like bl --version. bl get -v stays verbose.
func isRootVersionShorthand(args []string) bool {
	// Naming a command makes the resolver reject arguments that are not one,
	// so only flags (global ones, as normal execution reads them) reach bl.
	return slices.Contains(args, "-v") && ResolveStartupCommand(args, "version") == "bl"
}

// versionShorthandArgs returns args with -v replaced by --version.
func versionShorthandArgs(args []string) []string {
	rewritten := slices.Clone(args)
	for i, arg := range rewritten {
		if arg == "-v" {
			rewritten[i] = "--version"
		}
	}
	return rewritten
}

// IsMCPBridgeCommand reports bl mcp, which keeps stdout for JSON-RPC. bl get
// mcp is an alias of functions and does not match.
func IsMCPBridgeCommand(cmd *cobra.Command) bool {
	return cmd.Name() == "mcp" && cmd.Parent() == cmd.Root()
}
