# Operations and their guarantees

The operations split by where they run. `up`, `down`, `status`, `push` and `prune` act on the developer machine and need no board, unless a [board builds the images](#building-on-a-board): a `push` and a `prune` then reach it, and so does whatever drops a stale tag. The others target one board (`--board`) and one session, named by the dev image tag (`--tag`). Without a tag the board runs its released stack. Each operation returns one result, printed as text or as JSON with `--format json`, and the MCP tools return the same result as structured content.

## Rules every board operation follows

- **Sessions take turns.** `run` and `cleanup` hold the board for their whole duration, queueing for up to `--wait` (default 30 minutes) while another session holds it, and report how long they waited. The turn is an `flock` on the board held by an ssh session whose input the tool owns, so it ends when the tool exits for any reason, `kill -9` included. When that input closes, the board side also ends its own SSH session, which drops any connection the board's Docker still keeps open through the tunnel; on a VENTUNO Q nothing of a killed session remained 3 seconds later.
- **One App CLI at a time.** Every `arduino-app-cli` call runs under `flock -w 900 /tmp/arduino-test-buddy.lock`, since the CLI corrupts the board when run twice. A CLI typed in a shell on the board, or through `shell`, bypasses the lock.
- **Session names.** A session has a name: the one given with `--session`, else the tag, else `released`. A name is lower case letters and digits, in groups joined by one `-`; a tag used as the name is written that way. A local test app is stored on the board as `bt-<session>_<name>`, so sessions with different names never collide on or remove each other's apps, also when one name starts with the other, such as `qa` and `qa-1`. Sessions with the same name on one board are one session: they share its apps, and either one's `run` restarts them and `cleanup` removes them. So sessions that share a tag, or run the released stack, need a name each to work at the same time. The images and the assets folder still belong to the tag: when two sessions share a tag on a board, the cleanup of one removes them and the next run of the other pulls again. Apps named `bt-*` by hand, or left by a version up to 0.8.0, which named them `bt-<tag>-<name>`, need `cleanup --app <name>`.
- **What a turn does not cover.** `run --keep` leaves the app running after the turn ends, so the next session may start apps beside it. A session killed while it queues leaves its `ssh` waiting until the board frees up or the wait expires; it then takes the board for an instant and exits.
- **Dev variables only where they belong.** Calls that run apps carry `DOCKER_REGISTRY_BASE` and `DOCKER_PYTHON_BASE_IMAGE`; cleanup calls never do, since any call carrying them recreates the assets folder of the tag.

## push

Builds on the developer machine from an `app-bricks-py` checkout, picked in this order: the one given with `--source`; the current folder, when it is a checkout; the one set as `source` in `~/.config/arduino-test-buddy/config.yaml`. The current folder comes before the config file so a session inside a worktree builds that worktree, and the config file serves the sessions started anywhere else. The result names the checkout that was built. The build goes through the repository's own `task build:bricks` and `task build:containers PUSH=1`, on the tool's dedicated builder, which pushes straight into the registry. Nothing lands in Docker's own image store on the developer machine. Whether the checkout is a worktree is the caller's choice; the tool never creates one.

By default every container is built and pushed, so nothing a brick's compose files name can be missing on any board, and at the end the build cache and the tags no push used for 3 days are dropped. `--targets` narrows the build, and the push ends the same way. Unchanged layers come from the cache, so a Python-only change rebuilds the wheel layer and little else.

The result lists every image the registry holds under the tag after the push, so a narrowed push also shows what an earlier full push of the tag left. When the wheel build, the image build or the push to the registry fails, the result names the failed step with its output and the command exits with code 1. Every image carries the commit it was built from in its `org.opencontainers.image.revision` label, with a `-dirty` suffix for an unclean tree. The tag defaults to the branch name made safe for an image tag; a detached HEAD uses `bt-<worktree folder>`, so parallel worktrees at the same commit never share a tag.

### Building on a board

Flag a board with `builder: true` in `~/.config/arduino-test-buddy/boards.yaml` and pushes build the images on that board instead of on the developer machine; without a flagged board nothing changes. It is for a machine that cannot build them, such as one behind a proxy that inspects TLS: the downloads inside the build steps do not trust the proxy's certificates, and a board is not behind it.

```yaml
boards:
  - board: ventuno-q
    ssh:
      alias: ventunoq
    builder: true
```

A push builds in the first place that applies:

1. `push --builder <board>` builds on that board, given as an SSH alias or `user@host`; `push --builder local` builds on the developer machine.
2. The first board flagged `builder: true` in the boards file.
3. The developer machine.

`--builder` is about where the images are built; `--board` stays the board to test on, and a push does not read it. Several boards can be flagged: the first in the file builds by default, the others build when `--builder` names them, and the tool maintains the disk of all of them. The tool never picks a board by how busy it is.

A board named with `--builder` that is not flagged is borrowed. No later cleanup knows about it, so the push itself removes the images it built and empties the board's build cache, also when the build fails or is interrupted. Each push on a borrowed board therefore builds from scratch, and a run on it pulls the images like on any other board. Flag the board to keep the cache and the images between pushes.

The wheel is still built on the developer machine. The push then takes the session's turn on the builder board, as a `run` does, and runs the repository's `task build:containers` against the board's Docker over SSH, so the build reads the checkout from the developer machine and downloads everything on the board. The images land in the board's Docker, and each one is pushed from there into the registry on the developer machine, through the tunnel of the turn. The result names the board as `built_on` and says how long the push waited for it.

- **Every other board pulls as before.** The registry holds the same images whoever built them, so one push still serves several boards.
- **A run on the board that built the tag transfers nothing**, when that board is flagged. It asks the registry for the tag, gets the digest its Docker already holds, and finds every layer there.
- **The builder board can push, never delete.** For the length of the push, its end of the tunnel accepts uploads; deletes are refused. A board that only runs apps reaches the registry for pulls only.
- **One copy of the tag stays on the builder board.** Each push names its images after a fresh tunnel port, then drops the copies of the same images that an earlier push or run of the tag left under other ports. A copy a container still uses is refused by Docker and stays until `cleanup`.
- **A tag leaves the flagged boards when it leaves the registry.** `prune --tag` and the 3 days rule remove the tag's images from the Docker of every flagged board first, then from the registry, so both ways of building give the disk back by the same rules. An image a container still uses stays until `cleanup`.
- **One cleanup covers the developer machine and every flagged board**, wherever the last push built. `up`, `down` and every push drop the build cache no push used for 3 days on each of them, and `prune --cache` empties it on each of them.
- **No tag is dropped while a flagged board is away.** When a board does not answer within 30 seconds, it keeps its build cache and the registry keeps the tags, as the record of what the board may hold: `prune` fails before removing anything, and `up`, `down` and `push` still trim the cache of the places that answer, say which board was away and leave the tags to the next `up`, `down` or `push`.
- **The board needs the containerd image store**, as on a VENTUNO Q. The build attaches an SBOM to each image, which the classic image store cannot hold: on a UNO Q the build fails at once with `Attestation is not supported for the docker driver`.
- **`up`, `down` and `status` work while the boards are off.** `status` never contacts them and lists the flagged boards; `up` and `down` contact them for the cleanup only. With a flagged board `up` starts only the registry: a push that builds on the developer machine starts its builder by itself, `down` stops it, and `prune --all` removes it.

## up, down, status

The tool runs two containers on the developer machine: the registry the boards pull from and the builder, which buildx runs in its own container. Nothing runs until `up`, and neither container restarts with Docker or after a reboot.

- `up` creates what is missing and starts what is stopped, waits until the registry answers, then drops the build cache and the tags no push used for 3 days. With a board flagged as builder it leaves the builder alone, see [Building on a board](#building-on-a-board).
- `down` waits for running pushes, prunes and board runs to end, drops the build cache and the tags no push used for 3 days, then stops both. The rest of their data stays for the next `up`.
- `status` reports both states, the registry folder and its size, the build cache size, and every tag with its images and last push time, oldest first, marking tags not pushed for 3 days as stale: the next `up`, `down` or `push` drops them. It reads the tags from the registry folder, so it works while the tool is down, and it starts nothing.

A tag lives 3 days from its last push. Only a push dates it: a board run does not, so a tag still in use after 3 days needs a new push, which rebuilds little while its cache is warm. `up` and `down` report the tags they dropped.

`push`, `prune --tag` and `prune --cache` need the tool up, and so does a `run` that pulls from the host registry; while it is down they fail at once and ask for `up`, before taking a turn on any board. See [disk.md](disk.md).

## prune

Gives back disk on the developer machine, after running pushes and board runs end. `--tag` deletes the tag's images, from the Docker of the boards flagged as builder too, and frees the layers no other tag uses, ahead of the 3 days after which the tool drops it by itself; `--cache` empties the build cache of the developer machine and of those boards; `--all` removes the registry container, its folder and the builder with its cache, and on those boards the images of every tag and the build cache. It touches nothing outside the tool's registry, folder and builder, and on those boards their build cache and the images of the pruned tags.

## pick

Chooses the board a session works on among boards that all fit it, so sessions started at the same time spread over the boards instead of queueing on one. The caller lists the candidates, preferred first, since only the caller knows which boards have the hardware a test needs:

```console
$ arduino-test-buddy --session qa-camera pick unoq-1 unoq-2 unoq-3
board: unoq-2  session: qa-camera
  unoq-1  other sessions: qa-audio
  unoq-2  other sessions: none
  unoq-3  other sessions: none
work with: --board unoq-2 --session qa-camera
```

It picks the board the session is already on, else the one with the fewest other sessions, the first of the list among equals, and records the session there. The session then passes that board to every later call, as it passes its tag and name: the tool keeps no session state on the developer machine.

- **A record never holds a board.** It is an empty file on the board, `bt-<session>.session`, that only orders the candidates of a later pick. `pick` never waits and never refuses: with every board busy it returns the least busy one, and the sessions on it take turns as ever.
- **A record cannot go stale for long.** It counts for one hour from the session's last `pick` or `run` on the board, each `run` renews it, `cleanup` removes it, and a `pick` or `run` on the board deletes the records older than that. A session that died without a cleanup stops counting an hour later.
- **Every session counts, picked or not.** A session sent to a board with `--board` is recorded there by its first `run`.
- **Two sessions never take the same free board.** The records of a board are read and written under a lock on the board, and a board another session took since the first look is left to that session.
- **A board that does not answer is left out** and named in the result; `pick` fails only when no candidate answers.

## preflight

One round trip returning the board state as facts: hostname, CLI version, free disk, kernel version, the sessions working on the board, apps, app folders, containers, images, which images of the tag the board already pulled, models, assets folders, video devices and audio cards.

## examples

Lists the shipped examples of a brick, named by the brick id (`video_object_detection`) or its folder, with the `examples:<path>` name `run` takes and whether the example has a sketch, which flashes the MCU.

## run

Takes `examples:<path>` for a shipped example, `user:<name>` or a bare name for an app on the board, stored as `bt-<session>_<name>` so sessions with different names never collide, or `host:<folder>` for an app folder on this machine, copied to the board first under its folder name. It holds the host registry so a `down` waits for the run, waits for the session's turn, opens a tunnel from the board's loopback to a view of the host registry that serves pulls only, on a fresh port, so the board can pull but nothing on it can push or delete, starts the app or example, polls the log and the container state, and stops the app unless asked to keep it running. The board pulls only the images the app's compose files name. The result is the evidence of the run:

- The log of this run only, cut at the last `App is starting` line, so an old traceback never shadows a healthy restart.
- The images the start added to the board besides the session's dev images, such as the database a brick runs. They are recorded on the board for the session, so `cleanup` removes them and leaves the ones the board held before.
- Each container with its image, the revision label the image was built from and, for the dev images, the digest the board holds. The dev images whose digest is not the one the host registry serves for the tag are listed apart: a swapped image, or one the App CLI did not pull again.
- Whether the marker appeared, the run timed out, or the app exited first; a crash returns its traceback at once instead of after the timeout.
- On a failed start, the start output and the brick variables it asked for.
- How long the session waited for the board.

A session's own test app is restarted rather than started, so one left running by a killed session or by `--keep` never blocks the next run; an example already running is reported instead, since it may belong to another session. Test apps default to the `BOARD-TEST SUMMARY` marker, shipped examples to the framework's `App started` line; `--marker` takes any regex for a stronger line. An example with a sketch is refused unless `--allow-flash` is given. A first start that pulls a runner image can take minutes.

## logs, exec, shell

`logs` returns the app log cut to the last run, or whole with `--all`. `exec` runs a shell command inside a container of the board, `shell` on the board's host OS; both return stdout, stderr and the exit code. Neither is meant for `arduino-app-cli`, which must stay under the lock. None of them takes a turn.

## cleanup

Waits for the session's turn, then removes in this order and only this: the session's `bt-<session>_*` apps and their folders through `app destroy`, found by folder since the CLI names apps after their folders; the containers with their volumes and the networks of those apps and of the named brick's examples, except an example another session kept running, which is reported; the images of the tag pulled on the board, under any tunnel port; the other images the session's runs recorded as pulled by its apps, then their record; the assets folder of the tag; the record that the session works on the board, last. An image a container outside the session uses is refused by Docker: it stays, with its record, and is reported. Without a tag the session is the released stack: its record then names the release images its runs pulled, and they go too.

Data written inside shipped example folders is reported, never deleted, since it sits among shipped files. The result lists every step with its output and ends with what the board still holds. `--dry-run` prints the plan without running it. The host registry is untouched: one tag serves every board, so `prune --tag` handles it once the last board is clean, and the tool drops it by itself 3 days after its last push.

### Emergency cleanup

`cleanup --all` gives back everything a board used only for tests can spare, whatever session it belongs to. It is for a board that is out of disk, not for the end of a session. It waits for a turn, then removes in this order: every `bt-*` app and its folder through `app destroy`; every container with its volumes, running ones included; every image and network; every volume; the whole build cache; the assets folders the installed release does not ship; the records of pulled images; the downloaded models. The released images and the models are downloaded again by the first app that needs them, and the next push builds from scratch.

- **A person approves it.** The command prints its plan, with how much the images, the build cache and the models hold, then asks to type the board name. It refuses to run when its input is not a terminal, and no flag skips the question, so no script and no agent can approve it. It is not an MCP tool.
- **`--dry-run` prints the plan only**, from anywhere.
- **What it never touches:** the apps in `ArduinoApps` not named `bt-*`, the files of the home folder, the data runs wrote inside shipped example folders, and what needs root, such as the system journal and the package cache, for which it prints the commands.
