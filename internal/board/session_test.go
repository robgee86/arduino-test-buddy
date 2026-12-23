// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// looked and asked match the script that reads the sessions of a board without recording qa1, and the one that records it when at most that many other sessions are there.
const looked = ` bt-qa1 -1$`

func asked(limit string) string { return ` bt-qa1 ` + limit + `$` }

// sessions is what a board answers about its sessions: whether qa1 was on it, whether it is now, and the others.
func sessions(held, taken bool, others ...string) string {
	yes := map[bool]string{true: "yes", false: "no"}
	out := "@@held\n" + yes[held] + "\n@@taken\n" + yes[taken] + "\n@@others\n"
	for _, o := range others {
		out += StateDir + "/bt-" + o + ".session\n"
	}
	return out
}

// pick lets the session qa1 pick among boards named after their position, a, b, c.
func pick(t *testing.T, runners ...*fakeRunner) (*Picked, error) {
	var candidates []*Board
	for i, f := range runners {
		b := New(string(rune('a'+i)), f, Dev{})
		b.Session = "qa1"
		candidates = append(candidates, b)
	}
	return Pick(context.Background(), candidates)
}

func TestASessionOwnsItsAppsAndRecordsUnderItsNameWhateverItsTag(t *testing.T) {
	for _, c := range []struct{ tag, session, app, pulled string }{
		{"", "", "bt-released_mytest", "bt-released.pulled"},
		{"feature.x", "", "bt-feature-x_mytest", "bt-feature-x.pulled"},
		{"Feature_X.1", "", "bt-feature-x-1_mytest", "bt-feature-x-1.pulled"},
		{"", "qa1", "bt-qa1_mytest", "bt-qa1.pulled"},
		{"feature.x", "qa1", "bt-qa1_mytest", "bt-qa1.pulled"},
		{"feature.x", "bt-qa1", "bt-qa1_mytest", "bt-qa1.pulled"},
	} {
		b := New("x", &fakeRunner{}, Dev{Tag: c.tag})
		b.Session = c.session
		if got := b.SessionApp("bt-mytest"); got != c.app || b.pulledFile() != StateDir+"/"+c.pulled {
			t.Errorf("tag %q session %q: app %q and record %q, want %q and %q", c.tag, c.session, got, b.pulledFile(), c.app, c.pulled)
		}
		if c.tag != "" && !slices.Contains(b.Dev.Env(), "DOCKER_PYTHON_BASE_IMAGE=app-bricks/python-apps-base:"+c.tag) {
			t.Errorf("a session name must leave the images to the tag: %v", b.Dev.Env())
		}
	}
	for _, name := range []string{"qa/1", "../x", "a b", "-x", "a.b", "$HOME", "QA", "qa_1", "qa--1", "qa-", "bt-"} {
		if ValidSession(name) == nil {
			t.Errorf("%q could be taken for another session on the board and must be refused", name)
		}
	}
	if err := ValidSession(""); err != nil {
		t.Errorf("no name takes the default: %v", err)
	}
}

func TestPickTakesTheBoardWithTheFewestSessionsTheFirstAmongEquals(t *testing.T) {
	a := (&fakeRunner{}).on(looked, sessions(false, false, "qa7"))
	b := (&fakeRunner{}).on(looked, sessions(false, false)).on(asked("0"), sessions(false, true))
	c := (&fakeRunner{}).on(looked, sessions(false, false))
	res, err := pick(t, a, b, c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Board != "b" || res.Session != "qa1" || len(res.Candidates) != 3 || !slices.Equal(res.Candidates[0].Sessions, []string{"qa7"}) {
		t.Errorf("the first board without sessions must be picked, with what each candidate holds: %+v", res)
	}
	if len(a.scripts) != 1 || len(c.scripts) != 1 || !b.ran(asked("0")) {
		t.Errorf("only the picked board records the session: a %d, b %d, c %d scripts", len(a.scripts), len(b.scripts), len(c.scripts))
	}
}

func TestPickKeepsASessionOnTheBoardItIsOn(t *testing.T) {
	a := (&fakeRunner{}).on(looked, sessions(false, false))
	b := (&fakeRunner{}).on(looked, sessions(true, false, "qa7", "qa8")).on(asked("2"), sessions(true, true, "qa7", "qa8"))
	res, err := pick(t, a, b)
	if err != nil || res.Board != "b" || len(a.scripts) != 1 {
		t.Errorf("a session that picks again stays on its board, however busy: %+v %v", res, err)
	}
}

func TestPickLeavesOutABoardThatDoesNotAnswerAndFailsOnlyWhenNoneDoes(t *testing.T) {
	off := func() *fakeRunner {
		return (&fakeRunner{}).onExit(looked, 255, "ssh: connect to host a port 22: Operation timed out")
	}
	b := (&fakeRunner{}).on(looked, sessions(false, false, "qa7")).on(asked("1"), sessions(false, true, "qa7"))
	res, err := pick(t, off(), b)
	if err != nil || res.Board != "b" || !strings.Contains(res.Candidates[0].Away, "Operation timed out") || res.Candidates[1].Away != "" {
		t.Errorf("a board that is off must be left out and named, and a busy board that answers picked: %+v %v", res, err)
	}
	if _, err := pick(t, off(), off()); err == nil || !strings.Contains(err.Error(), "a: ") || !strings.Contains(err.Error(), "b: ") {
		t.Errorf("with no board answering the pick must fail naming each: %v", err)
	}
}

func TestPickLeavesABoardAnotherSessionJustTookAndSharesOneOnlyWhenEveryBoardGotBusier(t *testing.T) {
	// Another session took a between the look and the record: b, as busy as a is now, is still free of new ones.
	a := (&fakeRunner{}).on(looked, sessions(false, false)).on(asked("0"), sessions(false, false, "qa9"))
	b := (&fakeRunner{}).on(looked, sessions(false, false, "qa7")).on(asked("1"), sessions(false, true, "qa7"))
	res, err := pick(t, a, b)
	if err != nil || res.Board != "b" || !slices.Equal(res.Candidates[0].Sessions, []string{"qa9"}) {
		t.Errorf("a board taken meanwhile must be left to the session that took it: %+v %v", res, err)
	}

	a = (&fakeRunner{}).on(looked, sessions(false, false)).on(asked("0"), sessions(false, false, "qa9")).on(asked("2147483647"), sessions(false, true, "qa9"))
	b = (&fakeRunner{}).on(looked, sessions(false, false, "qa7")).on(asked("1"), sessions(false, false, "qa7", "qa8"))
	if res, err = pick(t, a, b); err != nil || res.Board != "a" {
		t.Errorf("when every board got busier the pick must not wait or fail: the first one is shared: %+v %v", res, err)
	}
}

func TestRunKeepsTheSessionCountingOnItsBoardAndCleanupForgetsIt(t *testing.T) {
	f := (&fakeRunner{}).on(`app start`, startedEvent).on(`@@logs`, poll("BOARD-TEST SUMMARY: 1/1\n", "running"))
	b := tunneled(f, "bt-x")
	b.Session = "qa1"
	if _, err := b.Run(context.Background(), RunRequest{App: "bt-mytest"}); err != nil {
		t.Fatal(err)
	}
	if record := slices.IndexFunc(f.scripts, func(s string) bool { return strings.HasSuffix(s, " "+StateDir+" bt-qa1 2147483647") }); record != 0 {
		t.Errorf("a run must record its session on the board first, whatever the other sessions: script %d of\n%s", record, strings.Join(f.scripts, "\n"))
	}

	inventory := "@@apps\n@@containers\n@@networks\n@@images\n@@assets\n@@pulled\n@@present\n" + StateDir + "/bt-qa1.session\n@@packaged\n"
	f = (&fakeRunner{}).on(`@@apps`, inventory)
	b = New("x", f, Dev{Tag: "bt-x"})
	b.Session = "qa1"
	report, err := b.Cleanup(context.Background(), CleanupRequest{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Steps) != 1 || !strings.HasPrefix(report.Steps[0].Command, "rm -f "+StateDir+"/bt-qa1.session;") {
		t.Errorf("cleanup must forget that the session works on the board: %+v", report.Steps)
	}
}
