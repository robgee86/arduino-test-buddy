// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

// Package mcpserver exposes the board operations as MCP tools over stdio; stdout is the protocol channel, so nothing else may print to it.
package mcpserver

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/robgee86/arduino-test-buddy/internal/board"
	"github.com/robgee86/arduino-test-buddy/internal/host"
	"github.com/robgee86/arduino-test-buddy/internal/version"
)

// Defaults fill the target fields a tool call leaves empty.
type Defaults struct {
	Board    string
	Tag      string
	Session  string
	Registry string
	Wait     time.Duration
}

// Target names the board and the dev images every tool acts on.
type Target struct {
	Board    string `json:"board,omitempty" jsonschema:"SSH alias or user@host of the board; defaults to the server's --board"`
	Tag      string `json:"tag,omitempty" jsonschema:"tag of the session's dev images; empty runs the released stack"`
	Session  string `json:"session,omitempty" jsonschema:"name of the session, which owns its apps on the board, in lower case letters, digits and -; default the tag, or released without one. Sessions that share a tag or run the released stack at the same time need a name each, and the same one in every call"`
	Registry string `json:"registry,omitempty" jsonschema:"registry prefix of the dev images; default the host registry through a tunnel, dev.local/ for images loaded by hand"`
}

func (d Defaults) board(t Target) (*board.Board, error) {
	name, tag, session, registry := t.Board, t.Tag, t.Session, t.Registry
	if name == "" {
		name = d.Board
	}
	if tag == "" {
		tag = d.Tag
	}
	if session == "" {
		session = d.Session
	}
	if registry == "" {
		registry = d.Registry
	}
	if name == "" {
		return nil, fmt.Errorf("no board given: pass board or start the server with --board")
	}
	if err := board.ValidSession(session); err != nil {
		return nil, err
	}
	h, err := host.New()
	if err != nil {
		return nil, err
	}
	b := board.New(name, board.SSH{Target: name}, board.Dev{Registry: registry, Tag: tag})
	b.Session, b.Host = session, h
	if d.Wait > 0 {
		b.Wait = d.Wait
	}
	return b, nil
}

type preflightIn struct{ Target }

type pickIn struct {
	Boards   []string `json:"boards" jsonschema:"SSH alias or user@host of every board that fits the session, in order of preference"`
	Tag      string   `json:"tag,omitempty" jsonschema:"tag of the session's dev images; empty runs the released stack"`
	Session  string   `json:"session,omitempty" jsonschema:"name of the session, in lower case letters, digits and -; default the tag, or released without one. Sessions that share a tag or run the released stack at the same time need a name each"`
	Registry string   `json:"registry,omitempty" jsonschema:"registry prefix of the dev images; default the host registry through a tunnel"`
}

type hostIn struct{}

type examplesIn struct {
	Target
	Brick string `json:"brick,omitempty" jsonschema:"brick id without the arduino: prefix; empty lists every example"`
}

type examplesOut struct {
	Examples []board.Example `json:"examples"`
}

type runIn struct {
	Target
	board.RunRequest
}

type logsIn struct {
	Target
	App  string `json:"app" jsonschema:"app name or examples:<path>"`
	Tail int    `json:"tail,omitempty" jsonschema:"lines to fetch before cutting to the last run; default 400"`
	All  bool   `json:"all,omitempty" jsonschema:"keep earlier runs too"`
}

type logsOut struct {
	Log string `json:"log"`
}

type execIn struct {
	Target
	Container string `json:"container" jsonschema:"container name, see the run result or preflight"`
	Command   string `json:"command" jsonschema:"shell command run with sh -c inside the container"`
}

type shellIn struct {
	Target
	Command string `json:"command" jsonschema:"shell command run on the board's host OS; use the other tools for arduino-app-cli so calls stay serialized"`
}

type cleanupIn struct {
	Target
	board.CleanupRequest
}

// stopGrace is how long the running calls get to return once the session ends.
const stopGrace = 2 * time.Second

// Serve registers the tools and blocks until the client disconnects or ctx ends.
func Serve(ctx context.Context, defaults Defaults) error {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "arduino-test-buddy",
		Title:   "Arduino Test Buddy",
		Version: version.Version,
	}, nil)
	register(server, defaults)
	return serve(ctx, server, os.Stdin, os.Stdout, stopGrace)
}

// serve runs the server over in and out until the session ends: ctx ends or the client leaves, which shows as in ending or out failing. The running calls are then cancelled and get grace to return.
func serve(ctx context.Context, server *mcp.Server, in io.Reader, out io.Writer, grace time.Duration) error {
	ctx, end := context.WithCancel(ctx)
	defer end()
	// The SDK cancels the running calls only when its input ends, and a read of stdin cannot be interrupted: the input goes through a pipe that ends with the session.
	input, feed := io.Pipe()
	go func() {
		io.Copy(feed, in)
		end()
	}()
	context.AfterFunc(ctx, func() { feed.Close() })

	ran := make(chan error, 1)
	go func() {
		ran <- server.Run(context.WithoutCancel(ctx), &mcp.IOTransport{Reader: input, Writer: clientOutput{out, end}})
	}()
	var err error
	select {
	case err = <-ran:
	case <-ctx.Done():
		select {
		case err = <-ran:
		case <-time.After(grace):
			return fmt.Errorf("the session ended with a call still running after %s", grace)
		}
	}
	// Once the session ended, what the SDK reports is that end and not a failure.
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// clientOutput writes to the client and ends the session when the client is gone. It leaves stdout open, which the process owns.
type clientOutput struct {
	io.Writer
	gone func()
}

func (o clientOutput) Write(p []byte) (int, error) {
	n, err := o.Writer.Write(p)
	if err != nil {
		o.gone()
	}
	return n, err
}

func (clientOutput) Close() error { return nil }

func register(s *mcp.Server, d Defaults) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	destructive := &mcp.ToolAnnotations{DestructiveHint: ptr(true)}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_pick",
		Description: "Choose the board a session works on among boards that all fit it, so sessions running at the same time spread over the boards: the board the session is already on, else the one with the fewest other sessions, the first of the list among equals. Records the session on that board and returns it with the other sessions on each candidate; pass it as board, with the same tag and session, to every later call. Never waits and never refuses: a record only orders the candidates, stops counting an hour after the session's last run and goes with board_cleanup. A board that does not answer is left out and named.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pickIn) (*mcp.CallToolResult, *board.Picked, error) {
		if len(in.Boards) == 0 {
			return nil, nil, fmt.Errorf("no board to pick from: pass boards")
		}
		var candidates []*board.Board
		for _, name := range in.Boards {
			b, err := d.board(Target{Board: name, Tag: in.Tag, Session: in.Session, Registry: in.Registry})
			if err != nil {
				return nil, nil, err
			}
			candidates = append(candidates, b)
		}
		out, err := board.Pick(ctx, candidates)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_preflight",
		Description: "Board state as facts before a test session: disk, CLI version, kernel version, the sessions working on the board, apps, app folders, containers, images, dev images present for the tag, models, assets, video devices and audio cards.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in preflightIn) (*mcp.CallToolResult, *board.Preflight, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		out, err := b.Preflight(ctx)
		return nil, out, err
	})

	hostTool(s, d, "buddy_up", "On the developer machine: power up the tool, creating or starting the registry the boards pull from and the builder, and drop the build cache and the tags no push used for 3 days. When boards are flagged as builder in the boards file, only the registry starts and the cleanup covers each of them; if one does not answer, it keeps its cache, no tag is dropped and the result says so in cleanup_skipped. Nothing runs in the background until this is called, and nothing restarts with Docker.", nil,
		func(ctx context.Context, h *host.Host, _ hostIn) (*host.Status, error) { return h.Up(ctx) })
	hostTool(s, d, "buddy_down", "On the developer machine: power down the tool once running pushes and board runs end, drop the build cache and the tags no push used for 3 days, on the boards flagged as builder too, then stop the registry and the builder. The rest of their data stays for the next buddy_up. Other sessions using the tool then get an error asking for buddy_up.", nil,
		func(ctx context.Context, h *host.Host, _ hostIn) (*host.Status, error) { return h.Down(ctx) })
	hostTool(s, d, "buddy_status", "On the developer machine: whether the registry and the builder of this machine run, the boards flagged as builder, the first of which builds unless a push says otherwise, the folder holding the registry data with its size, the build cache size of this machine, and every tag with its images and last push time, oldest first; a tag not pushed for 3 days is dropped by the next buddy_up, buddy_down or buddy_push, from the boards flagged as builder too, and a board run does not count as a push. Works while the tool is down and starts nothing.", readOnly,
		func(ctx context.Context, h *host.Host, _ hostIn) (*host.Status, error) { return h.Status(ctx) })
	hostTool(s, d, "buddy_push", "On the developer machine, with the tool up: build the wheel and every container image of an app-bricks-py checkout and push them into the local registry, which every board pulls from during board_run. Where it builds: on the first board flagged with builder: true in ~/.config/arduino-test-buddy/boards.yaml, else on this machine. Leave builder out unless the user asks for a place: it is their choice, never yours. On a board the images are built during a turn on it and pushed from its Docker, which keeps them when the board is flagged, so a run there transfers nothing; the result names it as built_on. Returns the tag to pass to the board tools, the git revision stamped into the images and per-step timings. The first push of a builder builds everything, minutes and several GB of cache; later pushes rebuild only what changed. Every push also drops the build cache and the tags no push used for 3 days.", nil,
		func(ctx context.Context, h *host.Host, in host.PushRequest) (*host.PushResult, error) {
			if in.Tag == "" {
				in.Tag = d.Tag
			}
			return h.Push(ctx, in)
		})
	hostTool(s, d, "buddy_prune", "On the developer machine, after running pushes and runs end: delete one tag's images from the registry, and from the Docker of the boards flagged as builder, and free the layers no other tag uses, empty the build cache of this machine and of those boards, or remove everything the tool created here and, on those boards, the images of every tag and the build cache. A tag or the cache needs the tool up. Touches nothing outside the tool's registry, folder and builder, and on the boards flagged as builder their build cache and the pruned tag's images; nothing is pruned while one of them cannot be reached.", destructive,
		func(ctx context.Context, h *host.Host, in host.PruneRequest) (*host.PruneResult, error) {
			return h.Prune(ctx, in)
		})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_examples",
		Description: "Shipped examples whose app.yaml declares the brick, with the examples:<path> name to run each one and whether it has a sketch that flashes the MCU.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in examplesIn) (*mcp.CallToolResult, *examplesOut, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		examples, err := b.Examples(ctx, in.Brick)
		if err != nil {
			return nil, nil, err
		}
		return nil, &examplesOut{Examples: examples}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_run",
		Description: "Wait for this session's turn on the board, copy the app folder first for host:<folder>, start the app or example with the session's dev images pulled from the host registry through a read-only tunnel that lives only for the call, wait until the marker appears in the log of this run or the timeout passes, record each container with its image, build revision and digest, listing the dev images whose digest differs from the host registry's and the other images the start pulled, which board_cleanup removes, then stop the app unless keep_running. Local apps are stored on the board as bt-<session>_<name>, so sessions never collide. A failed start returns the start output and any brick variables it asked for.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in runIn) (*mcp.CallToolResult, *board.RunResult, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		out, err := b.Run(ctx, in.RunRequest)
		return nil, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_logs",
		Description: "App log, by default only the lines written since the last start so an old traceback never shadows a healthy run.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in logsIn) (*mcp.CallToolResult, *logsOut, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		tail := in.Tail
		if tail == 0 {
			tail = 400
		}
		log, err := b.Logs(ctx, in.App, tail, in.All)
		if err != nil {
			return nil, nil, err
		}
		return nil, &logsOut{Log: log}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_exec",
		Description: "Run a shell command inside a container on the board and return stdout, stderr and the exit code.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in execIn) (*mcp.CallToolResult, *board.Output, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		out, err := b.Exec(ctx, in.Container, in.Command)
		return nil, &out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_shell",
		Description: "Run a shell command on the board's host OS and return stdout, stderr and the exit code. Not for arduino-app-cli: the other tools serialize those calls.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in shellIn) (*mcp.CallToolResult, *board.Output, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		out, err := b.Shell(ctx, in.Command)
		return nil, &out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "board_cleanup",
		Description: "Wait for this session's turn, then remove only what it owns: its bt-<session>_* apps and their folders, the containers with their volumes and the networks of those apps and of the brick's examples unless another session kept one running, the images of the tag pulled on the board, the other images its apps pulled unless a container outside the session uses them, and the assets folder of the tag, last. Returns each step with its output and what the board still holds. Use dry_run to see the steps first.",
		Annotations: destructive,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in cleanupIn) (*mcp.CallToolResult, *board.CleanupReport, error) {
		b, err := d.board(in.Target)
		if err != nil {
			return nil, nil, err
		}
		out, err := b.Cleanup(ctx, in.CleanupRequest)
		return nil, out, err
	})
}

// hostTool registers an operation of the developer machine; it needs no board.
func hostTool[In, Out any](s *mcp.Server, d Defaults, name, description string, annotations *mcp.ToolAnnotations, op func(context.Context, *host.Host, In) (*Out, error)) {
	wait := d.Wait
	if wait <= 0 {
		wait = board.DefaultWait
	}
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: description, Annotations: annotations},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, *Out, error) {
			h, err := host.New()
			if err != nil {
				return nil, nil, err
			}
			h.Turn = board.BuilderTurn(wait)
			out, err := op(ctx, h, in)
			return nil, out, err
		})
}

func ptr[T any](v T) *T { return &v }
