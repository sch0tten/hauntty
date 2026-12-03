package daemon

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The agent-info tier: the machine facts of a guest whose agent answers and
// refuses guest-exec, from the agent's own queries.

// agentInfoCensus builds the machine facts of a guest whose agent refuses
// guest-exec, from the agent's built-in queries. call issues one query;
// enabled says which the agent honours. It returns the facts, the guest's
// IPv4 addresses, and which queries answered.
func agentInfoCensus(enabled map[string]bool, call func(cmd string) ([]byte, error)) (*protocol.InventoryInfo, []string, []string) {
	inv := &protocol.InventoryInfo{TakenAt: time.Now().UTC().Format(time.RFC3339), OS: &protocol.OSInfo{}}
	var answered, ips []string
	ask := func(cmd string, into any) bool {
		if !enabled[cmd] {
			return false
		}
		body, err := call(cmd)
		if err != nil || json.Unmarshal(body, into) != nil {
			return false
		}
		answered = append(answered, cmd)
		return true
	}
	var osinfo struct {
		Return struct {
			ID            string `json:"id"`
			VersionID     string `json:"version-id"`
			Pretty        string `json:"pretty-name"`
			KernelRelease string `json:"kernel-release"`
			Machine       string `json:"machine"`
		} `json:"return"`
	}
	if ask("guest-get-osinfo", &osinfo) {
		o := osinfo.Return
		inv.OS.ID, inv.OS.VersionID, inv.OS.Pretty = strings.ToLower(o.ID), o.VersionID, o.Pretty
		inv.OS.Kernel, inv.OS.Arch = o.KernelRelease, o.Machine
	}
	var host struct {
		Return struct {
			Name string `json:"host-name"`
		} `json:"return"`
	}
	if ask("guest-get-host-name", &host) {
		inv.Hostname = host.Return.Name
	}
	var ifaces struct {
		Return []struct {
			Addrs []struct {
				Type string `json:"ip-address-type"`
				Addr string `json:"ip-address"`
			} `json:"ip-addresses"`
		} `json:"return"`
	}
	if ask("guest-network-get-interfaces", &ifaces) {
		for _, ifc := range ifaces.Return {
			for _, a := range ifc.Addrs {
				if a.Type == "ipv4" && a.Addr != "" && !isLoopback(a.Addr) {
					ips = append(ips, a.Addr)
				}
			}
		}
	}
	if len(answered) == 0 {
		return nil, nil, nil
	}
	return inv, ips, answered
}

// agentEnabledCommands asks the agent which RPCs it honours.
func agentEnabledCommands(call func(req map[string]any) ([]byte, error)) map[string]bool {
	enabled := map[string]bool{}
	body, err := call(map[string]any{"execute": "guest-info"})
	if err != nil {
		return enabled
	}
	var info struct {
		Return struct {
			Supported []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"supported_commands"`
		} `json:"return"`
	}
	if json.Unmarshal(body, &info) != nil {
		return enabled
	}
	for _, c := range info.Return.Supported {
		enabled[c.Name] = c.Enabled
	}
	return enabled
}

// tierAgentInfo is the tier for a guest whose agent answers but will not run
// anything: the agent's own queries give its machine facts. The guest stays
// INCOMPLETE — knowing its OS is not having looked inside — with the same
// blind spot for its contents it had before.
func (r *censusRun) tierAgentInfo(g *guestReach) (*protocol.InventoryInfo, string, bool) {
	call := func(req map[string]any) ([]byte, error) { return agentCallT(g.c.l, g.dom, req, censusAgentTimeoutS) }
	inv, ips, answered := agentInfoCensus(agentEnabledCommands(call), func(cmd string) ([]byte, error) {
		return call(map[string]any{"execute": cmd})
	})
	if inv == nil {
		return nil, "", false // nothing more to say than the collector did
	}
	if len(g.vm.IPs) == 0 {
		g.vm.IPs = ips
	}
	why := "the guest agent refuses guest-exec"
	if g.vm.Agent != nil && g.vm.Agent.Detail != "" {
		why = g.vm.Agent.Detail
	}
	note := why + "; machine facts only, from the agent's own queries (" + strings.Join(answered, ", ") + ")"
	// The nested object says for itself that it is not a census of the
	// guest's contents — a reader of nested.visibility must not find "complete".
	inv.Visibility = &protocol.Visibility{Complete: false, BlindSpots: []string{"contents not censused — " + note}}
	return inv, note, true
}
