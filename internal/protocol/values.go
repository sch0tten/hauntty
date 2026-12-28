package protocol

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The values a census field takes, and the names a census request may
// carry. Package daemon writes them, packages census and cli read them, and
// both sides check a request's names by the same rule; they are named here
// so that the reading side does not have to link the collectors.

// Tiers of a guest census taken over the agent (VMInfo.NestedTier).
//
// A hypervisor does not own its guests' images, so "a hauntty is in the
// guest" is one way to census a guest, not a precondition for it (ADR-0007).
// Each way is a tier; the daemon tries them in order and records which one
// answered:
//
//	guest-binary  a trusted hauntty already in the guest runs its own census —
//	              the most precise, and what --deploy forces everywhere
//	shell-probe   THE DEFAULT where there is none: one read-only sh script
//	              over guest-exec, parsed on the hypervisor; writes nothing
//	agent-info    the agent refuses guest-exec: its own queries give the
//	              machine facts, and the guest stays incomplete
//
// A tier that cannot answer for a guest says why and the next one is tried.
const (
	TierGuestBinary = "guest-binary"
	TierShellProbe  = "shell-probe"
	TierAgentInfo   = "agent-info"
)

// Trust kinds a guest candidate can carry (GuestBin.Trust).
const (
	TrustDigest    = "digest"
	TrustRoot      = "root"
	TrustUntrusted = "untrusted"
)

// The telemetry field of a card whose readings this census does not have,
// and why (GPUCard.Telemetry): its driver is in a guest, nothing here can
// read it, or the driver does not report.
const (
	TelemetryInGuest     = "in-guest"
	TelemetryUnavailable = "unavailable"
	TelemetryUnsupported = "unsupported"
)

// CensusAreas are the parts a census can be narrowed to (inventory
// --collect). Each is the area, or the first word of the area, of the
// sources that report it. containers/os (each running container's OS and
// the asked packages in it, read out of its root) is read through
// containers: it is collected only with them.
var CensusAreas = []string{"containers", "containers/os", "ports", "units", "vms"}

// ContainerStateArea is the facet of the containers that the runtime's
// inspect states: restart count and policy, last exit status, start and
// finish times, networks and addresses (ContainerInfo.Restarts …
// Networks). It is read with the containers, by the same call per scope,
// and is no part of its own: a narrowed census that collects the
// containers collects it. A source of this area is written only where it
// could not be read (a blind spot over these fields alone).
const ContainerStateArea = "containers/state"

// GuestGPUArea is the facet of the vms that says which domains a GPU is
// given to (VMInfo.GuestHasGPU, GuestGPUType): read from each
// domain's definition on the hypervisor, with the GPU census. Its source
// carries age_s when a value came from the daemon's resident inventory, and
// is a blind spot over these two fields alone where a definition could not
// be read.
const GuestGPUArea = "vms/gpu"

// The values of VMInfo.GuestHasGPU. Empty is "not read", never GuestGPUNo.
const (
	GuestGPUYes = "yes"
	GuestGPUNo  = "no"
)

// RestartPolicies are the restart policies a container can carry
// (ContainerInfo.RestartPolicy), in the runtimes' own words; Kubernetes'
// Always, OnFailure and Never read always, on-failure and no.
var RestartPolicies = []string{"no", "always", "on-failure", "unless-stopped"}

// The origin of a listener (PortInfo.Origin): what started the process that
// holds the socket, read from that process's cgroup (OriginOf).
const (
	OriginUnit      = "unit"      // a system unit: a service, or a scope a system service registered
	OriginUserUnit  = "user-unit" // a unit of a user's own systemd manager
	OriginContainer = "container" // a container's scope or cgroup
	OriginSocket    = "socket"    // a systemd manager itself (its init.scope): socket activation
	OriginSession   = "session"   // a login session's scope: started by hand
	OriginNone      = "none"      // a cgroup no systemd manager made
)

// OriginValues are the origins, in the order the contract lists them.
var OriginValues = []string{OriginUnit, OriginUserUnit, OriginContainer, OriginSocket, OriginSession, OriginNone}

// unitsArea is the area of the unit census's source.
const unitsArea = "units"

var unitNameRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]+$`)

// unitSuffixes are systemd's unit types; a name without one is a service.
var unitSuffixes = []string{".service", ".socket", ".target", ".timer", ".mount", ".automount", ".path", ".slice", ".scope", ".swap", ".device"}

// CleanUnitNames validates --unit names (systemd's unit-name alphabet, so a
// name can never be read as an option or reach a shell as anything but one
// word), gives a bare name its ".service", and sorts and deduplicates.
func CleanUnitNames(names []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if len(n) > 255 || strings.HasPrefix(n, "-") || !unitNameRE.MatchString(n) {
			return nil, fmt.Errorf("--unit %q: not a systemd unit name (letters, digits, and : _ . @ \\ -)", n)
		}
		typed := false
		for _, s := range unitSuffixes {
			if strings.HasSuffix(n, s) {
				typed = true
				break
			}
		}
		if !typed {
			n += ".service"
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

var pkgNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+._:-]*$`)

// CleanPackageNames validates --pkg names — exact package names only, in the
// alphabet every supported manager uses, so a name is never a pattern, an
// option or shell syntax — and sorts and deduplicates them.
func CleanPackageNames(names []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if len(n) > 200 || !pkgNameRE.MatchString(n) {
			return nil, fmt.Errorf("--pkg %q: exact package names only (^[a-z0-9][a-z0-9+._:-]*$)", n)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}
