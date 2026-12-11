package main

import (
	"context"
	_ "embed"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/pipelineorbit/fc-scaleset/internal/agent"
)

// AgentNetworkConfig is the configuration of the agent network commands.
type AgentNetworkConfig struct {
	LogConfig
	ConfigFile string
	// Apply applies the rules instead of printing them.
	Apply bool
}

func (c *AgentNetworkConfig) Validate() error {
	return c.LogConfig.Validate()
}

// AgentConfig is the configuration of the agent command.
type AgentConfig struct {
	LogConfig
	ConfigFile string
}

func (c *AgentConfig) Validate() error {
	return c.LogConfig.Validate()
}

//go:embed versions.env
var versionsEnv string

// versions are the variables versions.env sets.
func versions() map[string]string {
	vars := map[string]string{}
	for _, line := range strings.Split(versionsEnv, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(k, "#") {
			vars[k] = v
		}
	}
	return vars
}

// firecrackerReleases are the releases this build may install, with their
// SHA-256: the one versions.env pins, and the one before it, so that the
// controller and agents can be upgraded before firecracker.version is.
func firecrackerReleases() agent.Releases {
	vars := versions()
	releases := agent.Releases{vars["FIRECRACKER_VERSION"]: vars["FIRECRACKER_SHA256"]}
	if v := vars["FIRECRACKER_PREVIOUS_VERSION"]; v != "" {
		releases[v] = vars["FIRECRACKER_PREVIOUS_SHA256"]
	}
	return releases
}

func newAgentCommand(a actions) *cobra.Command {
	var cfg AgentConfig
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the agent that boots a server's microVMs for a controller",
		Long: "Join the controller with the join token the first time, then boot and stop this server's microVMs as the controller assigns them. " +
			"Runs as root on a server with KVM. See docs/design/03-agent.md.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.agent(ctx, cfg)
		}, nil),
	}
	cmd.Flags().StringVar(&cfg.ConfigFile, "config", agent.DefaultConfigFile, "The agent's configuration file")
	addLogFlags(cmd.Flags(), &cfg.LogConfig)
	network := &cobra.Command{
		Use:   "network",
		Short: "The guests' network rules",
		Args:  cobra.NoArgs,
	}
	for _, apply := range []bool{false, true} {
		cfg := AgentNetworkConfig{Apply: apply}
		sub := &cobra.Command{
			Use:           "print",
			Short:         "Print the nftables rules the agent applies for its guests",
			Long:          "Print the nftables script that replaces the agent's inet fc_scaleset table, made from the agent's configuration.",
			Args:          cobra.NoArgs,
			SilenceUsage:  true,
			SilenceErrors: true,
		}
		if apply {
			sub.Use = "apply"
			sub.Short = "Apply the agent's network rules for its guests"
			sub.Long = "Turn on IPv4 forwarding and replace the inet fc_scaleset table, in one transaction, as the agent does when it starts. Needs root."
		}
		sub.RunE = commandRunner(&cfg, func(ctx context.Context) error {
			return a.agentNetwork(ctx, cfg)
		}, nil)
		sub.Flags().StringVar(&cfg.ConfigFile, "config", agent.DefaultConfigFile, "The agent's configuration file")
		addLogFlags(sub.Flags(), &cfg.LogConfig)
		network.AddCommand(sub)
	}
	cmd.AddCommand(network)
	var pathsConfig string
	paths := &cobra.Command{
		Use:   "paths",
		Short: "Print the state directory and join-token file, one per line, from the agent's configuration",
		// For host/install.sh, which must not parse YAML itself.
		Hidden:        true,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := agent.LoadConfig(pathsConfig)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n%s\n", cfg.StateDir, cfg.JoinTokenFile)
			return err
		},
	}
	paths.Flags().StringVar(&pathsConfig, "config", agent.DefaultConfigFile, "The agent's configuration file")
	cmd.AddCommand(paths)
	return cmd
}

func runAgent(ctx context.Context, c AgentConfig) error {
	cfg, err := agent.LoadConfig(c.ConfigFile)
	if err != nil {
		return err
	}
	return agent.New(cfg, c.Logger(), version, firecrackerReleases()).Serve(ctx)
}

func agentNetwork(ctx context.Context, c AgentNetworkConfig) error {
	cfg, err := agent.LoadConfig(c.ConfigFile)
	if err != nil {
		return err
	}
	rules, err := cfg.NetworkRules(ctx, net.DefaultResolver)
	if err != nil {
		return err
	}
	if c.Apply {
		return agent.ApplyNetworkRules(ctx, rules)
	}
	script, err := rules.Render()
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(os.Stdout, script)
	return err
}
