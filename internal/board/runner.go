// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/robgee86/arduino-test-buddy/internal/shell"
)

// Output is what a command printed on the board and how it ended.
type Output struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr,omitempty"`
	ExitCode int    `json:"exit_code"`
}

// OK reports whether the command exited with zero.
func (o Output) OK() bool { return o.ExitCode == 0 }

// Runner executes shell scripts on a board, copies folders to it and takes turns on it.
type Runner interface {
	Run(ctx context.Context, script string) (Output, error)
	Push(ctx context.Context, localDir, remoteDir string) error
	Lease(ctx context.Context, hostPort string, wait time.Duration) (*Lease, error)
}

// Lease is one session's turn on the board, with the board-side port of the tunnel to the host registry when one was asked.
type Lease struct {
	Port    int
	WaitedS float64
	release func()
}

// Close ends the turn and the tunnel.
func (l *Lease) Close() {
	if l.release != nil {
		l.release()
	}
}

// SSH runs scripts through the system ssh client so aliases, keys and jumps from the user's config apply.
type SSH struct {
	Target string
}

var sshOptions = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}

// command builds the ssh call that runs script on the board. A target ssh would read as an option is refused: an option can run a program on this machine.
func (s SSH) command(ctx context.Context, options []string, script string) (*exec.Cmd, error) {
	if s.Target == "" || strings.HasPrefix(s.Target, "-") {
		return nil, fmt.Errorf("%q is not a board: want an SSH alias or user@host", s.Target)
	}
	args := append(append(append([]string{}, sshOptions...), options...), s.Target, "--", script)
	return exec.CommandContext(ctx, "ssh", args...), nil
}

// Run executes script on the board and returns its output; a non-zero exit is not a Go error.
func (s SSH) Run(ctx context.Context, script string) (Output, error) {
	cmd, err := s.command(ctx, nil, script)
	if err != nil {
		return Output{}, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	out := Output{Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		out.ExitCode = exitErr.ExitCode()
		if out.ExitCode == 255 {
			return out, fmt.Errorf("ssh to %s failed: %s", s.Target, bytes.TrimSpace(stderr.Bytes()))
		}
	default:
		return out, fmt.Errorf("ssh to %s: %w", s.Target, err)
	}
	return out, nil
}

// Push replaces remoteDir with a copy of the contents of localDir, archived here and streamed to the board's tar, so the developer machine needs neither tar nor a shell.
func (s SSH) Push(ctx context.Context, localDir, remoteDir string) error {
	remote := shell.Join("rm", "-rf", remoteDir) + " && " + shell.Join("mkdir", "-p", remoteDir) + " && " + shell.Join("tar", "xzf", "-", "-C", remoteDir)
	cmd, err := s.command(ctx, nil, remote)
	if err != nil {
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ssh to %s: %w", s.Target, err)
	}
	// A board that stops reading ends the stream with a broken pipe, and its own error says why.
	archiveErr := archive(localDir, stdin)
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("push %s to %s:%s: %w: %s", localDir, s.Target, remoteDir, err, bytes.TrimSpace(stderr.Bytes()))
	}
	if archiveErr != nil {
		return fmt.Errorf("push %s to %s:%s: %w", localDir, s.Target, remoteDir, archiveErr)
	}
	return nil
}

// Lease paths and markers on the board.
const (
	leaseFile   = "/tmp/arduino-test-buddy.lease"
	leaseMarker = "ARDUINO-TEST-BUDDY-LEASED"
)

// leaseScript holds the turn until stdin closes, then ends its own ssh session: ssh would otherwise stay up while the board's Docker keeps an idle connection open through the tunnel.
const leaseScript = `echo ` + leaseMarker + `; cat >/dev/null; kill -TERM "$(cut -d" " -f4 /proc/$PPID/stat)"`

// Lease waits for the board's turn file through an ssh session whose remote side holds it until its stdin closes. The tool owns that stdin, so the turn and the tunnel end when the tool exits for any reason, kill -9 included.
func (s SSH) Lease(ctx context.Context, hostPort string, wait time.Duration) (*Lease, error) {
	remote := shell.Join("exec", "flock", "-w", strconv.Itoa(int(wait.Seconds())), leaseFile, "sh", "-c", leaseScript)
	var lastErr error
	for range 5 {
		port := 0
		options := []string{"-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=4"}
		if hostPort != "" {
			// A fresh port each time, so a listener left by a dropped connection never blocks the next session.
			port = 20000 + rand.IntN(10000)
			options = append(options, "-R", remoteForward(port, hostPort))
		}
		lease, err := s.lease(ctx, options, remote, port)
		if err == nil {
			return lease, nil
		}
		lastErr = err
		if !strings.Contains(err.Error(), "remote port forwarding failed") {
			break
		}
	}
	return nil, lastErr
}

// BuilderTurn takes turns on the board that builds the images, for the host side of a push: the turn comes with the board's end of a tunnel to hostPort on this machine, as for a run.
func BuilderTurn(wait time.Duration) func(ctx context.Context, target, hostPort string) (int, float64, func(), error) {
	return func(ctx context.Context, target, hostPort string) (int, float64, func(), error) {
		lease, err := SSH{Target: target}.Lease(ctx, hostPort, wait)
		if err != nil {
			return 0, 0, nil, err
		}
		return lease.Port, lease.WaitedS, lease.Close, nil
	}
}

// remoteForward is the tunnel of a turn: the board's loopback port leading to the port on this machine that serves the registry for that turn, for pulls only unless the board is building. The explicit 127.0.0.1 keeps the listener off the board's network under any GatewayPorts setting of its sshd.
func remoteForward(port int, hostPort string) string {
	return fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%s", port, hostPort)
}

func (s SSH) lease(ctx context.Context, options []string, remote string, port int) (*Lease, error) {
	cmd, err := s.command(ctx, options, remote)
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	begin := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ssh to %s: %w", s.Target, err)
	}
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if scanner.Text() == leaseMarker {
			release := func() {
				stdin.Close()
				done := make(chan struct{})
				go func() { _ = cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					_ = cmd.Process.Kill()
				}
			}
			return &Lease{Port: port, WaitedS: time.Since(begin).Seconds(), release: release}, nil
		}
	}
	_ = cmd.Wait()
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = "the board was not free within the wait time"
	}
	return nil, fmt.Errorf("taking a turn on %s: %s", s.Target, msg)
}
