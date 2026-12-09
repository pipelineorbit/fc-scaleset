package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"oras.land/oras-go/v2/registry"

	"github.com/pipelineorbit/fc-scaleset/internal/agent"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
)

const applicationName = "fc-scaleset"

var (
	version   = "dev"
	commitSHA = "unknown"
)

func main() {
	if err := newCommand(defaultActions()).Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(agent.ExitStatus(err))
	}
}

// actions are what the commands run, replaceable in tests.
type actions struct {
	run    func(context.Context, Config) error
	delete func(context.Context, DeleteConfig) error
	pull   func(context.Context, PullConfig) error
	push   func(context.Context, PushConfig) error
	smoke  func(context.Context, SmokeConfig) error

	agent        func(context.Context, AgentConfig) error
	agentNetwork func(context.Context, AgentNetworkConfig) error

	controller   func(context.Context, ControllerConfig) error
	ctlJoinToken func(context.Context, CtlConfig) error
	ctlServers   func(context.Context, CtlConfig) error

	ctlJoinTokens      func(context.Context, CtlConfig) error
	ctlJoinTokenDelete func(context.Context, CtlConfig) error
	ctlServer          func(context.Context, CtlConfig) error
	ctlStatus          func(context.Context, CtlConfig) error
	ctlScaleSets       func(context.Context, CtlConfig) error
	ctlRunners         func(context.Context, CtlConfig) error
	ctlServerLabel     func(context.Context, CtlConfig) error
	ctlServerDelete    func(context.Context, CtlConfig) error
	ctlRunnerStop      func(context.Context, CtlConfig) error
	ctlScaleSetPause   func(context.Context, CtlConfig) error
	ctlScaleSetRemove  func(context.Context, CtlConfig) error
}

func defaultActions() actions {
	return actions{
		run: run, delete: deleteScaleSet, pull: pullImage, push: pushImage, smoke: smoke, agent: runAgent, agentNetwork: agentNetwork,
		controller: runController, ctlJoinToken: ctlJoinToken, ctlServers: ctlServers,
		ctlJoinTokens: ctlJoinTokens, ctlJoinTokenDelete: ctlJoinTokenDelete, ctlServer: ctlServer,
		ctlStatus: ctlStatus, ctlScaleSets: ctlScaleSets, ctlRunners: ctlRunners,
		ctlServerLabel: ctlServerLabel, ctlServerDelete: ctlServerDelete, ctlRunnerStop: ctlRunnerStop,
		ctlScaleSetPause: ctlScaleSetPause, ctlScaleSetRemove: ctlScaleSetRemove,
	}
}

// DeleteConfig is the configuration of the delete command.
type DeleteConfig struct {
	LogConfig
	ScaleSetConfig
}

func (c *DeleteConfig) Validate() error {
	if err := c.LogConfig.Validate(); err != nil {
		return err
	}
	return c.ScaleSetConfig.Validate()
}

// PullConfig is the configuration of the image pull command.
type PullConfig struct {
	LogConfig
	VMConfig
	// Dir, if set, is where to write the image's files instead of preparing
	// it in the state directory.
	Dir string
}

func (c *PullConfig) Validate() error {
	if err := c.LogConfig.Validate(); err != nil {
		return err
	}
	return c.VMConfig.Validate()
}

// PushConfig is the configuration of the image push command.
type PushConfig struct {
	LogConfig
	Image       string
	Dir         string
	Annotations []string
}

func (c *PushConfig) Validate() error {
	if err := c.LogConfig.Validate(); err != nil {
		return err
	}
	ref, err := registry.ParseReference(c.Image)
	if err != nil {
		return fmt.Errorf("--image %q isn't an OCI reference: %w", c.Image, err)
	}
	if ref.ValidateReferenceAsTag() != nil {
		return fmt.Errorf("--image %q needs a tag to push to, such as %s:dev", c.Image, ref.Registry+"/"+ref.Repository)
	}
	if info, err := os.Stat(c.Dir); err != nil || !info.IsDir() {
		return fmt.Errorf("--dir %q isn't a directory", c.Dir)
	}
	_, err = c.annotations()
	return err
}

func (c *PushConfig) annotations() (map[string]string, error) {
	out := map[string]string{}
	for _, a := range c.Annotations {
		key, value, ok := strings.Cut(a, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("annotation %q isn't key=value", a)
		}
		out[key] = value
	}
	return out, nil
}

// SmokeConfig is the configuration of the smoke command.
type SmokeConfig struct {
	LogConfig
	VMConfig
	Timeout time.Duration
}

func (c *SmokeConfig) Validate() error {
	if err := c.LogConfig.Validate(); err != nil {
		return err
	}
	if c.Timeout <= 0 {
		return errors.New("timeout must be positive")
	}
	return c.VMConfig.Validate()
}

type validator interface{ Validate() error }

func newCommand(a actions) *cobra.Command {
	var cfg Config
	cmd := &cobra.Command{
		Use:               applicationName,
		Short:             "Autoscale GitHub Actions runners in Firecracker microVMs",
		Long:              "Register a GitHub Actions runner scale set and boot an ephemeral Firecracker microVM for every runner as jobs arrive. Runs as root on a server with KVM.",
		Version:           version,
		Args:              cobra.NoArgs,
		SilenceUsage:      true,
		SilenceErrors:     true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.run(ctx, cfg)
		}, func() { readTokenEnv(cfg.Token, &cfg.ScaleSetConfig) }),
	}

	flags := cmd.Flags()
	addScaleSetFlags(flags, &cfg.ScaleSetConfig)
	addVMFlags(flags, &cfg.VMConfig)
	addLogFlags(flags, &cfg.LogConfig)
	flags.IntVar(&cfg.MaxRunners, "max-runners", 2, "Maximum number of runners, and of microVMs on this server")
	flags.IntVar(&cfg.MinRunners, "min-runners", 0, "Idle runners to keep ready in addition to the assigned jobs")
	flags.StringSliceVar(&cfg.Labels, "labels", nil, "Labels for workflow targeting (comma-separated or repeated). Defaults to --name if not provided.")
	flags.DurationVar(&cfg.MaxRunnerLifetime, "max-runner-lifetime", 6*time.Hour, "Stop a runner's microVM after this long, busy or not (0: never)")
	flags.DurationVar(&cfg.IdleTimeout, "idle-timeout", 10*time.Minute, "Remove runners above the desired count once they have been idle this long (0: never)")
	markRequired(cmd, "url", "name")

	cmd.AddCommand(newDeleteCommand(a), newImageCommand(a), newSmokeCommand(a), newAgentCommand(a), newControllerCommand(a), newCtlCommand(a))
	return cmd
}

func newDeleteCommand(a actions) *cobra.Command {
	var cfg DeleteConfig
	cmd := &cobra.Command{
		Use:           "delete",
		Short:         "Delete a runner scale set",
		Long:          "Delete the runner scale set with the given name from its runner group. Running microVMs are not stopped.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.delete(ctx, cfg)
		}, func() { readTokenEnv(cfg.Token, &cfg.ScaleSetConfig) }),
	}
	addScaleSetFlags(cmd.Flags(), &cfg.ScaleSetConfig)
	addLogFlags(cmd.Flags(), &cfg.LogConfig)
	markRequired(cmd, "url", "name")
	return cmd
}

func newImageCommand(a actions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Manage guest images",
		Args:  cobra.NoArgs,
	}
	var cfg PullConfig
	pull := &cobra.Command{
		Use:           "pull",
		Short:         "Pull a guest image and prepare its root file system",
		Long:          "Pull --image into the state directory and grow its root file system to --disk-gib, as the main command does at startup.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.pull(ctx, cfg)
		}, nil),
	}
	addVMFlags(pull.Flags(), &cfg.VMConfig)
	addLogFlags(pull.Flags(), &cfg.LogConfig)
	pull.Flags().StringVar(&cfg.Dir, "dir", "", "Write the image's vmlinux, rootfs.ext4 and image.json to this directory instead, without root")
	cmd.AddCommand(pull)

	var pushCfg PushConfig
	push := &cobra.Command{
		Use:   "push",
		Short: "Push a guest image from a directory",
		Long: "Make a runner image from --dir, which holds vmlinux, rootfs.ext4 and optionally image.json " +
			"(the layout fc-runner-images' build.sh writes), and push it to --image. The kernel must be an x86_64 ELF " +
			"file and the root file system ext4. Registry credentials come from the Docker config file, as for pulls.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&pushCfg, func(ctx context.Context) error {
			return a.push(ctx, pushCfg)
		}, nil),
	}
	push.Flags().StringVar(&pushCfg.Image, "image", "", "REQUIRED: where to push, with a tag, e.g. registry.example.com/runners/ubuntu-24.04:dev")
	push.Flags().StringVar(&pushCfg.Dir, "dir", "", "REQUIRED: directory with vmlinux, rootfs.ext4 and optionally image.json")
	push.Flags().StringArrayVar(&pushCfg.Annotations, "annotation", nil, "Manifest annotation key=value, repeatable (e.g. org.opencontainers.image.source=https://github.com/acme/images)")
	addLogFlags(push.Flags(), &pushCfg.LogConfig)
	markRequired(push, "image", "dir")
	cmd.AddCommand(push)
	return cmd
}

func newSmokeCommand(a actions) *cobra.Command {
	var cfg SmokeConfig
	cmd := &cobra.Command{
		Use:   "smoke",
		Short: "Boot a guest image and run its smoke test",
		Long: "Boot one microVM from --image without registering a runner. The guest runs its smoke test, prints the result to the console and reboots. " +
			"Uses the same state directory and tap devices as the main command, so stop the service first or pass a different --state-dir, --tap-prefix and --subnet.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.smoke(ctx, cfg)
		}, nil),
	}
	addVMFlags(cmd.Flags(), &cfg.VMConfig)
	addLogFlags(cmd.Flags(), &cfg.LogConfig)
	cmd.Flags().DurationVar(&cfg.Timeout, "timeout", 15*time.Minute, "Fail if the smoke test hasn't finished by then")
	return cmd
}

func addLogFlags(flags *pflag.FlagSet, cfg *LogConfig) {
	flags.StringVar(&cfg.LogLevel, "log-level", "info", "Logging level (debug, info, warn, error). Debug includes complete polling messages.")
	flags.StringVar(&cfg.LogFormat, "log-format", "text", "Logging format (text, json, none)")
}

// addScaleSetFlags binds the flags needed to locate a scale set and authenticate with GitHub.
func addScaleSetFlags(flags *pflag.FlagSet, cfg *ScaleSetConfig) {
	flags.StringVar(&cfg.RegistrationURL, "url", "", "REQUIRED: URL where to register your scale set (e.g. https://github.com/org/repo)")
	flags.StringVar(&cfg.ScaleSetName, "name", "", "REQUIRED: Name of your scale set")
	flags.StringVar(&cfg.RunnerGroup, "runner-group", scaleset.DefaultRunnerGroup, "Name of the runner group your scale set should belong to")
	flags.StringVar(&cfg.GitHubApp.ClientID, "app-client-id", "", "GitHub App client ID")
	flags.Int64Var(&cfg.GitHubApp.InstallationID, "app-installation-id", 0, "GitHub App installation ID")
	flags.StringVar(&cfg.GitHubApp.PrivateKey, "app-private-key", "", "GitHub App private key PEM contents (not a file path)")
	flags.StringVar(&cfg.PrivateKeyFile, "app-private-key-file", "", "File with the GitHub App private key, instead of --app-private-key")
	flags.StringVar(&cfg.Token, "token", "", "Personal access token (defaults to GITHUB_TOKEN; GitHub App authentication is recommended)")
}

func addVMFlags(flags *pflag.FlagSet, cfg *VMConfig) {
	flags.StringVar(&cfg.Image, "image", defaultImage, "Guest image: an OCI reference, or a directory with vmlinux and rootfs.ext4")
	flags.StringVar(&cfg.StateDir, "state-dir", defaultStateDir, "Directory for images, jails, console logs and runner records")
	flags.StringVar(&cfg.FirecrackerBin, "firecracker", defaultFirecrackerBin, "Path to the firecracker binary")
	flags.StringVar(&cfg.JailerBin, "jailer", defaultJailerBin, "Path to the jailer binary")
	flags.IntVar(&cfg.VCPUs, "vcpus", 2, "vCPUs per microVM (1 or an even number)")
	flags.IntVar(&cfg.MemoryMiB, "memory-mib", 8192, "Memory per microVM, in MiB")
	flags.IntVar(&cfg.DiskGiB, "disk-gib", 40, "Root disk size per microVM, in GiB (sparse: only written blocks use space)")
	flags.StringVar(&cfg.Subnet, "subnet", defaultSubnet, "IPv4 range for microVM networks; each microVM gets a /30 of it")
	flags.StringVar(&cfg.TapPrefix, "tap-prefix", defaultTapPrefix, "Tap device name prefix; devices are <prefix><slot>")
	flags.IntVar(&cfg.UIDBase, "jail-uid-base", defaultUIDBase, "Each Firecracker process runs as this UID and GID plus its slot number")
	flags.StringSliceVar(&cfg.DNS, "dns", defaultDNS, "One or two DNS servers for the guests")
	flags.StringVar(&cfg.BootArgs, "boot-args", "", "Extra kernel command line arguments for the guests")
}

func markRequired(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err)
		}
	}
}

// readTokenEnv uses GITHUB_TOKEN when --token wasn't given.
func readTokenEnv(flagValue string, cfg *ScaleSetConfig) {
	if flagValue == "" {
		cfg.Token = os.Getenv("GITHUB_TOKEN")
	}
}

func commandRunner(cfg validator, fn func(context.Context) error, before func()) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		if before != nil {
			before()
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return fn(ctx)
	}
}

func resolveRunnerGroupID(ctx context.Context, client *scaleset.Client, name string) (int, error) {
	if name == scaleset.DefaultRunnerGroup {
		return 1, nil
	}
	runnerGroup, err := client.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("failed to get runner group ID: %w", err)
	}
	return runnerGroup.ID, nil
}

func deleteScaleSet(ctx context.Context, c DeleteConfig) error {
	logger := c.Logger()
	client, err := c.ScalesetClient(logger.WithGroup("client"))
	if err != nil {
		return fmt.Errorf("failed to create scaleset client: %w", err)
	}
	runnerGroupID, err := resolveRunnerGroupID(ctx, client, c.RunnerGroup)
	if err != nil {
		return err
	}
	scaleSet, err := client.GetRunnerScaleSet(ctx, runnerGroupID, c.ScaleSetName)
	if err != nil {
		return fmt.Errorf("failed to look up runner scale set: %w", err)
	}
	if scaleSet == nil {
		return fmt.Errorf("runner scale set %q not found in runner group %q", c.ScaleSetName, c.RunnerGroup)
	}
	logger.Info("Deleting runner scale set", slog.Int("scaleSetID", scaleSet.ID), slog.String("name", c.ScaleSetName))
	if err := client.DeleteRunnerScaleSet(ctx, scaleSet.ID); err != nil {
		return fmt.Errorf("failed to delete runner scale set %d: %w", scaleSet.ID, err)
	}
	logger.Info("Deleted runner scale set", slog.Int("scaleSetID", scaleSet.ID), slog.String("name", c.ScaleSetName))
	return nil
}

func run(ctx context.Context, c Config) error {
	logger := c.Logger()

	// Host and image first: a broken host fails before anything is registered.
	host, err := prepareHost(ctx, logger, c.VMConfig, c.MaxRunners, true)
	if err != nil {
		return err
	}
	defer host.close()

	client, err := c.ScalesetClient(logger.WithGroup("client"))
	if err != nil {
		return fmt.Errorf("failed to create scaleset client: %w", err)
	}
	runnerGroupID, err := resolveRunnerGroupID(ctx, client, c.RunnerGroup)
	if err != nil {
		return err
	}

	// Reuse an existing scale set so restarts keep the same scale-set ID; it is not deleted on shutdown.
	scaleSet, err := client.GetRunnerScaleSet(ctx, runnerGroupID, c.ScaleSetName)
	if err != nil {
		return fmt.Errorf("failed to look up runner scale set: %w", err)
	}
	if scaleSet == nil {
		scaleSet, err = client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          c.ScaleSetName,
			RunnerGroupID: runnerGroupID,
			Labels:        c.BuildLabels(),
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return fmt.Errorf("failed to create runner scale set: %w", err)
		}
		logger.Info("Using runner scale set", slog.Int("scaleSetID", scaleSet.ID), slog.Bool("created", true))
	} else {
		logger.Info("Using runner scale set", slog.Int("scaleSetID", scaleSet.ID), slog.Bool("created", false))
		if want := c.BuildLabels(); labelsDiffer(scaleSet.Labels, want) {
			// GitHub keeps the labels a scale set was created with: updates
			// ignore them.
			logger.Warn("The scale set's labels on GitHub differ from --labels, and GitHub doesn't change the labels of an existing scale set. "+
				"Jobs are only routed by the labels on GitHub. To use the new labels, stop, run the delete command, and start again.",
				slog.Any("labelsOnGitHub", labelNames(scaleSet.Labels)),
				slog.Any("configuredLabels", labelNames(want)),
			)
		}
		if !scaleSet.RunnerSetting.DisableUpdate {
			// The images pin the runner version, so runners must not update themselves.
			logger.Info("Turning off runner self-updates for the scale set")
			scaleSet, err = client.UpdateRunnerScaleSet(ctx, scaleSet.ID, &scaleset.RunnerScaleSet{
				Name:          scaleSet.Name,
				RunnerGroupID: scaleSet.RunnerGroupID,
				Labels:        scaleSet.Labels,
				RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
			})
			if err != nil {
				return fmt.Errorf("failed to update runner scale set: %w", err)
			}
		}
	}
	client.SetSystemInfo(systemInfo(scaleSet.ID))

	go host.pruneLogsEvery(ctx, logger, time.Hour)

	journal := &runnerJournal{dir: host.runnersDir, logger: logger}
	removeRecordedRunners(ctx, logger, client, journal)

	hostname, err := os.Hostname()
	if err != nil {
		hostname = uuid.NewString()
		logger.Info("Failed to get hostname, fallback to uuid", "uuid", hostname, "error", err)
	}
	sessionClient, err := client.MessageSessionClient(ctx, scaleSet.ID, hostname)
	if err != nil {
		return fmt.Errorf("failed to create message session client: %w", err)
	}
	defer func() {
		logger.Info("Closing message session", slog.Int("scaleSetID", scaleSet.ID))
		if err := sessionClient.Close(context.WithoutCancel(ctx)); err != nil {
			logger.Error("Failed to close message session", slog.String("error", err.Error()))
		}
	}()

	l, err := listener.New(sessionClient, listener.Config{
		ScaleSetID: scaleSet.ID,
		MaxRunners: c.MaxRunners,
		Logger:     logger.WithGroup("listener"),
	})
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	scalerCtx, cancelScaler := context.WithCancel(ctx)
	scaler := &Scaler{
		logger:      logger.WithGroup("scaler"),
		registry:    client,
		jobs:        sessionClient,
		launcher:    host.launcher,
		journal:     journal,
		scaleSetID:  scaleSet.ID,
		minRunners:  c.MinRunners,
		maxRunners:  c.MaxRunners,
		maxLifetime: c.MaxRunnerLifetime,
		idleTimeout: c.IdleTimeout,
		now:         time.Now,
		ctx:         scalerCtx,
		cancel:      cancelScaler,
		runners:     make(map[string]*runner),
	}
	defer scaler.shutdown(context.WithoutCancel(ctx))

	logger.Info("Starting listener")
	if err := l.Run(ctx, scaler); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("listener run failed: %w", err)
	}
	return nil
}

// labelsDiffer reports whether two label sets have different names, in any order.
func labelsDiffer(have, want []scaleset.Label) bool {
	a, b := labelNames(have), labelNames(want)
	slices.Sort(a)
	slices.Sort(b)
	return !slices.Equal(a, b)
}

func labelNames(labels []scaleset.Label) []string {
	names := make([]string, len(labels))
	for i, l := range labels {
		names[i] = l.Name
	}
	return names
}

// removeRecordedRunners removes runners that an earlier run registered and
// didn't get to remove, for example after a power loss.
func removeRecordedRunners(ctx context.Context, logger *slog.Logger, client runnerRegistry, journal *runnerJournal) {
	entries, err := journal.entries()
	if err != nil {
		logger.Error("Failed to read runner records", slog.String("error", err.Error()))
		return
	}
	for _, e := range entries {
		err := client.RemoveRunner(ctx, e.ID)
		if err != nil && !errors.Is(err, scaleset.NotFoundError) && !errors.Is(err, scaleset.RunnerNotFoundError) {
			logger.Warn("Failed to remove a runner left by an earlier run", slog.String("name", e.Name), slog.Int64("runnerId", e.ID), slog.String("error", err.Error()))
			continue
		}
		logger.Info("Removed a runner left by an earlier run", slog.String("name", e.Name), slog.Int64("runnerId", e.ID))
		journal.remove(e.Name)
	}
}

func pullImage(ctx context.Context, c PullConfig) error {
	logger := c.Logger()
	if c.Dir != "" {
		return exportImage(ctx, logger, c)
	}
	host, err := prepareHost(ctx, logger, c.VMConfig, 0, false)
	if err != nil {
		return err
	}
	defer host.close()
	fmt.Printf("kernel: %s\nrootfs: %s\n", host.launcher.kernel, host.launcher.rootfs)
	return nil
}

// exportImage pulls an image into a temporary store next to --dir and writes
// its files to --dir.
func exportImage(ctx context.Context, logger *slog.Logger, c PullConfig) error {
	parent := filepath.Dir(filepath.Clean(c.Dir))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".fc-scaleset-pull-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	store := &image.Store{Dir: tmp, Logger: logger}
	// A registry reference, or an image directory, as everywhere else.
	img, err := store.Get(ctx, c.Image)
	if err != nil {
		return err
	}
	if err := img.Export(ctx, c.Dir); err != nil {
		return err
	}
	fmt.Printf("%s\n%s\n", img.Source, c.Dir)
	return nil
}

func pushImage(ctx context.Context, c PushConfig) error {
	repo, tag, err := image.NewRepository(c.Image)
	if err != nil {
		return err
	}
	annotations, err := c.annotations()
	if err != nil {
		return err
	}
	desc, err := image.Push(ctx, c.Dir, repo, tag, image.PushOptions{Annotations: annotations, Logger: c.Logger()})
	if err != nil {
		return err
	}
	fmt.Printf("%s@%s\n", repo.Reference.Registry+"/"+repo.Reference.Repository, desc.Digest)
	return nil
}
