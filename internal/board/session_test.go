// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package board

import (
	"slices"
	"testing"
)

func TestASessionOwnsItsAppsAndRecordsUnderItsNameWhateverItsTag(t *testing.T) {
	for _, c := range []struct{ tag, session, app, pulled string }{
		{"", "", "bt-released-mytest", "bt-released.pulled"},
		{"feature.x", "", "bt-feature-x-mytest", "bt-feature-x.pulled"},
		{"", "qa1", "bt-qa1-mytest", "bt-qa1.pulled"},
		{"feature.x", "qa1", "bt-qa1-mytest", "bt-qa1.pulled"},
		{"feature.x", "bt-qa1", "bt-qa1-mytest", "bt-qa1.pulled"},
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
	for _, name := range []string{"qa/1", "../x", "a b", "-x", "a.b", "$HOME"} {
		if ValidSession(name) == nil {
			t.Errorf("%q cannot name an app folder and a file on the board and must be refused", name)
		}
	}
	if err := ValidSession(""); err != nil {
		t.Errorf("no name takes the default: %v", err)
	}
}
