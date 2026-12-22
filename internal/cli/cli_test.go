// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cli

import (
	"io"
	"strings"
	"testing"
)

func TestTheEmergencyCleanupIsRefusedWithoutAPersonAtATerminal(t *testing.T) {
	// A board that does not exist: a refusal must come before anything reaches it.
	cmd := New()
	cmd.SetArgs([]string{"--board", "atb-no-such-board.invalid", "cleanup", "--all"})
	cmd.SetIn(strings.NewReader("atb-no-such-board.invalid\n"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "needs a person") {
		t.Errorf("the board name piped in must not approve the cleanup: %v", err)
	}
}

func TestTheEmergencyCleanupTakesNoSessionScope(t *testing.T) {
	for _, scope := range [][]string{{"--brick", "tps"}, {"--app", "bt-old"}} {
		cmd := New()
		cmd.SetArgs(append([]string{"--board", "atb-no-such-board.invalid", "cleanup", "--all"}, scope...))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "[all "+strings.TrimPrefix(scope[0], "--")+"]") {
			t.Errorf("--all with %s must be refused: %v", scope[0], err)
		}
	}
}
