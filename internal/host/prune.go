// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// PruneRequest names what to give back: one tag's images, the whole build cache, or everything the tool created.
type PruneRequest struct {
	Tag   string `json:"tag,omitempty" jsonschema:"delete this tag from the registry and from the Docker of the boards flagged as builder, and free the layers no other tag uses"`
	Cache bool   `json:"cache,omitempty" jsonschema:"empty the build cache of this machine and of the boards flagged as builder; the next push builds from scratch"`
	All   bool   `json:"all,omitempty" jsonschema:"remove the registry container, its folder and the builder with its cache, and on the boards flagged as builder the images of every tag and the build cache"`
}

// PruneResult lists each step and how much the registry folder shrank.
type PruneResult struct {
	Steps   []Step `json:"steps"`
	FreedMB int64  `json:"freed_mb"`
	Path    string `json:"path"`
	SizeMB  int64  `json:"size_mb"`
}

// Prune waits for running pushes and runs to end, then removes what was asked; it touches only the tool's registry, folder and builder, and on the boards flagged as builder their build cache and the images of the pruned tags. A tag or the cache needs the tool up, all does not.
func (h *Host) Prune(ctx context.Context, req PruneRequest) (*PruneResult, error) {
	if req.Tag == "" && !req.Cache && !req.All {
		return nil, fmt.Errorf("nothing to prune: give a tag, the cache or all")
	}
	flagged, err := h.builders()
	if err != nil {
		return nil, err
	}
	exclusive, err := h.lock(true, true)
	if err != nil {
		return nil, err
	}
	// Whatever is pruned also leaves the flagged boards, so nothing goes while one is away.
	if _, away := h.reach(ctx, flagged); away != nil {
		exclusive.release()
		return nil, away
	}

	res := &PruneResult{Steps: []Step{}, Path: h.RegistryDir()}
	before := dirSizeMB(h.RegistryDir())
	if req.All {
		res.Steps = append(res.Steps, h.removeAll(ctx, flagged)...)
		exclusive.release()
		// The lock file lives in the folder, so the folder goes last, once the lock is released.
		folder := Step{Name: "remove " + h.Dir}
		if err := os.RemoveAll(h.Dir); err != nil {
			folder.Output, folder.ExitCode = err.Error(), 1
		}
		res.Steps = append(res.Steps, folder)
		res.FreedMB = before
		return res, nil
	}
	defer exclusive.release()
	registry, builder := h.state(ctx)
	caches := places(builder == Running, flagged)
	// A stopped builder would boot to give its cache back: up comes first.
	if registry != Running || (req.Cache && len(caches) == 0) {
		return nil, ErrDown
	}
	if req.Tag != "" {
		refs, err := h.Images(ctx, req.Tag)
		if err != nil {
			return nil, err
		}
		steps, err := h.dropTags(ctx, flagged, refs)
		if err != nil {
			return nil, err
		}
		res.Steps = append(res.Steps, steps...)
	}
	if req.Cache {
		for _, place := range caches {
			res.Steps = append(res.Steps, h.emptyCache(ctx, place))
		}
	}
	res.SizeMB = dirSizeMB(h.RegistryDir())
	res.FreedMB = before - res.SizeMB
	return res, nil
}

// errBoardAway is why a cleanup keeps the tags: a builder board, which may hold their images, did not answer.
var errBoardAway = errors.New("a builder board cannot be reached, so it keeps its build cache and its images, and the registry its tags")

// boardReach bounds the wait for a builder board that may be off.
const boardReach = 30 * time.Second

// reach splits the flagged boards into those whose Docker answers within boardReach and the others, which it reports as errBoardAway with the reason of each.
func (h *Host) reach(ctx context.Context, flagged []string) (on []string, away error) {
	var whys []string
	for _, board := range flagged {
		bounded, cancel := context.WithTimeout(ctx, boardReach)
		step, _ := h.step(bounded, "reach "+board, "", boardEngine(board), "docker", "version", "--format", "{{.Server.Version}}")
		cancel()
		if step.OK() {
			on = append(on, board)
			continue
		}
		why := tail(step.Output, 1)
		if why == "" {
			why = fmt.Sprintf("no answer within %s", boardReach)
		}
		whys = append(whys, board+": "+why)
	}
	if len(whys) > 0 {
		away = fmt.Errorf("%w: %s", errBoardAway, strings.Join(whys, "; "))
	}
	return on, away
}

// dropTags deletes each repository:tag, from the flagged boards first, then from the registry, so a tag gives its disk back by the same rules wherever it was built. The caller reached the boards.
func (h *Host) dropTags(ctx context.Context, flagged []string, refs []string) ([]Step, error) {
	var steps []Step
	for _, board := range flagged {
		steps = append(steps, h.dropOnBoard(ctx, board, refs)...)
	}
	deleted, err := h.deleteTags(ctx, refs)
	return append(steps, deleted...), err
}

// dropOnBoard removes each repository:tag from the Docker of a builder board, under every tunnel port a push or a run named it after. Docker refuses an image a container still uses: that one stays until cleanup removes it with its app.
func (h *Host) dropOnBoard(ctx context.Context, board string, refs []string) []Step {
	if len(refs) == 0 {
		return nil
	}
	list, held := h.boardImages(ctx, board)
	if !list.OK() {
		return []Step{list}
	}
	var images []string
	for _, image := range held {
		if m := tunnelRefRE.FindStringSubmatch(image); m != nil && slices.Contains(refs, m[2]+":"+m[3]) {
			images = append(images, image)
		}
	}
	if len(images) == 0 {
		return nil
	}
	step, _ := h.step(ctx, "remove the images of the dropped tags on "+board, "", boardEngine(board), "docker", append([]string{"image", "rm"}, images...)...)
	return []Step{step}
}

// deleteTags deletes each repository:tag, then collects the layers nothing references any more.
func (h *Host) deleteTags(ctx context.Context, refs []string) ([]Step, error) {
	var steps []Step
	for _, ref := range refs {
		step := Step{Name: "delete " + ref}
		if err := h.deleteTag(ctx, ref); err != nil {
			step.Output, step.ExitCode = err.Error(), 1
		}
		steps = append(steps, step)
	}
	gc, _ := h.step(ctx, "collect unreferenced layers", "", nil, "docker", "exec", RegistryName,
		"registry", "garbage-collect", "--delete-untagged", "/etc/distribution/config.yml")
	// The registry caches blob descriptors in memory and would keep claiming the deleted layers exist, so later pushes would skip them.
	restart, _ := h.step(ctx, "restart registry to drop its cache", "", nil, "docker", "restart", RegistryName)
	steps = append(steps, gc, restart)
	return steps, h.waitReady(ctx)
}

// emptyCache drops the whole build cache, on a board when one is given, else on this machine.
func (h *Host) emptyCache(ctx context.Context, board string) Step {
	if board != "" {
		step, _ := h.step(ctx, "empty build cache on "+board, "", boardEngine(board), "docker", "builder", "prune", "--force", "--all")
		return step
	}
	step, _ := h.step(ctx, "empty build cache", "", nil, "docker", "buildx", "prune", "--builder", BuilderName, "--force", "--all")
	return step
}

// removeAll removes from the flagged boards the images of every tag and their cache, then the registry container and the builder; Prune removes the folder after releasing its lock. The caller reached the boards.
func (h *Host) removeAll(ctx context.Context, flagged []string) []Step {
	var refs []string
	var out []Step
	for _, t := range h.tags() {
		refs = append(refs, t.refs()...)
	}
	for _, board := range flagged {
		out = append(append(out, h.dropOnBoard(ctx, board, refs)...), h.emptyCache(ctx, board))
	}
	container, _ := h.step(ctx, "remove registry container", "", nil, "docker", "rm", "-f", RegistryName)
	out = append(out, container)
	if _, code := h.cmd.Run(ctx, "", nil, "docker", "buildx", "inspect", BuilderName); code == 0 {
		builder, _ := h.step(ctx, "remove builder and its cache", "", nil, "docker", "buildx", "rm", BuilderName)
		out = append(out, builder)
	}
	return out
}
