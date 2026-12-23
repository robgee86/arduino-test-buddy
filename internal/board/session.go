// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robgee86/arduino-test-buddy/internal/shell"
)

// A session leaves one empty file on each board it works on, <StateDir>/bt-<session>.session, dated by its last pick or run. Pick reads them to spread sessions over boards. A record never holds a board: it only orders the candidates, it stops counting after sessionIdle and cleanup removes it.
const (
	// sessionIdle is how long a session counts on a board after its last pick or run there.
	sessionIdle = time.Hour
	// sessionsLock serializes the reads and writes of the records on a board, so two sessions never take the same free board.
	sessionsLock    = "/tmp/arduino-test-buddy.sessions"
	sessionSuffix   = ".session"
	sessionLockWait = "30"
	// surveyTimeout bounds the wait for a candidate board that may be off.
	surveyTimeout = 30 * time.Second
)

// Limits of recordScript.
const (
	lookOnly = -1
	anyCount = math.MaxInt32
)

// recordScript drops the records older than sessionIdle, then records the session when it is already on the board or when at most limit other sessions are; it prints whether the session was on the board, whether it is now, and the records of the other sessions. Its arguments are the folder, the session's file name without suffix and the limit.
const recordScript = `dir=$1; mine=$2; limit=$3; ` +
	`find "$dir" -maxdepth 1 -name "*` + sessionSuffix + `" -mmin +%d -delete 2>/dev/null; ` +
	`others=$(find "$dir" -maxdepth 1 -name "*` + sessionSuffix + `" ! -name "$mine` + sessionSuffix + `" 2>/dev/null | sort); ` +
	`held=no; [ -e "$dir/$mine` + sessionSuffix + `" ] && held=yes; ` +
	`taken=no; ` +
	`if [ "$limit" -ge 0 ] && { [ "$held" = yes ] || [ "$(printf %%s "$others" | grep -c .)" -le "$limit" ]; }; then mkdir -p "$dir" && touch "$dir/$mine` + sessionSuffix + `" && taken=yes; fi; ` +
	`printf "` + sectionMarker + `held\n%%s\n` + sectionMarker + `taken\n%%s\n` + sectionMarker + `others\n%%s\n" "$held" "$taken" "$others"`

// sessionFile is the record of the session on the board.
func (b *Board) sessionFile() string {
	return StateDir + "/" + testPrefix + b.session() + sessionSuffix
}

// presence is what a board says about the sessions working on it.
type presence struct {
	held, taken bool
	others      []string
}

// record reads the sessions on the board and records this one when at most limit others are there; lookOnly records nothing.
func (b *Board) record(ctx context.Context, limit int) (presence, error) {
	out, err := b.run(ctx, recordCommand(StateDir, testPrefix+b.session(), limit))
	if err != nil {
		return presence{}, err
	}
	if !out.OK() {
		return presence{}, fmt.Errorf("reading the sessions on %s failed: %s", b.Name, strings.TrimSpace(out.Stderr))
	}
	return parsePresence(out.Stdout), nil
}

// recordCommand runs recordScript on the records of dir, alone on the board.
func recordCommand(dir, mine string, limit int) string {
	script := fmt.Sprintf(recordScript, int(sessionIdle.Minutes()))
	return shell.Join("flock", "-w", sessionLockWait, sessionsLock, "sh", "-c", script, "sh", dir, mine, strconv.Itoa(limit))
}

func parsePresence(out string) presence {
	s := parseSections(out)
	return presence{held: s["held"] == "yes", taken: s["taken"] == "yes", others: sessionNames(s["others"])}
}

// sessionNames reads the names of the sessions from a list of their records.
func sessionNames(records string) []string {
	names := []string{}
	for _, record := range lines(records) {
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(path.Base(record), testPrefix), sessionSuffix))
	}
	return names
}

// liveSessions lists the records of the sessions that still count on the board.
func liveSessions() string {
	return shell.Join("find", StateDir, "-maxdepth", "1", "-name", "*"+sessionSuffix, "-mmin", "-"+strconv.Itoa(int(sessionIdle.Minutes())))
}

// Candidate is one board a session could work on.
type Candidate struct {
	Board string `json:"board"`
	// Sessions are the other sessions that picked the board or ran on it within the last hour and did not clean up.
	Sessions []string `json:"sessions"`
	// Away is why the board was left out: it did not answer.
	Away string `json:"away,omitempty"`
}

// Picked is the board a session works on, and what the choice was made on.
type Picked struct {
	Board      string      `json:"board"`
	Session    string      `json:"session"`
	Candidates []Candidate `json:"candidates"`
}

// Pick chooses the board a session works on among candidates that all fit it, and records the session there: the board the session is already on, else the one with the fewest other sessions, the first of the list among equals. It never waits and never refuses a board for being busy: sessions sharing a board take turns, as ever. The candidates carry the same session and differ by board.
func Pick(ctx context.Context, candidates []*Board) (*Picked, error) {
	if len(candidates) == 0 {
		return nil, errors.New("no board to pick from")
	}
	seen := make([]presence, len(candidates))
	res := &Picked{Session: candidates[0].session(), Candidates: make([]Candidate, len(candidates))}
	var wg sync.WaitGroup
	for i, b := range candidates {
		wg.Go(func() {
			bounded, cancel := context.WithTimeout(ctx, surveyTimeout)
			defer cancel()
			res.Candidates[i] = Candidate{Board: b.Name, Sessions: []string{}}
			var err error
			if seen[i], err = b.record(bounded, lookOnly); err != nil {
				res.Candidates[i].Away = err.Error()
				return
			}
			res.Candidates[i].Sessions = seen[i].others
		})
	}
	wg.Wait()

	var order []int
	for i, c := range res.Candidates {
		if c.Away == "" {
			order = append(order, i)
		}
	}
	if len(order) == 0 {
		var whys []string
		for _, c := range res.Candidates {
			whys = append(whys, c.Board+": "+c.Away)
		}
		return nil, fmt.Errorf("no candidate board answers: %s", strings.Join(whys, "; "))
	}
	// The boards with fewer sessions come first, in the order given among equals; a session stays on the board it is on.
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(len(seen[i].others), len(seen[j].others)) })
	if at := slices.IndexFunc(order, func(i int) bool { return seen[i].held }); at >= 0 {
		order = []int{order[at]}
	}
	take := func(i, limit int) (bool, error) {
		now, err := candidates[i].record(ctx, limit)
		if err != nil {
			return false, err
		}
		res.Board, res.Candidates[i].Sessions = candidates[i].Name, now.others
		return now.taken, nil
	}
	// A board another session took since the survey is left to that session.
	for _, i := range order {
		if taken, err := take(i, len(seen[i].others)); err != nil {
			return nil, err
		} else if taken {
			return res, nil
		}
	}
	// Every board got busier since the survey: the first one is shared.
	if _, err := take(order[0], anyCount); err != nil {
		return nil, err
	}
	return res, nil
}
