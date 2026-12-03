//go:build darwin

package daemon

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// gpuUnsupportedNote: GPU telemetry is NVIDIA-only (NVML / nvidia-smi); an
// Apple GPU has neither, so say why rather than "no NVIDIA driver".
const gpuUnsupportedNote = "GPU telemetry is NVIDIA-only (NVML/nvidia-smi); the Apple GPU on darwin is not reported"

// gatherHostTelemetry fills uptime, load and memory from sysctl. darwin has
// no PSI; the kernel's own memory-pressure level stands in as a warning when
// it is above normal.
func gatherHostTelemetry(h *protocol.HealthInfo) {
	if tv, err := unix.SysctlTimeval("kern.boottime"); err == nil {
		h.UptimeS = time.Since(time.Unix(tv.Unix())).Seconds()
	} else {
		h.Warnings = append(h.Warnings, fmt.Sprintf("uptime: %v", err))
	}

	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil && len(raw) >= int(unsafe.Sizeof(loadavg{})) {
		la := (*loadavg)(unsafe.Pointer(&raw[0]))
		if la.Fscale > 0 {
			f := float64(la.Fscale)
			h.LoadAvg = []float64{float64(la.Ldavg[0]) / f, float64(la.Ldavg[1]) / f, float64(la.Ldavg[2]) / f}
		}
	} else {
		h.Warnings = append(h.Warnings, fmt.Sprintf("loadavg: %v", err))
	}

	h.Warnings = append(h.Warnings, "pressure stall info unavailable (darwin has no PSI)")
	if lvl, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil && lvl > 1 {
		name := map[uint32]string{2: "warn", 4: "critical"}[lvl]
		h.Warnings = append(h.Warnings, fmt.Sprintf("macOS memory pressure level %d (%s)", lvl, name))
	}

	if m, err := darwinMemInfo(); err == nil {
		h.Memory = m
	} else {
		h.Warnings = append(h.Warnings, fmt.Sprintf("memory: %v", err))
	}
}

// loadavg mirrors struct loadavg (sys/resource.h).
type loadavg struct {
	Ldavg  [3]uint32
	Fscale int64
}

// xswUsage mirrors struct xsw_usage (sys/sysctl.h), vm.swapusage.
type xswUsage struct {
	Total, Avail, Used uint64
	Pagesize           uint32
	Encrypted          bool
}

// darwinMemInfo maps the VM page counters onto MemInfo. "Available" is
// free + speculative + file-backed pageable pages — what the kernel can hand
// out without compressing or swapping anonymous memory; it is the closest
// analogue to Linux's MemAvailable, not an identical quantity.
func darwinMemInfo() (*protocol.MemInfo, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return nil, err
	}
	ps := unix.Getpagesize()
	if ps <= 0 {
		return nil, fmt.Errorf("page size %d", ps)
	}
	page := uint64(ps)
	count := func(name string) uint64 {
		v, _ := unix.SysctlUint32(name)
		return uint64(v)
	}
	free := count("vm.page_free_count")
	spec := count("vm.page_speculative_count")
	external := count("vm.page_pageable_external_count")
	mi := &protocol.MemInfo{
		TotalKB:     total / 1024,
		FreeKB:      free * page / 1024,
		CachedKB:    external * page / 1024,
		AvailableKB: (free + spec + external) * page / 1024,
	}
	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(raw) >= int(unsafe.Sizeof(xswUsage{})) {
		sw := (*xswUsage)(unsafe.Pointer(&raw[0]))
		mi.SwapTotalKB = sw.Total / 1024
		mi.SwapFreeKB = sw.Avail / 1024
	}
	return mi, nil
}

// readLocalPressure: darwin has no PSI, so the guest fan-out's pressure
// guard is off here (and reports it).
func readLocalPressure() (Pressure, error) { return Pressure{}, nil }
