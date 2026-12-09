package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/pipelineorbit/fc-scaleset/internal/controller"
)

// ControllerConfig is the configuration of the controller command.
type ControllerConfig struct {
	LogConfig
	ConfigFile  string
	AdminSocket string
}

func (c *ControllerConfig) Validate() error { return c.LogConfig.Validate() }

// CtlConfig is the configuration of the ctl commands.
type CtlConfig struct {
	AdminSocket string
	// For join-token create.
	Labels    []string
	Dedicated []string
	Uses      int
	TTL       string
	JSON      bool
}

func (c *CtlConfig) Validate() error { return nil }

func newControllerCommand(a actions) *cobra.Command {
	var cfg ControllerConfig
	cmd := &cobra.Command{
		Use:   "controller",
		Short: "Run the controller that runs scale sets on agents' servers",
		Long: "Run every configured scale set's listener, place their runners on the servers whose agents have joined, " +
			"and answer the agents. See docs/design/02-controller.md.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.controller(ctx, cfg)
		}, nil),
	}
	cmd.Flags().StringVar(&cfg.ConfigFile, "config", "/etc/fc-scaleset/controller.yaml", "The controller's configuration file")
	cmd.Flags().StringVar(&cfg.AdminSocket, "admin-socket", controller.DefaultAdminSocket, "Where ctl reaches the controller")
	addLogFlags(cmd.Flags(), &cfg.LogConfig)
	return cmd
}

func runController(ctx context.Context, c ControllerConfig) error {
	known := map[string]string{}
	for v, sum := range firecrackerReleases() {
		known[v] = sum
	}
	cfg, err := controller.LoadConfig(c.ConfigFile, known)
	if err != nil {
		return err
	}
	return controller.Run(ctx, cfg, controller.Options{Logger: c.Logger(), Version: version, AdminSocket: c.AdminSocket})
}

func newCtlCommand(a actions) *cobra.Command {
	var cfg CtlConfig
	cmd := &cobra.Command{
		Use:   "ctl",
		Short: "Operate the running controller",
		Long:  "Talk to the running controller over its admin socket. Run as root or as the controller's user.",
		Args:  cobra.NoArgs,
	}
	cmd.PersistentFlags().StringVar(&cfg.AdminSocket, "admin-socket", controller.DefaultAdminSocket, "Where the controller listens")

	joinToken := &cobra.Command{Use: "join-token", Short: "Join tokens, which let servers join", Args: cobra.NoArgs}
	create := &cobra.Command{
		Use:   "create",
		Short: "Make a join token",
		Long: "Make a join token for the agent's joinToken file. It's shown once: the controller keeps only its hash. " +
			"Servers that join with it get its labels.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.ctlJoinToken(ctx, cfg)
		}, nil),
	}
	create.Flags().StringSliceVar(&cfg.Labels, "labels", nil, "Labels for the servers that join, as key=value")
	create.Flags().StringSliceVar(&cfg.Dedicated, "dedicated", nil, "Labels the servers are dedicated to: only scale sets asking for them run there")
	create.Flags().IntVar(&cfg.Uses, "uses", 1, "How many servers can join with it")
	create.Flags().StringVar(&cfg.TTL, "ttl", "1h", "How long it's valid, such as 30m, 6h or 7d")
	create.Flags().BoolVar(&cfg.JSON, "json", false, "Print JSON")
	joinToken.AddCommand(create)

	servers := &cobra.Command{
		Use:           "servers",
		Short:         "List the servers that joined",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: commandRunner(&cfg, func(ctx context.Context) error {
			return a.ctlServers(ctx, cfg)
		}, nil),
	}
	servers.Flags().BoolVar(&cfg.JSON, "json", false, "Print JSON")
	cmd.AddCommand(joinToken, servers)
	return cmd
}

func ctlJoinToken(ctx context.Context, c CtlConfig) error {
	labels := map[string]string{}
	for _, l := range c.Labels {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			return fmt.Errorf("label %q isn't key=value", l)
		}
		labels[k] = v
	}
	tok, err := controller.NewAdminClient(c.AdminSocket).CreateJoinToken(ctx, controller.JoinTokenRequest{
		Labels: labels, Dedicated: c.Dedicated, Uses: c.Uses, TTL: c.TTL,
	})
	if err != nil {
		return err
	}
	return printJoinToken(os.Stdout, os.Stderr, tok, c.JSON)
}

// printJoinToken shows a new token, the only time it can be shown, and
// fails if it couldn't be, so a pipe that broke doesn't pass for a token
// delivered.
func printJoinToken(out, note io.Writer, tok controller.JoinTokenResponse, asJSON bool) error {
	var err error
	if asJSON {
		err = json.NewEncoder(out).Encode(tok)
	} else {
		fmt.Fprintf(note, "Join token %s, valid until %s. Put it in the agent's joinToken file; it isn't shown again.\n", tok.ID, tok.ExpiresAt.Format(time.RFC3339))
		_, err = fmt.Fprintln(out, tok.Token)
	}
	if err != nil {
		return fmt.Errorf("join token %s was made but couldn't be shown, so make another (it expires at %s): %w", tok.ID, tok.ExpiresAt.Format(time.RFC3339), err)
	}
	return nil
}

func ctlServers(ctx context.Context, c CtlConfig) error {
	servers, err := controller.NewAdminClient(c.AdminSocket).Servers(ctx)
	if err != nil {
		return err
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(servers)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tLAST SEEN\tLABELS\tSTATE")
	for _, s := range servers {
		state := s.Health
		switch {
		case s.Draining:
			state += ", draining"
		case s.Cordoned:
			state += ", cordoned"
		}
		seen := "never"
		if s.LastSeenAt.UnixMilli() > 0 {
			seen = time.Since(s.LastSeenAt).Round(time.Second).String() + " ago"
		}
		var labels []string
		for k, v := range s.Labels {
			labels = append(labels, k+"="+v)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.Name, seen, strings.Join(labels, ","), state)
	}
	return w.Flush()
}
