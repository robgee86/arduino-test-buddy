// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robgee86/arduino-test-buddy/internal/board"
	"github.com/robgee86/arduino-test-buddy/internal/host"
)

// text renders a result compactly for a terminal; anything unknown falls back to JSON.
func text(v any) string {
	var sb strings.Builder
	switch r := v.(type) {
	case *board.Preflight:
		fmt.Fprintf(&sb, "board: %s (%s)  cli: %s  disk free: %d MB\n", r.Board, r.Hostname, r.CLIVersion, r.DiskFreeMB)
		fmt.Fprintf(&sb, "kernel: %s\n", r.Kernel)
		fmt.Fprintf(&sb, "sessions on the board: %s\n", orNone(r.Sessions))
		if r.Dev.Enabled() {
			fmt.Fprintf(&sb, "dev tag: %s  pulled: %s\n", r.Dev.Tag, orNone(r.DevImages))
		}
		fmt.Fprintf(&sb, "apps: %s\n", orNone(appNames(r.Apps)))
		fmt.Fprintf(&sb, "app folders: %s\n", orNone(r.AppFolders))
		sb.WriteString("containers:\n")
		for _, c := range r.Containers {
			fmt.Fprintf(&sb, "  %s  %s  %s\n", c.Name, c.Image, c.Status)
		}
		sb.WriteString("images:\n")
		for _, i := range r.Images {
			fmt.Fprintf(&sb, "  %s  %s\n", i.Ref, i.Size)
		}
		fmt.Fprintf(&sb, "models: %s\n", orNone(r.Models))
		fmt.Fprintf(&sb, "assets: %s\n", orNone(r.Assets))
		fmt.Fprintf(&sb, "video: %s\n", orNone(r.VideoDevices))
		fmt.Fprintf(&sb, "audio: %s\n", orNone(r.AudioCards))
	case *board.Picked:
		fmt.Fprintf(&sb, "board: %s  session: %s\n", r.Board, r.Session)
		for _, c := range r.Candidates {
			if c.Away != "" {
				fmt.Fprintf(&sb, "  %s  left out: %s\n", c.Board, c.Away)
				continue
			}
			fmt.Fprintf(&sb, "  %s  other sessions: %s\n", c.Board, orNone(c.Sessions))
		}
		fmt.Fprintf(&sb, "work with: --board %s --session %s\n", r.Board, r.Session)
	case *host.Status:
		power := "down"
		if r.Up() {
			power = "up"
		}
		fmt.Fprintf(&sb, "arduino-test-buddy is %s  registry: %s  builder: %s\n", power, r.Registry, r.Builder)
		if len(r.BuilderBoards) > 0 {
			fmt.Fprintf(&sb, "builder boards: %s  (a push builds on %s unless --builder names another place)\n", strings.Join(r.BuilderBoards, ", "), r.BuilderBoards[0])
		}
		fmt.Fprintf(&sb, "registry data: %s  (%d MB)\n", r.Path, r.SizeMB)
		if r.Cache != "" {
			fmt.Fprintf(&sb, "build cache of this machine: %s\n", r.Cache)
		}
		if r.Trimmed != "" {
			fmt.Fprintf(&sb, "trimmed build cache no push used for 3 days: %s\n", r.Trimmed)
		}
		if r.Skipped != "" {
			fmt.Fprintf(&sb, "cleanup skipped: %s\n", r.Skipped)
		}
		if len(r.Dropped) > 0 {
			fmt.Fprintf(&sb, "dropped tags no push used for 3 days: %s\n", strings.Join(r.Dropped, ", "))
		}
		if len(r.Tags) == 0 {
			sb.WriteString("tags: none\n")
		}
		now := time.Now()
		for _, t := range r.Tags {
			stale := ""
			if t.Stale(now) {
				stale = "  stale: dropped by the next up, down or push"
			}
			fmt.Fprintf(&sb, "tag %s  pushed %s (%s ago)  images: %d%s\n", t.Name, t.Pushed.Format("2006-01-02 15:04"), age(now.Sub(t.Pushed)), len(t.Images), stale)
		}
	case *host.PushResult:
		fmt.Fprintf(&sb, "tag: %s  revision: %s\nsource: %s\n", r.Tag, r.Revision, r.Source)
		if r.BuiltOn != "" {
			fmt.Fprintf(&sb, "built on: %s  (waited %.0fs for the board)\n", r.BuiltOn, r.WaitedS)
		}
		writeSteps(&sb, r.Steps)
		fmt.Fprintf(&sb, "images: %s\n", orNone(r.Images))
		if r.Error != "" && len(r.Steps) > 0 {
			// The step that failed explains the error; a borrowed board is cleaned after it.
			cause := r.Steps[len(r.Steps)-1]
			if failed := slices.IndexFunc(r.Steps, func(s host.Step) bool { return !s.OK() }); failed >= 0 {
				cause = r.Steps[failed]
			}
			fmt.Fprintf(&sb, "error: %s\n%s\n", r.Error, indent(cause.Output))
		} else if r.Error != "" {
			fmt.Fprintf(&sb, "error: %s\n", r.Error)
		}
		fmt.Fprintf(&sb, "run with: --tag %s\n", r.Tag)
	case *host.PruneResult:
		writeSteps(&sb, r.Steps)
		fmt.Fprintf(&sb, "freed: %d MB  registry data: %s (%d MB)\n", r.FreedMB, r.Path, r.SizeMB)
	case []board.Example:
		for _, e := range r {
			flash := ""
			if e.HasSketch {
				flash = "  [sketch: flashes the MCU]"
			}
			fmt.Fprintf(&sb, "%s  %q%s\n", e.App, e.Name, flash)
		}
		if len(r) == 0 {
			sb.WriteString("no examples\n")
		}
	case *board.RunResult:
		fmt.Fprintf(&sb, "app: %s  started: %t  marker found: %t  timed out: %t  stopped: %t  elapsed: %.0fs\n",
			r.App, r.Started, r.MarkerFound, r.TimedOut, r.Stopped, r.ElapsedS)
		if r.WaitedS >= 1 {
			fmt.Fprintf(&sb, "waited for the board: %.0fs\n", r.WaitedS)
		}
		if r.Error != "" {
			fmt.Fprintf(&sb, "error: %s\n", r.Error)
		}
		if len(r.MissingVariables) > 0 {
			fmt.Fprintf(&sb, "missing variables: %s  (fix: arduino-app-cli app brick config <app> <brick> NAME=value)\n", strings.Join(r.MissingVariables, ", "))
		}
		if !r.Started {
			fmt.Fprintf(&sb, "start output:\n%s\n", indent(r.StartLog))
		}
		if len(r.Containers) > 0 {
			sb.WriteString("containers:\n")
			for _, c := range r.Containers {
				fmt.Fprintf(&sb, "  %s  %s  %s  %s\n", c.Name, c.Image, orDash(c.Revision), orDash(c.Digest))
			}
		}
		if len(r.PulledImages) > 0 {
			fmt.Fprintf(&sb, "pulled by the app, removed by cleanup: %s\n", strings.Join(r.PulledImages, ", "))
		}
		if len(r.DifferingImages) > 0 {
			fmt.Fprintf(&sb, "WARNING: images on the board differ from the host registry, swapped under the tag or not pulled again: %s\n", strings.Join(r.DifferingImages, ", "))
		}
		if r.Log != "" {
			fmt.Fprintf(&sb, "log of this run:\n%s\n", indent(r.Log))
		}
	case *board.CleanupReport:
		for _, s := range r.Steps {
			status := "planned"
			if s.Output != nil {
				status = fmt.Sprintf("exit %d", s.Output.ExitCode)
			}
			fmt.Fprintf(&sb, "%-7s %s\n        %s\n", status, s.Description, s.Command)
		}
		if len(r.Steps) == 0 {
			sb.WriteString("nothing to remove\n")
		}
		rem := r.Remaining
		fmt.Fprintf(&sb, "remaining: apps %s | containers %s | networks %s | dev images %s | pulled images %s | assets %s\n",
			orNone(rem.Apps), orNone(rem.Containers), orNone(rem.Networks), orNone(rem.DevImages), orNone(rem.PulledImages), orNone(rem.Assets))
		if len(rem.ExampleLeftovers) > 0 {
			fmt.Fprintf(&sb, "example leftovers: %s\n", strings.Join(rem.ExampleLeftovers, ", "))
		}
		for _, w := range r.Warnings {
			fmt.Fprintf(&sb, "warning: %s\n", w)
		}
	case *board.CleanupAllReport:
		for _, s := range r.Steps {
			status := "planned"
			if s.Output != nil {
				status = fmt.Sprintf("exit %d", s.Output.ExitCode)
			}
			fmt.Fprintf(&sb, "%-7s %s\n        %s\n", status, s.Description, s.Command)
		}
		fmt.Fprintf(&sb, "free disk: %d MB", r.DiskFreeMB)
		if r.FreedMB != 0 {
			fmt.Fprintf(&sb, ", %d MB given back", r.FreedMB)
		}
		sb.WriteString("\nnot touched:\n")
		for _, l := range r.Left {
			fmt.Fprintf(&sb, "  %s\n", l)
		}
	default:
		data, _ := json.MarshalIndent(v, "", "  ")
		sb.Write(data)
		sb.WriteString("\n")
	}
	return sb.String()
}

// age prints a duration in the largest whole unit that fits.
func age(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	}
}

func writeSteps(sb *strings.Builder, steps []host.Step) {
	for _, s := range steps {
		fmt.Fprintf(sb, "  %-30s %6.1fs  exit %d\n", s.Name, s.Seconds, s.ExitCode)
	}
}

func appNames(apps []board.App) []string {
	names := make([]string, 0, len(apps))
	for _, a := range apps {
		names = append(names, a.Folder+"("+a.Status+")")
	}
	return names
}

func orNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n  ")
}
