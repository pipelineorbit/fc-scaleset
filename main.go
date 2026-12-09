package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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
	pull  func(context.Context, PullConfig) error
	push  func(context.Context, PushConfig) error
	smoke func(context.Context, SmokeConfig) error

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
		pull: pullImage, push: pushImage, smoke: smoke, agent: runAgent, agentNetwork: agentNetwork,
		controller: runController, ctlJoinToken: ctlJoinToken, ctlServers: ctlServers,
		ctlJoinTokens: ctlJoinTokens, ctlJoinTokenDelete: ctlJoinTokenDelete, ctlServer: ctlServer,
		ctlStatus: ctlStatus, ctlScaleSets: ctlScaleSets, ctlRunners: ctlRunners,
		ctlServerLabel: ctlServerLabel, ctlServerDelete: ctlServerDelete, ctlRunnerStop: ctlRunnerStop,
		ctlScaleSetPause: ctlScaleSetPause, ctlScaleSetRemove: ctlScaleSetRemove,
	}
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
	cmd := &cobra.Command{
		Use:               applicationName,
		Short:             "Autoscale GitHub Actions runners in Firecracker microVMs",
		Long:              "Run a controller for GitHub Actions scale sets and agents that boot a fresh Firecracker microVM for each job.",
		Version:           version,
		Args:              cobra.NoArgs,
		SilenceUsage:      true,
		SilenceErrors:     true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		RunE:              func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newImageCommand(a), newSmokeCommand(a), newAgentCommand(a), newControllerCommand(a), newCtlCommand(a))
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
		Long:          "Pull --image into the state directory and grow its root file system to --disk-gib, or export it with --dir.",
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
			"Uses the agent's state directory, tap devices and network rules, so drain and stop the agent first, then apply its rules with agent network apply. " +
			"Never run it beside a running agent: the rules cover one tap prefix, and applying rules for another replaces the agent's.",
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
