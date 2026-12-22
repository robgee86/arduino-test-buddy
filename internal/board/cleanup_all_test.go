// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// crowded is a board with 2000 MB free that holds two sessions' apps, an app of the developer, the assets of the release and of a session, images, build cache and models.
const crowded = "@@disk\n/dev/root 57000000 40000000 2048000 96% /\n@@apps\nbt-a-one\ntest-app\nbt-b-two\n@@assets\n0.13.2\nbt-a\n" +
	"@@packaged\n0.13.2\n@@docker\nImages|11.51GB\nContainers|69kB\nLocal Volumes|0B\nBuild Cache|8.129GB\n@@models\n7.9G\t/var/lib/arduino-app-cli/models\n"

// commands lists the command of every step.
func commands(steps []Step) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = s.Command
	}
	return out
}

func TestTheEmergencyCleanupPlansEverythingThatCanBeBuiltOrDownloadedAgain(t *testing.T) {
	f := (&fakeRunner{}).on(`@@disk`, crowded)
	report, err := New("x", f, Dev{}).CleanupAll(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"flock -w 900 /tmp/arduino-test-buddy.lock arduino-app-cli app destroy /home/arduino/ArduinoApps/bt-a-one",
		"rm -rf /home/arduino/ArduinoApps/bt-a-one",
		"flock -w 900 /tmp/arduino-test-buddy.lock arduino-app-cli app destroy /home/arduino/ArduinoApps/bt-b-two",
		"rm -rf /home/arduino/ArduinoApps/bt-b-two",
		"docker ps -aq | xargs -r docker rm -f -v",
		"docker system prune --all --force",
		"docker volume prune --all --force",
		"docker builder prune --all --force",
		"rm -rf /var/lib/arduino-app-cli/assets/bt-a",
		"rm -rf /home/arduino/.cache/arduino-test-buddy",
		"find /var/lib/arduino-app-cli/models -mindepth 2 -delete",
	}
	if got := commands(report.Steps); !slices.Equal(got, want) {
		t.Errorf("every session's apps, all of Docker, the sessions' assets and the models go; the developer's app and the release's assets stay:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	sizes := func(s Step) bool {
		return slices.Contains([]string{"remove every image and network (11.51GB)", "empty the build cache (8.129GB)", "remove the downloaded models (7.9G)"}, s.Description)
	}
	if n := len(slices.DeleteFunc(slices.Clone(report.Steps), func(s Step) bool { return !sizes(s) })); n != 3 {
		t.Errorf("the plan must say how much the images, the cache and the models hold: %+v", report.Steps)
	}
	if len(f.scripts) != 1 || len(f.leases) != 1 || report.DiskFreeMB != 2000 || report.FreedMB != 0 {
		t.Errorf("a plan reads the board once, during a turn, and removes nothing: %d scripts, %d turns, %+v", len(f.scripts), len(f.leases), report)
	}
	if len(report.Left) == 0 {
		t.Error("the plan must say what the cleanup never touches")
	}
}

func TestTheEmergencyCleanupRunsItsPlanAndSaysWhatItGaveBack(t *testing.T) {
	f := (&fakeRunner{}).on(`@@disk`, crowded).on(`^df -k`, "/dev/root 57000000 20000000 22528000 48% /").onExit(`docker volume prune`, 1, "volume in use")
	report, err := New("x", f, Dev{}).CleanupAll(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Steps) != 11 || len(f.leases) != 1 {
		t.Fatalf("the whole plan must run in one turn: %d steps, %d turns", len(report.Steps), len(f.leases))
	}
	for _, s := range report.Steps {
		if s.Output == nil || !slices.Contains(f.scripts, s.Command) {
			t.Errorf("%q must run and report its output", s.Command)
		}
	}
	if failed := report.Steps[6]; failed.Output.ExitCode != 1 || report.Steps[7].Output.ExitCode != 0 {
		t.Errorf("a step that fails is reported and the others still run: %+v", failed)
	}
	if report.DiskFreeMB != 22000 || report.FreedMB != 20000 {
		t.Errorf("the report must say what is free now and what the cleanup gave back: %+v", report)
	}
}

func TestTheEmergencyCleanupKeepsEveryAssetsFolderWhenItCannotTellTheReleasesOwn(t *testing.T) {
	unknown := strings.Replace(crowded, "@@packaged\n0.13.2\n", "@@packaged\n", 1)
	f := (&fakeRunner{}).on(`@@disk`, unknown)
	report, err := New("x", f, Dev{}).CleanupAll(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(report.Steps, func(s Step) bool { return strings.Contains(s.Command, "/assets/") }) {
		t.Errorf("no assets folder may go without the list of what the release ships: %v", commands(report.Steps))
	}
}
