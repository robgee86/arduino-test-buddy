// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/robgee86/arduino-test-buddy/internal/shell"
)

// testPrefix marks every artifact a test session owns on a shared board.
const testPrefix = "bt-"

// CleanupRequest scopes a cleanup to one session: its apps, one brick's examples, the session's images and the images its apps pulled.
type CleanupRequest struct {
	Brick  string   `json:"brick,omitempty" jsonschema:"brick whose example containers and networks are removed, e.g. video_objectdetection"`
	Apps   []string `json:"apps,omitempty" jsonschema:"extra user apps to destroy besides the session's bt-<session>_* ones, each named by its folder in ArduinoApps"`
	DryRun bool     `json:"dry_run,omitempty" jsonschema:"list the steps without running them"`
}

// Step is one cleanup command and what it printed.
type Step struct {
	Description string  `json:"description"`
	Command     string  `json:"command"`
	Output      *Output `json:"output,omitempty"`
}

// Remaining is what the board still holds after cleanup, so the caller reads one table instead of five commands.
type Remaining struct {
	Apps       []string `json:"apps"`
	Containers []string `json:"containers"`
	Networks   []string `json:"networks"`
	DevImages  []string `json:"dev_images"`
	// PulledImages are the images the session's apps pulled by themselves and the board still holds.
	PulledImages     []string `json:"pulled_images"`
	Assets           []string `json:"assets"`
	ExampleLeftovers []string `json:"example_leftovers"`
	running          map[string]bool
	// recorded tells that the session still has a record of pulled images, even when none of them is left.
	recorded bool
	// present tells that the board still counts the session among those working on it.
	present bool
}

// CleanupReport lists what was removed and what remains.
type CleanupReport struct {
	Steps     []Step    `json:"steps"`
	Remaining Remaining `json:"remaining"`
	Warnings  []string  `json:"warnings"`
}

// Cleanup waits for the session's turn, removes the session's artifacts and nothing else, then reports what is left.
func (b *Board) Cleanup(ctx context.Context, req CleanupRequest) (*CleanupReport, error) {
	for _, a := range req.Apps {
		if a == "" || a == "." || a == ".." || strings.Contains(a, "/") {
			return nil, fmt.Errorf("%q is not an app: want the name of a folder in %s", a, AppsDir)
		}
	}
	var report *CleanupReport
	_, err := b.withTurn(ctx, false, func(Dev) error {
		var err error
		report, err = b.cleanup(ctx, req)
		return err
	})
	return report, err
}

func (b *Board) cleanup(ctx context.Context, req CleanupRequest) (*CleanupReport, error) {
	state, err := b.inventory(ctx, req.Brick)
	if err != nil {
		return nil, err
	}
	report := &CleanupReport{Steps: []Step{}, Warnings: []string{}}
	if req.DryRun {
		report.Steps = append(b.appSteps(req, state), b.dockerSteps(req, state)...)
		report.Remaining = state
	} else {
		// Destroying an app removes its containers and network, so the docker phase plans from a fresh inventory.
		for _, phase := range []func(CleanupRequest, Remaining) []Step{b.appSteps, b.dockerSteps} {
			steps, err := b.execute(ctx, phase(req, state))
			if err != nil {
				return nil, err
			}
			report.Steps = append(report.Steps, steps...)
			if state, err = b.inventory(ctx, req.Brick); err != nil {
				return nil, err
			}
		}
		report.Remaining = state
	}
	if kept := b.keptRunning(req.Brick, state); len(kept) > 0 {
		report.Warnings = append(report.Warnings, "left running, another session kept it: "+strings.Join(kept, ", "))
	}
	if len(state.ExampleLeftovers) > 0 {
		report.Warnings = append(report.Warnings, "example folders hold data written by runs; they sit among shipped files and are left for you to decide")
	}
	if !req.DryRun && len(state.PulledImages) > 0 {
		report.Warnings = append(report.Warnings, "images the session's apps pulled stay, a container outside the session uses them: "+strings.Join(state.PulledImages, ", "))
	}
	if !b.Dev.Enabled() {
		report.Warnings = append(report.Warnings, "no dev tag given: only the "+b.sessionPrefix()+"* apps and the images they pulled were in scope, dev images and assets were not touched")
	}
	return report, nil
}

func (b *Board) execute(ctx context.Context, steps []Step) ([]Step, error) {
	for i := range steps {
		out, err := b.run(ctx, steps[i].Command)
		if err != nil {
			return nil, err
		}
		steps[i].Output = &out
	}
	return steps, nil
}

// appSteps destroys the session's apps through the App CLI, which also removes their containers and networks.
func (b *Board) appSteps(req CleanupRequest, state Remaining) []Step {
	var steps []Step
	apps := map[string]bool{}
	for _, a := range req.Apps {
		apps[a] = true
	}
	for _, a := range state.Apps {
		if strings.HasPrefix(a, b.sessionPrefix()) {
			apps[a] = true
		}
	}
	for _, a := range sorted(apps) {
		steps = append(steps, destroySteps(a)...)
	}
	return steps
}

// destroySteps destroys one user app through the App CLI, then removes its folder.
func destroySteps(app string) []Step {
	return []Step{
		step("destroy app "+app, appCLI(Dev{}, "app", "destroy", appRef(app))),
		step("remove app folder "+app, shell.Join("rm", "-rf", AppsDir+"/"+app)),
	}
}

// dockerSteps removes what the App CLI leaves behind, scoped by construction to the session's names, tag and record of pulled images; an example another session kept running stays.
func (b *Board) dockerSteps(req CleanupRequest, state Remaining) []Step {
	var steps []Step
	owned := b.sessionPattern(req.Brick)
	var stale []string
	for _, n := range matching(state.Containers, owned) {
		if strings.HasPrefix(n, b.sessionPrefix()) || !state.running[n] {
			stale = append(stale, n)
		}
	}
	if names := stale; len(names) > 0 {
		steps = append(steps, step("remove containers with their volumes", shell.Join(append([]string{"docker", "rm", "-f", "-v"}, names...)...)))
	}
	if names := matching(state.Networks, owned); len(names) > 0 {
		steps = append(steps, step("remove networks", shell.Join(append([]string{"docker", "network", "rm"}, names...)...)))
	}
	if b.Dev.Enabled() && len(state.DevImages) > 0 {
		steps = append(steps, step("remove the session's images", shell.Join(append([]string{"docker", "rmi"}, state.DevImages...)...)))
	}
	// The record goes only once every image it names is gone: one a container outside the session still uses is refused and stays listed.
	forget := shell.Join("rm", "-f", b.pulledFile()) + "; " + shell.Join("rmdir", StateDir) + " 2>/dev/null || true"
	switch {
	case len(state.PulledImages) > 0:
		steps = append(steps, step("remove the images the session's apps pulled", shell.Join(append([]string{"docker", "rmi"}, state.PulledImages...)...)+" && { "+forget+"; }"))
	case state.recorded:
		steps = append(steps, step("forget the images the session's apps pulled, none is left", forget))
	}
	if b.Dev.Enabled() {
		for _, a := range state.Assets {
			steps = append(steps, step("remove assets folder "+a, shell.Join("rm", "-rf", AssetsDir+"/"+a)))
		}
	}
	if state.present {
		steps = append(steps, step("forget that the session works on the board", shell.Join("rm", "-f", b.sessionFile())+"; "+shell.Join("rmdir", StateDir)+" 2>/dev/null || true"))
	}
	return steps
}

// packagedAssets lists the assets folders the installed release ships: never a session's, whatever its tag.
const packagedAssets = "dpkg -L arduino-app-cli 2>/dev/null | grep -o '^" + AssetsDir + "/[^/]*' | sort -u | xargs -rn1 basename"

func step(description, command string) Step {
	return Step{Description: description, Command: command}
}

// inventory lists the artifacts a session may own; the assets and images lists are already scoped to the session tag.
func (b *Board) inventory(ctx context.Context, brick string) (Remaining, error) {
	commands := map[string]string{
		"apps":       shell.Join("ls", "-1", AppsDir),
		"containers": "docker ps -a --format '{{.Names}}|{{.State}}'",
		"networks":   "docker network ls --format '{{.Name}}'",
		"images":     "docker images --format '{{.Repository}}:{{.Tag}}'",
		"assets":     shell.Join("ls", "-1", AssetsDir),
		"pulled":     shell.Join("cat", b.pulledFile()),
		"present":    shell.Join("ls", b.sessionFile()),
		"packaged":   packagedAssets,
	}
	order := []string{"apps", "containers", "networks", "images", "assets", "pulled", "present", "packaged"}
	if brick != "" {
		commands["leftovers"] = shell.Join("find", ExamplesDir+"/bricks/arduino/"+brick, "-mindepth", "2", "-maxdepth", "2", "(", "-name", "data", "-o", "-name", ".cache", ")")
		order = append(order, "leftovers")
	}
	out, err := b.run(ctx, sectioned(commands, order))
	if err != nil {
		return Remaining{}, err
	}
	s := parseSections(out.Stdout)
	state := Remaining{
		Apps:             []string{},
		Containers:       []string{},
		running:          map[string]bool{},
		Networks:         userNetworks(lines(s["networks"])),
		DevImages:        []string{},
		PulledImages:     []string{},
		Assets:           []string{},
		ExampleLeftovers: lines(s["leftovers"]),
		recorded:         len(lines(s["pulled"])) > 0,
		present:          s["present"] != "",
	}
	// The app folders are the apps: the CLI names apps after them, and lists only those it can parse.
	state.Apps = append(state.Apps, lines(s["apps"])...)
	images := lines(s["images"])
	for _, ref := range images {
		if b.isDevImage(ref) {
			state.DevImages = append(state.DevImages, ref)
		}
	}
	for _, ref := range lines(s["pulled"]) {
		if slices.Contains(images, ref) && !slices.Contains(state.PulledImages, ref) {
			state.PulledImages = append(state.PulledImages, ref)
		}
	}
	packaged := lines(s["packaged"])
	for _, a := range lines(s["assets"]) {
		// A tag equal to the release's runner version names the folder the package ships: removing it breaks the release
		if b.Dev.Enabled() && a == b.Dev.Tag && !slices.Contains(packaged, a) {
			state.Assets = append(state.Assets, a)
		}
	}
	for _, l := range lines(s["containers"]) {
		name, st, _ := strings.Cut(l, "|")
		state.Containers = append(state.Containers, name)
		state.running[name] = st == "running"
	}
	if state.Networks == nil {
		state.Networks = []string{}
	}
	if state.ExampleLeftovers == nil {
		state.ExampleLeftovers = []string{}
	}
	return state, nil
}

// userNetworks drops the networks Docker creates itself.
func userNetworks(names []string) []string {
	var out []string
	for _, n := range names {
		if n != "bridge" && n != "host" && n != "none" {
			out = append(out, n)
		}
	}
	return out
}

// sessionPattern matches the containers and networks of the session's apps and, when given, of one brick's examples.
func (b *Board) sessionPattern(brick string) *regexp.Regexp {
	pattern := "^" + regexp.QuoteMeta(b.sessionPrefix())
	if brick != "" {
		pattern = "^(" + regexp.QuoteMeta(b.sessionPrefix()) + "|" + regexp.QuoteMeta(containerPrefix("examples:bricks/arduino/"+brick)) + "-)"
	}
	return regexp.MustCompile(pattern)
}

// keptRunning lists the brick's example containers still running, which another session left on purpose.
func (b *Board) keptRunning(brick string, state Remaining) []string {
	var kept []string
	for _, n := range matching(state.Containers, b.sessionPattern(brick)) {
		if state.running[n] && !strings.HasPrefix(n, b.sessionPrefix()) {
			kept = append(kept, n)
		}
	}
	return kept
}

func matching(names []string, re *regexp.Regexp) []string {
	var out []string
	for _, n := range names {
		if re.MatchString(n) {
			out = append(out, n)
		}
	}
	return out
}

func sorted(set map[string]bool) []string {
	return slices.Sorted(maps.Keys(set))
}
