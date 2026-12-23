// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

// Package cli is the human entry point; every command maps to one operation on the board or the developer machine and prints its result.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/robgee86/arduino-test-buddy/internal/board"
	"github.com/robgee86/arduino-test-buddy/internal/host"
	"github.com/robgee86/arduino-test-buddy/internal/mcpserver"
	"github.com/robgee86/arduino-test-buddy/internal/version"
)

type options struct {
	board    string
	tag      string
	session  string
	registry string
	format   string
	wait     time.Duration
}

// New builds the root command with every subcommand attached.
func New() *cobra.Command {
	opts := &options{}
	root := &cobra.Command{
		Use:           "arduino-test-buddy",
		Short:         "Run and clean up App Bricks tests on a board over SSH",
		Version:       version.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.StringVar(&opts.board, "board", os.Getenv("ARDUINO_BOARD"), "SSH alias or user@host of the board to test on (env ARDUINO_BOARD)")
	pf.StringVar(&opts.tag, "tag", os.Getenv("ARDUINO_BOARD_TAG"), "tag of the session's dev images; empty runs the released stack (env ARDUINO_BOARD_TAG)")
	pf.StringVar(&opts.session, "session", os.Getenv("ARDUINO_BOARD_SESSION"), "name of the session, which owns its apps on the board, in lower case letters, digits and -; default the tag, or released without one, so parallel sessions that share a tag or run the released stack need a name each (env ARDUINO_BOARD_SESSION)")
	pf.StringVar(&opts.registry, "registry", "", "registry prefix of the dev images; empty pulls from the host registry through a tunnel, "+board.LoadedRegistry+" for images loaded by hand")
	pf.StringVar(&opts.format, "format", "text", "output format: text or json")
	pf.DurationVar(&opts.wait, "wait", board.DefaultWait, "how long run, cleanup and a push that builds on a board queue for their turn on a busy board")

	root.AddCommand(
		upCmd(opts), downCmd(opts), statusCmd(opts), pushCmd(opts), pruneCmd(opts), pickCmd(opts), preflightCmd(opts), examplesCmd(opts), runCmd(opts), logsCmd(opts),
		execCmd(opts), shellCmd(opts), cleanupCmd(opts), mcpCmd(opts),
	)
	return root
}

func (o *options) target() (*board.Board, error) {
	if o.board == "" {
		return nil, fmt.Errorf("no board given: pass --board or set ARDUINO_BOARD")
	}
	return o.on(o.board)
}

// on is the session of the command on the board named.
func (o *options) on(name string) (*board.Board, error) {
	if err := board.ValidSession(o.session); err != nil {
		return nil, err
	}
	h, err := host.New()
	if err != nil {
		return nil, err
	}
	b := board.New(name, board.SSH{Target: name}, board.Dev{Registry: o.registry, Tag: o.tag})
	b.Session, b.Wait, b.Host = o.session, o.wait, h
	return b, nil
}

// hostCmd runs one operation on the developer machine and prints its result.
func (o *options) hostCmd(use, short string, op func(context.Context, *host.Host) (any, error)) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			h, err := host.New()
			if err != nil {
				return err
			}
			h.Turn = board.BuilderTurn(o.wait)
			res, err := op(cmd.Context(), h)
			if err != nil {
				return err
			}
			if err := o.print(cmd.OutOrStdout(), res); err != nil {
				return err
			}
			return failure(res)
		},
	}
}

// failure is the error of a push that reports its own failure, so the command exits with a failure code once the result with the output of the failed step is printed.
func failure(res any) error {
	if push, ok := res.(*host.PushResult); ok && push.Error != "" {
		return errors.New("push failed: " + push.Error)
	}
	return nil
}

func (o *options) print(w io.Writer, v any) error {
	if o.format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	_, err := io.WriteString(w, text(v))
	return err
}

func pickCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "pick <board>...",
		Short: "Choose the board a session works on among boards that all fit it: the one with the fewest sessions, recorded there until cleanup",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var candidates []*board.Board
			for _, name := range args {
				b, err := o.on(name)
				if err != nil {
					return err
				}
				candidates = append(candidates, b)
			}
			res, err := board.Pick(cmd.Context(), candidates)
			if err != nil {
				return err
			}
			return o.print(cmd.OutOrStdout(), res)
		},
	}
}

func preflightCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "preflight",
		Short: "Print the board state as facts: disk, CLI, kernel, apps, containers, images, models, devices",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := o.target()
			if err != nil {
				return err
			}
			res, err := b.Preflight(cmd.Context())
			if err != nil {
				return err
			}
			return o.print(cmd.OutOrStdout(), res)
		},
	}
}

func upCmd(o *options) *cobra.Command {
	return o.hostCmd("up", "Power up: create or start the registry on this machine, and the builder unless a board is flagged as builder",
		func(ctx context.Context, h *host.Host) (any, error) { return h.Up(ctx) })
}

func downCmd(o *options) *cobra.Command {
	return o.hostCmd("down", "Power down: wait for running pushes and runs, then stop the registry and the builder; their data stays",
		func(ctx context.Context, h *host.Host) (any, error) { return h.Down(ctx) })
}

func statusCmd(o *options) *cobra.Command {
	return o.hostCmd("status", "Show whether the registry and the builder run, where the data is, its size and the images",
		func(ctx context.Context, h *host.Host) (any, error) { return h.Status(ctx) })
}

func pushCmd(o *options) *cobra.Command {
	req := host.PushRequest{}
	cmd := o.hostCmd("push", "Build the wheel and the images of a checkout, on this machine or on a board, and push them to the registry of this machine",
		func(ctx context.Context, h *host.Host) (any, error) {
			req.Tag = o.tag
			return h.Push(ctx, req)
		})
	f := cmd.Flags()
	f.StringVar(&req.Source, "source", "", "app-bricks-py checkout to build from; default the current folder when it is one, else the source set in ~/.config/arduino-test-buddy/config.yaml")
	f.StringSliceVar(&req.Targets, "targets", nil, "names of the bake targets to build and push, default every container")
	f.BoolVar(&req.SkipWheel, "skip-wheel", false, "reuse dist/ instead of rebuilding the wheel")
	f.StringVar(&req.Builder, "builder", "", "where this push builds: "+host.Local+" for this machine, or the SSH alias or user@host of a board; default the first board flagged builder: true in boards.yaml, else this machine. A board that is not flagged builds from scratch and the push leaves nothing on it")
	return cmd
}

func pruneCmd(o *options) *cobra.Command {
	req := host.PruneRequest{}
	cmd := o.hostCmd("prune", "Give back disk on this machine: a tag's images (--tag), the build cache (--cache) or everything the tool created (--all)",
		func(ctx context.Context, h *host.Host) (any, error) {
			req.Tag = o.tag
			return h.Prune(ctx, req)
		})
	cmd.Flags().BoolVar(&req.Cache, "cache", false, "empty the build cache of this machine and of the boards flagged as builder")
	cmd.Flags().BoolVar(&req.All, "all", false, "remove the registry, its folder and the builder with its cache, and on the boards flagged as builder the images of every tag and the build cache")
	return cmd
}

func examplesCmd(o *options) *cobra.Command {
	var brick string
	cmd := &cobra.Command{
		Use:   "examples",
		Short: "List the shipped examples that declare a brick, and which ones flash the MCU",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := o.target()
			if err != nil {
				return err
			}
			res, err := b.Examples(cmd.Context(), brick)
			if err != nil {
				return err
			}
			return o.print(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&brick, "brick", "", "brick id without the arduino: prefix")
	return cmd
}

func runCmd(o *options) *cobra.Command {
	req := board.RunRequest{}
	cmd := &cobra.Command{
		Use:   "run <examples:<path>|user:<name>|host:<folder>>",
		Short: "Start an app, wait for a marker in the log of this run, record its containers, stop it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.App = args[0]
			b, err := o.target()
			if err != nil {
				return err
			}
			res, err := b.Run(cmd.Context(), req)
			if err != nil {
				return err
			}
			return o.print(cmd.OutOrStdout(), res)
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.Marker, "marker", "", "regex that ends the run; default "+board.DefaultMarker+", or "+board.ExampleMarker+" for examples")
	f.DurationVar(&req.Timeout, "timeout", 2*time.Minute, "how long to wait for the marker")
	f.BoolVar(&req.KeepRunning, "keep", false, "leave the app running")
	f.BoolVar(&req.AllowFlash, "allow-flash", false, "allow an example with a sketch")
	return cmd
}

func logsCmd(o *options) *cobra.Command {
	var tail int
	var all bool
	cmd := &cobra.Command{
		Use:   "logs <app>",
		Short: "Print the app log, by default only the part since the last start",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := o.target()
			if err != nil {
				return err
			}
			log, err := b.Logs(cmd.Context(), args[0], tail, all)
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), log)
			return err
		},
	}
	cmd.Flags().IntVar(&tail, "tail", 400, "lines to fetch before cutting")
	cmd.Flags().BoolVar(&all, "all", false, "keep earlier runs too")
	return cmd
}

func execCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "exec <container> <command...>",
		Short: "Run a shell command inside a container on the board",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := o.target()
			if err != nil {
				return err
			}
			out, err := b.Exec(cmd.Context(), args[0], strings.Join(args[1:], " "))
			return o.printOutput(cmd, out, err)
		},
	}
}

func shellCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "shell <command...>",
		Short: "Run a shell command on the board's host OS",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := o.target()
			if err != nil {
				return err
			}
			out, err := b.Shell(cmd.Context(), strings.Join(args, " "))
			return o.printOutput(cmd, out, err)
		},
	}
}

func (o *options) printOutput(cmd *cobra.Command, out board.Output, err error) error {
	if err != nil {
		return err
	}
	if o.format == "json" {
		return o.print(cmd.OutOrStdout(), out)
	}
	io.WriteString(cmd.OutOrStdout(), out.Stdout)
	io.WriteString(cmd.ErrOrStderr(), out.Stderr)
	if !out.OK() {
		return fmt.Errorf("exit code %d", out.ExitCode)
	}
	return nil
}

func cleanupCmd(o *options) *cobra.Command {
	req := board.CleanupRequest{}
	var all bool
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Remove the session's apps, containers, networks, images and assets, then list what remains; --all is the emergency cleanup of the whole board",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if all {
				return o.cleanupAll(cmd, req.DryRun)
			}
			b, err := o.target()
			if err != nil {
				return err
			}
			res, err := b.Cleanup(cmd.Context(), req)
			if err != nil {
				return err
			}
			return o.print(cmd.OutOrStdout(), res)
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.Brick, "brick", "", "brick whose example containers and networks are removed")
	f.StringArrayVar(&req.Apps, "app", nil, "extra user app to destroy, named by its folder in ArduinoApps, repeatable")
	f.BoolVar(&req.DryRun, "dry-run", false, "list the steps without running them")
	f.BoolVar(&all, "all", false, "emergency cleanup of a board used only for tests: remove everything that can be built or downloaded again, whatever its session, the models included; asks for the board name on a terminal")
	cmd.MarkFlagsMutuallyExclusive("all", "brick")
	cmd.MarkFlagsMutuallyExclusive("all", "app")
	return cmd
}

// cleanupAll prints the plan of the emergency cleanup and runs it only once a person at a terminal types the name of the board: no flag skips the question, so no script or agent can approve it.
func (o *options) cleanupAll(cmd *cobra.Command, dryRun bool) error {
	if !dryRun && !isTerminal(cmd.InOrStdin()) {
		return errors.New("cleanup --all needs a person to approve it: run it from a terminal, or pass --dry-run to read its plan")
	}
	b, err := o.target()
	if err != nil {
		return err
	}
	plan, err := b.CleanupAll(cmd.Context(), true)
	if err != nil {
		return err
	}
	if err := o.print(cmd.OutOrStdout(), plan); err != nil || dryRun {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Type the board name (%s) to remove all of this from it: ", o.board)
	typed, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if strings.TrimSpace(typed) != o.board {
		return errors.New("not approved: nothing was removed")
	}
	res, err := b.CleanupAll(cmd.Context(), false)
	if err != nil {
		return err
	}
	return o.print(cmd.OutOrStdout(), res)
}

// isTerminal reports whether in is a terminal, where only a person can type.
func isTerminal(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func mcpCmd(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve the same operations as MCP tools over stdio",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defaults := mcpserver.Defaults{Board: o.board, Tag: o.tag, Session: o.session, Registry: o.registry, Wait: o.wait}
			return mcpserver.Serve(cmd.Context(), defaults)
		},
	}
}

// Execute runs the CLI and maps errors to the exit code.
func Execute(ctx context.Context) int {
	if err := New().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}
