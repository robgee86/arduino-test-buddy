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

// builder is the SSH target of the board flagged `builder: true` in the boards file: a push builds the images there. Empty when no board is flagged or the file is missing: a push then builds on this machine.
func (h *Host) builder() (string, error) {
	if h.BoardsFile == "" {
		return "", nil
	}
	f, err := os.Open(h.BoardsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	var file struct {
		Boards []boardEntry `yaml:"boards"`
	}
	if err := yaml.NewDecoder(f).Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("%s: %w", h.BoardsFile, err)
	}
	target := ""
	for _, b := range file.Boards {
		if !b.Builder {
			continue
		}
		if target != "" {
			return "", fmt.Errorf("%s flags more than one board as builder: keep `builder: true` on one", h.BoardsFile)
		}
		// A target ssh would read as an option is refused: an option can run a program on this machine.
		if target = b.target(); target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t/") {
			return "", fmt.Errorf("%s: the builder board needs an ssh alias or host, got %q", h.BoardsFile, target)
		}
	}
	return target, nil
}

// boardEngine points docker at the engine of the builder board and at that engine's own builder, whatever the developer's shell selects.
func boardEngine(target string) []string {
	return []string{"DOCKER_HOST=ssh://" + target, "DOCKER_CONTEXT=", "BUILDX_BUILDER="}
}
