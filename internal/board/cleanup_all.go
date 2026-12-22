// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"context"
	"slices"
	"strings"

	"github.com/robgee86/arduino-test-buddy/internal/shell"
)

// CleanupAllReport is the plan of an emergency cleanup, or what it did and how much disk it gave back.
type CleanupAllReport struct {
	Steps []Step `json:"steps"`
	// DiskFreeMB is the free space on the board: before the cleanup in a plan, after it otherwise.
	DiskFreeMB int64 `json:"disk_free_mb"`
	FreedMB    int64 `json:"freed_mb"`
	// Left is what the cleanup never touches, for a person to decide.
	Left []string `json:"left"`
}

// cleanupAllLeft is what an emergency cleanup leaves: what is not the tool's to judge, and what needs root.
var cleanupAllLeft = []string{
	"apps in " + AppsDir + " not named " + testPrefix + "*, and the files of the home folder: never removed",
	"data that runs wrote inside the shipped example folders",
	"the system journal, which needs root: sudo journalctl --vacuum-size=200M",
	"the package cache, which needs root: sudo apt-get clean",
}

// CleanupAll is the emergency cleanup of a board used only for tests: it waits for a turn, then removes everything that can be built or downloaded again, whatever session it belongs to: the test apps, every container, image, network and volume, the build cache, the assets of the sessions and the models. With plan it only lists the steps. It is for a person to start: no MCP tool reaches it.
func (b *Board) CleanupAll(ctx context.Context, plan bool) (*CleanupAllReport, error) {
	report := &CleanupAllReport{Steps: []Step{}, Left: cleanupAllLeft}
	_, err := b.withTurn(ctx, false, func(Dev) error {
		steps, free, err := b.cleanupAllSteps(ctx)
		if err != nil {
			return err
		}
		report.Steps, report.DiskFreeMB = steps, free
		if plan {
			return nil
		}
		if report.Steps, err = b.execute(ctx, steps); err != nil {
			return err
		}
		out, err := b.run(ctx, diskFree)
		if err != nil {
			return err
		}
		report.DiskFreeMB = diskFreeMB(out.Stdout)
		report.FreedMB = report.DiskFreeMB - free
		return nil
	})
	return report, err
}

// diskFree prints the free space of the root filesystem as the last df line.
const diskFree = "df -k / | tail -1"

// cleanupAllSteps plans the emergency cleanup from what the board holds, and reads its free space.
func (b *Board) cleanupAllSteps(ctx context.Context) ([]Step, int64, error) {
	order := []string{"disk", "apps", "assets", "packaged", "docker", "models"}
	out, err := b.run(ctx, sectioned(map[string]string{
		"disk":     diskFree,
		"apps":     shell.Join("ls", "-1", AppsDir),
		"assets":   shell.Join("ls", "-1", AssetsDir),
		"packaged": packagedAssets,
		"docker":   "docker system df --format '{{.Type}}|{{.Size}}'",
		"models":   shell.Join("du", "-sh", ModelsDir),
	}, order))
	if err != nil {
		return nil, 0, err
	}
	s := parseSections(out.Stdout)
	size := map[string]string{}
	for _, l := range lines(s["docker"]) {
		kind, held, _ := strings.Cut(l, "|")
		size[kind] = held
	}
	var steps []Step
	for _, a := range lines(s["apps"]) {
		if strings.HasPrefix(a, testPrefix) {
			steps = append(steps, destroySteps(a)...)
		}
	}
	steps = append(steps,
		step("remove every container with its volumes", "docker ps -aq | xargs -r docker rm -f -v"),
		step("remove every image and network"+held(size["Images"]), "docker system prune --all --force"),
		step("remove every volume"+held(size["Local Volumes"]), "docker volume prune --all --force"),
		step("empty the build cache"+held(size["Build Cache"]), "docker builder prune --all --force"))
	// Without the list of what the release ships, no assets folder is safe to remove.
	if packaged := lines(s["packaged"]); len(packaged) > 0 {
		for _, a := range lines(s["assets"]) {
			if !slices.Contains(packaged, a) {
				steps = append(steps, step("remove assets folder "+a, shell.Join("rm", "-rf", AssetsDir+"/"+a)))
			}
		}
	}
	models, _, _ := strings.Cut(s["models"], "\t")
	steps = append(steps,
		step("forget the images the sessions' apps pulled", shell.Join("rm", "-rf", StateDir)),
		// The folder of each kind of model stays: the downloads recreate what is inside.
		step("remove the downloaded models"+held(strings.TrimSpace(models)), shell.Join("find", ModelsDir, "-mindepth", "2", "-delete")))
	return steps, diskFreeMB(s["disk"]), nil
}

// held is how much disk a step's target holds, for the person reading the plan.
func held(size string) string {
	if size == "" {
		return ""
	}
	return " (" + size + ")"
}
