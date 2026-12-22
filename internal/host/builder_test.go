// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// boardEnv is how every docker call on the builder board's engine starts.
const boardEnv = "DOCKER_HOST=ssh://ventunoq DOCKER_CONTEXT= BUILDX_BUILDER="

// boards writes the developer's boards file for h.
func boards(t *testing.T, h *Host, content string) {
	h.BoardsFile = filepath.Join(t.TempDir(), "boards.yaml")
	if err := os.WriteFile(h.BoardsFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// builderBoard flags ventunoq as the builder and grants every turn on it at once, with the board's end of the tunnel on port 23456. It returns how many turns were taken and how many are still held.
func builderBoard(t *testing.T, h *Host) (taken, held *int) {
	boards(t, h, "boards:\n  - board: ventuno-q\n    ssh:\n      alias: ventunoq\n    builder: true\n  - board: uno-q\n    ssh:\n      alias: unoq\n")
	taken, held = new(int), new(int)
	h.Turn = func(_ context.Context, target, _ string) (int, float64, func(), error) {
		if target != "ventunoq" {
			t.Errorf("the turn must be taken on the builder board, not on %q", target)
		}
		*taken++
		*held++
		return 23456, 1.5, func() { *held-- }, nil
	}
	return taken, held
}

func TestTheBuildersAreTheBoardsFlaggedInTheBoardsFileInItsOrder(t *testing.T) {
	h, _, _ := newHost(t, map[string][]string{})
	if st, err := h.Status(context.Background()); err != nil || len(st.BuilderBoards) != 0 {
		t.Errorf("without a boards file no board builds: %+v %v", st, err)
	}
	for content, want := range map[string][]string{
		"":          nil,
		"boards:\n": nil,
		"boards:\n  - board: uno-q\n    ssh:\n      alias: unoq\n":                                                                                         nil,
		"boards:\n  - board: uno-q\n    ssh:\n      alias: unoq\n    builder: false\n":                                                                     nil,
		"boards:\n  - board: uno-q\n    ssh:\n      alias: unoq\n  - board: ventuno-q\n    ssh:\n      alias: ventunoq\n    builder: true\n":               {"ventunoq"},
		"boards:\n  - board: ventuno-q\n    ssh:\n      host: 192.168.1.42\n      user: arduino\n    builder: true\n":                                      {"arduino@192.168.1.42"},
		"boards:\n  - board: ventuno-q\n    ssh:\n      host: 192.168.1.42\n    builder: true\n":                                                           {"192.168.1.42"},
		"boards:\n  - board: ventuno-q\n    ssh:\n      alias: ventunoq\n    ram: 2G\n    peripherals:\n      - usb-camera\n    builder: true\n":           {"ventunoq"},
		"boards:\n  - ssh:\n      alias: b\n    builder: true\n  - ssh:\n      alias: a\n    builder: true\n  - ssh:\n      alias: b\n    builder: true\n": {"b", "a"},
	} {
		boards(t, h, content)
		if st, err := h.Status(context.Background()); err != nil || !slices.Equal(st.BuilderBoards, want) {
			t.Errorf("builder boards of %q = %+v %v, want %v", content, st, err, want)
		}
	}
	for content, problem := range map[string]string{
		"boards:\n  - board: uno-q\n    builder: true\n":                        "ssh alias or host",
		"boards:\n  - ssh:\n      alias: -oProxyCommand=x\n    builder: true\n": "ssh alias or host",
		"boards: [\n": "boards.yaml: yaml:",
	} {
		boards(t, h, content)
		if _, err := h.Status(context.Background()); err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("%q must be refused naming %q: %v", content, problem, err)
		}
	}
}

// unoqEnv is how every docker call on the engine of the board unoq starts.
const unoqEnv = "DOCKER_HOST=ssh://unoq DOCKER_CONTEXT= BUILDX_BUILDER="

// turnOn grants every turn on any board at once, with the board's end of the tunnel on port 23456, and records the boards asked.
func turnOn(h *Host) (asked *[]string, held *int) {
	asked, held = new([]string), new(int)
	h.Turn = func(_ context.Context, target, _ string) (int, float64, func(), error) {
		*asked = append(*asked, target)
		*held++
		return 23456, 0, func() { *held-- }, nil
	}
	return asked, held
}

func TestPushBuildsWhereItIsToldElseOnTheFirstFlaggedBoardElseOnThisMachine(t *testing.T) {
	two := "boards:\n  - ssh:\n      alias: ventunoq\n    builder: true\n  - ssh:\n      alias: unoq\n    builder: true\n"
	for _, c := range []struct{ file, builder, want string }{
		{"", "", ""},
		{"", Local, ""},
		{two, "", "ventunoq"},
		{two, "unoq", "unoq"},
		{two, Local, ""},
		{"boards:\n  - ssh:\n      alias: ventunoq\n", "ventunoq", "ventunoq"},
	} {
		h, cmd, _ := newHost(t, map[string][]string{"app-bricks/tps": {"main"}})
		boards(t, h, c.file)
		asked, _ := turnOn(h)
		cmd.answers["docker image ls"] = result{out: "localhost:23456/app-bricks/tps:main\n"}
		res, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "main"), Targets: []string{"tps"}, SkipWheel: true, Builder: c.builder})
		if err != nil || res.Error != "" || res.BuiltOn != c.want {
			t.Errorf("builder %q with boards %q: built on %q, want %q: %+v %v", c.builder, c.file, res.BuiltOn, c.want, res, err)
			continue
		}
		all := strings.Join(cmd.commands, "\n")
		if here := c.want == ""; here != cmd.ran("BUILDX_BUILDER="+BuilderName+" REGISTRY="+RegistryPrefix) || here != (len(*asked) == 0) {
			t.Errorf("builder %q with boards %q: this machine builds exactly when no board does, and takes no turn:\n%s", c.builder, c.file, all)
		}
		if c.want != "" && (!slices.Equal(*asked, []string{c.want}) || !cmd.ran("DOCKER_HOST=ssh://"+c.want+" DOCKER_CONTEXT= BUILDX_BUILDER= REGISTRY=localhost:23456/")) {
			t.Errorf("builder %q with boards %q: %s must build during a turn on it:\n%s", c.builder, c.file, c.want, all)
		}
	}

	h, cmd, _ := newHost(t, map[string][]string{})
	if _, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "main"), Builder: "-oProxyCommand=x"}); err == nil || !strings.Contains(err.Error(), "ssh alias or host") || cmd.ran("task ") {
		t.Errorf("a builder ssh would read as an option must be refused: %v", err)
	}
}

func TestAPushThatBuildsHereStartsTheBuilderUpLeftAloneAndStillCleansTheFlaggedBoards(t *testing.T) {
	h, cmd, _ := newHost(t, map[string][]string{"app-bricks/tps": {"main"}})
	builderBoard(t, h)
	cmd.answers["docker buildx inspect "+BuilderName] = result{out: "Status: stopped\n"}
	res, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "main"), Targets: []string{"tps"}, SkipWheel: true, Builder: Local})
	if err != nil || res.Error != "" {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	all := strings.Join(cmd.commands, "\n")
	if !cmd.ran("docker buildx inspect --bootstrap "+BuilderName) || !cmd.ran("docker update --restart=no "+builderContainer) || !cmd.ran("task build:containers PUSH=1 -- tps") {
		t.Errorf("the push must start the builder of this machine, without automatic restarts, and build on it:\n%s", all)
	}
	if !cmd.ran(boardEnv + " docker builder prune --force --filter until=72h") {
		t.Errorf("the cleanup covers the flagged board wherever the push built:\n%s", all)
	}
}

func TestABorrowedBoardGetsNothingLeftOnIt(t *testing.T) {
	req := PushRequest{Source: checkout(t, "main"), Targets: []string{"tps"}, SkipWheel: true, Builder: "unoq"}
	held := func(cmd *fakeCommander) {
		cmd.answers["docker image ls"] = result{out: strings.Join([]string{
			"localhost:23456/app-bricks/tps:main",
			"localhost:20001/app-bricks/tps:other",
			"ghcr.io/arduino/app-bricks/tps:main",
		}, "\n")}
	}
	givenBack := []string{unoqEnv + " docker image rm localhost:23456/app-bricks/tps:main", unoqEnv + " docker builder prune --force --all"}

	h, cmd, _ := newHost(t, map[string][]string{"app-bricks/tps": {"main"}})
	builderBoard(t, h)
	_, turns := turnOn(h)
	held(cmd)
	res, err := h.Push(context.Background(), req)
	if err != nil || res.Error != "" || res.BuiltOn != "unoq" || *turns != 0 {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	all := strings.Join(cmd.commands, "\n")
	pushed := slices.Index(cmd.commands, unoqEnv+" docker push localhost:23456/app-bricks/tps:main")
	for _, command := range givenBack {
		if at := slices.Index(cmd.commands, command); pushed < 0 || at < pushed {
			t.Errorf("once pushed, the images it built and its whole build cache must leave a board that is not flagged: %q missing\n%s", command, all)
		}
	}
	if cmd.ran("tps:other") || cmd.ran("rm ghcr.io") || cmd.ran(unoqEnv+" docker builder prune --force --filter") {
		t.Errorf("nothing else on the borrowed board is the tool's to touch, and no later cleanup reaches it:\n%s", all)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --filter until=72h") || cmd.ran(boardEnv+" docker builder prune --force --all") {
		t.Errorf("the flagged board keeps its cache under the 3-day rule:\n%s", all)
	}

	h, cmd, _ = newHost(t, map[string][]string{})
	_, turns = turnOn(h)
	held(cmd)
	cmd.answers["task build:containers"] = result{out: "boom", code: 1}
	res, err = h.Push(context.Background(), req)
	if err != nil || res.Error != "build failed" || *turns != 0 {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	for _, command := range givenBack {
		if !slices.Contains(cmd.commands, command) {
			t.Errorf("a failed build must give the board back as clean: %q missing\n%s", command, strings.Join(cmd.commands, "\n"))
		}
	}
}

func TestPushBuildsOnTheBuilderBoardAndPushesFromItsDocker(t *testing.T) {
	h, cmd, _ := newHost(t, map[string][]string{"app-bricks/python-apps-base": {"feature-x"}, "app-bricks/tps": {"feature-x"}})
	taken, held := builderBoard(t, h)
	// The builder of this machine is not needed when a board builds.
	cmd.answers["docker buildx inspect "+BuilderName] = result{out: "Status: stopped\n"}
	cmd.answers["docker image ls"] = result{out: strings.Join([]string{
		"localhost:23456/app-bricks/python-apps-base:feature-x",
		"localhost:23456/app-bricks/tps:feature-x",
		"localhost:20001/app-bricks/tps:feature-x",
		"localhost:20001/app-bricks/tps:other",
		"localhost:20001/app-bricks/models-downloader:feature-x",
		"ghcr.io/arduino/app-bricks/tps:feature-x",
	}, "\n")}
	res, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "feature/x")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.BuiltOn != "ventunoq" || res.WaitedS != 1.5 || len(res.Images) != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if *taken != 1 || *held != 0 {
		t.Errorf("the push must take one turn on the board and give it back: taken %d, held %d", *taken, *held)
	}
	all := strings.Join(cmd.commands, "\n")
	if !cmd.ran(boardEnv+" REGISTRY=localhost:23456/ IMAGE_TAG=feature-x BASE_IMAGE_VERSION=feature-x") || !cmd.ran("task build:containers --") {
		t.Errorf("the repository task must build on the board's Docker, naming the images after the board's end of the tunnel:\n%s", all)
	}
	if cmd.ran("PUSH=1") || cmd.ran("BUILDX_BUILDER="+BuilderName) {
		t.Errorf("the board's Docker keeps the images, and the builder of this machine stays out of it:\n%s", all)
	}
	for _, ref := range []string{"localhost:23456/app-bricks/python-apps-base:feature-x", "localhost:23456/app-bricks/tps:feature-x"} {
		if !cmd.ran(boardEnv + " docker push " + ref) {
			t.Errorf("%s must be pushed from the board's Docker:\n%s", ref, all)
		}
	}
	if !cmd.ran(boardEnv + " docker image rm localhost:20001/app-bricks/tps:feature-x") {
		t.Errorf("the older copy of an image just built must be dropped on the board:\n%s", all)
	}
	if cmd.ran("tps:other") || cmd.ran("rm localhost:20001/app-bricks/models-downloader") || cmd.ran("rm ghcr.io") {
		t.Errorf("another tag, an image this push did not build and a released image must stay on the board:\n%s", all)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --filter until=72h") || cmd.ran("buildx prune") {
		t.Errorf("a full push must drop the stale cache where the build ran:\n%s", all)
	}
}

func TestPushOfSelectedTargetsOnTheBuilderBoardTrimsItsCacheToo(t *testing.T) {
	h, cmd, _ := newHost(t, map[string][]string{"app-bricks/tps": {"main"}})
	builderBoard(t, h)
	cmd.answers["docker image ls"] = result{out: "localhost:23456/app-bricks/tps:main\n"}
	res, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "main"), Targets: []string{"tps"}, SkipWheel: true})
	if err != nil || res.Error != "" {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	if !cmd.ran("task build:containers -- tps") || !cmd.ran(boardEnv+" docker builder prune --force --filter until=72h") || cmd.ran("image rm") {
		t.Errorf("a push of selected targets builds them, trims the cache of the board and removes no image:\n%s", strings.Join(cmd.commands, "\n"))
	}
}

func TestPushOnTheBuilderBoardReportsWhatWentWrong(t *testing.T) {
	source := checkout(t, "main")
	req := PushRequest{Source: source, Targets: []string{"tps"}, SkipWheel: true}

	h, cmd, _ := newHost(t, map[string][]string{})
	builderBoard(t, h)
	h.Turn = func(context.Context, string, string) (int, float64, func(), error) {
		return 0, 0, nil, errors.New("taking a turn on ventunoq: the board was not free within the wait time")
	}
	if res, err := h.Push(context.Background(), req); err != nil || !strings.Contains(res.Error, "not free") || cmd.ran("task ") {
		t.Errorf("a board that never frees up must be reported and nothing built: %+v %v", res, err)
	}

	h, cmd, _ = newHost(t, map[string][]string{})
	_, held := builderBoard(t, h)
	cmd.answers["task build:containers"] = result{out: "boom", code: 1}
	if res, err := h.Push(context.Background(), req); err != nil || res.Error != "build failed" || cmd.ran("docker push") || *held != 0 {
		t.Errorf("a failed build must be reported, push nothing and give the board back: %+v %v", res, err)
	}

	h, cmd, _ = newHost(t, map[string][]string{})
	builderBoard(t, h)
	cmd.answers["docker image ls"] = result{out: "localhost:20001/app-bricks/tps:main\n"}
	if res, err := h.Push(context.Background(), req); err != nil || !strings.Contains(res.Error, "left no image tagged main on ventunoq") || cmd.ran("image rm") {
		t.Errorf("a build that left nothing must say so and remove nothing: %+v %v", res, err)
	}

	h, cmd, _ = newHost(t, map[string][]string{})
	builderBoard(t, h)
	cmd.answers["docker image ls"] = result{out: "localhost:23456/app-bricks/tps:main\n"}
	cmd.answers["docker push"] = result{out: "denied", code: 1}
	if res, err := h.Push(context.Background(), req); err != nil || res.Error != "push failed" {
		t.Errorf("a failed push must be reported: %+v %v", res, err)
	}
}

func TestTheBuilderBoardPushesThroughItsTunnelButNeverDeletes(t *testing.T) {
	h, cmd, reg := newHost(t, map[string][]string{"app-bricks/tps": {"main"}})
	builderBoard(t, h)
	cmd.answers["docker image ls"] = result{out: "localhost:23456/app-bricks/tps:main\n"}
	end := ""
	h.Turn = func(_ context.Context, _, hostPort string) (int, float64, func(), error) {
		end = "http://127.0.0.1:" + hostPort
		for _, method := range pushMethods {
			req, _ := http.NewRequest(method, end+"/v2/app-bricks/tps/blobs/uploads/", strings.NewReader("{}"))
			// The board names the registry after its own end of the tunnel.
			req.Host = "localhost:23456"
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode == http.StatusMethodNotAllowed {
				t.Errorf("%s from the builder board must reach the registry: %v %v", method, resp, err)
				continue
			}
			resp.Body.Close()
		}
		req, _ := http.NewRequest(http.MethodDelete, end+"/v2/app-bricks/tps/manifests/main", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("a delete from the builder board must be refused: %v %v", resp, err)
		} else {
			resp.Body.Close()
		}
		return 23456, 0, func() {}, nil
	}
	if res, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "main"), Targets: []string{"tps"}, SkipWheel: true}); err != nil || res.Error != "" {
		t.Fatalf("unexpected result: %+v %v", res, err)
	}
	if len(reg.deleted) != 0 {
		t.Errorf("a refused delete must never reach the registry: %v", reg.deleted)
	}
	for _, method := range pushMethods {
		if !slices.Contains(reg.asked, method+" localhost:23456") {
			t.Errorf("the registry must see %s asked of the board's end of the tunnel, the host its upload URLs are built from: %v", method, reg.asked)
		}
	}
	if _, err := http.Get(end + "/v2/"); err == nil {
		t.Error("the tunnel end must close with the push")
	}
}

func TestUpAndDownTrimTheCacheOfTheBuilderBoardAndLeaveTheBuilderOfThisMachineAlone(t *testing.T) {
	h, cmd, _ := newHost(t, map[string][]string{})
	builderBoard(t, h)
	cmd.down()
	cmd.answers["docker builder prune"] = result{out: "Total:\t1.2GB\n"}
	trim := boardEnv + " docker builder prune --force --filter until=72h"
	st, err := h.Up(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmd.commands, "\n")
	if !cmd.ran("docker start arduino-test-buddy-registry") || cmd.ran("--bootstrap") || cmd.ran("buildx create") || cmd.ran("buildx prune") {
		t.Errorf("up must start the registry and leave the builder of this machine alone:\n%s", all)
	}
	if !cmd.ran("docker update --restart=no arduino-test-buddy-registry") || cmd.ran("buildx_buildkit") {
		t.Errorf("only the registry is the tool's to keep from restarting:\n%s", all)
	}
	if !slices.Equal(st.BuilderBoards, []string{"ventunoq"}) || st.Trimmed != "1.2GB on ventunoq" || st.Skipped != "" || !cmd.ran(trim) {
		t.Errorf("up must name the board that builds and trim its cache: %+v\n%s", st, all)
	}
	delete(cmd.answers, "docker ps")
	cmd.commands = nil
	if st, err = h.Status(context.Background()); err != nil || !st.Up() || st.Builder != Stopped || cmd.ran("DOCKER_HOST") {
		t.Errorf("the tool is up once the registry runs, and the status never reaches the board: %+v %v", st, err)
	}
	if st, err = h.Down(context.Background()); err != nil || st.Trimmed != "1.2GB on ventunoq" || !cmd.ran(trim) || cmd.ran("buildx prune") {
		t.Errorf("down must trim the cache of the board: %+v %v\n%s", st, err, strings.Join(cmd.commands, "\n"))
	}
}

// staleOnBoard gives h a builder board holding the stale tag forgotten under two tunnel ports and the fresh tag kept under the port of the next turn.
func staleOnBoard(t *testing.T) (*Host, *fakeCommander, *fakeRegistry) {
	h, cmd, reg := newHost(t, map[string][]string{"app-bricks/tps": {"forgotten", "kept"}})
	builderBoard(t, h)
	pushedAgo(t, h, "app-bricks/tps", "forgotten", 30*24*time.Hour)
	pushedAgo(t, h, "app-bricks/tps", "kept", time.Hour)
	cmd.answers["docker image ls"] = result{out: strings.Join([]string{
		"localhost:20001/app-bricks/tps:forgotten",
		"localhost:20002/app-bricks/tps:forgotten",
		"localhost:23456/app-bricks/tps:kept",
		"localhost:20001/app-bricks/models-downloader:forgotten",
		"ghcr.io/arduino/app-bricks/tps:forgotten",
	}, "\n")}
	return h, cmd, reg
}

// boardImagesRemoved is the one removal a dropped tps:forgotten asks of the board: its copies under every tunnel port, and nothing the registry did not drop.
const boardImagesRemoved = boardEnv + " docker image rm localhost:20001/app-bricks/tps:forgotten localhost:20002/app-bricks/tps:forgotten"

func TestAStaleTagIsDroppedFromTheBuilderBoardTooByUpDownAndAPush(t *testing.T) {
	drops := map[string]func(*Host) ([]string, error){
		"up": func(h *Host) ([]string, error) {
			st, err := h.Up(context.Background())
			return st.Dropped, err
		},
		"down": func(h *Host) ([]string, error) {
			st, err := h.Down(context.Background())
			return st.Dropped, err
		},
		"push": func(h *Host) ([]string, error) {
			_, err := h.Push(context.Background(), PushRequest{Source: checkout(t, "kept"), Targets: []string{"tps"}, SkipWheel: true})
			return []string{"forgotten"}, err
		},
	}
	for name, drop := range drops {
		h, cmd, reg := staleOnBoard(t)
		dropped, err := drop(h)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		all := strings.Join(cmd.commands, "\n")
		if !slices.Equal(reg.deleted, []string{"app-bricks/tps:forgotten"}) || !slices.Equal(dropped, []string{"forgotten"}) {
			t.Errorf("%s must drop the stale tag from the registry: %v %v", name, reg.deleted, dropped)
		}
		if !slices.Contains(cmd.commands, boardImagesRemoved) {
			t.Errorf("%s must remove the stale tag from the board, and only it:\n%s", name, all)
		}
	}
}

// away makes the builder board stop answering.
func away(cmd *fakeCommander) {
	cmd.answers["docker version"] = result{out: "ssh: connect to host ventunoq port 22: Operation timed out", code: 255}
}

func TestNothingIsCleanedWhileTheBuilderBoardIsAway(t *testing.T) {
	h, cmd, reg := staleOnBoard(t)
	away(cmd)
	st, err := h.Up(context.Background())
	if err != nil {
		t.Fatalf("up must work with the board off: %v", err)
	}
	all := strings.Join(cmd.commands, "\n")
	if len(reg.deleted) != 0 || len(st.Dropped) != 0 || cmd.ran("image rm") || cmd.ran("builder prune") || cmd.ran("garbage-collect") {
		t.Errorf("the board keeps its cache and the registry the tags the board still holds, for the next attempt: %v %v\n%s", reg.deleted, st.Dropped, all)
	}
	skipped := "it keeps its build cache and its images, and the registry its tags: ventunoq: ssh: connect to host ventunoq port 22: Operation timed out"
	if len(st.Tags) != 2 || !strings.Contains(st.Skipped, skipped) {
		t.Errorf("the status must still list the stale tag and say why nothing was cleaned: %+v", st)
	}
	if st, err = h.Down(context.Background()); err != nil || len(reg.deleted) != 0 || !strings.Contains(st.Skipped, skipped) || cmd.ran("builder prune") || !cmd.ran("docker stop "+RegistryName) {
		t.Errorf("down must stop the registry, clean nothing and say why: %+v %v", st, err)
	}
}

func TestPruneTagRemovesItFromTheBuilderBoardToo(t *testing.T) {
	h, cmd, reg := staleOnBoard(t)
	if _, err := h.Prune(context.Background(), PruneRequest{Tag: "forgotten"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reg.deleted, []string{"app-bricks/tps:forgotten"}) || !slices.Contains(cmd.commands, boardImagesRemoved) {
		t.Errorf("the tag must go from the registry and from the board: %v\n%s", reg.deleted, strings.Join(cmd.commands, "\n"))
	}

	h, cmd, reg = staleOnBoard(t)
	away(cmd)
	if _, err := h.Prune(context.Background(), PruneRequest{Tag: "forgotten"}); !errors.Is(err, errBoardAway) || len(reg.deleted) != 0 {
		t.Errorf("with the board away the prune must fail and delete nothing: %v %v", err, reg.deleted)
	}
}

func TestPruneEmptiesTheCacheOfThisMachineAndOfTheBuilderBoards(t *testing.T) {
	h, cmd, _ := newHost(t, map[string][]string{})
	builderBoard(t, h)
	if _, err := h.Prune(context.Background(), PruneRequest{Cache: true}); err != nil {
		t.Fatal(err)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --all") || !cmd.ran("docker buildx prune --builder "+BuilderName+" --force --all") {
		t.Errorf("the cache must go from the builder board and from the running builder of this machine:\n%s", strings.Join(cmd.commands, "\n"))
	}
	cmd.commands = nil
	cmd.answers["docker buildx inspect "+BuilderName] = result{out: "Status: stopped\n"}
	if _, err := h.Prune(context.Background(), PruneRequest{Cache: true}); err != nil || !cmd.ran(boardEnv+" docker builder prune --force --all") || cmd.ran("buildx prune") {
		t.Errorf("a stopped builder of this machine must stay stopped: %v\n%s", err, strings.Join(cmd.commands, "\n"))
	}
	cmd.commands = nil
	away(cmd)
	if _, err := h.Prune(context.Background(), PruneRequest{Cache: true}); !errors.Is(err, errBoardAway) || cmd.ran("builder prune") {
		t.Errorf("with the board away the prune must fail: %v", err)
	}
}

func TestWithSeveralBuilderBoardsATagGoesOnlyWhenEveryOneAnswers(t *testing.T) {
	two := func() (*Host, *fakeCommander, *fakeRegistry) {
		h, cmd, reg := staleOnBoard(t)
		boards(t, h, "boards:\n  - ssh:\n      alias: ventunoq\n    builder: true\n  - ssh:\n      alias: unoq\n    builder: true\n")
		return h, cmd, reg
	}
	h, cmd, reg := two()
	st, err := h.Up(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmd.commands, "\n")
	if !slices.Equal(reg.deleted, []string{"app-bricks/tps:forgotten"}) || !slices.Contains(cmd.commands, boardImagesRemoved) || !cmd.ran(unoqEnv+" docker image rm localhost:20001/app-bricks/tps:forgotten") {
		t.Errorf("a stale tag must leave the registry and every flagged board: %v\n%s", reg.deleted, all)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --filter until=72h") || !cmd.ran(unoqEnv+" docker builder prune --force --filter until=72h") || st.Skipped != "" {
		t.Errorf("every flagged board must have its cache trimmed: %+v\n%s", st, all)
	}

	h, cmd, reg = two()
	cmd.answers[unoqEnv+" docker version"] = result{out: "ssh: connect to host unoq port 22: Operation timed out", code: 255}
	if st, err = h.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	all = strings.Join(cmd.commands, "\n")
	if len(reg.deleted) != 0 || cmd.ran("image rm") || !strings.Contains(st.Skipped, "unoq: ssh: connect to host unoq") || strings.Contains(st.Skipped, "ventunoq:") {
		t.Errorf("with one board away no tag goes, and up names that board: %v %+v\n%s", reg.deleted, st, all)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --filter until=72h") || cmd.ran(unoqEnv+" docker builder prune") {
		t.Errorf("the board that answers still has its cache trimmed:\n%s", all)
	}
	if _, err := h.Prune(context.Background(), PruneRequest{Tag: "forgotten"}); !errors.Is(err, errBoardAway) || len(reg.deleted) != 0 {
		t.Errorf("a prune must fail while one flagged board is away: %v %v", err, reg.deleted)
	}
}

func TestPruneAllRemovesEveryTagFromTheBuilderBoardOrNothingWhileItIsAway(t *testing.T) {
	h, cmd, _ := staleOnBoard(t)
	away(cmd)
	if _, err := h.Prune(context.Background(), PruneRequest{All: true}); !errors.Is(err, errBoardAway) || cmd.ran("docker rm") || cmd.ran("builder prune") {
		t.Errorf("with the board away nothing goes: %v\n%s", err, strings.Join(cmd.commands, "\n"))
	}
	if _, err := os.Stat(h.tagFile("app-bricks/tps", "forgotten")); err != nil {
		t.Errorf("the registry folder is the record of what the board holds and must stay: %v", err)
	}

	h, cmd, _ = staleOnBoard(t)
	if _, err := h.Prune(context.Background(), PruneRequest{All: true}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmd.commands, "\n")
	if !cmd.ran(boardEnv+" docker image rm localhost:20001/app-bricks/tps:forgotten localhost:20002/app-bricks/tps:forgotten localhost:23456/app-bricks/tps:kept") || cmd.ran("rm ghcr.io") || cmd.ran("models-downloader") {
		t.Errorf("every tag of the registry must leave the board, and nothing else:\n%s", all)
	}
	if !cmd.ran(boardEnv+" docker builder prune --force --all") || !cmd.ran("docker rm -f "+RegistryName) || !cmd.ran("docker buildx rm "+BuilderName) {
		t.Errorf("everything the tool created goes, here and on the builder board:\n%s", all)
	}
	if _, err := os.Stat(h.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder must go last: %v", err)
	}
}
