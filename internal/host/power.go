// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Container states as the status reports them.
const (
	Running = "running"
	Stopped = "stopped"
	Missing = "missing"
)

// builderContainer is the container buildx runs the builder in.
const builderContainer = "buildx_buildkit_" + BuilderName + "0"

// ErrDown is returned by every operation that needs the registry or the builder of this machine while they are powered down.
var ErrDown = errors.New("arduino-test-buddy is down: run `arduino-test-buddy up` first")

// Status is whether the two containers run, where the data is, how much of it there is and how old each tag is.
type Status struct {
	Registry string `json:"registry"`
	// Builder is the state of the builder of this machine, which a push uses unless a board builds.
	Builder string `json:"builder"`
	// BuilderBoard is the board flagged as builder in the boards file: a push builds there and never starts the builder of this machine.
	BuilderBoard string `json:"builder_board,omitempty"`
	URL          string `json:"url"`
	Path         string `json:"path"`
	SizeMB       int64  `json:"size_mb"`
	Cache        string `json:"build_cache,omitempty"`
	// Trimmed is what up or down gave back by dropping build cache no push used for 3 days.
	Trimmed string `json:"cache_trimmed,omitempty"`
	// Dropped are the tags up or down deleted because no push touched them for 3 days.
	Dropped []string `json:"tags_dropped,omitempty"`
	// Skipped is why up or down cleaned nothing: the builder board, which holds the cache and the images of the tags, did not answer.
	Skipped string `json:"cleanup_skipped,omitempty"`
	Tags    []Tag  `json:"tags"`
}

// Tag is one tag of the registry, oldest push first, so a forgotten branch stands out.
type Tag struct {
	Name   string    `json:"name"`
	Pushed time.Time `json:"pushed"`
	Images []string  `json:"images"`
}

// refs lists the tag as repository:tag entries.
func (t Tag) refs() []string {
	refs := make([]string, len(t.Images))
	for i, repo := range t.Images {
		refs[i] = repo + ":" + t.Name
	}
	return refs
}

// Stale reports whether no push touched the tag for longer than the tool keeps it: the next up, down or push drops it.
func (t Tag) Stale(now time.Time) bool { return now.Sub(t.Pushed) > keep }

// Up reports whether a push can run: the registry runs, and so does the builder of this machine unless a board builds.
func (s *Status) Up() bool {
	return s.Registry == Running && (s.BuilderBoard != "" || s.Builder == Running)
}

// Up creates or starts the registry and, unless a board builds, the builder, then drops the cache and the tags no push used for 3 days. Neither restarts with Docker, so nothing runs until the next up. With a builder board the cache and the images of the tags are there: when it does not answer, up cleans nothing and says so.
func (h *Host) Up(ctx context.Context) (*Status, error) {
	board, err := h.builder()
	if err != nil {
		return nil, err
	}
	registry, builder := h.state(ctx)
	switch registry {
	case Missing:
		if err := os.MkdirAll(h.RegistryDir(), 0o755); err != nil {
			return nil, err
		}
		args := []string{"run", "-d", "--name", RegistryName}
		// Running as the user keeps every file in the folder deletable without root; Windows has no user id, and Docker maps the folder to the user there.
		if uid := os.Getuid(); uid >= 0 {
			args = append(args, "--user", strconv.Itoa(uid)+":"+strconv.Itoa(os.Getgid()))
		}
		args = append(args, "-p", "127.0.0.1:"+RegistryPort+":5000", "-v", h.RegistryDir()+":/var/lib/registry",
			"-e", "REGISTRY_STORAGE_DELETE_ENABLED=true", RegistryImage)
		if err := h.do(ctx, "start the registry", "docker", args...); err != nil {
			return nil, err
		}
	case Stopped:
		if err := h.do(ctx, "start the registry", "docker", "start", RegistryName); err != nil {
			return nil, err
		}
	}
	owned := []string{RegistryName}
	if board == "" {
		switch builder {
		case Missing:
			// Host networking lets the builder push to the registry on localhost.
			if err := h.do(ctx, "create the builder", "docker", "buildx", "create", "--name", BuilderName,
				"--driver", "docker-container", "--driver-opt", "network=host", "--bootstrap"); err != nil {
				return nil, err
			}
		case Stopped:
			if err := h.do(ctx, "start the builder", "docker", "buildx", "inspect", "--bootstrap", BuilderName); err != nil {
				return nil, err
			}
		}
		owned = append(owned, builderContainer)
	}
	// Containers made before up/down existed restarted with Docker; this keeps every start explicit.
	if err := h.do(ctx, "disable automatic restarts", "docker", append([]string{"update", "--restart=no"}, owned...)...); err != nil {
		return nil, err
	}
	if err := h.waitReady(ctx); err != nil {
		return nil, err
	}
	steps, dropped, away := h.pruneUnused(ctx, board)
	st, err := h.Status(ctx)
	if err == nil {
		st.Trimmed, st.Dropped, st.Skipped = field(steps[0].Output, "Total:"), dropped, reason(away)
	}
	return st, err
}

// Down waits for running pushes, runs and prunes to end, drops the cache and the tags no push used for 3 days, then stops both containers; the rest of their data stays for the next up; with the builder board away it cleans nothing and says so.
func (h *Host) Down(ctx context.Context) (*Status, error) {
	board, err := h.builder()
	if err != nil {
		return nil, err
	}
	exclusive, err := h.lock(true, true)
	if err != nil {
		return nil, err
	}
	defer exclusive.release()
	registry, builder := h.state(ctx)
	// The end of a working session is a cleanup point too, so a cache or a tag nobody pushes to again doesn't stay forever.
	away := h.reach(ctx, board)
	trimmed := ""
	// The builder of this machine is trimmed only while it runs: buildx would boot a stopped one.
	if away == nil && (board != "" || builder == Running) {
		trimmed = field(h.trimCache(ctx, board).Output, "Total:")
	}
	var dropped []string
	if registry == Running {
		if away == nil {
			dropped, _ = h.dropStaleTags(ctx, board)
		}
		if err := h.do(ctx, "stop the registry", "docker", "stop", RegistryName); err != nil {
			return nil, err
		}
	}
	if builder == Running {
		if err := h.do(ctx, "stop the builder", "docker", "buildx", "stop", BuilderName); err != nil {
			return nil, err
		}
	}
	st, err := h.Status(ctx)
	if err == nil {
		st.Trimmed, st.Dropped, st.Skipped = trimmed, dropped, reason(away)
	}
	return st, err
}

// Status reads the state without starting anything; the tags come from the registry folder, so they show while the tool is down too.
func (h *Host) Status(ctx context.Context) (*Status, error) {
	st := &Status{URL: h.url, Path: h.RegistryDir(), SizeMB: dirSizeMB(h.RegistryDir()), Tags: h.tags()}
	var err error
	if st.BuilderBoard, err = h.builder(); err != nil {
		return nil, err
	}
	st.Registry, st.Builder = h.state(ctx)
	if st.Builder == Running {
		out, _ := h.cmd.Run(ctx, "", nil, "docker", "buildx", "du", "--builder", BuilderName)
		st.Cache = field(out, "Total:")
	}
	return st, nil
}

// Use holds the registry for a board run, so a down waits for it, and serves it for pulls only on a fresh loopback port, the end of the tunnel the board pulls through; it fails at once when the tool is down.
func (h *Host) Use(ctx context.Context) (port string, release func(), err error) {
	shared, err := h.lock(false, true)
	if err != nil {
		return "", nil, err
	}
	if registry, _ := h.state(ctx); registry != Running {
		shared.release()
		return "", nil, ErrDown
	}
	pulls, err := h.serve(pullMethods)
	if err != nil {
		shared.release()
		return "", nil, err
	}
	return pulls.Port(), func() { pulls.Close(); shared.release() }, nil
}

// tagLink is the file the registry rewrites on every push of a tag: <repo>/_manifests/tags/<tag>/current/link.
const tagLink = "current/link"

// repositories is where the registry keeps one folder per repository.
func (h *Host) repositories() string {
	return filepath.Join(h.RegistryDir(), "docker", "registry", "v2", "repositories")
}

// tagFile is the file the registry keeps for one repository's tag.
func (h *Host) tagFile(repo, tag string) string {
	return filepath.Join(h.repositories(), repo, "_manifests", "tags", tag, tagLink)
}

// tags reads every tag with the time of its last push from the registry folder; a deleted tag has no folder left.
func (h *Host) tags() []Tag {
	root := h.repositories()
	byName := map[string]*Tag{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		// The registry's layout is read with forward slashes on every platform.
		rel, relErr := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if relErr != nil || !strings.HasSuffix(rel, "/"+tagLink) {
			return nil
		}
		repo, name, ok := strings.Cut(strings.TrimSuffix(rel, "/"+tagLink), "/_manifests/tags/")
		info, statErr := d.Info()
		if !ok || statErr != nil {
			return nil
		}
		t := byName[name]
		if t == nil {
			t = &Tag{Name: name}
			byName[name] = t
		}
		t.Images = append(t.Images, repo)
		if info.ModTime().After(t.Pushed) {
			t.Pushed = info.ModTime()
		}
		return nil
	})
	tags := []Tag{}
	for _, t := range byName {
		slices.Sort(t.Images)
		tags = append(tags, *t)
	}
	slices.SortFunc(tags, func(a, b Tag) int { return a.Pushed.Compare(b.Pushed) })
	return tags
}

// requireUp fails with ErrDown unless the registry runs, and the builder of this machine too when no board builds.
func (h *Host) requireUp(ctx context.Context, board string) error {
	if registry, builder := h.state(ctx); registry != Running || (board == "" && builder != Running) {
		return ErrDown
	}
	return nil
}

// state reads both containers without starting either; a status query never boots the builder.
func (h *Host) state(ctx context.Context) (registry, builder string) {
	out, _ := h.cmd.Run(ctx, "", nil, "docker", "ps", "-a", "--filter", "name=^"+RegistryName+"$", "--format", "{{.State}}")
	registry = containerState(strings.TrimSpace(out))
	out, code := h.cmd.Run(ctx, "", nil, "docker", "buildx", "inspect", BuilderName)
	builder = Missing
	if code == 0 {
		builder = containerState(field(out, "Status:"))
	}
	return registry, builder
}

func containerState(s string) string {
	switch s {
	case "":
		return Missing
	case Running:
		return Running
	default:
		return Stopped
	}
}

// reason is the text of err, empty without one.
func reason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// field returns the value after the last line starting with key.
func field(out, key string) string {
	value := ""
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, key) {
			value = strings.TrimSpace(strings.TrimPrefix(l, key))
		}
	}
	return value
}

// do runs one command and turns a failure into an error carrying its output.
func (h *Host) do(ctx context.Context, what, name string, args ...string) error {
	out, code := h.cmd.Run(ctx, "", nil, name, args...)
	if code != 0 {
		return fmt.Errorf("could not %s: %s", what, strings.TrimSpace(out))
	}
	return nil
}
