package protocol

// InventoryInfo is a live census of what a host is running — VMs, containers,
// and listening ports — taken by the daemon on the remote side. It enumerates
// reality in a machine-diffable shape so any hand-written infrastructure
// declaration becomes a testable claim (the "drift oracle" of ADR-0001). It
// deliberately does NOT govern anything: no start/stop/restart, no caching —
// every call is a fresh read.
type InventoryInfo struct {
	Hostname  string `json:"hostname"`
	MachineID string `json:"machine_id,omitempty"` // /etc/machine-id — identity over names; fleets collide on hostnames
	// The hardware's identity, for joining a BMC's report to this machine
	// (ADR-0016): the MACs of its physical NICs (lowercase, sorted), and the
	// SMBIOS system UUID where it could be read (lowercase; root only on Linux).
	NICMACs    []string        `json:"nic_macs,omitempty"`
	HWUUID     string          `json:"hw_uuid,omitempty"`
	TakenAt    string          `json:"taken_at"`         // RFC3339 UTC — a census is only meaningful with its timestamp
	Access     *AccessInfo     `json:"access,omitempty"` // the vantage the census ran with = the ceiling on what it could see
	VMs        []VMInfo        `json:"vms,omitempty"`
	Containers []ContainerInfo `json:"containers,omitempty"`
	Ports      []PortInfo      `json:"ports,omitempty"`
	Sources    []SourceInfo    `json:"sources"`               // every probe attempted, honest per-area status
	Units      []UnitInfo      `json:"units,omitempty"`       // running non-stock services + failed units (system and users' managers)
	UnitsStock int             `json:"units_stock,omitempty"` // running system services left out as stock OS plumbing (count only)
	// Kubernetes Services that expose something outside the cluster network
	// (NodePort, LoadBalancer, externalIPs). kube-proxy serves them with NAT
	// rules, not a listening socket, so the port census alone never shows them.
	K8sServices []K8sService `json:"k8s_services,omitempty"`
	Visibility  *Visibility  `json:"visibility,omitempty"`
	Warnings    []string     `json:"warnings,omitempty"`

	// Via says which code took this census: "daemon" (the session's daemon
	// answered the inventory op) or "staged-binary" (a client-matching
	// binary ran `inventory --self` through the session, because the daemon
	// is older than the client — ADR-0005). Set by the client; empty in a
	// census a daemon or --self returns on its own.
	Via    string      `json:"via,omitempty"`
	Staged *StagedInfo `json:"staged,omitempty"`

	// Machine facts and asked-for facets (ADR-0006). OS is always present
	// in a census taken by a build that collects them, which is also how a
	// reader tells such a census from an older one.
	OS       *OSInfo       `json:"os,omitempty"`
	Packages []PackageInfo `json:"packages,omitempty"` // --pkg: one row per asked-for name
	Kernel   *KernelBrief  `json:"kernel,omitempty"`   // --kernel: this boot's kernel errors, in brief

	// Health and GPUs (--health, ADR-0008): this machine's load, pressure,
	// memory and steal with the flags they raise, and its GPUs — listed from
	// sysfs PCI whatever driver holds them, each with where it is placed.
	Health *MachineHealth `json:"health,omitempty"`
	GPUs   []GPUCard      `json:"gpus,omitempty"`
	// HealthThresholds are the values behind every health and GPU flag of
	// this census, so a reader never has to know them from a document.
	HealthThresholds *HealthThresholds `json:"health_thresholds,omitempty"`

	// Guest scope and fan-out of THIS machine's census of its guests.
	// VMMatch echoes the --vm-match globs that were applied (vms[] holds
	// only matching domains; VMsFiltered counts the ones left out) — a
	// census that carries no echo was not filtered.
	VMMatch       []string `json:"vm_match,omitempty"`
	VMsFiltered   int      `json:"vms_filtered,omitempty"`
	GuestParallel int      `json:"guest_parallel,omitempty"`     // guests in flight (limit used)
	ParallelMin   int      `json:"guest_parallel_min,omitempty"` // lowest the pressure guard took it to
	ThrottledS    *float64 `json:"throttled,omitempty"`          // seconds spent below the limit; present (0 included) whenever guest_parallel is
	PressureGuard string   `json:"pressure_guard,omitempty"`     // "off: …" when PSI could not be read

	// Collected are the parts (CensusAreas) this census of this machine was
	// narrowed to, sorted; empty = every part. A part not in it was not
	// read here: its lines are absent because nobody looked, which is
	// neither "none" nor a blind spot of the machine.
	Collected []string `json:"collected,omitempty"`
}

// MachineHealth is one machine's health at the moment of the census. Numbers
// change from one census to the next; Flags are what --diff and --by-fact
// compare.
type MachineHealth struct {
	UptimeS float64   `json:"uptime_s,omitempty"`
	Load    []float64 `json:"load,omitempty"` // 1, 5, 15 minutes
	CPUs    int       `json:"cpus,omitempty"`
	// PSI `some avg10`, percent. nil: this machine exposes no PSI — the
	// fields read "n/a" and no pressure flag can be raised.
	PSI         *PressureTriple `json:"psi,omitempty"`
	MemAvailKB  uint64          `json:"mem_avail_kb,omitempty"`
	MemTotalKB  uint64          `json:"mem_total_kb,omitempty"`
	SwapUsedKB  uint64          `json:"swap_used_kb,omitempty"`
	SwapTotalKB uint64          `json:"swap_total_kb,omitempty"`
	// StealPct is the share of CPU time the hypervisor gave to others between
	// two /proc/stat samples about a second apart. nil: not measured.
	StealPct *float64 `json:"steal_pct,omitempty"`
	Flags    []string `json:"flags"` // psi-cpu, psi-mem, psi-io, load-high, mem-low, swap-used, steal-high; empty = ok
}

// PressureTriple is PSI `some avg10` for cpu, memory and io.
type PressureTriple struct {
	CPU float64 `json:"cpu"`
	Mem float64 `json:"mem"`
	IO  float64 `json:"io"`
}

// HealthThresholds are the constants every health and GPU flag is decided by.
type HealthThresholds struct {
	PSICPU            float64 `json:"psi_cpu"`                    // psi-cpu above this (some avg10, %)
	PSIMem            float64 `json:"psi_mem"`                    // psi-mem
	PSIIO             float64 `json:"psi_io"`                     // psi-io
	LoadPerCPU        float64 `json:"load_per_cpu"`               // load-high: load1 / cpus above this
	MemAvailPct       float64 `json:"mem_avail_pct"`              // mem-low: available below this % of total
	SwapUsedPct       float64 `json:"swap_used_pct"`              // swap-used: above this % of swap
	StealPct          float64 `json:"steal_pct"`                  // steal-high
	GPUHotMarginC     int     `json:"gpu_hot_margin_c"`           // gpu-hot: within this many °C of the card's slowdown threshold
	GPUPowerMaxPct    float64 `json:"gpu_power_max_pct"`          // gpu-power-max: draw above this % of the limit
	GPUBusyUtilPct    int     `json:"gpu_busy_util_pct"`          // the utilization above which clock and link are judged at all
	GPUClockLowPct    float64 `json:"gpu_clock_low_pct"`          // gpu-clock-low: clock below this % of max, when busy
	GPUThrottleMask   string  `json:"gpu_throttle_mask"`          // the reason bits that raise gpu-throttled
	GPUThrottleInform string  `json:"gpu_throttle_informational"` // reason bits that are named and never a flag
}

// GPUCard is one GPU as the machine's PCI bus lists it — whatever driver
// holds it — with where it is placed and, where the card can be read from
// this machine, its telemetry.
type GPUCard struct {
	PCI        string `json:"pci"`    // 0000:01:00.0
	Vendor     string `json:"vendor"` // PCI vendor id, hex: 10de
	Device     string `json:"device"` // PCI device id, hex
	Name       string `json:"name,omitempty"`
	Driver     string `json:"driver"` // nvidia | vfio-pci | nouveau | … | none
	IOMMUGroup string `json:"iommu_group,omitempty"`
	// Placement: "host" (a host driver holds it), "host+mig" (MIG mode on),
	// "vgpu" (mediated devices carved from it), "vm:<domain>" (a RUNNING
	// domain's hostdev names it), "unbound" (no host driver, no running domain).
	Placement string `json:"placement"`
	// ReservedFor: shut-off domains whose configuration names this card.
	ReservedFor []string `json:"reserved_for,omitempty"`
	// Telemetry says why Info is absent: "in-guest" (read it under the
	// guest's path), "in-guest (not readable: …)", "unavailable" (no NVIDIA
	// driver on this machine for it), "unsupported" (not an NVIDIA card).
	// Empty: Info was read (Source says how).
	Telemetry string   `json:"telemetry,omitempty"`
	Source    string   `json:"source,omitempty"` // nvml | nvidia-smi
	Info      *GPUInfo `json:"info,omitempty"`
	// Reasons decodes Info.ThrottleMask: the names the driver's header
	// defines, and every other bit raw ("0x400") — never mapped by guess.
	Reasons []string      `json:"reasons,omitempty"`
	MIG     []GPUInstance `json:"mig,omitempty"`   // host+mig: the instances
	VGPUs   []GPUMdev     `json:"vgpus,omitempty"` // vgpu: the mediated devices and who holds each
	Procs   []string      `json:"procs,omitempty"` // host cards: who computes on it — container, vm:<domain>, unit or process name
	Flags   []string      `json:"flags"`           // gpu-throttled, gpu-hot, gpu-capped, gpu-power-max, gpu-clock-low, gpu-link-degraded, gpu-ecc; empty = ok
}

// GPUInstance is one MIG instance of a card. Index is the instance's place
// in the driver's list of MIG devices; the two ids are the driver's own and
// are what a process's gpu_instance_id and compute_instance_id refer to.
// Memory is present when it was read (0 used is an idle instance).
type GPUInstance struct {
	Index             int    `json:"index"`
	Profile           string `json:"profile,omitempty"` // 1g.24gb
	MemUsedMiB        *int   `json:"mem_used_mib,omitempty"`
	MemTotalMiB       *int   `json:"mem_total_mib,omitempty"`
	GPUInstanceID     *int   `json:"gpu_instance_id,omitempty"`
	ComputeInstanceID *int   `json:"compute_instance_id,omitempty"`
	UUID              string `json:"uuid,omitempty"` // MIG-…
}

// GPUMdev is one mediated device (vGPU) carved from a card.
type GPUMdev struct {
	UUID   string `json:"uuid"`
	Type   string `json:"type,omitempty"`   // the mdev type, e.g. nvidia-558
	Domain string `json:"domain,omitempty"` // the libvirt domain whose configuration names it ("" = none)
}

// OSInfo is what kind of machine a census describes, read from artifacts
// (os-release, /proc, well-known paths) — nothing is executed to learn it.
type OSInfo struct {
	ID        string `json:"id,omitempty"`         // os-release ID: ubuntu, debian, rhel, alpine, … (darwin: macos)
	VersionID string `json:"version_id,omitempty"` // os-release VERSION_ID
	Pretty    string `json:"pretty,omitempty"`     // os-release PRETTY_NAME
	Kernel    string `json:"kernel,omitempty"`     // uname -r
	Arch      string `json:"arch,omitempty"`       // uname -m
	Init      string `json:"init"`                 // systemd | openrc | sysvinit | busybox | unknown (darwin: launchd)
	Pkg       string `json:"pkg"`                  // dpkg | rpm | apk | pacman | "" (none recognised)
}

// PackageInfo is one package asked for with --pkg.
type PackageInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"` // several installed instances: comma-joined
	Manager string `json:"manager"`           // dpkg | rpm | apk | pacman
	Status  string `json:"status"`            // installed | absent | unsupported (a container whose package database is not plain text: rpm)
}

// KernelBrief is the census's short form of the kernel report (hauntty
// kernel): this boot, priority err and worse. Errors counts the lines the
// KERNEL logged; lines a process wrote to /dev/kmsg are counted apart in
// Injected, and their groups are marked userspace_injected.
type KernelBrief struct {
	Errors          int                `json:"errors"`
	Injected        int                `json:"injected,omitempty"`
	RingWrapped     bool               `json:"ring_wrapped"`
	Groups          []KernelBriefGroup `json:"groups"`                     // largest first, at most 5
	GroupsTruncated int                `json:"groups_truncated,omitempty"` // groups not listed
}

// KernelBriefGroup is one normalized message of a KernelBrief.
type KernelBriefGroup struct {
	Msg               string `json:"msg"` // the normalized pattern (<pci>, <hex>, <n>): stable across censuses
	Count             int    `json:"count"`
	Prio              string `json:"prio"`
	UserspaceInjected bool   `json:"userspace_injected,omitempty"`
}

// UnitInfo is one systemd unit the census reports: a running service that is
// not stock OS plumbing (internal/daemon/inv_units.go stockUnit), or any failed unit.
// Scope "user" rows come from a user's own manager (systemctl --user -M
// <user>@), which is where lingering users run services.
type UnitInfo struct {
	Unit  string `json:"unit"`
	Scope string `json:"scope"`           // "system" | "user"
	Owner string `json:"owner,omitempty"` // user scope: whose manager
	State string `json:"state"`           // "running" | "failed"; a unit asked for with --unit: systemd's ActiveState (active | inactive | failed | activating | …) or "absent"
	Desc  string `json:"desc,omitempty"`
	// Enabled is systemd's UnitFileState (enabled, disabled, static, masked,
	// …); empty when it could not be read.
	Enabled string `json:"enabled,omitempty"`
	// Named marks a unit reported because --unit asked for it: its State is
	// the ActiveState vocabulary above, whatever it is doing.
	Named bool   `json:"named,omitempty"`
	Sub   string `json:"sub,omitempty"` // named units: systemd's SubState (running, exited, dead, …)
}

// K8sService is one externally reachable Kubernetes Service. Ports carries
// one entry per service port; NodePort is 0 when the type does not allocate one.
type K8sService struct {
	Namespace   string           `json:"namespace"`
	Name        string           `json:"name"`
	Type        string           `json:"type"` // "NodePort" | "LoadBalancer" | "ClusterIP" (only with externalIPs)
	ClusterIP   string           `json:"cluster_ip,omitempty"`
	ExternalIPs []string         `json:"external_ips,omitempty"`
	Ports       []K8sServicePort `json:"ports,omitempty"`
}

// K8sServicePort is one port of a K8sService.
type K8sServicePort struct {
	Protocol   string `json:"protocol"` // "TCP" | "UDP" | "SCTP"
	Port       int    `json:"port"`
	NodePort   int    `json:"node_port,omitempty"`
	TargetPort string `json:"target_port,omitempty"` // number or named port, as declared
}

// AccessInfo is the privilege the census ran with. A reader cannot judge an
// empty result without it: "no rootful containers" means something different
// from an unprivileged probe than from a root one.
type AccessInfo struct {
	Root bool   `json:"root"`
	Sudo string `json:"sudo"` // "ok" | "denied" | "absent" | "disabled" (--no-sudo)
}

// Visibility is the consolidated honesty rollup: did this census see
// everything it tried to, and if not, exactly where was it blind. Derived from
// sources + warnings + nested guests, so one boolean answers "may I conclude
// nothing runs here". Blind spots are plain language, meant to be read.
type Visibility struct {
	Complete   bool     `json:"complete"`
	BlindSpots []string `json:"blind_spots"`
}

// SourceInfo records how one area of the inventory was (or wasn't) read.
// "no containers listed" is fatally ambiguous without it: absent runtime,
// denied permission, and empty host all look identical otherwise.
type SourceInfo struct {
	Area   string `json:"area"`             // e.g. "containers/docker-system", "vms", "ports"
	Source string `json:"source,omitempty"` // how it was read: "api", "cli", "sudo-cli", "procfs", "procfs+ss"
	Status string `json:"status"`           // "ok", "absent", "denied", "error"
	Note   string `json:"note,omitempty"`
	// AgeS is the age, in seconds, of the oldest value of this area that was
	// served from the daemon's resident inventory and not read for this
	// census. Absent: everything was read for this census.
	AgeS *int `json:"age_s,omitempty"`
}

// VMInfo is one libvirt guest. Nested is filled client-side only: when the
// caller holds a live session to the guest, the guest's own inventory is
// embedded here (pstree-style), so one call can show containers inside VMs.
type VMInfo struct {
	Name   string   `json:"name"`
	UUID   string   `json:"uuid,omitempty"` // libvirt domain UUID — the fleet-unique key
	State  string   `json:"state"`          // "running", "shut off", "paused", ...
	VCPU   int      `json:"vcpu,omitempty"`
	MemMiB uint64   `json:"mem_mib,omitempty"` // maximum memory
	CurMiB uint64   `json:"cur_mib,omitempty"` // current memory (the balloon's actual), native libvirt tier
	IPs    []string `json:"ips,omitempty"`
	// GuestHasGPU and GuestGPUType are hypervisor facts, read from
	// the domain's definition and never from inside the guest, with the GPU
	// census (--health). GuestHasGPU is "yes" when the definition names a
	// display-class PCI card whole or a mediated device of one, "no" when its
	// host devices were read and name none, and empty when they were not
	// read: unread is never "no". The definition is what counts, running or
	// not (State says which). GuestGPUType has one entry per such device:
	// the card's name where a driver on the host names that vendor:device
	// id, else "<vendor>:<device>"; for a mediated device its mdev type.
	GuestHasGPU  string      `json:"guest_has_gpu,omitempty"`
	GuestGPUType []string    `json:"guest_gpu_type,omitempty"`
	Agent        *GuestAgent `json:"agent,omitempty"`      // qemu-guest-agent reachability (native libvirt tier only)
	Hauntty      *GuestBin   `json:"hauntty,omitempty"`    // hauntty found inside the guest, when one was looked for
	Deployed     bool        `json:"deployed,omitempty"`   // this census wrote its build into the guest (--deploy)
	NestedVia    string      `json:"nested_via,omitempty"` // "session" | "guest-agent" — how Nested was obtained
	// NestedTier names what answered inside the guest when Nested came over
	// the guest agent. "guest-binary": a hauntty in the guest ran
	// its own census (one already there, or the one --deploy just placed:
	// see Deployed). "shell-probe": no trusted hauntty there — a read-only
	// sh script over guest-exec, parsed on the hypervisor; nothing was
	// written in the guest. "agent-info": the agent refuses guest-exec, so
	// only machine facts are known (its own queries) and the guest's
	// contents stay a blind spot. Tiers are tried in that order, and a
	// census always says which one answered for each guest.
	NestedTier string `json:"nested_tier,omitempty"`
	NestNote   string `json:"nest_note,omitempty"` // why Nested is absent — or, beside a Nested census, what it could not answer — in the words that name the fix
	// NestInfo is something worth knowing about HOW the guest was censused
	// that is no gap in the census: an older hauntty in the guest that was
	// bypassed because the read-only script answers what it could not.
	// Never a blind spot.
	NestInfo string         `json:"nest_info,omitempty"`
	Nested   *InventoryInfo `json:"nested,omitempty"`
}

// ContainerInfo is one container as its runtime reports it. Ports are kept as
// display strings ("0.0.0.0:443->443/tcp") — honest passthrough, no schema of
// our own. Labels are present only when read via the runtime API socket.
type ContainerInfo struct {
	Runtime string            `json:"runtime"`         // "docker" | "podman" | k8s rows: "containerd" | "cri-o" | "docker"
	Scope   string            `json:"scope"`           // "system" (rootful) | "user" (rootless) | "k8s" (a Kubernetes pod's container)
	Owner   string            `json:"owner,omitempty"` // rootless only: the user whose podman owns it — a census taken as root sees several
	ID      string            `json:"id"`              // short id
	Name    string            `json:"name"`
	Image   string            `json:"image"`
	State   string            `json:"state"`  // "running", "exited", ...
	Status  string            `json:"status"` // human, e.g. "Up 3 days"
	Ports   []string          `json:"ports,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
	// Kubernetes rows (scope "k8s", runtime containerd | cri-o | docker):
	// the pod and namespace the container belongs to. Pod sandbox (pause)
	// containers are never listed.
	Namespace string `json:"namespace,omitempty"`
	Pod       string `json:"pod,omitempty"`
	// OS is what the container's image is, read out of band from its root
	// filesystem through /proc/<pid>/root and never by exec into it, so it
	// works for images with no shell. Running containers only.
	OS *ContainerOS `json:"os,omitempty"`
	// Packages are the --pkg names looked up in the container's own package
	// database (dpkg status, apk installed), the same way.
	Packages []PackageInfo `json:"packages,omitempty"`
	// The runtime's record of the container's runs (the containers/state
	// facet), read with ONE inspect per runtime scope. Restarts is nil when
	// it was not read (a row read from a store on disk, a census taken
	// before this facet); a read zero is 0.
	Restarts *int `json:"restarts,omitempty"`
	// RestartPolicy is the policy's name: no, always, on-failure,
	// unless-stopped (a Kubernetes container: its pod's policy, in these
	// words). Empty = not read, or a source that does not give it (crictl).
	RestartPolicy string `json:"restart_policy,omitempty"`
	// ExitCode is the last run's exit status of a container that is not
	// running and has run: exited, dead, stopped, restarting, or a
	// Kubernetes container waiting to run again (its last termination's).
	ExitCode *int `json:"exit_code,omitempty"`
	// StartedAt and FinishedAt are the runtime's timestamps of the last
	// start and the last exit, RFC 3339; empty = never, or not read. They
	// move on every restart, so no flat line carries them.
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	// Networks are the networks the container is attached to, with its
	// addresses on each; an address is empty where it holds none (not
	// running, host network).
	Networks []ContainerNet `json:"networks,omitempty"`
}

// ContainerNet is one network of a container. Name is empty for a
// Kubernetes pod's network (the runtime does not name it).
type ContainerNet struct {
	Name string `json:"name,omitempty"`
	IP   string `json:"ip,omitempty"`
	IPv6 string `json:"ipv6,omitempty"`
}

// ContainerOS is a container image's os-release, in brief. ID "unknown": the
// image has no os-release (scratch, some distroless) — stated, not omitted.
type ContainerOS struct {
	ID        string `json:"id"`
	VersionID string `json:"version_id,omitempty"`
	Pkg       string `json:"pkg,omitempty"` // dpkg | apk | rpm | pacman | "" — the package database found in the image
}

// PortInfo is one listening socket, with best-effort process attribution:
// PID/Comm/Unit are filled where /proc allows (own processes always; all
// processes when passwordless sudo lets the daemon run `ss -p`). The systemd
// unit comes from /proc/<pid>/cgroup — world-readable, so it works whenever
// the PID is known.
type PortInfo struct {
	Proto string `json:"proto"` // "tcp", "tcp6", "udp", "udp6"
	Addr  string `json:"addr"`
	Port  int    `json:"port"`
	UID   int    `json:"uid"`
	User  string `json:"user,omitempty"` // login name of uid from the machine's passwd, else the number
	PID   int    `json:"pid,omitempty"`
	Comm  string `json:"comm,omitempty"`
	Unit  string `json:"unit,omitempty"` // systemd unit (e.g. "caddy.service")
	VM    string `json:"vm,omitempty"`   // libvirt domain, when the unit is a machine-qemu scope (e.g. a VNC console port)
	// Origin is what started the listening process, from its cgroup
	// (OriginOf): unit, user-unit, container, socket, session or none.
	// Empty when the process or its cgroup could not be read.
	Origin string `json:"origin,omitempty"`
}
