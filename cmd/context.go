package cmd

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"

	"github.com/idebeijer/kubert/internal/config"
	"github.com/idebeijer/kubert/internal/fzf"
	"github.com/idebeijer/kubert/internal/kubeconfig"
	"github.com/idebeijer/kubert/internal/kubert"
	"github.com/idebeijer/kubert/internal/state"
)

type ContextOptions struct {
	Out    io.Writer
	ErrOut io.Writer

	Args   []string
	Nested bool

	Config         config.Config
	ContextLoader  func() ([]kubeconfig.Context, error)
	StateManager   func() (*state.Manager, error)
	Selector       func([]string) (string, error)
	IsInteractive  func() bool
	ShellLauncher  func(kubeconfigPath, originalPath, contextName string, cfg config.Config) error
	TempFileWriter func(kubeconfigPath, contextName, namespace string) (*os.File, func(), error)
	InPlaceWriter  func(kubeconfigPath, contextName, namespace, targetPath string) error
	CurrentContext func() string
}

func NewContextOptions() *ContextOptions {
	return &ContextOptions{
		Out:    os.Stdout,
		ErrOut: os.Stderr,

		ContextLoader: func() ([]kubeconfig.Context, error) {
			cfg := config.Cfg
			fsProvider := kubeconfig.NewFileSystemProvider(cfg.KubeconfigPaths.Include, cfg.KubeconfigPaths.Exclude)
			loader := kubeconfig.NewLoader(kubeconfig.WithProvider(fsProvider))
			return loader.LoadContexts()
		},
		StateManager:  state.NewManager,
		Selector:      fzf.Select,
		IsInteractive: fzf.IsInteractive,
		ShellLauncher: func(kubeconfigPath, originalPath, contextName string, cfg config.Config) error {
			return launchShellWithKubeconfig(kubeconfigPath, originalPath, contextName, cfg)
		},
		TempFileWriter: createTempKubeconfigFile,
		InPlaceWriter:  writeContextToExistingFile,
		CurrentContext: activeShellContext,
	}
}

func NewContextCommand() *cobra.Command {
	o := NewContextOptions()

	cmd := &cobra.Command{
		Use:   "ctx [context-name | -]",
		Short: "Spawn a shell with the selected context",
		Long: `Start a shell with the KUBECONFIG environment variable set to the selected context.
Kubert will issue a temporary kubeconfig file with the selected context, so that multiple shells can be spawned with different contexts.

Use '-' to switch to the previously selected context.`,
		Example: `  # Select a context interactively
  kubert ctx

  # Switch to a specific context
  kubert ctx my-cluster

  # Switch to the previously selected context
  kubert ctx -`,
		Aliases:           []string{"context"},
		SilenceUsage:      true,
		ValidArgsFunction: validContextArgsFunction,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Complete(cmd, args); err != nil {
				return err
			}
			if err := o.Validate(); err != nil {
				return err
			}
			return o.Run()
		},
	}

	cmd.Flags().BoolVar(&o.Nested, "nested", false, "spawn a nested sub-shell instead of switching context in-place")

	return cmd
}

func (o *ContextOptions) Complete(cmd *cobra.Command, args []string) error {
	o.Out = cmd.OutOrStdout()
	o.ErrOut = cmd.ErrOrStderr()
	o.Args = args
	o.Config = config.Cfg
	o.Nested = o.Nested || o.Config.Nested
	return nil
}

func (o *ContextOptions) Validate() error {
	return nil
}

func (o *ContextOptions) Run() error {
	sm, err := o.StateManager()
	if err != nil {
		return fmt.Errorf("error creating state manager: %w", err)
	}

	contexts, err := o.ContextLoader()
	if err != nil {
		return fmt.Errorf("error loading contexts: %w", err)
	}
	slog.Debug("Contexts loaded", "count", len(contexts))

	contextNames := getContextNames(contexts)
	sort.Strings(contextNames)

	currentContext := o.currentContext()

	selectedContextName, err := o.selectContextName(contextNames, sm, currentContext)
	if err != nil {
		return err
	}
	if selectedContextName == "" {
		return nil
	}

	selectedContext, found := findContextByName(contexts, selectedContextName)
	if !found {
		return fmt.Errorf("context %s not found", selectedContextName)
	}

	if os.Getenv(kubert.ShellActiveEnvVar) == "1" && !o.Nested {
		return o.switchContextInPlace(sm, currentContext, selectedContextName, selectedContext)
	}

	contextInState, _ := sm.ContextInfo(selectedContextName)
	tempKubeconfig, cleanup, err := o.TempFileWriter(selectedContext.FilePath, selectedContextName, contextInState.LastNamespace)
	if err != nil {
		return err
	}
	defer cleanup()

	slog.Debug("Created a new kubeconfig with the specified context", "tempKubeconfig", tempKubeconfig.Name())

	if err := sm.RecordContextSwitch(currentContext, selectedContextName); err != nil {
		slog.Warn("Failed to record context switch", "error", err)
	}

	return o.ShellLauncher(tempKubeconfig.Name(), selectedContext.FilePath, selectedContextName, o.Config)
}

func validateManagedKubeconfigPath(path string) error {
	clean := filepath.Clean(path)
	tmpDir := filepath.Clean(os.TempDir())
	if !strings.HasPrefix(clean, tmpDir+string(filepath.Separator)) {
		return fmt.Errorf("KUBERT_SHELL_KUBECONFIG %q is not inside the system temp directory, refusing to overwrite", path)
	}
	fi, err := os.Lstat(clean) //nolint:gosec // G703: path is validated above
	if err != nil {
		return fmt.Errorf("cannot stat KUBERT_SHELL_KUBECONFIG: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("KUBERT_SHELL_KUBECONFIG %q is not a regular file, refusing to overwrite", path)
	}
	return nil
}

func (o *ContextOptions) switchContextInPlace(sm *state.Manager, currentContext, contextName string, ctx kubeconfig.Context) error {
	existingKubeconfigPath := os.Getenv(kubert.ShellKubeconfigEnvVar)
	if existingKubeconfigPath == "" {
		return fmt.Errorf("KUBERT_SHELL_KUBECONFIG not set; cannot switch context in-place")
	}
	if err := validateManagedKubeconfigPath(existingKubeconfigPath); err != nil {
		return err
	}

	if n := sm.InPlaceSwitchWarnCount(); n < state.InPlaceSwitchWarnMax {
		yellow := color.New(color.FgHiYellow).SprintFunc()
		remaining := state.InPlaceSwitchWarnMax - n - 1
		var timesNote string
		switch remaining {
		case 0:
			timesNote = "(last time this warning is shown)"
		case 1:
			timesNote = "(this warning will be shown 1 more time)"
		default:
			timesNote = fmt.Sprintf("(this warning will be shown %d more times)", remaining)
		}
		fmt.Fprintf(o.ErrOut, "%s kubert context behavior has changed (v0.8.0+) - showing this warning because you switched contexts in an active kubert shell.\n",
			yellow("Warning:"))
		fmt.Fprintln(o.ErrOut)
		fmt.Fprintln(o.ErrOut, "         Contexts are now updated in-place instead of spawning a new nested shell on every switch.")
		fmt.Fprintln(o.ErrOut, "         This does not break isolation between shells, but kubert will now reuse the existing shell rather than nesting a new one.")
		fmt.Fprintln(o.ErrOut)
		fmt.Fprintln(o.ErrOut, "         You can safely ignore this if you don't rely on a new nested sub-shell being created on every context switch.")
		fmt.Fprintln(o.ErrOut, "         Use --nested or set 'nested: true' in config to restore the previous behaviour.")
		fmt.Fprintln(o.ErrOut)
		fmt.Fprintln(o.ErrOut, "         See https://github.com/idebeijer/kubert/releases/tag/v0.8.0 for details.")
		fmt.Fprintln(o.ErrOut)
		fmt.Fprintf(o.ErrOut, "         %s\n", timesNote)
		if err := sm.RecordInPlaceSwitchWarn(); err != nil {
			slog.Warn("Failed to record in-place switch warning count", "error", err)
		}
	}

	contextInState, _ := sm.ContextInfo(contextName)

	// Fire post-context hook before switching (signals leaving the old context).
	if o.Config.Hooks.PostShell != "" {
		if err := executeHook(
			o.Config.Hooks.PostShell, "post-context",
			kubert.ShellContextEnvVar+"="+os.Getenv(kubert.ShellContextEnvVar),
			kubert.ShellOriginalKubeconfigEnvVar+"="+os.Getenv(kubert.ShellOriginalKubeconfigEnvVar),
		); err != nil {
			slog.Warn("Failed to execute post-context hook", "error", err)
		}
	}

	if err := o.InPlaceWriter(ctx.FilePath, contextName, contextInState.LastNamespace, existingKubeconfigPath); err != nil {
		return fmt.Errorf("failed to update kubeconfig: %w", err)
	}

	if err := sm.RecordContextSwitch(currentContext, contextName); err != nil {
		slog.Warn("Failed to record context switch", "error", err)
	}

	// Write env-update file so the shell function can source the new values.
	if os.Getenv(kubert.ShellInitEnvVar) == "1" {
		if err := writeEnvUpdateFile(contextName, ctx.FilePath); err != nil {
			slog.Warn("Failed to write env update file", "error", err)
		}
	}

	// Fire pre-context hook after switching (signals entering the new context).
	// Inject the new context name so the hook sees the correct value even though
	// KUBERT_SHELL_CONTEXT in the running shell cannot be updated from a child process.
	if o.Config.Hooks.PreShell != "" {
		if err := executeHook(
			o.Config.Hooks.PreShell, "pre-context",
			kubert.ShellContextEnvVar+"="+contextName,
			kubert.ShellOriginalKubeconfigEnvVar+"="+ctx.FilePath,
		); err != nil {
			slog.Warn("Failed to execute pre-context hook", "error", err)
		}
	}

	return nil
}

func (o *ContextOptions) currentContext() string {
	if o.CurrentContext != nil {
		return o.CurrentContext()
	}
	return activeShellContext()
}

func activeShellContext() string {
	if os.Getenv(kubert.ShellActiveEnvVar) != "1" {
		return ""
	}
	kubeconfigPath := os.Getenv(kubert.ShellKubeconfigEnvVar)
	if kubeconfigPath != "" {
		cfg, err := clientcmd.LoadFromFile(kubeconfigPath)
		if err == nil && cfg.CurrentContext != "" {
			return cfg.CurrentContext
		}
	}
	return os.Getenv(kubert.ShellContextEnvVar)
}

func (o *ContextOptions) selectContextName(contextNames []string, sm *state.Manager, currentContext string) (string, error) {
	if len(o.Args) > 0 {
		if o.Args[0] != "-" {
			return o.Args[0], nil
		}

		previousContext, exists := sm.PreviousContext(currentContext)
		if !exists {
			return "", fmt.Errorf("no previous context found")
		}
		return previousContext, nil
	}

	if !o.IsInteractive() {
		o.printContextNames(contextNames)
		return "", nil
	}

	return o.Selector(contextNames)
}

func (o *ContextOptions) printContextNames(contextNames []string) {
	for _, name := range contextNames {
		fmt.Fprintln(o.Out, name)
	}
}

func getContextNames(contexts []kubeconfig.Context) []string {
	names := make([]string, 0, len(contexts))
	for _, context := range contexts {
		names = append(names, context.Name)
	}
	return names
}

func findContextByName(contexts []kubeconfig.Context, name string) (kubeconfig.Context, bool) {
	for _, context := range contexts {
		if context.Name == name {
			return context, true
		}
	}
	return kubeconfig.Context{}, false
}

func buildKubeconfigForContext(kubeconfigPath, selectedContextName, namespace string) (*api.Config, error) {
	cfg, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		return nil, err
	}

	selectedContext := cfg.Contexts[selectedContextName]
	if selectedContext == nil {
		return nil, fmt.Errorf("context %s not found in kubeconfig", selectedContextName)
	}
	selectedCluster := cfg.Clusters[selectedContext.Cluster]
	if selectedCluster == nil {
		return nil, fmt.Errorf("cluster %s not found in kubeconfig", selectedContext.Cluster)
	}
	selectedAuthInfo := cfg.AuthInfos[selectedContext.AuthInfo]
	if selectedAuthInfo == nil {
		return nil, fmt.Errorf("auth info %s not found in kubeconfig", selectedContext.AuthInfo)
	}

	newConfig := api.NewConfig()
	newConfig.Contexts[selectedContextName] = selectedContext
	newConfig.Clusters[selectedContext.Cluster] = selectedCluster
	newConfig.AuthInfos[selectedContext.AuthInfo] = selectedAuthInfo
	newConfig.CurrentContext = selectedContextName
	if namespace != "" {
		newConfig.Contexts[selectedContextName].Namespace = namespace
	}

	return newConfig, nil
}

func createTempKubeconfigFile(kubeconfigPath, selectedContextName, namespace string) (*os.File, func(), error) {
	newConfig, err := buildKubeconfigForContext(kubeconfigPath, selectedContextName, namespace)
	if err != nil {
		return nil, nil, err
	}

	tempKubeconfig, err := os.CreateTemp("", "kubert-*.yaml")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = tempKubeconfig.Close()
		// #nosec G703 -- temporal file created by the program is safe
		_ = os.Remove(tempKubeconfig.Name())
	}

	if err := tempKubeconfig.Chmod(0o600); err != nil {
		cleanup()
		return nil, nil, err
	}

	if err := clientcmd.WriteToFile(*newConfig, tempKubeconfig.Name()); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("failed to write kubeconfig: %w", err)
	}

	return tempKubeconfig, cleanup, nil
}

func writeContextToExistingFile(kubeconfigPath, selectedContextName, namespace, targetPath string) error {
	newConfig, err := buildKubeconfigForContext(kubeconfigPath, selectedContextName, namespace)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), "kubert-*.yaml")
	if err != nil {
		return fmt.Errorf("failed to create temp kubeconfig: %w", err)
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	if err := clientcmd.WriteToFile(*newConfig, tmpName); err != nil {
		// #nosec G703 -- tmpName is created by os.CreateTemp, not user input
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to write kubeconfig: %w", err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil { // #nosec G703 -- tmpName is created by os.CreateTemp, not user input
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to replace kubeconfig: %w", err)
	}
	return nil
}

func getUserShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh" // Default to /bin/sh if SHELL is not set
	}
	return shell
}

type ShellOptions struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func DefaultShellOptions() ShellOptions {
	return ShellOptions{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
}

func launchShellWithKubeconfig(kubeconfigPath, originalKubeconfigPath, contextName string, cfg config.Config, opts ...ShellOptions) error {
	opt := DefaultShellOptions()
	if len(opts) > 0 {
		opt = opts[0]
	}

	env := os.Environ()
	env = append(env, "KUBECONFIG="+kubeconfigPath)
	env = append(env, kubert.ShellActiveEnvVar+"=1")
	env = append(env, kubert.ShellKubeconfigEnvVar+"="+kubeconfigPath)
	// Only set KUBERT_SHELL_CONTEXT and KUBERT_SHELL_ORIGINAL_KUBECONFIG when the
	// shell function is active. Without it there is no mechanism to update these vars
	// after in-place switches, so a stale value is worse than no value.
	if os.Getenv(kubert.ShellInitEnvVar) == "1" {
		env = append(env, kubert.ShellOriginalKubeconfigEnvVar+"="+originalKubeconfigPath)
		env = append(env, kubert.ShellContextEnvVar+"="+contextName)
	}

	statefile, _ := state.FilePath()
	env = append(env, kubert.ShellStateFilePathEnvVar+"="+statefile)

	// Execute pre-shell hook if configured
	if cfg.Hooks.PreShell != "" {
		if err := executeHook(
			cfg.Hooks.PreShell, "pre-shell",
			kubert.ShellContextEnvVar+"="+contextName,
			kubert.ShellOriginalKubeconfigEnvVar+"="+originalKubeconfigPath,
		); err != nil {
			slog.Warn("Failed to execute pre-shell hook", "error", err)
		}
	}

	// Launch the shell with the current environment, including the modified KUBECONFIG
	shellCmd := exec.Command(getUserShell())
	shellCmd.Env = env
	shellCmd.Stdin = opt.Stdin
	shellCmd.Stdout = opt.Stdout
	shellCmd.Stderr = opt.Stderr

	shellErr := shellCmd.Run()

	// Execute post-shell hook if configured (always run, even if shell exited with error)
	if cfg.Hooks.PostShell != "" {
		if err := executeHook(
			cfg.Hooks.PostShell, "post-shell",
			kubert.ShellContextEnvVar+"="+contextName,
			kubert.ShellOriginalKubeconfigEnvVar+"="+originalKubeconfigPath,
		); err != nil {
			slog.Warn("Failed to execute post-shell hook", "error", err)
		}
	}

	if shellErr != nil {
		if exitErr, ok := shellErr.(*exec.ExitError); ok && exitErr.ExitCode() == 130 {
			return nil // Exit code 130 means the shell received SIGINT (Ctrl+C), not an error
		}
		return fmt.Errorf("failed to launch shell: %w", shellErr)
	}

	return nil
}

func executeHook(hookCommand, hookType string, extraEnv ...string) error {
	hookCmd := exec.Command(getUserShell(), "-c", hookCommand)
	env := os.Environ()
	env = append(env, extraEnv...)
	hookCmd.Env = env
	hookCmd.Stdout = os.Stdout
	hookCmd.Stderr = os.Stderr

	if err := hookCmd.Run(); err != nil {
		return fmt.Errorf("%s hook failed: %w", hookType, err)
	}

	return nil
}

func validContextArgsFunction(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	cfg := config.Cfg
	fsProvider := kubeconfig.NewFileSystemProvider(cfg.KubeconfigPaths.Include, cfg.KubeconfigPaths.Exclude)
	loader := kubeconfig.NewLoader(kubeconfig.WithProvider(fsProvider))

	contexts, err := loader.LoadContexts()
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}

	contextNames := getContextNames(contexts)
	sort.Strings(contextNames)

	return contextNames, cobra.ShellCompDirectiveNoFileComp
}
