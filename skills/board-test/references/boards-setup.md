# Boards setup

## No board in `boards.yaml`

When `~/.config/arduino-test-buddy/boards.yaml` is missing or lists no board:

- With a human to answer, ask for the model among the `id`s of `boards/*.yaml`, the SSH alias or `user@host`, the RAM variant when the model has several, and the peripherals at hand. Remind them the alias needs a key the board accepts, since the tool cannot answer a password prompt: an `IdentityFile` in `~/.ssh/config` whose public key is in the board's `~/.ssh/authorized_keys`, for example through `ssh-copy-id <alias>`. Confirm the board answers with `board_preflight`, then offer to add the entry to the file and write it only on a yes. Write `ssh.alias`, or `ssh.host` with `ssh.user`, never `key` or `password`: the tool runs ssh without prompts and passes neither.
- Without one, as a subagent or an unattended run, stop before any board call and report the missing file with its path, the example to copy and the key the alias needs.

## Board descriptors

`boards/*.yaml` describe board models: features with their `check` commands, `platform_key` selecting the `brick_compose.<platform_key>.yaml` variant, storage thresholds. Add a model by copying `boards/TEMPLATE.yaml` in the `arduino-test-buddy` repository, under `skills/board-test/boards/`: an installed copy is replaced on update. Record only verified facts, with the `scouted` date.
