package daemon

import (
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestListReportsRunningAndLastCommand(t *testing.T) {
	c, sess := newTestController(t)
	cmd, release := held(t)
	res := runCmd(t, c, sess, 1, cmd, false, 30*time.Second)
	var info protocol.SessionInfo
	for _, s := range c.ListSessions() {
		if s.SID == sess.SID {
			info = s
		}
	}
	if info.RunningSeq != 1 || info.LastCmd != cmd || info.LastCmdAt == "" {
		t.Fatalf("list should show the running command: %+v", info)
	}
	release()
	waitDone(t, res, 8*time.Second)
	for _, s := range c.ListSessions() {
		if s.SID == sess.SID && s.RunningSeq != 0 {
			t.Fatalf("finished command still reported running: %+v", s)
		}
	}
}

// TestConcurrentListAndMutate hammers the read path (ListSessions, which the
// `list` command and shell completion hit) concurrently with the write paths
// (ClaimSeq, SetCWD, marking commands done). Run with -race, this fails if
// session.seq / session.cwd are accessed without consistent locking: `list`
// runs at any moment, also while a command is being started.
func TestConcurrentListAndMutate(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	c := NewController(base)
	sess, err := NewSession(base)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Kill()
	c.AddSession(sess)
	c.PrimarySID = sess.SID

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Reader: ListSessions reads seq, cwd, pid, alive.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = c.ListSessions()
				}
			}
		}()
	}

	// Writers: bump seq, set cwd, register/finish commands.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				seq, _ := sess.ClaimSeq(0)
				sess.SetCWD("/tmp/dir")
				sess.mu.Lock()
				sess.running[seq] = &commandState{Seq: seq}
				sess.mu.Unlock()
				_ = sess.isOldestRunning(seq)
				sess.GetCWD()
				sess.Seq()
				sess.IsAlive()
			}
		}
	}()

	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
}
