package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// wrapperReadyTimeout bounds the wait for the shell to confirm that it sourced
// the exec wrapper. It is generous, so that a loaded host is not taken for a
// shell that does not answer.
const wrapperReadyTimeout = 5 * time.Second

func randToken() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// wrapperScript is the shell side of a session: the function every command
// runs through. It is formatted with the session directory, the readiness
// token and the path the token is written to.
//
// What it guarantees, and how:
//
//   - The shell's own stdout and stderr are never pointed at a record. The
//     command runs with redirections that belong to that one command, which
//     bash undoes when the command ends and also when it is interrupted. A
//     redirection of the shell itself (`exec >file`) would outlive an
//     interrupted call: every later command's terminal copy would land in
//     that call's record and the terminal would stay silent.
//   - After every command, and whenever the wrapper is sourced, the shell's
//     stdin, stdout and stderr are opened on its controlling terminal again
//     (__hauntty_tty). That changes nothing unless the command took away
//     what bash needs to undo the redirections: bash parks the redirected
//     descriptors on numbers from 10 up (its manual warns scripts off them),
//     and a script that opens or closes one of those (`exec 10>file`) can
//     leave the shell on the record, or on the stdin payload.
//   - The record files are opened for appending. A background job the
//     command leaves behind keeps the descriptor; because it appends, what
//     it writes after the daemon has rewritten the record (redact.go) lands
//     at the end of the record instead of at the job's old offset.
//   - The stdin payload is opened as the command's stdin and its file is
//     removed before the command starts, so the payload is reachable only
//     through that descriptor, and the descriptor is the command's, not the
//     shell's: it does not stay open after the command.
//   - The command text runs in a function of its own (__hauntty_run), so a
//     `return` in it ends that function with that status and the wrapper
//     still writes the exit code.
//   - Every name the wrapper uses starts with __hauntty_. Shell variables
//     are dynamically scoped: a local called `rc` or `cmd` here would
//     capture the command's own assignment to that name and discard it when
//     the wrapper returns.
//   - Mode "sub" runs the command in a subshell, so an `exit` or a `set -e`
//     failure in it ends the subshell and not the session's shell. That is
//     what `--script` uses.
//   - cwd is written before rc, and rc is renamed into place: a reader that
//     sees rc finds a directory and a whole number. cwd is the first thing
//     written after the command returns, so a daemon that finds it while
//     the shell is frozen knows the command line has ended (stop.go).
//   - A command line the shell abandons (a deadline interrupts it, and an
//     interactive bash that gets SIGINT drops the whole line, this function
//     included) is closed before the next prompt by __hauntty_prompt, run
//     from PROMPT_COMMAND: it writes the cwd the shell is in and the exit
//     code the daemon left in cmd.N/stop (or, without one, the status bash
//     gives the abandoned line). __hauntty_cur names the command in flight;
//     it is a global, so the abandonment does not unwind it. The hook is put
//     back in PROMPT_COMMAND before every command, ahead of the caller's own.
//   - When the wrapper reaches its end and finds cmd.N/stop, the shell did
//     not abandon the line: the line has its own SIGINT trap. Inline, the
//     statements after the stopped one ran, and that is recorded (went-on).
//     In a subshell (mode "sub") the line was the subshell, which the stop
//     ended: nothing went on, and the stop's exit code is recorded.
//   - The session directory, the token and the ready file go into the script
//     as single-quoted shell words (shellQuote), so a base directory with a
//     space, a $, a backtick or a quote in its name is taken as it is, never
//     expanded or split. Go's %q is not shell quoting: it makes a
//     double-quoted string, in which bash still expands $ and backticks.
const wrapperScript = `__hauntty_dir=%s

__hauntty_run() {
    eval "$__hauntty_cmd"
}

__hauntty_tty() {
    exec 0</dev/tty 1>/dev/tty 2>/dev/tty
}
__hauntty_tty

__hauntty_prompt() {
    local __hauntty_st=$?
    if [ -z "${__hauntty_cur-}" ]; then
        return 0
    fi
    local __hauntty_seq="$__hauntty_cur"
    local __hauntty_rec="${__hauntty_dir}/cmd.${__hauntty_cur}"
    __hauntty_cur=
    if [ -e "${__hauntty_rec}/rc" ]; then
        return 0
    fi
    __hauntty_tty
    pwd > "${__hauntty_rec}/cwd"
    if [ -f "${__hauntty_rec}/stop" ]; then
        read -r __hauntty_st < "${__hauntty_rec}/stop"
    fi
    rm -f "${__hauntty_dir}/cmd.${__hauntty_seq}.pending"
    echo "$__hauntty_st" > "${__hauntty_rec}/rc.tmp" && mv -f "${__hauntty_rec}/rc.tmp" "${__hauntty_rec}/rc"
    echo "### END ${__hauntty_seq} RC=${__hauntty_st} [$(date '+%%Y-%%m-%%d %%H:%%M:%%S')] ###"
    return 0
}

__hauntty_hook() {
    case "${PROMPT_COMMAND-}" in
        *__hauntty_prompt*) ;;
        *) PROMPT_COMMAND="__hauntty_prompt${PROMPT_COMMAND:+; $PROMPT_COMMAND}" ;;
    esac
}
__hauntty_hook

__hauntty_exec() {
    local __hauntty_seq="${1-}"
    local __hauntty_mode="${2-}"
    local __hauntty_quiet="${3-}"
    local __hauntty_rec="${__hauntty_dir}/cmd.${__hauntty_seq}"
    local __hauntty_pending="${__hauntty_dir}/cmd.${__hauntty_seq}.pending"
    local __hauntty_stdin="${__hauntty_dir}/cmd.${__hauntty_seq}.stdin"
    local __hauntty_withdrawn="${__hauntty_dir}/cmd.${__hauntty_seq}.withdrawn"
    local __hauntty_cmd
    local __hauntty_rc
    # The directory is made BEFORE the withdrawal check: a daemon that writes
    # the marker and then finds no directory knows this line has not been
    # reached, so the marker will be seen.
    mkdir -p "${__hauntty_rec}"
    if [ -e "$__hauntty_withdrawn" ]; then
        # Its deadline passed while it waited behind another command. It is
        # recorded as never run; the daemon has already reported it.
        cp "$__hauntty_pending" "${__hauntty_rec}/cmdline" 2>/dev/null
        : > "${__hauntty_rec}/stdout"; : > "${__hauntty_rec}/stderr"
        rm -f "$__hauntty_pending" "$__hauntty_stdin" "$__hauntty_withdrawn"
        pwd > "${__hauntty_rec}/cwd"
        echo -1 > "${__hauntty_rec}/rc.tmp" && mv -f "${__hauntty_rec}/rc.tmp" "${__hauntty_rec}/rc"
        return 0
    fi
    __hauntty_hook
    __hauntty_cur="$__hauntty_seq"
    __hauntty_cmd="$(cat "$__hauntty_pending")"
    cp "$__hauntty_pending" "${__hauntty_rec}/cmdline"
    echo "### CMD ${__hauntty_seq} [$(date '+%%Y-%%m-%%d %%H:%%M:%%S')] ${__hauntty_cmd} ###"
    if [ -f "$__hauntty_stdin" ]; then
        if [ "$__hauntty_mode" = "sub" ]; then
            ( rm -f "$__hauntty_stdin" 2>/dev/null; __hauntty_run ) <"$__hauntty_stdin" >>"${__hauntty_rec}/stdout" 2>>"${__hauntty_rec}/stderr"
        else
            { rm -f "$__hauntty_stdin" 2>/dev/null; __hauntty_run; } <"$__hauntty_stdin" >>"${__hauntty_rec}/stdout" 2>>"${__hauntty_rec}/stderr"
        fi
    elif [ "$__hauntty_mode" = "sub" ]; then
        ( __hauntty_run ) >>"${__hauntty_rec}/stdout" 2>>"${__hauntty_rec}/stderr"
    else
        __hauntty_run >>"${__hauntty_rec}/stdout" 2>>"${__hauntty_rec}/stderr"
    fi
    __hauntty_rc=$?
    pwd > "${__hauntty_rec}/cwd"
    if [ -f "${__hauntty_rec}/stop" ]; then
        if [ "$__hauntty_mode" = "sub" ]; then
            read -r __hauntty_rc < "${__hauntty_rec}/stop"
        else
            : > "${__hauntty_rec}/went-on"
        fi
    fi
    __hauntty_tty
    if [ "$__hauntty_quiet" != "q" ]; then
        cat "${__hauntty_rec}/stdout"
        if [ -s "${__hauntty_rec}/stderr" ]; then
            cat "${__hauntty_rec}/stderr" >&2
        fi
    fi
    rm -f "$__hauntty_pending"
    # The rc file's existence means "done", so it must never exist empty:
    # written beside its name, then renamed into place.
    echo "$__hauntty_rc" > "${__hauntty_rec}/rc.tmp" && mv -f "${__hauntty_rec}/rc.tmp" "${__hauntty_rec}/rc"
    __hauntty_cur=
    echo "### END ${__hauntty_seq} RC=${__hauntty_rc} [$(date '+%%Y-%%m-%%d %%H:%%M:%%S')] ###"
    return $__hauntty_rc
}
printf '%%s' %s > %s
`

// injectWrapper writes the wrapper into the session directory, has the shell
// source it, and blocks until the shell confirms by writing a token to a
// ready file. A command sent before that confirmation could reach a shell
// that does not have the function yet.
func (s *Session) injectWrapper() error {
	token := randToken()
	wrapperPath := filepath.Join(s.Dir, ".hauntty_wrapper.sh")
	readyPath := filepath.Join(s.Dir, ".wrapper_ready")
	osguard.Remove(readyPath)

	wrapper := fmt.Sprintf(wrapperScript, shellQuote(s.Dir), shellQuote(token), shellQuote(readyPath))
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0600); err != nil {
		return fmt.Errorf("write wrapper: %w", err)
	}
	if err := s.writePTY([]byte("source " + shellQuote(wrapperPath) + "\n")); err != nil {
		return fmt.Errorf("source wrapper: %w", err)
	}

	deadline := time.Now().Add(wrapperReadyTimeout)
	for time.Now().Before(deadline) {
		if data, err := readSmall(readyPath, int64(len(token))+1); err == nil && strings.TrimSpace(string(data)) == token {
			return nil
		}
		if !s.shellRunning() {
			return fmt.Errorf("shell exited before wrapper was ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("wrapper not ready within %v", wrapperReadyTimeout)
}

// reloadWrapper sources the wrapper again in a shell that is idle at its
// prompt. Nothing is interrupted: an interrupt flushes the terminal's input
// queue, and with it the line of a command queued behind.
func (s *Session) reloadWrapper() {
	if err := s.injectWrapper(); err != nil {
		s.rebuild(fmt.Sprintf("the shell did not take the wrapper (%v)", err))
	}
}
