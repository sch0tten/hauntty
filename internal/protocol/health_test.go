package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// A reading that was not taken is absent on the wire, and a reading of 0 is
// present: the two are never the same JSON.
func TestGPUInfoAbsentIsNotZero(t *testing.T) {
	unread, _ := json.Marshal(GPUInfo{Name: "x", UtilNote: "not supported in MIG mode"})
	zero, _ := json.Marshal(GPUInfo{Name: "x", UtilGPU: Ptr(0), UtilMem: Ptr(0), FanSpeedPct: Ptr(0), MemUsedMiB: Ptr(0), MemTotalMiB: Ptr(1)})
	if strings.Contains(string(unread), "util_gpu_pct") || strings.Contains(string(unread), "fan_speed_pct") || strings.Contains(string(unread), "mem_used_mib") {
		t.Errorf("unread readings on the wire: %s", unread)
	}
	for _, want := range []string{`"util_gpu_pct":0`, `"util_mem_pct":0`, `"fan_speed_pct":0`, `"mem_used_mib":0`} {
		if !strings.Contains(string(zero), want) {
			t.Errorf("%s missing: %s", want, zero)
		}
	}
	if Deref[int](nil) != 0 || Deref(Ptr(7)) != 7 {
		t.Error("Deref")
	}
}

// Across versions. A client built before these fields were pointers decodes
// them into plain ints: from this daemon, an absent utilization reads as 0
// there, as it always did, and the fields it does not know are ignored. This
// client decoding an older daemon gets that daemon's 0 as a reading: the
// older daemon claimed it.
func TestGPUInfoAcrossVersions(t *testing.T) {
	type olderGPUInfo struct {
		UtilGPU    int `json:"util_gpu_pct"`
		UtilMem    int `json:"util_mem_pct"`
		MemUsedMiB int `json:"mem_used_mib"`
		MIG        []struct {
			Index      int `json:"index"`
			MemUsedMiB int `json:"mem_used_mib,omitempty"`
		} `json:"mig,omitempty"`
		Processes []struct {
			PID        int `json:"pid"`
			UsedMemMiB int `json:"used_mem_mib"`
		} `json:"processes,omitempty"`
	}
	newer, _ := json.Marshal(GPUInfo{Name: "x", UtilNote: "not supported in MIG mode", MIGEnabled: true, MemUsedMiB: Ptr(5), MemTotalMiB: Ptr(9),
		MIG:       []GPUInstance{{Index: 0, GPUInstanceID: Ptr(1), ComputeInstanceID: Ptr(0), UUID: "MIG-aa", MemUsedMiB: Ptr(0), MemTotalMiB: Ptr(9)}},
		Processes: []GPUProcess{{PID: 4101, GPUInstanceID: Ptr(1), ComputeInstanceID: Ptr(0)}}})
	var o olderGPUInfo
	if err := json.Unmarshal(newer, &o); err != nil {
		t.Fatalf("an older client cannot decode this daemon: %v", err)
	}
	if o.UtilGPU != 0 || o.MemUsedMiB != 5 || len(o.MIG) != 1 || len(o.Processes) != 1 || o.Processes[0].UsedMemMiB != 0 {
		t.Errorf("older client: %+v", o)
	}

	var n GPUInfo
	if err := json.Unmarshal([]byte(`{"index":0,"name":"x","util_gpu_pct":0,"util_mem_pct":0,"mem_used_mib":5,"mem_total_mib":9,"mig_enabled":true,
		"mig":[{"index":0,"profile":"1g.24gb","mem_total_mib":9}],"processes":[{"pid":4101,"used_mem_mib":3}]}`), &n); err != nil {
		t.Fatal(err)
	}
	if n.UtilGPU == nil || *n.UtilGPU != 0 || n.UtilNote != "" || n.MIG[0].GPUInstanceID != nil || n.MIG[0].MemUsedMiB != nil ||
		Deref(n.Processes[0].UsedMemMiB) != 3 || n.Processes[0].GPUInstanceID != nil {
		t.Errorf("an older daemon, decoded here: %+v", n)
	}
}
