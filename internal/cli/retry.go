package cli

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Fan-out retry. Under load (many clients on the same daemons) a target of a
// fan-out can fail with a bare EOF: the local ssh forward accepted the
// connection and then closed it, because its channel to the remote socket
// was never opened or was dropped. Asking again almost always works, and a
// caller that has to do so by hand repeats the whole fan-out for one target.
//
// The rule, in one place:
//
//   - Only a TRANSPORT failure is retried: EOF / unexpected EOF, connection
//     reset, broken pipe, not connected, connection refused, an i/o timeout
//     while dialing.
//     Anything the daemon ANSWERED — an error JSON, session_busy, a non-zero
//     rc — is a result, never retried. (Those errors carry no wrapped
//     transport error, so errors.Is cannot mistake them for one.)
//   - An idempotent request (kernel, inventory, health, guest-list, wait
//     --until, the read-only guest query of kernel --guests) is retried on any
//     transport failure.
//   - A NON-idempotent one (exec --each, on a session or in a guest) is
//     retried only when the failure provably happened before the request was
//     delivered: while dialing, or during a probe round trip made on the same
//     connection BEFORE the command is sent. Once the command is sent, nothing
//     is retried — not even before the ack: the daemon starts the command
//     before it writes the ack (daemon.handleExec), so "no ack" does not mean
//     "did not run", and a command must never run twice.
//
// At most fanoutMaxAttempts tries per target, with a jittered pause between
// them (250–500 ms, then 500–1000 ms).
//
// Retries never multiply the caller's -t: a call with a deadline gives every
// try what is LEFT of it (withRetryBy), and no try or pause starts once less
// than minTryBudget remains. An idempotent session command whose verdict was
// lost after its ack is not re-run at all when it can be collected: the seq
// is waited for and its output read (collectSeq) — it already ran.

// fanoutMaxAttempts bounds the tries per target: the first plus two retries.
const fanoutMaxAttempts = 3

// retrySleep and retryJitter are swappable so tests run without waiting.
var (
	retrySleep  = time.Sleep
	retryJitter = jitter
)

// jitter is a value in [0, n). It draws from crypto/rand, which cannot fail
// (if the system's source does, the runtime ends the process), so the error
// it would return is only answered with no jitter at all.
func jitter(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}

// retryBackoff is the pause before retry number n (1-based): 250–500 ms, then
// 500–1000 ms.
func retryBackoff(n int) time.Duration {
	base := 250 * time.Millisecond << (n - 1)
	return base + time.Duration(retryJitter(int64(base)))
}

// retryPolicy says which transport failures a request may be retried after.
type retryPolicy int

const (
	// retryIdempotent: any transient transport failure — re-asking a
	// read-only question cannot change what the host does.
	retryIdempotent retryPolicy = iota + 1
	// retryUndelivered: only a failure marked notDelivered — the request
	// itself never reached the daemon.
	retryUndelivered
)

// notDeliveredError marks a transport failure that happened before the
// request was sent: the dial, or the probe round trip that precedes a
// non-idempotent request on the same connection.
type notDeliveredError struct{ err error }

func (e *notDeliveredError) Error() string { return e.err.Error() }
func (e *notDeliveredError) Unwrap() error { return e.err }

// notDelivered wraps err as a pre-delivery failure (nil stays nil).
func notDelivered(err error) error {
	if err == nil {
		return nil
	}
	return &notDeliveredError{err}
}

// verdictLostError is a transport failure AFTER the daemon acknowledged a
// command: it runs (or ran) remotely as seq Seq. Only an idempotent caller
// retries it, and only after that seq has finished (settleLostSeq) — the
// session would otherwise refuse the re-run as busy with the first one.
type verdictLostError struct {
	Seq int
	err error
}

func (e *verdictLostError) Error() string { return fmt.Sprintf("waiting for seq %d: %v", e.Seq, e.err) }
func (e *verdictLostError) Unwrap() error { return e.err }

// transientTransport says whether err is a transport failure worth one more
// try: the connection ended or was refused, or a dial timed out. A read
// deadline that expired while waiting for a verdict is NOT transient (the
// command may still be running; asking again would double the wait), and
// neither is any error the daemon answered.
func transientTransport(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		// darwin: a write on a unix socket the forward closed right after
		// accept is ENOTCONN, not EPIPE — the same lost transport.
		errors.Is(err, syscall.ENOTCONN) {
		return true
	}
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial" && oe.Timeout()
}

// shouldRetry applies the policy to one failure.
func shouldRetry(p retryPolicy, err error) bool {
	if !transientTransport(err) {
		return false
	}
	if p == retryIdempotent {
		return true
	}
	var nd *notDeliveredError
	return errors.As(err, &nd)
}

// withRetry is THE fan-out retry: it calls fn until it succeeds, fails with
// something the policy does not retry, or fanoutMaxAttempts tries are spent.
// It returns the last value and error and how many tries were made. before,
// when set, runs between a failure and the next try (after the pause).
func withRetry[T any](p retryPolicy, before func(error), fn func() (T, error)) (T, int, error) {
	return withRetryBy(time.Time{}, p, before, fn)
}

// minTryBudget is the least time left before a deadline worth starting a try
// with: per-try timeouts travel as whole seconds (TimeoutS), and 0 there
// means the daemon's 10-minute default.
const minTryBudget = time.Second

// withRetryBy is withRetry under ONE overall deadline (zero = none): no pause
// or try starts once less than minTryBudget of it would be left, so retries
// can never stretch a call past its -t. fn computes its own per-try timeout
// from the same deadline (budgetLeft).
func withRetryBy[T any](deadline time.Time, p retryPolicy, before func(error), fn func() (T, error)) (T, int, error) {
	for attempt := 1; ; attempt++ {
		v, err := fn()
		if err == nil || attempt >= fanoutMaxAttempts || !shouldRetry(p, err) {
			return v, attempt, err
		}
		pause := retryBackoff(attempt)
		if !deadline.IsZero() && time.Until(deadline)-pause < minTryBudget {
			return v, attempt, err
		}
		retrySleep(pause)
		if before != nil {
			before(err)
		}
		if !deadline.IsZero() && time.Until(deadline) < minTryBudget {
			return v, attempt, err
		}
	}
}

// budgetLeft is what remains of deadline for one try, whole seconds, never
// below minTryBudget (the caller checked there was that much).
func budgetLeft(deadline time.Time) time.Duration {
	left := time.Until(deadline).Truncate(time.Second)
	if left < minTryBudget {
		return minTryBudget
	}
	return left
}

// attemptsField is a result row's `attempts`: omitted (0) when the first try
// was the only one.
func attemptsField(n int) int {
	if n > 1 {
		return n
	}
	return 0
}

// probeDaemon makes one cheap round trip (list) on an open connection, so a
// forward that accepted the connection but has no channel behind it fails
// HERE — before a non-idempotent request is sent — as a retryable
// notDelivered failure.
func probeDaemon(enc *protocol.Encoder, dec *protocol.Decoder) error {
	if err := enc.Encode(&protocol.Request{Op: protocol.OpList}); err != nil {
		return notDelivered(fmt.Errorf("probe daemon: %w", err))
	}
	var resp protocol.Response
	if err := dec.Decode(&resp); err != nil {
		return notDelivered(fmt.Errorf("probe daemon: %w", err))
	}
	return nil
}

// settleLostSeq returns the hook an idempotent session request runs before
// its retry: when the failed try lost the verdict of an acknowledged command
// (and collectSeq could not pick it up), wait — within what is left of the
// deadline — for that command to finish, so the re-run is not refused as
// session_busy behind its own first attempt.
func settleLostSeq(sock, sid string, deadline time.Time) func(error) {
	return func(err error) {
		var lv *verdictLostError
		if !errors.As(err, &lv) || lv.Seq <= 0 || time.Until(deadline) < minTryBudget {
			return
		}
		conn, derr := protocol.DialDaemonTimeout(sock, 2*time.Second)
		if derr != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(deadline)
		// The answer does not matter, only that the wait returned: done,
		// timed out or failed, the retry that follows asks the daemon again
		// and gets the session's real state.
		_, _ = protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpWait, SID: sid, Seq: lv.Seq, TimeoutS: int(budgetLeft(deadline).Seconds())})
	}
}

// collectSeq picks up the verdict of an acknowledged command whose exec
// connection was lost: wait for seq (within the deadline) on a fresh
// connection, then read its output — what sessionExec would have returned.
// The command already ran; for an idempotent query this answer is as good as
// a re-run's, and costs no second run.
func collectSeq(sock, sid string, seq int, deadline time.Time) (int, []string, []string, error) {
	if time.Until(deadline) < minTryBudget {
		return 0, nil, nil, fmt.Errorf("no time left to collect seq %d", seq)
	}
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return 0, nil, nil, err
	}
	defer conn.Close()
	conn.SetDeadline(deadline.Add(10 * time.Second))
	enc, dec := protocol.NewEncoder(conn), protocol.NewDecoder(conn)
	if err := enc.Encode(&protocol.Request{Op: protocol.OpWait, SID: sid, Seq: seq, TimeoutS: int(budgetLeft(deadline).Seconds())}); err != nil {
		return 0, nil, nil, err
	}
	var done protocol.Response
	if err := dec.Decode(&done); err != nil {
		return 0, nil, nil, err
	}
	if done.Op != protocol.OpDone || done.RC == nil {
		return 0, nil, nil, fmt.Errorf("seq %d not finished: %s", seq, firstNonEmpty(done.Error, done.State))
	}
	// Read regardless of the counts: a daemon that predates them in wait
	// answers would otherwise look like empty output.
	out, err := fetchStream(enc, dec, sid, seq, "stdout", 0, 0)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read stdout of seq %d: %w", seq, err)
	}
	errLines, _ := fetchStream(enc, dec, sid, seq, "stderr", 0, 200)
	return *done.RC, out, errLines, nil
}

// sessionExecBy is sessionExec for an IDEMPOTENT command under an overall
// deadline: the command gets what is left of it, and a verdict lost after
// the ack is collected (collectSeq) rather than handed back for a re-run.
func sessionExecBy(sock, sid, command string, deadline time.Time) (int, []string, []string, error) {
	return sessionExecInputBy(sock, sid, command, nil, deadline)
}

// sessionExecInputBy is sessionExecBy with a stdin payload (sessionExecInput).
func sessionExecInputBy(sock, sid, command string, stdin []byte, deadline time.Time) (int, []string, []string, error) {
	rc, out, errLines, err := sessionExecInput(sock, sid, command, stdin, budgetLeft(deadline))
	var lv *verdictLostError
	if errors.As(err, &lv) && lv.Seq > 0 {
		if crc, cout, cerr, e := collectSeq(sock, sid, lv.Seq, deadline); e == nil {
			return crc, cout, cerr, nil
		}
	}
	return rc, out, errLines, err
}

// sessionExecRetry is sessionExec for an IDEMPOTENT command (wait --until's
// loop): transport failures are retried under the fan-out rule within ONE
// timeout across all tries, and the number of tries is returned.
func sessionExecRetry(sock, sid, command string, timeout time.Duration) (int, []string, []string, int, error) {
	type res struct {
		rc       int
		out, err []string
	}
	deadline := time.Now().Add(timeout)
	v, n, err := withRetryBy(deadline, retryIdempotent, settleLostSeq(sock, sid, deadline), func() (res, error) {
		rc, out, errLines, err := sessionExecBy(sock, sid, command, deadline)
		return res{rc, out, errLines}, err
	})
	return v.rc, v.out, v.err, n, err
}
