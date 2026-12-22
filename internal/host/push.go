// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PushRequest builds the images of a checkout, on this machine or on the builder board, and pushes them to the registry on the developer machine.
type PushRequest struct {
	Source    string   `json:"source,omitempty" jsonschema:"app-bricks-py checkout to build from; default the current directory when it is one, else the source set in ~/.config/arduino-test-buddy/config.yaml; whether it is a worktree is the caller's choice"`
	Tag       string   `json:"tag,omitempty" jsonschema:"image tag; default the branch name, or bt-<worktree folder> on a detached HEAD"`
	Targets   []string `json:"targets,omitempty" jsonschema:"names of the bake targets to build and push; default every container"`
	SkipWheel bool     `json:"skip_wheel,omitempty" jsonschema:"reuse dist/ instead of rebuilding the wheel"`
	Builder   string   `json:"builder,omitempty" jsonschema:"where this push builds: local for this machine, or the SSH alias of a board; default the first board flagged builder: true in boards.yaml, else this machine. A board that is not flagged is borrowed: it builds from scratch and the push leaves nothing on it"`
}

// PushResult is what the registry holds under the tag after the push, from which commit, and how long each step took.
type PushResult struct {
	Tag string `json:"tag"`
	// Source is the checkout that was built: the one asked for, the current folder or the one of the config file.
	Source   string `json:"source"`
	Revision string `json:"revision"`
	// BuiltOn is the board that built the images, which holds them in its Docker already when it is flagged as builder; empty when this machine built them.
	BuiltOn string `json:"built_on,omitempty"`
	// WaitedS is how long the push queued for its turn on the builder board.
	WaitedS float64 `json:"waited_for_board_seconds,omitempty"`
	// Images lists every repository carrying the tag, including those an earlier push of the tag left.
	Images []string `json:"images"`
	Steps  []Step   `json:"steps"`
	Error  string   `json:"error,omitempty"`
}

// keep is how long build cache entries and registry tags survive without any push using them: branches tested in parallel keep theirs, abandoned ones age out.
const keep = 72 * time.Hour

var slugRE = regexp.MustCompile(`[^a-z0-9._-]+`)

// targetRE is the name of a bake target: anything else would reach bake as an option or as a remote build definition.
var targetRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

// Push builds with the repository's own tasks, on the tool's builder or on a board, and the images reach the registry; it then drops the cache and the tags no push used for 3 days. It needs the tool up.
func (h *Host) Push(ctx context.Context, req PushRequest) (*PushResult, error) {
	for _, t := range req.Targets {
		if !targetRE.MatchString(t) {
			return nil, fmt.Errorf("%q is not a bake target: want a name made of letters, digits, _ and -", t)
		}
	}
	source, err := h.source(req.Source)
	if err != nil {
		return nil, err
	}
	revision, err := gitRevision(ctx, source)
	if err != nil {
		return nil, err
	}
	if req.Tag == "" {
		if req.Tag, err = defaultTag(ctx, source); err != nil {
			return nil, err
		}
	}
	flagged, err := h.builders()
	if err != nil {
		return nil, err
	}
	board, borrowed, err := pick(req.Builder, flagged)
	if err != nil {
		return nil, err
	}
	res := &PushResult{Tag: req.Tag, Source: source, Revision: revision, BuiltOn: board, Images: []string{}, Steps: []Step{}}
	ok, err := h.pushHoldingTheCache(ctx, board, borrowed, source, revision, req, res)
	if err != nil {
		return nil, err
	}
	if !ok {
		return res, nil
	}
	if len(res.Images) == 0 {
		res.Error = "the build pushed nothing tagged " + req.Tag
		return res, nil
	}
	res.Steps = append(res.Steps, h.pruneUnused(ctx, flagged).steps...)
	return res, nil
}

// pushHoldingTheCache builds and pushes while it shares the cache with other pushes, so no prune runs under it, and lists what the registry then holds under the tag.
func (h *Host) pushHoldingTheCache(ctx context.Context, board string, borrowed bool, source, revision string, req PushRequest, res *PushResult) (bool, error) {
	shared, err := h.lock(false, true)
	if err != nil {
		return false, err
	}
	defer shared.release()
	registry, builder := h.state(ctx)
	if registry != Running {
		return false, ErrDown
	}
	// Up leaves the builder of this machine alone when a board builds by default: a push that builds here starts it.
	if board == "" && builder != Running {
		if err := h.startBuilder(ctx, builder); err != nil {
			return false, err
		}
	}
	if !h.build(ctx, board, borrowed, source, revision, req, res) {
		return false, nil
	}
	// The tag is dated before the lock goes, so no prune ever finds a tag just pushed stale.
	if res.Images, err = h.Images(ctx, req.Tag); err != nil {
		return false, err
	}
	h.markPushed(res.Images)
	return true, nil
}

func (h *Host) build(ctx context.Context, board string, borrowed bool, source, revision string, req PushRequest, res *PushResult) bool {
	if !req.SkipWheel {
		step, _ := h.step(ctx, "wheel", source, []string{"BRICKS_RELEASE_VERSION=" + req.Tag}, "task", "build:bricks")
		res.Steps = append(res.Steps, step)
		if !step.OK() {
			res.Error = "wheel build failed"
			return false
		}
	}
	if board != "" {
		return h.buildOnBoard(ctx, board, borrowed, source, revision, req, res)
	}
	env := []string{"BUILDX_BUILDER=" + BuilderName, "REGISTRY=" + RegistryPrefix, "IMAGE_TAG=" + req.Tag, "BASE_IMAGE_VERSION=" + req.Tag, "GITHUB_SHA=" + revision}
	args := append([]string{"build:containers", "PUSH=1", "--"}, req.Targets...)
	step, _ := h.step(ctx, "build and push", source, env, "task", args...)
	res.Steps = append(res.Steps, step)
	if !step.OK() {
		res.Error = "build failed"
		return false
	}
	return true
}

// tunnelRefRE splits an image a board holds under the board's end of a tunnel into that port, the repository and the tag.
var tunnelRefRE = regexp.MustCompile(`^localhost:([0-9]+)/(.+):([^:/]+)$`)

// boardImages lists the images the Docker of a board holds, as repository:tag.
func (h *Host) boardImages(ctx context.Context, board string) (Step, []string) {
	step, out := h.step(ctx, "list the images on "+board, "", boardEngine(board), "docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
	return step, strings.Fields(out)
}

// buildOnBoard builds on the Docker engine of a board during the session's turn on it, then pushes from that engine through a tunnel whose end on this machine accepts pushes. On a flagged board the images stay in its Docker, so a run there finds every layer and transfers none; a borrowed board gives everything back.
func (h *Host) buildOnBoard(ctx context.Context, board string, borrowed bool, source, revision string, req PushRequest, res *PushResult) bool {
	fail := func(reason string) bool {
		res.Error = reason
		return false
	}
	if h.Turn == nil {
		return fail("no way to take a turn on the builder board " + board)
	}
	pushes, err := h.serve(pushMethods)
	if err != nil {
		return fail(err.Error())
	}
	defer pushes.Close()
	port, waited, release, err := h.Turn(ctx, board, pushes.Port())
	if err != nil {
		return fail(err.Error())
	}
	defer release()
	res.WaitedS = waited

	engine := boardEngine(board)
	tunnel := strconv.Itoa(port)
	if borrowed {
		// No later cleanup knows a borrowed board, so the push leaves nothing on it, failed or interrupted too.
		defer func() { res.Steps = append(res.Steps, h.giveBack(context.WithoutCancel(ctx), board, tunnel)...) }()
	}
	env := append(slices.Clone(engine), "REGISTRY=localhost:"+tunnel+"/", "IMAGE_TAG="+req.Tag, "BASE_IMAGE_VERSION="+req.Tag, "GITHUB_SHA="+revision)
	// Without an output the engine's builder leaves the images in the board's Docker.
	step, _ := h.step(ctx, "build on "+board, source, env, "task", append([]string{"build:containers", "--"}, req.Targets...)...)
	res.Steps = append(res.Steps, step)
	if !step.OK() {
		return fail("build failed")
	}
	list, images := h.boardImages(ctx, board)
	if !list.OK() {
		res.Steps = append(res.Steps, list)
		return fail("listing the built images failed")
	}
	// The port is fresh for this turn, so the images under it are the ones this build made; the same repository under another port is an older copy of the tag.
	var built, repos, older []string
	for _, ref := range images {
		if m := tunnelRefRE.FindStringSubmatch(ref); m != nil && m[3] == req.Tag && m[1] == tunnel {
			built, repos = append(built, ref), append(repos, m[2])
		}
	}
	for _, ref := range images {
		if m := tunnelRefRE.FindStringSubmatch(ref); m != nil && m[3] == req.Tag && m[1] != tunnel && slices.Contains(repos, m[2]) {
			older = append(older, ref)
		}
	}
	if len(built) == 0 {
		return fail("the build left no image tagged " + req.Tag + " on " + board)
	}
	for i, ref := range built {
		step, _ := h.step(ctx, "push "+repos[i]+":"+req.Tag, "", engine, "docker", "push", ref)
		res.Steps = append(res.Steps, step)
		if !step.OK() {
			return fail("push failed")
		}
	}
	if len(older) > 0 {
		// Docker refuses a copy a container still uses, so the step can fail with the push done: that copy stays until cleanup removes it with its app.
		step, _ := h.step(ctx, "drop the older copies of the tag on "+board, "", engine, "docker", append([]string{"image", "rm"}, older...)...)
		res.Steps = append(res.Steps, step)
	}
	return true
}

// giveBack removes from a borrowed board what the push left on it: the images it built, named after the tunnel of its turn, and the whole build cache.
func (h *Host) giveBack(ctx context.Context, board, tunnel string) []Step {
	var steps []Step
	var built []string
	_, images := h.boardImages(ctx, board)
	for _, ref := range images {
		if m := tunnelRefRE.FindStringSubmatch(ref); m != nil && m[1] == tunnel {
			built = append(built, ref)
		}
	}
	if len(built) > 0 {
		step, _ := h.step(ctx, "remove the images built on "+board+", a borrowed board", "", boardEngine(board), "docker", append([]string{"image", "rm"}, built...)...)
		steps = append(steps, step)
	}
	return append(steps, h.emptyCache(ctx, board))
}

// markPushed dates each image's tag file to now: the registry rewrites it only when the content changes, and status reads it as the last push.
func (h *Host) markPushed(images []string) {
	now := time.Now()
	for _, ref := range images {
		repo, tag, _ := strings.Cut(ref, ":")
		_ = os.Chtimes(h.tagFile(repo, tag), now, now)
	}
}

// swept is what a cleanup point gave back.
type swept struct {
	steps []Step
	// trimmed is how much build cache went, with the board it was on.
	trimmed string
	dropped []string
	// skipped is why the stale tags stayed: a builder board did not answer.
	skipped string
}

// pruneUnused is the cleanup point of up and of every push. A push, a prune or a board run that holds the cache leaves the cleanup to the next up, down or push.
func (h *Host) pruneUnused(ctx context.Context, flagged []string) swept {
	exclusive, err := h.lock(true, false)
	if errors.Is(err, errBusy) {
		return swept{steps: []Step{{Name: "prune unused build cache and tags: skipped, a push or a board run is in progress"}}}
	}
	if err != nil {
		return swept{steps: []Step{{Name: "prune unused build cache and tags", Output: err.Error(), ExitCode: -1}}}
	}
	defer exclusive.release()
	return h.sweep(ctx, flagged)
}

// sweep drops the build cache no build used within keep, on this machine and on every flagged board that answers, then the tags no push touched within keep. The images of a tag may be on any flagged board, so the tags stay while one of them is away. The caller holds the lock.
func (h *Host) sweep(ctx context.Context, flagged []string) swept {
	registry, builder := h.state(ctx)
	on, away := h.reach(ctx, flagged)
	var s swept
	var totals []string
	for _, place := range places(builder == Running, on) {
		step := h.trimCache(ctx, place)
		s.steps = append(s.steps, step)
		if total := field(step.Output, "Total:"); total != "" && total != "0B" {
			if place != "" {
				total += " on " + place
			}
			totals = append(totals, total)
		}
	}
	s.trimmed = strings.Join(totals, ", ")
	switch {
	case away != nil:
		s.skipped = away.Error()
		s.steps = append(s.steps, Step{Name: "drop the stale tags: skipped, " + s.skipped})
	case registry == Running:
		var steps []Step
		s.dropped, steps = h.dropStaleTags(ctx, flagged)
		s.steps = append(s.steps, steps...)
	}
	return s
}

// places lists where the tool has build cache to maintain: this machine while its builder runs, which an empty board names, since buildx would boot a stopped builder, then the boards.
func places(local bool, boards []string) []string {
	if local {
		return append([]string{""}, boards...)
	}
	return boards
}

// trimCache drops the build cache no build used within keep, on a board when one is given, else on this machine.
func (h *Host) trimCache(ctx context.Context, board string) Step {
	until := fmt.Sprintf("until=%dh", int(keep.Hours()))
	if board != "" {
		step, _ := h.step(ctx, "prune unused build cache on "+board, "", boardEngine(board), "docker", "builder", "prune", "--force", "--filter", until)
		return step
	}
	step, _ := h.step(ctx, "prune unused build cache", "", nil, "docker", "buildx", "prune", "--builder", BuilderName, "--force", "--filter", until)
	return step
}

// dropStaleTags deletes the tags no push touched within keep, from the flagged boards too, and frees the layers only they used; a board run does not date a tag. The caller holds the lock and reached the boards, and the registry runs.
func (h *Host) dropStaleTags(ctx context.Context, flagged []string) ([]string, []Step) {
	now := time.Now()
	var tags, refs []string
	for _, t := range h.tags() {
		if !t.Stale(now) {
			continue
		}
		tags, refs = append(tags, t.Name), append(refs, t.refs()...)
	}
	if len(refs) == 0 {
		return nil, nil
	}
	steps, err := h.dropTags(ctx, flagged, refs)
	if err != nil {
		steps = append(steps, Step{Name: "wait for the registry", Output: err.Error(), ExitCode: 1})
	}
	return tags, steps
}

func gitRevision(ctx context.Context, dir string) (string, error) {
	head, err := gitOutput(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if _, err := gitOutput(ctx, dir, "diff", "--quiet", "HEAD", "--", ".", ":!dist"); err != nil {
		head += "-dirty"
	}
	return head, nil
}

// defaultTag is the branch name made safe for an image tag; a detached HEAD uses the worktree folder, so parallel worktrees never share a tag.
func defaultTag(ctx context.Context, dir string) (string, error) {
	branch, err := gitOutput(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	if branch != "HEAD" {
		return Slug(branch), nil
	}
	top, err := gitOutput(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return "bt-" + Slug(filepath.Base(top)), nil
}

// Slug lowercases a name and replaces what an image tag cannot hold.
func Slug(name string) string {
	return strings.Trim(slugRE.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, code := Exec{}.Run(ctx, dir, nil, "git", args...)
	if code != 0 {
		return "", fmt.Errorf("git %s in %s: %s", strings.Join(args, " "), dir, strings.TrimSpace(out))
	}
	return strings.TrimSpace(out), nil
}
