package daemon

import (
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Controller manages command execution and monitoring across sessions.
type Controller struct {
	mu         sync.RWMutex
	sessions   map[string]*Session
	commands   map[commandKey]*commandHandle
	baseDir    string
	PrimarySID string // SID of the first session, used as default
}

type commandKey struct {
	sid string
	seq int
}

// NewController creates a new controller.
func NewController(baseDir string) *Controller {
	return &Controller{
		sessions: make(map[string]*Session),
		commands: make(map[commandKey]*commandHandle),
		baseDir:  baseDir,
	}
}

// assignNameLocked gives sess a unique name within this controller. An
// explicit (pre-set) name must be valid and free; an empty name is
// generated. Caller holds c.mu: the name is written and checked under the
// same lock that guards registration, so concurrent spawns cannot take the
// same name.
func (c *Controller) assignNameLocked(sess *Session) error {
	if sess.Name == "" {
		sess.Name = c.freeNameLocked()
		return nil
	}
	if err := ValidateName(sess.Name); err != nil {
		return err
	}
	for _, s := range c.sessions {
		if s.Name == sess.Name {
			return fmt.Errorf("session name %q already in use by %s", sess.Name, s.SID)
		}
	}
	return nil
}

// freeNameLocked generates a name no session of this controller has.
func (c *Controller) freeNameLocked() string {
	return generateName(func(n string) bool {
		for _, s := range c.sessions {
			if s.Name == n {
				return true
			}
		}
		return false
	})
}

// AddSession registers a session with the controller, naming it if it has no
// name. A caller that sets a name validates it first (the daemon does, for
// the primary's --name; spawn uses AddSessionLimited, which refuses). A name
// that is invalid or taken all the same is replaced by a generated one: the
// session exists, and one that could not be addressed by any name would be
// worse than one under a different name.
func (c *Controller) AddSession(sess *Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.assignNameLocked(sess); err != nil {
		log.Printf("session %s: name %q not usable (%v); a name was generated", sess.SID, sess.Name, err)
		sess.Name = c.freeNameLocked()
	}
	c.sessions[sess.SID] = sess
}

// AddSessionLimited registers a session only if the count is below max,
// enforcing the cap atomically (no check-then-add race across spawns), and
// assigns/validates its name under the same lock.
func (c *Controller) AddSessionLimited(sess *Session, max int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sessions) >= max {
		return fmt.Errorf("session limit reached (%d/%d)", len(c.sessions), max)
	}
	if err := c.assignNameLocked(sess); err != nil {
		return err
	}
	c.sessions[sess.SID] = sess
	return nil
}

// GetSession returns a session by SID.
func (c *Controller) GetSession(sid string) (*Session, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.sessions[sid]
	return s, ok
}

// GetSessionByName returns a session by its memorable name.
func (c *Controller) GetSessionByName(name string) (*Session, bool) {
	if name == "" {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, s := range c.sessions {
		if s.Name == name {
			return s, true
		}
	}
	return nil, false
}

// RemoveSession removes and kills a session.
func (c *Controller) RemoveSession(sid string) error {
	sess, err := c.detachSession(sid)
	if err != nil {
		return err
	}
	return sess.Kill()
}

// detachSession takes a session out of the controller and cancels its
// monitored commands, and returns it for the caller to kill: no request
// finds it from then on.
func (c *Controller) detachSession(sid string) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sess, ok := c.sessions[sid]
	if !ok {
		return nil, fmt.Errorf("session not found: %s", sid)
	}
	delete(c.sessions, sid)

	for key, handle := range c.commands {
		if key.sid == sid {
			handle.Cancel()
			delete(c.commands, key)
		}
	}
	return sess, nil
}

// HasRunning reports whether a foreground command is being monitored in the
// session — an entry in c.commands exists from exec until its monitor ends.
func (c *Controller) HasRunning(sid string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key := range c.commands {
		if key.sid == sid {
			return true
		}
	}
	return false
}

// SessionCount returns the number of active sessions.
func (c *Controller) SessionCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.sessions)
}

// ListSessions returns info about all sessions.
func (c *Controller) ListSessions() []protocol.SessionInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var infos []protocol.SessionInfo
	for _, sess := range c.sessions {
		runSeq, runStart := sess.RunningBefore()
		runFor := 0
		if runSeq > 0 {
			runFor = int(time.Since(runStart).Seconds())
		}
		lastCmd, lastStart := sess.lastCommand()
		lastAt := ""
		if !lastStart.IsZero() {
			lastAt = lastStart.UTC().Format(time.RFC3339)
		}
		infos = append(infos, protocol.SessionInfo{
			SID:        sess.SID,
			Name:       sess.Name,
			User:       sess.User,
			Host:       sess.Hostname,
			IP:         sess.IP,
			PID:        sess.PID(),
			Created:    sess.Created.Format(time.RFC3339),
			CWD:        sess.GetCWD(),
			LastSeq:    sess.Seq(),
			RunningSeq: runSeq,
			RunningFor: runFor,
			LastCmd:    lastCmd,
			LastCmdAt:  lastAt,
			Primary:    sess.SID == c.PrimarySID,
			Alive:      sess.IsAlive(),
			LastActive: sess.LastActive().UTC().Format(time.RFC3339),
		})
	}
	// Stable order, primary first. c.sessions is a map, and a client that
	// reads `list` as text may take the first row for the daemon's primary,
	// whose socket is the only one that exists.
	sort.SliceStable(infos, func(i, j int) bool {
		if infos[i].Primary != infos[j].Primary {
			return infos[i].Primary
		}
		if infos[i].Created != infos[j].Created {
			return infos[i].Created < infos[j].Created
		}
		return infos[i].SID < infos[j].SID // one-second Created resolution: same-second spawns must not swap
	})
	return infos
}

// SendInput writes text to a session's PTY (for interactive commands).
func (c *Controller) SendInput(sess *Session, input string) error {
	return sess.writePTY([]byte(input))
}

// Shutdown cancels all active commands and kills all sessions.
func (c *Controller) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, handle := range c.commands {
		handle.Cancel()
	}
	for _, sess := range c.sessions {
		if err := sess.Kill(); err != nil {
			log.Printf("session %s: %v", sess.SID, err)
		}
	}
}
