package protocol

// KernelReport is one machine's answer to "which kernel errors happened"
// (hauntty kernel; `kernel --self --json` prints exactly this). Lines are
// grouped by a normalized message (PCI addresses, hex, numbers → <pci>,
// <hex>, <n>) so a 3,800-line retry flood is one row with a count.
type KernelReport struct {
	Machine         string        `json:"machine"`
	Via             string        `json:"via,omitempty"`    // staged-binary | guest-binary | guest-shell | self
	Binary          string        `json:"binary,omitempty"` // the hauntty that produced it (path + version), when one did
	Source          string        `json:"source"`           // journal | sudo-journal | dmesg | sudo-dmesg (+"-shell" from the shell fallback) | none
	Priority        string        `json:"priority"`         // the threshold: this level and more severe
	Since           string        `json:"since"`            // "boot" or an RFC3339 instant
	RingWrapped     bool          `json:"ring_wrapped"`     // the kernel ring buffer no longer holds this boot's start
	Ring            *KernelRing   `json:"ring,omitempty"`
	Total           int           `json:"total"`              // matching lines
	Injected        int           `json:"injected,omitempty"` // of total: lines whose syslog facility is not kernel
	Groups          []KernelGroup `json:"groups"`
	GroupsTruncated int           `json:"groups_truncated,omitempty"` // groups not listed (smallest counts)
	Notes           []string      `json:"notes,omitempty"`
	ErrorCode       string        `json:"error_code,omitempty"`
	Error           string        `json:"error,omitempty"`
	// Attempts is set by the fleet client (hauntty kernel --each), never by a
	// machine: how many tries this machine's query took when a transient
	// transport failure was retried. Omitted when the first try was the only one.
	Attempts int `json:"attempts,omitempty"`
}

// KernelRing is the evidence behind ring_wrapped: how many kernel lines the
// journal holds for this boot vs how many the ring buffer (dmesg) still has,
// and the timestamp of the oldest record the ring kept.
type KernelRing struct {
	JournalLines int     `json:"journal_lines"`
	DmesgLines   int     `json:"dmesg_lines"`
	DmesgFirstS  float64 `json:"dmesg_first_s"`  // seconds since boot of the oldest ring record (0 = boot is still there)
	Readable     bool    `json:"dmesg_readable"` // false: dmesg was not readable, ring state unknown
	Note         string  `json:"note,omitempty"`
}

// KernelGroup is one normalized message with its count and time span.
// UserspaceInjected marks lines a PROCESS wrote to /dev/kmsg (syslog
// facility other than kernel): they look like kernel messages in dmesg and
// the journal's -k view, and are not.
type KernelGroup struct {
	Pattern           string `json:"pattern"`
	Count             int    `json:"count"`
	Priority          string `json:"priority"` // most severe in the group
	Facility          string `json:"facility"` // kern | user | daemon | ... | unknown
	UserspaceInjected bool   `json:"userspace_injected,omitempty"`
	First             string `json:"first,omitempty"` // RFC3339
	Last              string `json:"last,omitempty"`
	Sample            string `json:"sample"`
}
