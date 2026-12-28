package daemon

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/digitalocean/go-libvirt"
)

// The resident inventory: what a hypervisor's daemon keeps in
// memory between requests about its domains, read from libvirt by one
// poller with no request in flight. It holds, per domain UUID, the host
// devices the domain's definition names, and nothing else of the
// definition. It never calls a guest agent, it is a cache and never the
// only source (a census reads what the memory cannot serve), and it lives
// and dies with the daemon.
//
// It is off unless the daemon was started with --resident-inventory, and
// it is not started on a host with no libvirt socket.

const (
	// DefaultResidentInterval is the time between two passes of the poller.
	DefaultResidentInterval = 60 * time.Second
	// residentMaxAge is how old an entry may be and still be served to a
	// census; an older one is read again for that census.
	residentMaxAge = time.Hour
	// residentMaxDomains bounds the domains kept. The domains past it are
	// "not indexed": a census reads them itself.
	residentMaxDomains = 500
	// residentCallTimeout bounds every libvirt call of the poller. libvirt's
	// own calls take no deadline; a call that outlives this one is
	// abandoned with its connection.
	residentCallTimeout = 5 * time.Second
	// residentPassTimeout bounds one pass. A pass past it ends, keeps what
	// the memory had, and says so.
	residentPassTimeout = 30 * time.Second
	// residentRefreshAge is when the definition of a domain that has not
	// changed (same libvirt id, state and name) is read again anyway: a
	// device attached to a running domain changes none of the three.
	residentRefreshAge = 10 * time.Minute
)

// residentLibvirt is ALL of libvirt the poller can call: the domain list, a
// domain's state and its definition. It has no agent method and no method
// that changes anything, so the poller cannot reach into a guest or alter a
// domain whatever connection it is given: by construction, and
// TestResidentPollerCannotCallAnAgent holds its source file to it.
type residentLibvirt interface {
	ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error)
	DomainGetInfo(dom libvirt.Domain) (state uint8, maxMem, memory uint64, nrVirtCPU uint16, cpuTime uint64, err error)
	DomainGetXMLDesc(dom libvirt.Domain, flags libvirt.DomainXMLFlags) (string, error)
	Disconnect() error
}

var _ residentLibvirt = (*libvirt.Libvirt)(nil)

// residentDialer opens the poller's connection: the connection, and whether
// it is a read-only one. readWrite asks for a read-write socket first.
type residentDialer func(readWrite bool) (conn residentLibvirt, readOnly bool, err error)

var (
	errResidentTimeout = errors.New("no answer from libvirt within the poller's deadline")
	errResidentBusy    = errors.New("a libvirt call of an earlier pass has not returned")
)

// residentPass is how one pass of the poller went.
type residentPass struct {
	at      time.Time
	listed  int    // domains libvirt listed
	read    int    // definitions read on this pass
	failed  int    // of those, the ones libvirt would not give
	problem string // why the pass did not complete ("" = it did)
}

// residentInventory is the poller and its memory.
type residentInventory struct {
	store    *residentStore
	interval time.Duration
	dial     residentDialer

	// inflight holds the one libvirt call the poller may have outstanding.
	// A call that timed out keeps it until it returns: while libvirt hangs,
	// later passes start nothing new, so a stuck libvirtd costs one
	// goroutine and not one per pass.
	inflight chan struct{}

	mu        sync.Mutex
	conn      residentLibvirt
	readOnly  bool
	preferRW  bool // a read-only connection would not give definitions
	last      residentPass
	passes    int
	lastState string // the outcome last logged: a pass is logged when it differs

	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

// libvirtSocketPresent says whether this host has a libvirt socket, or a
// path where one may be that could not be looked at. Detection is by the
// artifact alone: nothing is run and nothing is dialled.
var libvirtSocketPresent = func() bool {
	for _, s := range libvirtSocketPaths {
		if _, err := os.Stat(s.path); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// dialResidentLibvirt is the poller's connection to this host's libvirt:
// one connection of its own, on a read-only socket when there is one (the
// poller only reads), on a read-write one when asked or when no read-only
// socket answers.
func dialResidentLibvirt(readWrite bool) (residentLibvirt, bool, error) {
	paths := libvirtSocketPaths
	if !readWrite {
		paths = nil
		for _, ro := range []bool{true, false} {
			for _, s := range libvirtSocketPaths {
				if s.readOnly == ro {
					paths = append(paths, s)
				}
			}
		}
	}
	c, err := openLibvirtAmong(paths)
	if err != nil {
		return nil, false, err
	}
	// Handed on as the narrow interface: from here on the poller has no
	// name for an agent call.
	return c.l, c.readOnly, nil
}

// newResidentInventory makes a resident inventory that is not running yet.
func newResidentInventory(interval time.Duration, dial residentDialer) *residentInventory {
	if interval <= 0 {
		interval = DefaultResidentInterval
	}
	if dial == nil {
		dial = dialResidentLibvirt
	}
	return &residentInventory{
		store:    newResidentStore(residentMaxDomains),
		interval: interval,
		dial:     dial,
		inflight: make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// start runs the poller until close: one pass now, then one per interval.
func (ri *residentInventory) start() {
	go func() {
		defer close(ri.done)
		for {
			ri.pass()
			select {
			case <-ri.stop:
				ri.dropConn()
				return
			case <-time.After(ri.interval):
			}
		}
	}()
}

// close stops the poller. It does not wait: a pass in flight ends at its
// next step, and a libvirt call that hangs is abandoned with its
// connection. Safe on a nil inventory and more than once.
func (ri *residentInventory) close() {
	if ri == nil {
		return
	}
	ri.stopOnce.Do(func() { close(ri.stop) })
}

// stopped says whether close was called.
func (ri *residentInventory) stopped() bool {
	select {
	case <-ri.stop:
		return true
	default:
		return false
	}
}

// call runs one libvirt call under the poller's deadline, and only when no
// earlier call is still out. A call that does not answer in time is
// abandoned: it keeps the in-flight slot until it returns, which the
// caller hastens by dropping the connection.
func (ri *residentInventory) call(fn func() error) error {
	select {
	case ri.inflight <- struct{}{}:
	default:
		return errResidentBusy
	}
	done := make(chan error, 1)
	go func() {
		err := fn()
		<-ri.inflight
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(residentCallTimeout):
		return errResidentTimeout
	case <-ri.stop:
		return errResidentTimeout
	}
}

// dropConn gives the connection up. Disconnect is itself a libvirt call and
// can hang with the daemon it talks to, so it runs on its own and is not
// waited for.
func (ri *residentInventory) dropConn() {
	ri.mu.Lock()
	c := ri.conn
	ri.conn = nil
	ri.mu.Unlock()
	if c != nil {
		go func() { _ = c.Disconnect() }()
	}
}

// connection is the poller's one connection, opened when there is none.
func (ri *residentInventory) connection() (residentLibvirt, error) {
	ri.mu.Lock()
	c, rw := ri.conn, ri.preferRW
	ri.mu.Unlock()
	if c != nil {
		return c, nil
	}
	// The dial is a call like any other: it can outlive its deadline. A
	// connection that arrives after the poller gave up on it is closed by
	// whichever side sees it last.
	var (
		dialMu   sync.Mutex
		gaveUp   bool
		readOnly bool
	)
	err := ri.call(func() error {
		conn, ro, err := ri.dial(rw)
		if err != nil {
			return err
		}
		dialMu.Lock()
		defer dialMu.Unlock()
		if gaveUp {
			_ = conn.Disconnect()
			return errResidentTimeout
		}
		c, readOnly = conn, ro
		return nil
	})
	dialMu.Lock()
	if err != nil {
		gaveUp = true
		if late := c; late != nil {
			go func() { _ = late.Disconnect() }()
		}
		c = nil
	}
	dialMu.Unlock()
	if err != nil {
		return nil, err
	}
	ri.mu.Lock()
	ri.conn, ri.readOnly = c, readOnly
	ri.mu.Unlock()
	return c, nil
}

// pass is one pass of the poller: the domain list, each domain's state, and
// the definition of every domain that is new, changed or due (needsRead).
// Whatever goes wrong, the memory keeps what it had: a pass only ever adds
// what it read and forgets the domains libvirt no longer lists.
func (ri *residentInventory) pass() {
	began := time.Now()
	p := residentPass{at: began}
	defer func() { ri.record(p) }()

	c, err := ri.connection()
	if err != nil {
		p.problem = "libvirt could not be reached: " + firstLine(err.Error())
		return
	}
	var doms []libvirt.Domain
	if err := ri.call(func() error {
		var err error
		doms, _, err = c.ConnectListAllDomains(1, 0)
		return err
	}); err != nil {
		ri.dropConn()
		p.problem = "libvirt would not list its domains: " + firstLine(err.Error())
		return
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })
	p.listed = len(doms)
	listed := make([]string, 0, len(doms))
	for _, d := range doms {
		listed = append(listed, uuidString(d.UUID))
	}

	var reads []domainRead
	for _, d := range doms {
		if ri.stopped() {
			p.problem = "the daemon is stopping"
			break
		}
		if time.Since(began) >= residentPassTimeout {
			p.problem = fmt.Sprintf("the pass took longer than %s; the domains after %q keep what was known of them", residentPassTimeout, clipName(d.Name))
			break
		}
		var state uint8
		infoErr := ri.call(func() error {
			var err error
			state, _, _, _, _, err = c.DomainGetInfo(d)
			return err
		})
		if errors.Is(infoErr, errResidentTimeout) || errors.Is(infoErr, errResidentBusy) {
			ri.dropConn()
			p.problem = fmt.Sprintf("libvirt did not answer for %q: %s", clipName(d.Name), infoErr)
			break
		}
		r := newDomainRead(d, state, infoErr)
		if !ri.needsRead(r, began) {
			continue
		}
		var xmlText string
		xmlErr := ri.call(func() error {
			var err error
			xmlText, err = c.DomainGetXMLDesc(d, 0)
			return err
		})
		if errors.Is(xmlErr, errResidentTimeout) || errors.Is(xmlErr, errResidentBusy) {
			ri.dropConn()
			p.problem = fmt.Sprintf("libvirt did not answer for %q: %s", clipName(d.Name), xmlErr)
			break
		}
		// The text is parsed for <hostdev> and dropped here: nothing else
		// of a definition is kept or logged.
		r.setXML(xmlText, xmlErr)
		p.read++
		if r.unread != "" {
			p.failed++
		}
		reads = append(reads, r)
	}
	ri.store.update(listed, reads, began)

	// A read-only connection that lists domains and gives no definition at
	// all: the next pass asks on a read-write socket.
	ri.mu.Lock()
	if ri.readOnly && !ri.preferRW && p.read > 0 && p.failed == p.read {
		ri.preferRW = true
		ri.mu.Unlock()
		ri.dropConn()
		return
	}
	ri.mu.Unlock()
}

// needsRead says whether a pass reads a domain's definition: it has no
// entry (and there is room for one), its libvirt id, state or name is not
// what the entry was read at, or the entry is older than the refresh age.
func (ri *residentInventory) needsRead(r domainRead, now time.Time) bool {
	e, ok := ri.store.get(r.uuid)
	if !ok {
		return ri.store.wants(r.uuid)
	}
	return e.read.id != r.id || e.read.state != r.state || e.read.name != r.name || now.Sub(e.readAt) >= residentRefreshAge
}

// clipName bounds a domain name that goes into a note or a log line.
func clipName(name string) string {
	if len(name) > 64 {
		return name[:64] + "…"
	}
	return name
}

// record keeps how the pass went and logs it when the outcome is not the
// one last logged: a host with nobody on it gets one line per change of
// state, not one per minute.
func (ri *residentInventory) record(p residentPass) {
	held, notIndexed := ri.store.stats()
	state := "ok"
	if p.problem != "" {
		state = p.problem
	} else if notIndexed > 0 {
		state = fmt.Sprintf("%d domain(s) not indexed", notIndexed)
	}
	ri.mu.Lock()
	ri.last = p
	ri.passes++
	changed := state != ri.lastState
	ri.lastState = state
	ri.mu.Unlock()
	if !changed {
		return
	}
	if p.problem != "" {
		log.Printf("resident inventory: pass incomplete: %s (%d domain(s) held)", p.problem, held)
		return
	}
	log.Printf("resident inventory: %d domain(s) listed, %d held, %d not indexed (cap %d), %d definition(s) read, %d refused",
		p.listed, held, notIndexed, residentMaxDomains, p.read, p.failed)
}

// lastPass is how the most recent pass went, and how many passes ran.
func (ri *residentInventory) lastPass() (residentPass, int) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.last, ri.passes
}

// serve answers a census for one domain from memory: the host devices of
// its definition as last read, when the entry is younger than maxAge and
// the domain's libvirt id and state are the ones it was read at. Anything
// else is for the census to read itself.
func (ri *residentInventory) serve(r *domainRead, now time.Time, maxAge time.Duration) (age time.Duration, ok bool) {
	if ri == nil || r.state == "unknown" {
		return 0, false
	}
	e, found := ri.store.get(r.uuid)
	if !found || e.read.id != r.id || e.read.state != r.state {
		return 0, false
	}
	age = now.Sub(e.readAt)
	if age < 0 || age >= maxAge {
		return 0, false
	}
	r.pci, r.mdev, r.unread = e.read.pci, e.read.mdev, ""
	return age, true
}
