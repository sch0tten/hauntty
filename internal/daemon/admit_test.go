package daemon

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Requests that arrive together on one idle session, every one asking to be
// refused if the session is busy: exactly one is admitted and the others are
// refused behind it. The busy check, the sequence number and the command's
// place in the session are one step (Session.Admit).
//
// Each request carries a large stdin payload. Deriving its masks takes the
// daemon a while, and in a daemon that checked first and registered the
// command only after that work, every request found the session idle: all
// of them were admitted and queued, none refused.
func TestConcurrentExecOnOneSessionAdmitsExactlyOne(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	// The admitted command runs until every request has been answered, so
	// no request can arrive after it ended and be admitted to an idle
	// session (decoding a 2 MiB frame is slow under -race).
	gate := filepath.Join(t.TempDir(), "gate")
	const clients = 8
	var payload strings.Builder
	for i := 0; payload.Len() < 2<<20; i++ {
		fmt.Fprintf(&payload, "LINE_%07d=value-%07d\n", i, i)
	}
	conns := make([]*routeClient, clients)
	for i := range conns {
		conns[i] = h.dial(t)
	}

	var (
		start sync.WaitGroup
		done  sync.WaitGroup
		mu    sync.Mutex
		acks  []protocol.Response
		busy  []protocol.Response
		other []string
	)
	start.Add(1)
	for i, c := range conns {
		done.Add(1)
		go func(i int, c *routeClient) {
			defer done.Done()
			req := &protocol.Request{Op: protocol.OpExec, Cmd: "until [ -e " + gate + " ]; do sleep 0.05; done; echo admitted-" + fmt.Sprint(i), IfBusy: "fail", TimeoutS: 60, Stdin: []byte(payload.String())}
			c.conn.SetDeadline(time.Now().Add(60 * time.Second))
			start.Wait()
			if err := c.enc.Encode(req); err != nil {
				mu.Lock()
				other = append(other, fmt.Sprintf("client %d: send: %v", i, err))
				mu.Unlock()
				return
			}
			var r protocol.Response
			if err := c.dec.Decode(&r); err != nil {
				mu.Lock()
				other = append(other, fmt.Sprintf("client %d: no answer: %v", i, err))
				mu.Unlock()
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Op == protocol.OpAck:
				acks = append(acks, r)
			case r.Op == protocol.OpError && r.ErrorCode == "session_busy":
				busy = append(busy, r)
			default:
				other = append(other, fmt.Sprintf("client %d: %+v", i, r))
			}
		}(i, c)
	}
	start.Done()
	done.Wait()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, o := range other {
		t.Error(o)
	}
	if len(acks) != 1 || len(busy) != clients-1 {
		t.Fatalf("%d admitted and %d refused as busy, want exactly 1 and %d", len(acks), len(busy), clients-1)
	}
	for _, b := range busy {
		if b.QueuedBehind != acks[0].Seq {
			t.Errorf("refused behind seq %d, want the admitted seq %d", b.QueuedBehind, acks[0].Seq)
		}
	}
	if list := h.routeSessions(t)[h.primary]; list.LastSeq != acks[0].Seq {
		t.Errorf("last_seq %d, want %d: a refused request must not take a number", list.LastSeq, acks[0].Seq)
	}
	// The admitted command runs to its end once released.
	waitDoneOn(t, conns, acks[0].Seq)
}

// Admit itself: the busy check and the reservation are one step, so a
// command admitted to an idle session is what the next request is refused
// behind, before any command line has been typed.
func TestAdmitReservesBeforeTheCommandIsSent(t *testing.T) {
	_, sess := newTestController(t)
	first, err := sess.Admit(0, true, false)
	if err != nil || first.Seq != 1 || first.BusySeq != 0 {
		t.Fatalf("first admission = %+v, %v", first, err)
	}
	second, err := sess.Admit(0, true, false)
	if !errors.Is(err, errSessionBusy) || second.BusySeq != first.Seq {
		t.Fatalf("second admission = %+v, %v; want refused behind seq %d", second, err, first.Seq)
	}
	if sess.Seq() != 1 {
		t.Errorf("a refusal took a number: seq %d", sess.Seq())
	}
	// Without the refusal it is admitted to queue behind the first.
	queued, err := sess.Admit(0, false, false)
	if err != nil || queued.Seq != 2 || queued.BusySeq != first.Seq {
		t.Errorf("queued admission = %+v, %v", queued, err)
	}
	// A command whose send fails leaves nothing behind: the table is what
	// makes a session busy.
	if err := sess.Kill(); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int{first.Seq, queued.Seq} {
		if err := sess.ExecWith(seq, "true", ExecOptions{}); err == nil {
			t.Fatalf("exec on a killed session succeeded")
		}
	}
	if n := sess.tableSize(); n != 0 {
		t.Errorf("%d reservations left after their sends failed", n)
	}
}

// A sequence number a peer names is bounded: above every number the session
// used (or it could name a record) and at most maxSeqSkip above the last
// one, so the counter can never be pushed to where the next number assigned
// would overflow.
func TestClaimSeqIsBounded(t *testing.T) {
	_, sess := newTestController(t)
	if seq, err := sess.ClaimSeq(0); err != nil || seq != 1 {
		t.Fatalf("first seq = %d, %v", seq, err)
	}
	for _, want := range []int{math.MaxInt, 1 + maxSeqSkip + 1} {
		if seq, err := sess.ClaimSeq(want); !errors.Is(err, errSeqRange) || seq != 0 {
			t.Errorf("ClaimSeq(%d) = %d, %v; want errSeqRange", want, seq, err)
		}
	}
	if seq, err := sess.ClaimSeq(0); err != nil || seq != 2 {
		t.Errorf("the next assigned seq = %d, %v; want 2", seq, err)
	}
	if seq, err := sess.ClaimSeq(2 + maxSeqSkip); err != nil || seq != 2+maxSeqSkip {
		t.Errorf("ClaimSeq at the bound = %d, %v", seq, err)
	}
	if seq, err := sess.ClaimSeq(0); err != nil || seq != 3+maxSeqSkip || seq <= 0 {
		t.Errorf("after the bound the next seq = %d, %v", seq, err)
	}
	if _, err := sess.ClaimSeq(1); !errors.Is(err, errSeqUsed) {
		t.Errorf("ClaimSeq of a used number: %v, want errSeqUsed", err)
	}
}

// Over the wire: a seq out of range is a usage error, distinct from a seq
// that could name an existing record.
func TestExecRefusesASeqOutOfRange(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	r := c.do(&protocol.Request{Op: protocol.OpExec, Cmd: "echo never", Seq: math.MaxInt, TimeoutS: 10})
	if r.Op != protocol.OpError || r.ErrorCode != "usage" || !strings.Contains(r.Error, "at most") {
		t.Fatalf("exec with seq MaxInt = %+v, want a usage error", r)
	}
	ack, done := c.run("", "echo next")
	if ack.Seq != 1 || done.RC == nil || *done.RC != 0 {
		t.Errorf("the next command: ack %+v done %+v, want seq 1 and rc 0", ack, done)
	}
}

// waitDoneOn reads the done frame of seq from whichever of conns carries it.
func waitDoneOn(t *testing.T, conns []*routeClient, seq int) {
	t.Helper()
	got := make(chan protocol.Response, len(conns))
	for _, c := range conns {
		go func(c *routeClient) {
			c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			for {
				var r protocol.Response
				if err := c.dec.Decode(&r); err != nil {
					return
				}
				if r.Op == protocol.OpDone && r.Seq == seq {
					got <- r
					return
				}
			}
		}(c)
	}
	select {
	case r := <-got:
		if r.RC == nil || *r.RC != 0 {
			t.Errorf("the admitted command ended with %+v, want rc 0", r)
		}
	case <-time.After(30 * time.Second):
		t.Error("the admitted command did not finish after its gate opened")
	}
}
