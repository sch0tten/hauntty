package daemon

import (
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Many clients at once, each on its own connection, queueing commands on
// three sessions and asking for the session list on the same connection
// while its command runs. Every frame that comes back is whole and belongs
// to the request it answers; no two commands of a session share a sequence
// number; each record holds the output of its own command and nobody else's.
// Run under -race this is also the check that a command monitor and the
// request loop never write one connection at the same time.
func TestRouteConcurrentClientsDoNotCross(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	setup := h.dial(t)
	refs := []string{h.primary}
	for _, name := range []string{"west", "east"} {
		r := setup.do(&protocol.Request{Op: protocol.OpSpawn, Name: name})
		routeMustOp(t, r, protocol.OpOK, "spawn "+name)
		refs = append(refs, r.SID)
	}

	const clients, rounds = 8, 4
	type ran struct {
		ref, token string
		seq        int
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		all  []ran
		errs []string
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		errs = append(errs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	conns := make([]*routeClient, clients)
	for i := range conns {
		conns[i] = h.dial(t)
	}
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := conns[i]
			c.conn.SetDeadline(time.Now().Add(90 * time.Second))
			for r := 0; r < rounds; r++ {
				ref := refs[(i+r)%len(refs)]
				token := fmt.Sprintf("tok-%d-%d", i, r)
				cmd := fmt.Sprintf("echo %s; echo %s-err >&2", token, token)
				if err := c.enc.Encode(&protocol.Request{Op: protocol.OpExec, SID: ref, Cmd: cmd, TimeoutS: 60}); err != nil {
					fail("client %d: send exec: %v", i, err)
					return
				}
				if err := c.enc.Encode(&protocol.Request{Op: protocol.OpList}); err != nil {
					fail("client %d: send list: %v", i, err)
					return
				}
				var ack, done, list *protocol.Response
				for done == nil || list == nil {
					var f protocol.Response
					if err := c.dec.Decode(&f); err != nil {
						fail("client %d round %d: a frame did not decode: %v", i, r, err)
						return
					}
					f2 := f
					switch f.Op {
					case protocol.OpAck:
						if ack != nil || done != nil {
							fail("client %d round %d: a second or late ack: %+v", i, r, f)
						}
						ack = &f2
					case protocol.OpDone:
						if ack == nil {
							fail("client %d round %d: done before ack", i, r)
							return
						}
						done = &f2
					case protocol.OpSessions:
						if list != nil {
							fail("client %d round %d: two answers to one list", i, r)
						}
						list = &f2
					case protocol.OpStatus, protocol.OpPrompt:
						if ack == nil || f.Seq != ack.Seq {
							fail("client %d round %d: a status for seq %d on a connection running seq %+v", i, r, f.Seq, ack)
						}
					default:
						fail("client %d round %d: unexpected frame %+v", i, r, f)
						return
					}
				}
				if done.Seq != ack.Seq || done.RC == nil || *done.RC != 0 || done.StdoutLines != 1 || done.StderrLines != 1 {
					fail("client %d round %d: done %+v for ack seq %d", i, r, *done, ack.Seq)
				}
				if len(list.Sessions) != len(refs) {
					fail("client %d round %d: list shows %d sessions, want %d", i, r, len(list.Sessions), len(refs))
				}
				mu.Lock()
				all = append(all, ran{ref: ref, token: token, seq: ack.Seq})
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		t.Error(e)
	}
	if len(all) != clients*rounds {
		t.Fatalf("%d of %d commands completed", len(all), clients*rounds)
	}

	// Per session: the sequence numbers are 1..n, each used once.
	seqs := map[string][]int{}
	for _, r := range all {
		seqs[r.ref] = append(seqs[r.ref], r.seq)
	}
	for ref, got := range seqs {
		sort.Ints(got)
		for i, s := range got {
			if s != i+1 {
				t.Errorf("session %s handed out the sequence numbers %v, want 1..%d each once", ref, got, len(got))
				break
			}
		}
	}
	// Every record is its own command's.
	for _, r := range all {
		for stream, want := range map[string]string{"stdout": r.token, "stderr": r.token + "-err"} {
			got := setup.do(&protocol.Request{Op: protocol.OpRead, SID: r.ref, Seq: r.seq, Stream: stream})
			if got.Op != protocol.OpData || len(got.DataLines) != 1 || got.DataLines[0] != want {
				t.Errorf("session %s seq %d %s = %q, want [%q]", r.ref, r.seq, stream, got.DataLines, want)
			}
		}
	}
}

// One connection carries frames from two kinds of writer: the request loop,
// which answers list, and the monitor of each running command, which sends
// that command's verdict whenever it ends. With commands finishing on three
// sessions while the loop is answering a burst of lists, every line read
// from the socket is still exactly one frame.
func TestRouteFramesOnOneConnectionAreNeverTorn(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	c := h.dial(t)
	refs := []string{h.primary}
	for _, name := range []string{"north", "south"} {
		r := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: name})
		routeMustOp(t, r, protocol.OpOK, "spawn "+name)
		refs = append(refs, r.SID)
	}

	const rounds, lists = 20, 40
	c.conn.SetDeadline(time.Now().Add(120 * time.Second))
	for round := 0; round < rounds; round++ {
		for _, ref := range refs {
			if err := c.enc.Encode(&protocol.Request{Op: protocol.OpExec, SID: ref, Cmd: "true", TimeoutS: 60}); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < lists; i++ {
			if err := c.enc.Encode(&protocol.Request{Op: protocol.OpList}); err != nil {
				t.Fatal(err)
			}
		}
		acks, dones, sessions := 0, 0, 0
		for dones < len(refs) || sessions < lists {
			var f protocol.Response
			if err := c.dec.Decode(&f); err != nil {
				t.Fatalf("round %d: a line from the daemon is not one frame: %v (after %d acks, %d verdicts, %d lists)", round, err, acks, dones, sessions)
			}
			switch f.Op {
			case protocol.OpAck:
				acks++
			case protocol.OpDone:
				if f.RC == nil || *f.RC != 0 {
					t.Fatalf("round %d: verdict %+v", round, f)
				}
				dones++
			case protocol.OpSessions:
				if len(f.Sessions) != len(refs) {
					t.Fatalf("round %d: a list frame with %d sessions, want %d", round, len(f.Sessions), len(refs))
				}
				sessions++
			case protocol.OpStatus, protocol.OpPrompt:
			default:
				t.Fatalf("round %d: unexpected frame %+v", round, f)
			}
		}
		if acks != len(refs) {
			t.Fatalf("round %d: %d acks for %d commands", round, acks, len(refs))
		}
	}
}
