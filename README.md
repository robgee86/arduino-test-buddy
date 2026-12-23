# arduino-test-buddy

Test App Bricks on a real Arduino board from your machine. One binary, two faces: a CLI for you and CI, an MCP server for Claude Code and other agents. Same operations, same structured results.

It replaces the SSH juggling of a board test session with a handful of calls that cannot step on each other. Images are built once, on your machine or on a board, and pushed to a registry on your machine; each board pulls only what its apps use, through a tunnel that lives for one run. Sessions sharing a board take turns, every `arduino-app-cli` call is serialized, logs come back cut to the current run, and cleanup removes only what the session created. Nothing runs in the background: `up` starts the tool's two containers, the registry and the builder, and `down` stops them. Everything it keeps on your machine is one folder and one builder, both removable with one command.

## Install

Needs macOS or Linux, Docker with buildx, [Task](https://taskfile.dev), uv, and an SSH alias for each board in `~/.ssh/config`. Windows works through WSL; native Windows is experimental, see [docs/development.md](docs/development.md#windows).

For Claude Code, install the plugin and nothing else. It adds the MCP server and the `board-test` skill, and it fetches the program of its own version from the release the first time the server starts. The skill holds the test workflow and loads only when a board test is asked for, so it costs no context the rest of the time. The [arduino-claude-plugins](https://github.com/robgee86/arduino-claude-plugins) catalog offers it:

```console
$ claude plugin marketplace add robgee86/arduino-claude-plugins
$ claude plugin install arduino-test-buddy@arduino-claude-plugins
```

For the CLI, or for any other agent, install the program yourself, from a [release](https://github.com/robgee86/arduino-test-buddy/releases) or with Go 1.26:

```console
$ go install github.com/robgee86/arduino-test-buddy/cmd/arduino-test-buddy@latest
```

Another agent then takes the two parts by hand: register `arduino-test-buddy mcp` as a stdio MCP server and copy [skills/board-test](skills/board-test) into its skills folder. Either way, describe your boards once in `~/.config/arduino-test-buddy/boards.yaml`, starting from [boards.example.yaml](skills/board-test/boards.example.yaml). See [docs/mcp.md](docs/mcp.md).

## Quickstart

From an `app-bricks-py` checkout of the branch to test:

```console
$ arduino-test-buddy up                                          # start the registry and the builder
$ arduino-test-buddy push                                        # wheel + every image, pushed to the registry on this machine; prints the tag
$ arduino-test-buddy --board ventunoq --tag my-branch preflight  # disk, CLI, apps, images, devices, as facts
$ arduino-test-buddy --board ventunoq --tag my-branch run host:./bt-mytest
$ arduino-test-buddy --board unoq --tag my-branch run host:./bt-mytest      # same images, another board
$ arduino-test-buddy --board ventunoq --tag my-branch examples --brick weather_forecast
$ arduino-test-buddy --board ventunoq --tag my-branch run examples:bricks/arduino/weather_forecast/01_weather_forecast_by_city_example
$ arduino-test-buddy --board ventunoq --tag my-branch cleanup --brick weather_forecast
$ arduino-test-buddy --board ventunoq cleanup --all              # emergency: free everything a test board can spare; asks for the board name
$ arduino-test-buddy --tag my-branch prune                       # give its registry space back now; the tool does it 3 days after the last push
$ arduino-test-buddy down                                        # stop both containers; the data stays for the next up
```

When your machine cannot build the images, for example behind a proxy that inspects TLS, flag a board with `builder: true` in `~/.config/arduino-test-buddy/boards.yaml`: `push` then builds on that board. `push --builder <board>` or `push --builder local` chooses the place for one push, see [docs/operations.md](docs/operations.md#building-on-a-board).

With several boards that fit a test, `pick` chooses the one with the fewest sessions, so sessions started at the same time spread over the boards; sessions that share a tag or run the released stack take a `--session` name each, see [docs/operations.md](docs/operations.md#pick).

`--board`, `--tag` and `--session` can come from `ARDUINO_BOARD`, `ARDUINO_BOARD_TAG` and `ARDUINO_BOARD_SESSION`; `--format json` prints the full result. A test app is a normal app folder whose `main.py` prints `BOARD-TEST PASS|FAIL: <check>` lines and ends with `BOARD-TEST SUMMARY: <passed>/<total>`; `run` returns as soon as that line appears.

## How a session flows

```mermaid
flowchart LR
    subgraph host [Developer machine]
        checkout[(branch checkout)]
        push[push]
        builder[(builder cache)]
        registry[(registry :5005<br/>~/Library/Caches/arduino-test-buddy)]
        run[run / cleanup]
    end
    subgraph boards [Boards, one turn at a time each]
        cli[arduino-app-cli]
        app[app containers]
    end
    checkout --> push
    push -->|wheel + bake| builder
    builder -->|direct push| registry
    run -->|turn + read-only tunnel, for one run| cli
    cli -->|pulls only what the app uses| registry
    cli --> app
    app -->|log of this run, image revision| run
```

Measured on an Apple Silicon Mac: a push of `python-apps-base` takes 2 minutes on an empty build cache and under 3 seconds when nothing changed; on a VENTUNO Q a test app run takes about 50 seconds including the pull.

## Documentation

- [docs/operations.md](docs/operations.md), what each operation does and guarantees, turns and cleanup included
- [docs/disk.md](docs/disk.md), what the tool stores where, and how to get every byte back
- [docs/mcp.md](docs/mcp.md), the MCP tools, the Claude Code plugin and the skill, timeouts and images loaded by hand
- [docs/development.md](docs/development.md), building, testing, CI and releases

## License

GPL-3.0-or-later. See [LICENSE](LICENSE).
