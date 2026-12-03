package protocol

// HealthInfo is a point-in-time snapshot of the remote host's load, memory
// pressure, and GPUs — gathered by the daemon on the remote side and returned
// over the hauntty channel so an agent never has to shell out and parse.
type HealthInfo struct {
	Hostname  string         `json:"hostname,omitempty"`
	UptimeS   float64        `json:"uptime_s,omitempty"`
	NumCPU    int            `json:"num_cpu,omitempty"`
	LoadAvg   []float64      `json:"loadavg,omitempty"`  // [1m, 5m, 15m]
	Pressure  map[string]PSI `json:"pressure,omitempty"` // keyed "cpu" / "memory" / "io" (PSI; empty if kernel lacks CONFIG_PSI)
	Memory    *MemInfo       `json:"memory,omitempty"`
	GPUs      []GPUInfo      `json:"gpus,omitempty"`
	GPUSource string         `json:"gpu_source,omitempty"` // how GPU data was obtained, e.g. "nvidia-smi"
	GPUNote   string         `json:"gpu_note,omitempty"`   // why GPUs is empty (e.g. "nvidia-smi not found")
	Warnings  []string       `json:"warnings,omitempty"`   // non-fatal gather errors (a metric was unavailable)
}

// PSI is Linux Pressure Stall Information for one resource: the fraction of
// time (percent) tasks stalled waiting on it, averaged over 10/60/300s.
// "some" = at least one task stalled; "full" = all non-idle tasks stalled
// (full is not reported by the kernel for cpu).
type PSI struct {
	SomeAvg10  float64 `json:"some_avg10"`
	SomeAvg60  float64 `json:"some_avg60"`
	SomeAvg300 float64 `json:"some_avg300"`
	FullAvg10  float64 `json:"full_avg10,omitempty"`
	FullAvg60  float64 `json:"full_avg60,omitempty"`
	FullAvg300 float64 `json:"full_avg300,omitempty"`
}

// MemInfo is the host memory picture (kilobytes, as /proc/meminfo reports).
type MemInfo struct {
	TotalKB     uint64 `json:"total_kb"`
	AvailableKB uint64 `json:"available_kb"`
	FreeKB      uint64 `json:"free_kb"`
	CachedKB    uint64 `json:"cached_kb,omitempty"`
	SwapTotalKB uint64 `json:"swap_total_kb,omitempty"`
	SwapFreeKB  uint64 `json:"swap_free_kb,omitempty"`
}

// GPUInfo is one GPU's telemetry, read in-process from the NVIDIA driver via
// NVML, or from nvidia-smi. Every field is best-effort, and a metric the
// board, the driver or the source did not report is never written as a
// reading:
//
//   - a metric whose true value can be 0 (utilization, memory, fan speed,
//     link throughput, error counts) is a pointer: present, 0 included,
//     exactly when it was read, and absent when it was not;
//   - a metric whose true value is never 0 on a card that answers
//     (temperature, power, clocks, link generation) stays a plain number
//     and is omitted at 0, which there can only mean "not reported".
//
// One of these per device.
type GPUInfo struct {
	// Identity
	Index    int    `json:"index"`
	Name     string `json:"name"`
	UUID     string `json:"uuid,omitempty"`
	Serial   string `json:"serial,omitempty"`
	PCIBusID string `json:"pci_bus_id,omitempty"`

	// Utilization (percent). UtilGPU and UtilMem come from one driver call
	// and are absent when it did not answer; UtilNote then says why. A card
	// in MIG mode has no whole-card utilization (nvml.h,
	// nvmlDeviceGetUtilizationRates: "On MIG-enabled GPUs, querying device
	// utilization rates is not currently supported"), and nvidia-smi prints
	// [N/A] for it.
	UtilGPU     *int   `json:"util_gpu_pct,omitempty"`
	UtilMem     *int   `json:"util_mem_pct,omitempty"`
	UtilNote    string `json:"util_note,omitempty"`
	UtilEncoder *int   `json:"util_encoder_pct,omitempty"`
	UtilDecoder *int   `json:"util_decoder_pct,omitempty"`

	// Memory (MiB). Used, free and total are one reading: all present or
	// all absent. Reserved is reported by NVML's v2 call only.
	MemUsedMiB     *int `json:"mem_used_mib,omitempty"`
	MemFreeMiB     *int `json:"mem_free_mib,omitempty"`
	MemTotalMiB    *int `json:"mem_total_mib,omitempty"`
	MemReservedMiB int  `json:"mem_reserved_mib,omitempty"`
	BAR1UsedMiB    *int `json:"bar1_used_mib,omitempty"`
	BAR1TotalMiB   int  `json:"bar1_total_mib,omitempty"`

	// Thermal
	TempC         int  `json:"temp_c,omitempty"`
	TempSlowdownC int  `json:"temp_slowdown_c,omitempty"`
	TempShutdownC int  `json:"temp_shutdown_c,omitempty"`
	FanSpeedPct   *int `json:"fan_speed_pct,omitempty"` // absent: no fan reported (a passively cooled card)

	// Power (watts)
	PowerW             float64 `json:"power_w,omitempty"`
	PowerLimitW        float64 `json:"power_limit_w,omitempty"`
	PowerDefaultLimitW float64 `json:"power_default_limit_w,omitempty"`
	PowerMinLimitW     float64 `json:"power_min_limit_w,omitempty"`
	PowerMaxLimitW     float64 `json:"power_max_limit_w,omitempty"`

	// Clocks (MHz)
	ClockGraphicsMHz int `json:"clock_graphics_mhz,omitempty"`
	ClockSMMHz       int `json:"clock_sm_mhz,omitempty"`
	ClockMemMHz      int `json:"clock_mem_mhz,omitempty"`
	ClockVideoMHz    int `json:"clock_video_mhz,omitempty"`
	ClockMaxSMMHz    int `json:"clock_max_sm_mhz,omitempty"`
	ClockMaxMemMHz   int `json:"clock_max_mem_mhz,omitempty"`

	// State
	PerfState       string `json:"perf_state,omitempty"` // "P0".."P15" (P0 = max performance)
	ComputeMode     string `json:"compute_mode,omitempty"`
	PersistenceMode bool   `json:"persistence_mode,omitempty"`
	MIGEnabled      bool   `json:"mig_enabled,omitempty"`

	// GPU "pressure" — active clock-throttle reasons (thermal/power/HW slowdown).
	// The GPU analog of host PSI: is the card being held back right now.
	ThrottleReasons []string `json:"throttle_reasons,omitempty"`
	// ThrottleMask is the driver's reason bitmask as it reported it, every
	// bit: ThrottleReasons names only five "pressure" bits, so without the
	// mask an idle card's 0x1, or a bit no header defines, could not be
	// told from "no reason". ThrottleMaskRead says the
	// mask was read at all (a mask of 0 is an answer).
	ThrottleMask     uint64 `json:"throttle_mask,omitempty"`
	ThrottleMaskRead bool   `json:"throttle_mask_read,omitempty"`
	// MIG instances of a card in MIG mode.
	MIG []GPUInstance `json:"mig,omitempty"`

	// Reliability
	ECC          *ECCInfo      `json:"ecc,omitempty"`
	RemappedRows *RemappedRows `json:"remapped_rows,omitempty"`

	// PCIe link
	PCIeGen      int  `json:"pcie_gen,omitempty"`
	PCIeWidth    int  `json:"pcie_width,omitempty"`
	PCIeMaxGen   int  `json:"pcie_max_gen,omitempty"`
	PCIeMaxWidth int  `json:"pcie_max_width,omitempty"`
	PCIeTxMBps   *int `json:"pcie_tx_mbps,omitempty"`
	PCIeRxMBps   *int `json:"pcie_rx_mbps,omitempty"`

	// NVLink (multi-GPU fabric). Absent when no link's state could be read
	// (a card without NVLink); 0 is a fabric whose links are all down.
	NVLinkActiveLinks *int `json:"nvlink_active_links,omitempty"`

	// Workload: compute processes currently resident on the device. An
	// absent list with no ProcessesNote is a card nothing computes on;
	// ProcessesNote says why the list could not be read.
	Processes     []GPUProcess `json:"processes,omitempty"`
	ProcessesNote string       `json:"processes_note,omitempty"`
}

// ECCInfo is the GPU's ECC error tally. Volatile counts reset at driver reload;
// aggregate counts persist for the life of the board. Rising uncorrected counts
// are an early hardware-failure signal worth alerting on.
//
// A count is present when the driver gave it, and absent when ECC is off
// (the counts are then not read) or the call failed.
type ECCInfo struct {
	Enabled              bool    `json:"enabled"`
	VolatileCorrected    *uint64 `json:"volatile_corrected,omitempty"`
	VolatileUncorrected  *uint64 `json:"volatile_uncorrected,omitempty"`
	AggregateCorrected   *uint64 `json:"aggregate_corrected,omitempty"`
	AggregateUncorrected *uint64 `json:"aggregate_uncorrected,omitempty"`
}

// RemappedRows reports the GPU's row-remapping state (Ampere+). A pending remap
// or any uncorrectable remap is a "schedule maintenance" signal.
type RemappedRows struct {
	Correctable   int  `json:"correctable"`
	Uncorrectable int  `json:"uncorrectable"`
	Pending       bool `json:"pending"`
	Failed        bool `json:"failed"`
}

// GPUProcess is one compute process resident on a GPU. UsedMemMiB is absent
// when the driver reports the amount as not available. On a card in MIG mode
// the two instance ids say which instance the process runs in: they match
// the ids of one entry of the card's mig[].
type GPUProcess struct {
	PID               int  `json:"pid"`
	UsedMemMiB        *int `json:"used_mem_mib,omitempty"`
	GPUInstanceID     *int `json:"gpu_instance_id,omitempty"`
	ComputeInstanceID *int `json:"compute_instance_id,omitempty"`
}

// Ptr returns a pointer to v: a reading that was taken, for the pointer
// fields of GPUInfo, where nil is a reading that was not.
func Ptr[T any](v T) *T { return &v }

// Deref is the value p points to, or the zero value when p is nil. For a
// reader that has already handled "not read", or one that renders a report
// of a daemon that omitted a zero.
func Deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// Capabilities describes what telemetry a daemon can provide — queried by the
// client so an agent can branch on whether GPU data is available before asking.
type Capabilities struct {
	HostTelemetry bool     `json:"host_telemetry"`           // load/PSI/memory — always true
	Inventory     bool     `json:"inventory"`                // this daemon answers the inventory op
	GPUTelemetry  bool     `json:"gpu_telemetry"`            // a GPU source is usable right now
	GPUSource     string   `json:"gpu_source,omitempty"`     // "nvml" / "nvidia-smi" / "" — the source that would be used
	GPUCount      int      `json:"gpu_count,omitempty"`      // GPUs visible to NVML
	DriverVersion string   `json:"driver_version,omitempty"` // NVIDIA driver
	NVMLVersion   string   `json:"nvml_version,omitempty"`
	CUDAVersion   string   `json:"cuda_version,omitempty"`
	GPUMetrics    []string `json:"gpu_metrics,omitempty"` // metric keys the active source can populate
	Note          string   `json:"note,omitempty"`        // why GPU telemetry is off, if it is
	// GuestReply is how this daemon has a guest command's output come back
	// over the guest agent: "gzip" (compressed in a guest that has gzip,
	// plain in one that has not) or "plain" (compression switched off).
	// Empty from a daemon that predates the choice: always plain.
	GuestReply string `json:"guest_reply,omitempty"`
}
