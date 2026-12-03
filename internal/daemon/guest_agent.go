package daemon

import "github.com/digitalocean/go-libvirt"

// The two interfaces below are every call this package makes to libvirt.
// *libvirt.Libvirt satisfies both as it is, so production code has no
// adapter of its own to get wrong; the tests put a hypervisor and a guest
// agent that enforce the real ones' limits behind the same methods.

// agentCaller is the one way into a guest: a single qemu-guest-agent
// command, as JSON text, to one domain, answered with JSON text.
//
// The functions that reach into a guest (agentExec, agentWriteFile,
// agentReadFile, the probes, the deploy) take this and nothing wider, so
// what they can do to a hypervisor is what this method can do. timeout is
// libvirt's: seconds when positive, and for the values below 1 one of
// "wait for ever", "libvirt's default" (which is to wait for ever) and "do
// not wait". Every caller goes through agentCallT, which passes a positive
// number of seconds: an agent that has stopped answering has to become an
// error here, because the only other way out of a blocked call is a login
// to the guest.
type agentCaller interface {
	QEMUDomainAgentCommand(dom libvirt.Domain, cmd string, timeout int32, flags uint32) (libvirt.OptString, error)
}

// hypervisor is what a virtConn asks of the local libvirt daemon: the
// domains it defines and what they are, a domain by name or UUID, the
// addresses its DHCP server leased, and the agent channel.
type hypervisor interface {
	agentCaller
	ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error)
	DomainGetInfo(dom libvirt.Domain) (state uint8, maxMem, memory uint64, nrVirtCPU uint16, cpuTime uint64, err error)
	DomainGetXMLDesc(dom libvirt.Domain, flags libvirt.DomainXMLFlags) (string, error)
	DomainLookupByName(name string) (libvirt.Domain, error)
	DomainLookupByUUID(uuid libvirt.UUID) (libvirt.Domain, error)
	DomainInterfaceAddresses(dom libvirt.Domain, source, flags uint32) ([]libvirt.DomainInterface, error)
	Disconnect() error
}

var _ hypervisor = (*libvirt.Libvirt)(nil)
