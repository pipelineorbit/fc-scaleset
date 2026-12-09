package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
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
	// Target is the join token or server a command is about, and Action
	// what to do to a server: cordon, drain or uncordon.
	Target string
	Action string
	// Wait makes drain wait, up to Timeout, until the server has no
	// runners left.
	Wait    bool
	Timeout time.Duration
}

func (c *CtlConfig) Validate() error { return nil }

// withTarget runs a ctl command with its one argument as cfg.Target.
func withTarget(cfg *CtlConfig, run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cfg.Target = args[0]
		return run(cmd, args)
	}
}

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
	list := &cobra.Command{
		Use:           "list",
		Short:         "List the join tokens that haven't been deleted",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          commandRunner(&cfg, func(ctx context.Context) error { return a.ctlJoinTokens(ctx, cfg) }, nil),
	}
	list.Flags().BoolVar(&cfg.JSON, "json", false, "Print JSON")
	del := &cobra.Command{
		Use:           "delete <id>",
		Short:         "Delete a join token, so no more servers can join with it",
		Long:          "Delete a join token. Servers that joined with it stay.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error { return a.ctlJoinTokenDelete(ctx, cfg) }, nil)),
	}
	joinToken.AddCommand(create, list, del)

	server := &cobra.Command{Use: "server", Short: "Take servers out of placement, or put them back", Args: cobra.NoArgs}
	for _, s := range []struct{ action, short, long string }{
		{"cordon", "Place no new runners on a server", "Place no new runners on the server. Its runners carry on."},
		{"drain", "Cordon a server and remove its runners that aren't busy", "Cordon the server, then remove its runners that aren't busy, through GitHub first, and let busy ones finish their jobs. Other servers get replacements. With --wait, wait until it has no runners left."},
		{"uncordon", "Undo cordon or drain", "Place runners on the server again."},
	} {
		c := &cobra.Command{
			Use: s.action + " <server>", Short: s.short, Long: s.long,
			Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
			RunE: withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error {
				cfg.Action = s.action
				return a.ctlServer(ctx, cfg)
			}, nil)),
		}
		if s.action == "drain" {
			c.Flags().BoolVar(&cfg.Wait, "wait", false, "Wait until the server has no runners left, listing the ones left as it goes")
			c.Flags().DurationVar(&cfg.Timeout, "timeout", 2*time.Hour, "How long --wait waits")
		}
		server.AddCommand(c)
	}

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
	cmd.AddCommand(joinToken, servers, server)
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

func ctlJoinTokens(ctx context.Context, c CtlConfig) error {
	tokens, err := controller.NewAdminClient(c.AdminSocket).JoinTokens(ctx)
	if err != nil {
		return err
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(tokens)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tUSES LEFT\tEXPIRES\tLABELS\tDEDICATED")
	for _, t := range tokens {
		expires := t.ExpiresAt.UTC().Format(time.RFC3339)
		if !t.ExpiresAt.After(time.Now()) {
			expires += " (expired)"
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\n", t.ID, t.UsesLeft, expires, labelsText(t.Labels), strings.Join(t.Dedicated, ","))
	}
	return w.Flush()
}

func ctlJoinTokenDelete(ctx context.Context, c CtlConfig) error {
	if err := controller.NewAdminClient(c.AdminSocket).DeleteJoinToken(ctx, c.Target); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Deleted join token %s.\n", c.Target)
	return nil
}

// drainPoll is how often drain --wait checks the server's runners.
var drainPoll = 5 * time.Second

func ctlServer(ctx context.Context, c CtlConfig) error {
	admin := controller.NewAdminClient(c.AdminSocket)
	if err := admin.ServerAction(ctx, c.Target, c.Action); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s: %s.\n", c.Target, map[string]string{"cordon": "cordoned", "drain": "draining", "uncordon": "uncordoned"}[c.Action])
	if c.Action != "drain" || !c.Wait {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	last := ""
	for {
		runners, err := admin.ServerRunners(ctx, c.Target)
		if err != nil {
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				return fmt.Errorf("%s still had runners after %s", c.Target, c.Timeout)
			case ctx.Err() != nil:
				return ctx.Err()
			}
			return err
		}
		if len(runners) == 0 {
			fmt.Fprintf(os.Stderr, "%s has no runners left.\n", c.Target)
			return nil
		}
		parts := make([]string, 0, len(runners))
		for _, r := range runners {
			parts = append(parts, r.Name+" ("+r.Phase+")")
		}
		if now := strings.Join(parts, ", "); now != last {
			fmt.Fprintf(os.Stderr, "%d left: %s\n", len(runners), now)
			last = now
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%s still had %d runners after %s", c.Target, len(runners), c.Timeout)
			}
			return ctx.Err()
		case <-time.After(drainPoll):
		}
	}
}

// labelsText is labels as key=value, sorted.
func labelsText(labels map[string]string) string {
	parts := make([]string, 0, len(labels))
	for k, v := range labels {
		parts = append(parts, k+"="+v)
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}
