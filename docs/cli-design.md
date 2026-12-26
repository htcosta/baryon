# The command line: how it looks and behaves

What `bunk` prints is decided in one place, the `internal/ui` package, and every command goes through it. This is
the contract; a command that prints in some other way is a bug.

## Two kinds of reader

- **A person at a terminal** gets colour, glyphs (`✔ ✘ ● ○ →`), a spinner while something takes time, a bar for
  downloads, readable summaries (`bunk info`) and a hint under every error.
- **Anything else** (a pipe, a file, a CI log, a script) gets the plain text it always got: `web1: started`, a table
  without glyphs, YAML for `info`, `bunk: message` for an error, and nothing redrawn. Colour never changes what a
  line says, so nothing depends on seeing it.

`ui.UI` carries three independent facts: `Color` (escape codes), `Unicode` (glyphs rather than ASCII) and `Rich`
(stdout is a terminal, so redraw and glyph lines are fine).

| Setting | Effect |
|---|---|
| `--color auto` (default) | colour on a terminal; off with `NO_COLOR` set or `TERM=dumb`; on with `CLICOLOR_FORCE` |
| `--color always` / `never` | decided by the flag (it wins over `NO_COLOR`: it was asked for) |
| UTF-8 in `LC_ALL`, `LC_CTYPE` or `LANG` | glyphs; otherwise `ok`, `fail`, `*`, `->` and a `-\|/` spinner |

## What the colours mean

| Colour | Used for |
|---|---|
| green | running, up, ok, success |
| yellow | stopped, warnings, "applies at the next start" |
| red | failed, crashed, down, errors |
| cyan | something to copy: names, addresses, commands |
| dim | headers, hints, secondary detail, the cause under an error |
| bold | headings, the thing you asked about |

## Errors

An error says what happened, what to do about it, and the underlying cause dimmed under it, so nothing is hidden:

```
✘ the bunk daemon is not running
  → start it: sudo systemctl start bunk
  → or by hand: sudo bunk daemon
  cannot reach the bunk daemon (is it running?): Get "http://bunk/v1/instances": dial unix ...
```

Hints come from `explain` in `internal/cli/report.go` (known failures) and from `withHint` (a command that knows
what to suggest). Exit statuses: 0 done, 1 failed, 2 usage, 3 not found, 4 the daemon cannot be reached; a command
run in a guest exits with the guest command's status.

## Commands

Help is grouped (`bunk --help`): **Everyday** (launch, list, info, ssh, exec, console, start, stop, delete, logs,
top, wait), **Change** (set, disk, nic, snapshot, iso, apply, export) and **Host** (status, image, network, events,
doctor, daemon, config, version, examples). `agent` and `completion` are hidden. Every new command has to be in a
group (a test checks).

- `bunk launch` shows its steps; on a terminal it also waits for the guest's address (`--wait` to do it elsewhere)
  and ends with what to type next.
- `bunk list` shows state with a dot, `-o wide` adds the source; an empty list says how to make one.
- `bunk info` is a readable summary on a terminal and the YAML record elsewhere (`-o text|yaml|json`).
- `bunk delete` asks on a terminal (`--yes` skips it); a script is never asked.
- `bunk ssh NAME [-- cmd]` looks up the address and the image's user. Host keys are not checked, because a VM that
  is deleted and made again comes back with the same address and a new key; `--strict` checks them.
- `bunk wait NAME [--ssh] [--timeout]` blocks until it is up, for scripts.
- `bunk status` is one screen: the daemon, instances by state, networks, and what `doctor` finds wrong.
- `bunk examples` prints recipes; a test checks that every one names a real command.
- Names, and only the right ones (stopped for `start`, running for `stop`), complete in the shell.

## Not done

`top` keeps its own full-screen drawing and `bunk console`, `exec` and `logs` pass the guest's output through
untouched, as they should.
