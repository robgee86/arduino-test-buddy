// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

// Package board holds the operations a board test needs, each returning one result struct.
package board

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/robgee86/arduino-test-buddy/internal/host"
	"github.com/robgee86/arduino-test-buddy/internal/shell"
)

// Paths owned by the App CLI on every supported board.
const (
	AppsDir     = "/home/arduino/ArduinoApps"
	ExamplesDir = "/var/lib/arduino-app-cli/examples"
	AssetsDir   = "/var/lib/arduino-app-cli/assets"
	ModelsDir   = "/var/lib/arduino-app-cli/models"

	// StateDir holds what a session remembers on the board between calls and reboots: the images its apps pulled, and that it works on the board.
	StateDir = "/home/arduino/.cache/arduino-test-buddy"

	// lockFile serializes every App CLI call across processes and hosts, the CLI corrupts the board when run twice.
	lockFile    = "/tmp/arduino-test-buddy.lock"
	lockTimeout = "900"

	// LoadedRegistry is the prefix for images loaded straight into the board's Docker: it never resolves, so a missing one fails instead of pulling a release.
	LoadedRegistry = "dev.local/"
)

// Dev names the development images a session runs on; an empty Tag means the released stack, an empty Registry the host registry through a tunnel.
type Dev struct {
	Registry string `json:"registry,omitempty"`
	Tag      string `json:"tag,omitempty"`
}

// Enabled reports whether the session targets development images.
func (d Dev) Enabled() bool { return d.Tag != "" }

// tunneled reports whether the images come from the host registry, reached through the lease's tunnel.
func (d Dev) tunneled() bool { return d.Enabled() && d.Registry == "" }

// Env returns the variables the App CLI reads to resolve the Python base image; outside a lease the host registry has no port on the board, which only matters to calls that pull.
func (d Dev) Env() []string {
	if !d.Enabled() {
		return nil
	}
	registry := d.Registry
	if registry == "" {
		registry = host.RegistryPrefix
	}
	return []string{
		"DOCKER_REGISTRY_BASE=" + registry,
		"DOCKER_PYTHON_BASE_IMAGE=app-bricks/python-apps-base:" + d.Tag,
	}
}

// DefaultWait is how long a session queues for its turn on a busy board.
const DefaultWait = 30 * time.Minute

// HostRegistry is the registry a turn's tunnel leads to. Use holds it up for the run, so it can't be powered down mid-pull, and serves it read-only on a loopback port of the developer machine, the only end of the registry a board ever reaches.
type HostRegistry interface {
	Use(ctx context.Context) (port string, release func(), err error)
	// Digest is the manifest digest the registry serves for repository:tag, what a board pulling it records; empty when it holds none.
	Digest(ctx context.Context, ref string) (string, error)
}

// Board is one reachable board plus the session working on it and the images it runs on.
type Board struct {
	Name string
	Dev  Dev
	// Session names the session, which owns its apps and its records on the board. Empty takes the tag, or releasedSession without one, so sessions that share a tag or run the released stack need a name each to work in parallel.
	Session string
	Wait    time.Duration
	Host    HostRegistry
	runner  Runner
	mu      sync.Mutex
}

// New wires a board to its runner.
func New(name string, runner Runner, dev Dev) *Board {
	return &Board{Name: name, Dev: dev, Wait: DefaultWait, runner: runner}
}

// withTurn runs fn while the session holds the board; with forward, the images are pulled from the host registry through the tunnel of the turn.
func (b *Board) withTurn(ctx context.Context, forward bool, fn func(dev Dev) error) (float64, error) {
	hostPort := ""
	if forward && b.Dev.tunneled() {
		if b.Host == nil {
			return 0, errors.New("no host registry to pull the images from")
		}
		port, release, err := b.Host.Use(ctx)
		if err != nil {
			return 0, err
		}
		defer release()
		hostPort = port
	}
	lease, err := b.runner.Lease(ctx, hostPort, b.Wait)
	if err != nil {
		return 0, err
	}
	defer lease.Close()
	dev := b.Dev
	if lease.Port != 0 {
		dev.Registry = fmt.Sprintf("localhost:%d/", lease.Port)
	}
	return lease.WaitedS, fn(dev)
}

// run executes one script; calls from the same process never overlap.
func (b *Board) run(ctx context.Context, script string) (Output, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runner.Run(ctx, script)
}

// appCLI builds a serialized App CLI call with the variables of dev; cleanup passes none, since any call carrying them recreates the assets folder.
func appCLI(dev Dev, args ...string) string {
	words := []string{"flock", "-w", lockTimeout, lockFile}
	if env := dev.Env(); env != nil {
		words = append(append(words, "env"), env...)
	}
	words = append(words, "arduino-app-cli")
	words = append(words, args...)
	return shell.Join(words...)
}

// SessionApp is the board name of a local test app, bt-<session>_<name>, so sessions sharing a board never collide on or remove each other's apps.
func (b *Board) SessionApp(name string) string {
	name = strings.TrimPrefix(name, userPrefix)
	if IsExample(name) || strings.HasPrefix(name, b.sessionPrefix()) {
		return name
	}
	return b.sessionPrefix() + strings.TrimPrefix(name, testPrefix)
}

// releasedSession names the session of a run on the released stack that gave no name, so it never sweeps a tagged session's apps.
const releasedSession = "released"

// sessionEnd ends the session name in the name of an app. No session name holds it, so the apps of a session are never taken for those of one whose name starts the same.
const sessionEnd = "_"

var (
	// sessionRE keeps a session name as the App CLI writes it in the names of the containers: lower case, with each run of other characters as one -.
	sessionRE    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	notSessionRE = regexp.MustCompile(`[^a-z0-9]+`)
)

// ValidSession refuses a session name the board could take for another one; empty is valid and takes the default.
func ValidSession(name string) error {
	if name != "" && !sessionRE.MatchString(strings.TrimPrefix(name, testPrefix)) {
		return fmt.Errorf("%q is not a session name: want lower case letters and digits, in groups joined by one -", name)
	}
	return nil
}

// session is the name of the session on the board: the one given, else the tag, else releasedSession.
func (b *Board) session() string {
	switch {
	case b.Session != "":
		return strings.TrimPrefix(b.Session, testPrefix)
	case b.Dev.Enabled():
		return strings.Trim(notSessionRE.ReplaceAllString(strings.ToLower(strings.TrimPrefix(b.Dev.Tag, testPrefix)), "-"), "-")
	}
	return releasedSession
}

// sessionPrefix starts every app the session owns.
func (b *Board) sessionPrefix() string { return testPrefix + b.session() + sessionEnd }

// pulledFile lists the images the session's apps pulled by themselves, one reference per line, for cleanup to remove.
func (b *Board) pulledFile() string { return StateDir + "/" + testPrefix + b.session() + ".pulled" }

// isDevImage matches only this session's tag, under its registry prefix or any tunnel port of the host registry.
func (b *Board) isDevImage(ref string) bool {
	if !b.Dev.Enabled() || !strings.HasSuffix(ref, ":"+b.Dev.Tag) {
		return false
	}
	if b.Dev.tunneled() {
		return tunnelImageRE.MatchString(ref)
	}
	return strings.HasPrefix(ref, b.Dev.Registry)
}

var tunnelImageRE = regexp.MustCompile(`^localhost:[0-9]+/app-bricks/`)

const (
	// hostPrefix names an app folder on the developer machine, copied to the board before the run.
	hostPrefix = "host:"
	// userPrefix names an app on the board, as the App CLI does.
	userPrefix = "user:"
)

// IsExample reports whether app names a shipped example rather than a user app.
func IsExample(app string) bool { return strings.HasPrefix(app, "examples:") }

// appRef is the argument the App CLI resolves from any working directory: the example id as is, or the full folder of a user app.
func appRef(app string) string {
	if IsExample(app) || strings.HasPrefix(app, "/") {
		return app
	}
	return AppsDir + "/" + app
}

// examplePath returns the folder of an example on the board.
func examplePath(app string) string {
	return ExamplesDir + "/" + strings.TrimPrefix(app, "examples:")
}

// containerPrefix is how compose names the containers and networks of an app.
func containerPrefix(app string) string {
	if IsExample(app) {
		return "var-lib-arduino-app-cli-examples-" + strings.ReplaceAll(strings.TrimPrefix(app, "examples:"), "/", "-")
	}
	return app
}
