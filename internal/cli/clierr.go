package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// ExitError carries a process exit code out of a command. Silent means the
// command already reported everything (e.g. `exec --raw` exiting with the
// remote rc, or a JSON error object on stdout) and main must print nothing.
type ExitError struct {
	Code   int
	Silent bool
	Err    error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

// ExitCode is what main exits with for err: an ExitError's code, else 1.
func ExitCode(err error) (int, bool) {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code, ee.Silent
	}
	return 1, false
}

// sessionError is a session-resolution failure with a machine-readable class,
// so that a `--json` caller branches on error_code and never has to parse
// prose, or meet plain text where it expected a JSON object.
type sessionError struct {
	// Code is one of: no_session_ref, no_sessions, session_not_found,
	// session_unreachable, ambiguous_ref, unbound_ref (daemons report the
	// ref and this client never bound it), client_state_rejected (the
	// client's record of its bindings cannot be used).
	Code string
	Ref  string
	Msg  string
	Hint string
}

func (e *sessionError) Error() string { return e.Msg }

// jsonError is the one shape every `--json` failure takes.
type jsonError struct {
	State     string `json:"state"` // always "error"
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
	Hint      string `json:"hint,omitempty"`
	SID       string `json:"sid,omitempty"`
	Seq       int    `json:"seq,omitempty"`
}

// emitJSONError prints err as a jsonError and returns the silent exit error the
// command should return.
func emitJSONError(err error, fallbackCode string) error {
	je := jsonError{State: "error", ErrorCode: fallbackCode, Error: err.Error()}
	var se *sessionError
	if errors.As(err, &se) {
		je.ErrorCode, je.Hint = se.Code, se.Hint
	}
	if ce, ok := asCodedError(err); ok {
		je.ErrorCode, je.Hint, je.SID, je.Seq = ce.Code, ce.Hint, ce.SID, ce.Seq
	}
	printJSON(je)
	return &ExitError{Code: 1, Silent: true, Err: err}
}

// codedError is any other failure that has a class worth naming.
type codedError struct {
	Code string
	Msg  string
	Hint string
	SID  string
	Seq  int
}

func (e *codedError) Error() string { return e.Msg }

// asCodedError is err's class when it has one: a codedError, or the error of a
// census view (a query, a value list or an agreement that cannot be used)
// as one.
func asCodedError(err error) (*codedError, bool) {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce, true
	}
	var ve *census.Error
	if errors.As(err, &ve) {
		return &codedError{Code: ve.Code, Msg: ve.Msg, Hint: ve.Hint}, true
	}
	return nil, false
}

// daemonError is the error for an `error` response of a daemon. The code the
// daemon gave travels with it, so that a --json caller gets `error_code` for
// a refusal the daemon made (session_busy, seq_used, usage, …) exactly as it
// does for one the client made.
func daemonError(resp *protocol.Response) error {
	if resp.ErrorCode == "" {
		return errors.New(resp.Error)
	}
	return &codedError{Code: resp.ErrorCode, Msg: resp.Error, Seq: resp.Seq}
}

// jsonRequested reports whether --json is on the command line. Flag-parse
// errors happen before a command's own flag variables are set, so the flag
// error handler asks the raw arguments.
func jsonRequested() bool {
	for _, a := range os.Args[1:] {
		if a == "--" {
			return false
		}
		if a == "--json" || a == "--json=true" {
			return true
		}
	}
	return false
}

// secondsDuration is a time.Duration flag that also takes a bare number as
// seconds. Go's own duration flag refuses `-t 650` with "missing unit in
// duration", an error printed before a command's --json handling exists.
type secondsDuration struct{ d *time.Duration }

func newSecondsDuration(p *time.Duration, def time.Duration) *secondsDuration {
	*p = def
	return &secondsDuration{d: p}
}

func (s *secondsDuration) String() string {
	if s.d == nil {
		return "0s"
	}
	return s.d.String()
}

func (s *secondsDuration) Set(v string) error {
	v = strings.TrimSpace(v)
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		if n < 0 {
			return fmt.Errorf("must not be negative")
		}
		*s.d = time.Duration(n * float64(time.Second))
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("%q is neither seconds (650) nor a duration (90s, 15m, 2h)", v)
	}
	if d < 0 {
		return fmt.Errorf("must not be negative")
	}
	*s.d = d
	return nil
}

func (s *secondsDuration) Type() string { return "duration" }
