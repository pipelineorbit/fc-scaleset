package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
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
	// Target is the join token, server, runner or scale set a command is
	// about, and Action what to do to it: cordon, drain or uncordon a
	// server, pause or resume a scale set.
	Target string
	Action string
	// Wait makes drain wait, up to Timeout, until the server has no
	// runners left.
	Wait    bool
	Timeout time.Duration
	// ScaleSet and Server filter ctl runners.
	ScaleSet string
	Server   string
	// LabelArgs are ctl server label's key=value and key- arguments, and
	// SetDedicated says --dedicated was given.
	LabelArgs    []string
	SetDedicated bool
	// Force makes ctl server delete stop the server's runners.
	Force bool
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
	cmd.AddCommand(&cobra.Command{
		Use:           "hash-password",
		Short:         "Prompt for a web UI password and print its bcrypt hash",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          hashControllerPassword,
	})
	var checkFile string
	var printStateDir bool
	check := &cobra.Command{
		Use:   "check-config",
		Short: "Check the controller's configuration with this binary, without starting it",
		Long: "Read and check the configuration as the controller would on its start, credential files included. " +
			"The installer runs it with a new binary before an upgrade. Run it as the controller's user to check those files' permissions too.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := controller.LoadConfig(checkFile, knownFirecracker())
			if err != nil {
				return err
			}
			if err := controller.CheckFiles(cfg); err != nil {
				return err
			}
			if printStateDir {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), cfg.StateDir)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s is valid for fc-scaleset %s\n", checkFile, version)
			}
			return err
		},
	}
	check.Flags().StringVar(&checkFile, "config", "/etc/fc-scaleset/controller.yaml", "The controller's configuration file")
	check.Flags().BoolVar(&printStateDir, "print-state-dir", false, "Print only the state directory the configuration names")
	cmd.AddCommand(check)
	addStorageCommands(cmd)
	return cmd
}

func hashControllerPassword(cmd *cobra.Command, _ []string) error {
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return errors.New("hash-password needs a terminal for hidden password input")
	}
	prompt := func(label string) ([]byte, error) {
		_, _ = fmt.Fprint(cmd.ErrOrStderr(), label)
		password, err := term.ReadPassword(int(in.Fd()))
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return nil, fmt.Errorf("failed to read the password: %w", err)
		}
		return password, nil
	}
	password, err := prompt("Web UI password: ")
	if err != nil {
		return err
	}
	defer clear(password)
	if len(password) == 0 || len(password) > 72 {
		return errors.New("the password must be 1 to 72 bytes")
	}
	again, err := prompt("Repeat password: ")
	if err != nil {
		return err
	}
	defer clear(again)
	if !bytes.Equal(password, again) {
		return errors.New("the passwords don't match")
	}
	hash, err := bcrypt.GenerateFromPassword(password, bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash the password: %w", err)
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), string(hash)); err != nil {
		return fmt.Errorf("failed to write the password hash: %w", err)
	}
	return nil
}

// knownFirecracker is the Firecracker releases a firecracker.version may pin:
// the ones this build's agents can install.
func knownFirecracker() map[string]string {
	known := map[string]string{}
	for v, sum := range firecrackerReleases() {
		known[v] = sum
	}
	return known
}

func runController(ctx context.Context, c ControllerConfig) error {
	known := knownFirecracker()
	cfg, err := controller.LoadConfig(c.ConfigFile, known)
	if err != nil {
		return err
	}
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	return controller.Run(ctx, cfg, controller.Options{
		Logger: c.Logger(), Version: version, AdminSocket: c.AdminSocket, Reload: reload,
		LoadConfig: func() (*controller.Config, error) { return controller.LoadConfig(c.ConfigFile, known) },
	})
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
	label := &cobra.Command{
		Use:   "label <server> key=value... [key-]...",
		Short: "Set or remove a server's labels, or dedicate some",
		Long: "Set labels (key=value) and remove them (key-). --dedicated replaces which labels are dedicated: " +
			"only scale sets asking for them run there. New runners follow the labels; running ones aren't moved.",
		Args: cobra.MinimumNArgs(1), SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.Target, cfg.LabelArgs = args[0], args[1:]
			cfg.SetDedicated = cmd.Flags().Changed("dedicated")
			if len(cfg.LabelArgs) == 0 && !cfg.SetDedicated {
				return errors.New("give labels to set (key=value) or remove (key-), or --dedicated")
			}
			return commandRunner(&cfg, func(ctx context.Context) error { return a.ctlServerLabel(ctx, cfg) }, nil)(cmd, args)
		},
	}
	label.Flags().StringSliceVar(&cfg.Dedicated, "dedicated", nil, "The labels the server is dedicated to, replacing the ones it had (empty for none)")
	del2 := &cobra.Command{
		Use:   "delete <server>",
		Short: "Forget a server and revoke its token",
		Long: "Forget the server and revoke its token: its agent stops its microVMs and exits, and its name can be used again. " +
			"Refused while it has runners, unless --force, which stops them, busy ones too.",
		Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
		RunE: withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error { return a.ctlServerDelete(ctx, cfg) }, nil)),
	}
	del2.Flags().BoolVar(&cfg.Force, "force", false, "Stop its runners, busy ones too")
	server.AddCommand(label, del2)

	runner := &cobra.Command{Use: "runner", Short: "Act on one runner", Args: cobra.NoArgs}
	runner.AddCommand(&cobra.Command{
		Use: "stop <runner>", Short: "Stop a runner at once, busy or not",
		Long: "Stop the runner at once: its agent stops its microVM, busy or not, so a job it runs fails. " +
			"Its registration is removed from GitHub.",
		Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
		RunE: withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error { return a.ctlRunnerStop(ctx, cfg) }, nil)),
	})

	scaleSet := &cobra.Command{Use: "scaleset", Short: "Act on a scale set", Args: cobra.NoArgs}
	for _, s := range []struct{ action, short, long string }{
		{"pause", "Stop taking jobs for a scale set", "Close the scale set's message session, so GitHub sends it no more jobs, " +
			"and remove its runners that aren't busy, through GitHub first. Busy runners finish their jobs."},
		{"resume", "Take jobs for a paused scale set again", "Open the scale set's message session again, and scale it as usual."},
	} {
		scaleSet.AddCommand(&cobra.Command{
			Use: s.action + " <scale set>", Short: s.short, Long: s.long,
			Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
			RunE: withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error {
				cfg.Action = s.action
				return a.ctlScaleSetPause(ctx, cfg)
			}, nil)),
		})
	}
	for _, s := range []struct{ action, short, long string }{
		{"delete", "Delete a removed, drained scale set", "Delete the scale set from GitHub and the controller. It must be out of the configuration and have no runners left."},
		{"forget", "Forget a removed scale set without contacting GitHub", "Stop its runners, busy ones too, and forget the scale set. " +
			"It must be out of the configuration. Registrations and the scale set remain on GitHub; clean them up there."},
	} {
		scaleSet.AddCommand(&cobra.Command{
			Use: s.action + " <scale set>", Short: s.short, Long: s.long,
			Args: cobra.ExactArgs(1), SilenceUsage: true, SilenceErrors: true,
			RunE: withTarget(&cfg, commandRunner(&cfg, func(ctx context.Context) error {
				cfg.Action = s.action
				return a.ctlScaleSetRemove(ctx, cfg)
			}, nil)),
		})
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
	simple := func(use, short string, run func(context.Context, CtlConfig) error) *cobra.Command {
		c := &cobra.Command{
			Use: use, Short: short, Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
			RunE: commandRunner(&cfg, func(ctx context.Context) error { return run(ctx, cfg) }, nil),
		}
		c.Flags().BoolVar(&cfg.JSON, "json", false, "Print JSON")
		return c
	}
	status := simple("status", "Show servers, scale sets, open breakers and recent problems", a.ctlStatus)
	scaleSets := simple("scalesets", "List the scale sets, with their runners by phase", a.ctlScaleSets)
	runners := simple("runners", "List the runners that aren't terminated", a.ctlRunners)
	runners.Flags().StringVar(&cfg.ScaleSet, "scale-set", "", "Only this scale set's")
	runners.Flags().StringVar(&cfg.Server, "server", "", "Only this server's")
	cmd.AddCommand(joinToken, servers, server, status, scaleSets, scaleSet, runners, runner)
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
	fmt.Fprintln(w, "NAME\tVERSION\tLAST SEEN\tLABELS\tSTATE")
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
		version := s.AgentVersion
		if version == "" {
			version = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Name, version, seen, strings.Join(labels, ","), state)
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

// phasesText is a scale set's runners by phase, in lifecycle order.
func phasesText(phases map[string]int64) string {
	var parts []string
	for _, p := range []string{"pending", "registering", "starting", "idle", "busy", "stopping"} {
		if n := phases[p]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, p))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// scaleSetState is a scale set's state in a word or two.
func scaleSetState(s controller.ScaleSetInfo) string {
	var parts []string
	switch {
	case s.Removed && phasesText(s.Phases) != "none":
		parts = append(parts, "removed, draining")
	case s.Removed:
		parts = append(parts, "removed")
	case s.Paused:
		parts = append(parts, "paused")
	case s.Listening:
		parts = append(parts, "listening")
	default:
		parts = append(parts, "not listening")
	}
	if len(s.BreakersOpenOn) > 0 {
		parts = append(parts, "breakers open on "+strings.Join(s.BreakersOpenOn, ","))
	}
	return strings.Join(parts, "; ")
}

func shortDigest(d string) string {
	if _, hex, ok := strings.Cut(d, ":"); ok && len(hex) > 12 {
		return hex[:12]
	}
	return d
}

func ctlScaleSets(ctx context.Context, c CtlConfig) error {
	sets, err := controller.NewAdminClient(c.AdminSocket).ScaleSets(ctx)
	if err != nil {
		return err
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(sets)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tJOBS\tDESIRED\tMAX\tRUNNERS\tIMAGE\tSTATE")
	for _, s := range sets {
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\t%s\t%s\n", s.Name, s.AssignedJobs, s.Desired, s.MaxRunners, phasesText(s.Phases), shortDigest(s.ImageDigest), scaleSetState(s))
	}
	return w.Flush()
}

func ctlRunners(ctx context.Context, c CtlConfig) error {
	runners, err := controller.NewAdminClient(c.AdminSocket).Runners(ctx, c.ScaleSet, c.Server)
	if err != nil {
		return err
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(runners)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSCALE SET\tSERVER\tPHASE\tAGE")
	for _, r := range runners {
		phase := r.Phase
		if r.EndReason != "" {
			phase += " (" + r.EndReason + ")"
		}
		server := r.Server
		if server == "" {
			server = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.ScaleSet, server, phase, time.Since(r.CreatedAt).Round(time.Second))
	}
	return w.Flush()
}

// statusProblems is how many of the last 24 hours' warnings ctl status
// shows, newest first, and statusPage how many events it reads at a time
// to find them.
const (
	statusProblems = 10
	statusPage     = 200
)

// recentProblems are the warnings and errors of the last 24 hours, newest
// first, at most statusProblems.
func recentProblems(ctx context.Context, admin *controller.AdminClient) ([]controller.EventInfo, error) {
	var problems []controller.EventInfo
	before := ""
	for len(problems) < statusProblems {
		page, err := admin.Events(ctx, statusPage, before)
		if err != nil {
			return nil, err
		}
		for _, e := range page {
			if time.Since(e.At) >= 24*time.Hour {
				return problems, nil
			}
			if e.Severity != "info" && len(problems) < statusProblems {
				problems = append(problems, e)
			}
		}
		if len(page) < statusPage {
			break
		}
		before = page[len(page)-1].ID
	}
	return problems, nil
}

// ctlStatus shows health, servers, scale sets and problems on one screen.
func ctlStatus(ctx context.Context, c CtlConfig) error {
	admin := controller.NewAdminClient(c.AdminSocket)
	servers, err := admin.Servers(ctx)
	if err != nil {
		return err
	}
	sets, err := admin.ScaleSets(ctx)
	if err != nil {
		return err
	}
	breakers, err := admin.Breakers(ctx)
	if err != nil {
		return err
	}
	problems, err := recentProblems(ctx, admin)
	if err != nil {
		return err
	}
	if c.JSON {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Servers  []controller.ServerInfo   `json:"servers"`
			ScaleSet []controller.ScaleSetInfo `json:"scaleSets"`
			Breakers []controller.BreakerInfo  `json:"breakers"`
			Problems []controller.EventInfo    `json:"problems"`
		}{servers, sets, breakers, problems})
	}
	health := map[string]int{}
	var out []string
	for _, s := range servers {
		health[s.Health]++
		switch {
		case s.Draining:
			out = append(out, s.Name+" draining")
		case s.Cordoned:
			out = append(out, s.Name+" cordoned")
		}
	}
	line := fmt.Sprintf("Servers: %d (%d ready, %d not ready, %d lost)", len(servers), health["ready"], health["not ready"], health["lost"])
	if len(out) > 0 {
		line += "; " + strings.Join(out, ", ")
	}
	fmt.Println(line)
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SCALE SET\tJOBS\tDESIRED\tRUNNERS\tSTATE")
	for _, s := range sets {
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n", s.Name, s.AssignedJobs, s.Desired, phasesText(s.Phases), scaleSetState(s))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if len(breakers) > 0 {
		fmt.Println()
		fmt.Println("Open breakers:")
		for _, b := range breakers {
			on := "server " + b.Server
			if b.ScaleSet != "" {
				on = "scale set " + b.ScaleSet + " on " + b.Server
			}
			next := "retries at " + b.RetryAt.UTC().Format(time.RFC3339)
			if b.Trial != "" {
				next = "letting " + b.Trial + " through"
			}
			fmt.Printf("  %s: last failure %s, %s\n", on, b.LastFailure, next)
		}
	}
	if len(problems) > 0 {
		fmt.Println()
		fmt.Println("Problems in the last 24 hours:")
		for _, e := range problems {
			fmt.Printf("  %s %s %s: %s\n", e.At.UTC().Format(time.RFC3339), printable(e.Object), printable(e.Kind), printable(e.Message))
		}
	}
	return nil
}

// printable is text from the controller made safe for a terminal, on one
// line: an image's errors come from its registry, and older events may not
// have been cleaned when they were recorded.
func printable(s string) string {
	return strings.Join(strings.Fields(agentapi.Sanitize(s, len(s)+utf8.UTFMax)), " ")
}

// parseLabelArgs splits key=value and key- arguments.
func parseLabelArgs(args []string) (map[string]string, []string, error) {
	set := map[string]string{}
	var remove []string
	for _, a := range args {
		if k, v, ok := strings.Cut(a, "="); ok {
			set[k] = v
			continue
		}
		if k, ok := strings.CutSuffix(a, "-"); ok && k != "" {
			remove = append(remove, k)
			continue
		}
		return nil, nil, fmt.Errorf("%q is neither key=value nor key-", a)
	}
	return set, remove, nil
}

func ctlServerLabel(ctx context.Context, c CtlConfig) error {
	set, remove, err := parseLabelArgs(c.LabelArgs)
	if err != nil {
		return err
	}
	req := controller.LabelRequest{Set: set, Remove: remove}
	if c.SetDedicated {
		dedicated := slices.DeleteFunc(slices.Clone(c.Dedicated), func(s string) bool { return s == "" })
		req.Dedicated = &dedicated
	}
	out, err := controller.NewAdminClient(c.AdminSocket).LabelServer(ctx, c.Target, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s: labels %s", c.Target, labelsText(out.Labels))
	if len(out.Dedicated) > 0 {
		fmt.Fprintf(os.Stderr, ", dedicated to %s", strings.Join(out.Dedicated, ","))
	}
	fmt.Fprintln(os.Stderr, ".")
	return nil
}

func ctlServerDelete(ctx context.Context, c CtlConfig) error {
	out, err := controller.NewAdminClient(c.AdminSocket).DeleteServer(ctx, c.Target, c.Force)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Deleted %s; its agent stops its microVMs and exits at its next request.", c.Target)
	if out.RunnersStopped > 0 {
		fmt.Fprintf(os.Stderr, " Stopped %d runners.", out.RunnersStopped)
	}
	fmt.Fprintln(os.Stderr)
	return nil
}

func ctlRunnerStop(ctx context.Context, c CtlConfig) error {
	rn, err := controller.NewAdminClient(c.AdminSocket).StopRunner(ctx, c.Target)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Stopping %s (it was %s).\n", c.Target, rn.Phase)
	return nil
}

func ctlScaleSetPause(ctx context.Context, c CtlConfig) error {
	paused := c.Action == "pause"
	out, err := controller.NewAdminClient(c.AdminSocket).PauseScaleSet(ctx, c.Target, paused)
	if err != nil {
		return err
	}

	switch {
	case !out.Changed && paused:
		fmt.Fprintf(os.Stderr, "%s was paused already.\n", c.Target)
	case !out.Changed:
		fmt.Fprintf(os.Stderr, "%s wasn't paused.\n", c.Target)
	case paused:
		fmt.Fprintf(os.Stderr, "Paused %s: GitHub sends it no more jobs, its runners that aren't busy are removed, and busy ones finish.\n", c.Target)
	default:
		fmt.Fprintf(os.Stderr, "Resumed %s: it listens for jobs again.\n", c.Target)
	}
	return nil
}

func ctlScaleSetRemove(ctx context.Context, c CtlConfig) error {
	admin := controller.NewAdminClient(c.AdminSocket)
	if c.Action == "forget" {
		if err := admin.ForgetScaleSet(ctx, c.Target); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Forgot %s: its runners stop, busy ones too. Its scale set and remaining registrations are left on GitHub; clean them up there.\n", c.Target)
		return nil
	}
	if err := admin.DeleteScaleSet(ctx, c.Target); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Deleted %s from GitHub and the controller.\n", c.Target)
	return nil
}
