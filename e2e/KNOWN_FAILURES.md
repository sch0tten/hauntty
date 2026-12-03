# Known failures

Cases the suite keeps running although they fail. Each is registered in
`e2e_test.go` with `s.runCase(name, pointer, …)` instead of `s.run(name, …)`:
a failure is reported as `KNOWN-FAIL` and does not fail the run; a pass is
reported as `XPASS` and does, so the entry here and the marker there get
removed together.

No case is registered as a known failure.

To reproduce a failure by hand, leave an estate up with `E2E_KEEP=1
e2e/run.sh` and open a shell in its client container, with the engine the
run used (`docker` if it is installed, else `podman`; `CONTAINER_ENGINE`
overrides):

    ${CONTAINER_ENGINE:-docker} exec -it -u ops -w /work -e HOME=/home/ops hauntty-e2e-client bash

## Found by the suite and fixed

Their cases run as ordinary cases.

- `exec/deadline-ends-the-command-line`: at a `-t` deadline the daemon
  signalled the command's foreground process group, and the session's shell
  went on with the next statement of the same command line: `sleep 61;
  touch …; echo after-deadline` with `-t 2` touched the file, printed
  `after-deadline` and recorded rc 0, and a `run` row said "stopped at the
  deadline" while the statements after the stopped one ran. The command
  runs in the session's shell itself, so that `cd` and `export` persist,
  and a group signal ends only the job in the foreground. The daemon now
  freezes the shell, ends the line's processes (the forks of the shell at
  once, the rest SIGTERM then SIGKILL), and interrupts the shell, which
  abandons the rest of the line; the wrapper's prompt hook records the
  stop's exit code (`internal/daemon/stop.go`).

- `exec/deadline-on-builtin-record`: after a `-t` deadline on a shell builtin
  (`read`), the session's shell stayed redirected onto that command's record.
  The terminal copy of every later command was appended to the record of the
  command that had timed out, the shell's prompt and the echo of the wrapper
  being sourced again were counted as that command's stderr, and `peek` and
  `attach` showed nothing for the rest of the session. The wrapper pointed
  the shell's own stdout and stderr at the record with `exec` and restored
  them after the command; the interrupt ended the wrapper before the
  restore. A command now runs with redirections of its own, which bash undoes
  when the command is interrupted, and the wrapper opens the shell's
  descriptors on its terminal again after every command
  (`internal/daemon/wrapper.go`, `wrapperScript`).
- `inventory/attribution-gap-is-named`: where `ss -p` ran but could not read
  other users' processes, the census listed a listener without its process
  and said nothing. The ports source now carries a note.
- `skew/upgrade-stdout-is-parseable`: `connect --upgrade` and `upgrade --yes
  --json` printed a cleanup line on stdout ahead of their own output.
