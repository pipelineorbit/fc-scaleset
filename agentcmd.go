package main

import (
	"context"
	"fmt"
	"net"
	"os"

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

func newAgentCommand(a actions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Commands for the agent that runs on every server",
		Args:  cobra.NoArgs,
	}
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
	return cmd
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
