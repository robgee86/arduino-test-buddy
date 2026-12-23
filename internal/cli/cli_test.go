// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package cli

import (
	"io"
	"strings"
	"testing"

	"github.com/robgee86/arduino-test-buddy/internal/host"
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

func TestAPushThatReportsAFailureEndsTheCommandWithAnError(t *testing.T) {
	if err := failure(&host.PushResult{Tag: "bt-x", Error: "build failed"}); err == nil || !strings.Contains(err.Error(), "build failed") {
		t.Errorf("a failed build must give the command a failure exit code: %v", err)
	}
	if err := failure(&host.PushResult{Tag: "bt-x", Images: []string{"app-bricks/python-apps-base:bt-x"}}); err != nil {
		t.Errorf("a push that pushed must succeed: %v", err)
	}
	if err := failure(&host.Status{}); err != nil {
		t.Errorf("a result that reports no failure must succeed: %v", err)
	}
}
