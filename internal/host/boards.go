// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// boardEntry is what the tool reads of one board in the developer's boards file; the skill owns the other keys, so they are ignored here.
type boardEntry struct {
	SSH struct {
		Alias string `yaml:"alias"`
		Host  string `yaml:"host"`
		User  string `yaml:"user"`
	} `yaml:"ssh"`
	Builder bool `yaml:"builder"`
}

// target is what ssh takes for the board: its alias, else its host with the user when one is set.
func (b boardEntry) target() string {
	switch {
	case b.SSH.Alias != "":
		return b.SSH.Alias
	case b.SSH.User != "" && b.SSH.Host != "":
		return b.SSH.User + "@" + b.SSH.Host
	}
	return b.SSH.Host
}

// boardsFile is the developer's boards file, next to the config file.
func boardsFile() string {
	if config := configFile(); config != "" {
		return filepath.Join(filepath.Dir(config), "boards.yaml")
	}
	return ""
}

// Local names this machine as the builder of a push.
const Local = "local"

// builders lists the SSH targets of the boards flagged `builder: true` in the boards file, in the order of the file: the first one builds by default, and the tool maintains the build cache and the images of the tags on all of them. Empty when no board is flagged or the file is missing: pushes then build on this machine.
func (h *Host) builders() ([]string, error) {
	if h.BoardsFile == "" {
		return nil, nil
	}
	f, err := os.Open(h.BoardsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var file struct {
		Boards []boardEntry `yaml:"boards"`
	}
	if err := yaml.NewDecoder(f).Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", h.BoardsFile, err)
	}
	var targets []string
	for _, b := range file.Boards {
		if !b.Builder || slices.Contains(targets, b.target()) {
			continue
		}
		if err := checkTarget(b.target()); err != nil {
			return nil, fmt.Errorf("%s: %w", h.BoardsFile, err)
		}
		targets = append(targets, b.target())
	}
	return targets, nil
}

// checkTarget refuses a target ssh would read as an option: an option can run a program on this machine.
func checkTarget(target string) error {
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t/") {
		return fmt.Errorf("a builder board needs an ssh alias or host, got %q", target)
	}
	return nil
}

// pick is where a push builds: the builder asked for, else the first flagged board, else this machine, which an empty board names. A board that is not flagged is borrowed: no later cleanup knows about it, so the push leaves nothing on it.
func pick(asked string, flagged []string) (board string, borrowed bool, err error) {
	switch {
	case asked == Local:
		return "", false, nil
	case asked != "":
		return asked, !slices.Contains(flagged, asked), checkTarget(asked)
	case len(flagged) > 0:
		return flagged[0], false, nil
	}
	return "", false, nil
}

// boardEngine points docker at the engine of a builder board and at that engine's own builder, whatever the developer's shell selects.
func boardEngine(target string) []string {
	return []string{"DOCKER_HOST=ssh://" + target, "DOCKER_CONTEXT=", "BUILDX_BUILDER="}
}
