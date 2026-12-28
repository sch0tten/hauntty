package daemon

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a guest is given of the host's GPUs, computed on the
// hypervisor: the domain's own definition names the host devices it holds,
// and the host's PCI listing says which of them are display-class. Nothing is
// read inside a guest — a shut-off domain counts exactly like a running one,
// because the definition is the fact.
//
// The two answers stay three-valued: a definition that was read and names no
// host device is "no", and one that could not be read is empty. Collapsing
// the second into the first would report a domain libvirt refused to describe
// as a guest without a GPU.

// guestGPUFacts says whether a domain's definition gives it a GPU, and which.
// names maps "<vendor>:<device>" (hex, as pciGPU has them) to the card name a
// driver on this host gave. has is protocol.GuestGPUYes, protocol.GuestGPUNo,
// or "" when it is not known; why is "" unless has is "".
//
// A PCI address no card of this host has is not a GPU at all — it is a NIC or
// a disk — and counts for nothing. A mediated device no card lists stays
// unknown: the mdev is not created on the host right now, so nothing here can
// tell a vGPU from another kind of mediated device, and a known GPU of the
// same domain still decides the answer.
func guestGPUFacts(cards []pciGPU, names map[string]string, r domainRead) (has string, types []string, why string) {
	if r.unread != "" {
		return "", nil, r.unread
	}

	var unknown string // the first mediated device no card lists
	for _, a := range r.pci {
		for _, c := range cards {
			if c.addr == a {
				types = append(types, cleanGPUType(cardModelName(names, c)))
				break
			}
		}
	}
	for _, u := range r.mdev {
		t, ok := "", false
		for _, c := range cards {
			for _, m := range c.mdevs {
				if !strings.EqualFold(m.UUID, u) {
					continue
				}
				// The mdev type IS the vGPU model; a host that lists the
				// device without one says only which card it is carved from.
				t, ok = m.Type, true
				if t == "" {
					t = c.vendor + ":" + c.device
				}
				break
			}
			if ok {
				break
			}
		}
		switch {
		case ok:
			types = append(types, cleanGPUType(t))
		case unknown == "":
			unknown = u
		}
	}

	if len(types) > 0 {
		sort.Strings(types) // one entry per device, duplicates kept
		return protocol.GuestGPUYes, types, ""
	}
	if unknown != "" {
		return "", nil, "its definition names a mediated device (" + unknown + ") this host does not list"
	}
	return protocol.GuestGPUNo, nil, ""
}

// cardModelName is what the host calls a card's model: the name a driver gave
// the card's vendor:device id where one did, else the id itself, which is the
// model as precisely as the host knows it.
func cardModelName(names map[string]string, c pciGPU) string {
	if n := names[c.vendor+":"+c.device]; n != "" {
		return n
	}
	return c.vendor + ":" + c.device
}

// cleanGPUType keeps a type one item of a comma-separated list: a name with a
// comma in it would read as two types.
func cleanGPUType(t string) string {
	return strings.TrimSpace(strings.ReplaceAll(t, ",", " "))
}

// gpuModelNames is the names map for guestGPUFacts, from the cards a census
// placed: every card with a non-empty Name gives names[Vendor+":"+Device] =
// Name. Cards of the same id share a model, so the name is the same for all
// of them.
func gpuModelNames(placed []protocol.GPUCard) map[string]string {
	names := map[string]string{}
	for _, c := range placed {
		if c.Name != "" {
			names[c.Vendor+":"+c.Device] = c.Name
		}
	}
	return names
}

// maxGuestGPUNoteUnread is how many domains an unread note names before it
// stops: the count in front of it says how many there are.
const maxGuestGPUNoteUnread = 3

// applyGuestGPUFacts sets GuestHasGPU and GuestGPUType on every vm of inv.VMs
// whose Name equals the name of a read in hd.reads, and appends ONE source of
// area protocol.GuestGPUArea to inv.Sources (none when hd.reads is empty).
//
// A vm with no read is left untouched: this census has nothing to say about
// it, and empty is already "not read". Where a definition could not be read,
// the source is an error over these two fields alone — the guest itself was
// still censused.
func applyGuestGPUFacts(inv *protocol.InventoryInfo, cards []pciGPU, names map[string]string, hd hostDomains) {
	if len(hd.reads) == 0 {
		return
	}
	total := 0
	var unread []string
	for i := range inv.VMs {
		var read *domainRead
		for j := range hd.reads {
			if hd.reads[j].name == inv.VMs[i].Name {
				read = &hd.reads[j]
				break
			}
		}
		if read == nil {
			continue
		}
		total++
		has, types, why := guestGPUFacts(cards, names, *read)
		inv.VMs[i].GuestHasGPU, inv.VMs[i].GuestGPUType = has, types
		if has == "" {
			unread = append(unread, inv.VMs[i].Name+": "+why)
		}
	}

	src := protocol.SourceInfo{Area: protocol.GuestGPUArea, Source: hd.source, Status: "ok"}
	if hd.fromMemory > 0 {
		// Values of a previous read kept in memory: the facts are true, but
		// the reader has to know how old the oldest of them is.
		age := hd.ageS
		src.AgeS = &age
		src.Note = fmt.Sprintf("%d of %d domain definitions served from the resident inventory", hd.fromMemory, len(hd.reads))
	}
	if len(unread) > 0 {
		first := unread
		if len(first) > maxGuestGPUNoteUnread {
			first = first[:maxGuestGPUNoteUnread]
		}
		src.Status = "error"
		src.Note = fmt.Sprintf("%d of %d domains: host devices not read (%s)", len(unread), total, strings.Join(first, "; "))
	}
	inv.Sources = append(inv.Sources, src)
}
