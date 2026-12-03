package daemon

import (
	"errors"
	"reflect"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// agent-info: an exec-blocked guest's machine facts from the agent's own
// queries — only the ones guest-info lists as enabled — and nothing more.
func TestAgentInfoTier(t *testing.T) {
	replies := map[string]string{
		"guest-get-osinfo":             `{"return":{"name":"Rocky Linux","kernel-release":"5.14.0-427.el9.x86_64","version":"9.4 (Blue Onyx)","pretty-name":"Rocky Linux 9.4 (Blue Onyx)","version-id":"9.4","kernel-version":"#1 SMP","machine":"x86_64","id":"rocky"}}`,
		"guest-get-host-name":          `{"return":{"host-name":"rhel9-db"}}`,
		"guest-network-get-interfaces": `{"return":[{"name":"lo","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"127.0.0.1","prefix":8}]},{"name":"eth0","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"192.0.2.40","prefix":24},{"ip-address-type":"ipv6","ip-address":"fe80::1","prefix":64}]}]}`,
	}
	var asked []string
	call := func(cmd string) ([]byte, error) {
		asked = append(asked, cmd)
		r, ok := replies[cmd]
		if !ok {
			return nil, errors.New("command disabled")
		}
		return []byte(r), nil
	}
	enabled := map[string]bool{"guest-get-osinfo": true, "guest-get-host-name": true, "guest-network-get-interfaces": true, "guest-exec": false}
	inv, ips, answered := agentInfoCensus(enabled, call)
	if inv == nil || inv.Hostname != "rhel9-db" {
		t.Fatalf("inv = %+v", inv)
	}
	want := protocol.OSInfo{ID: "rocky", VersionID: "9.4", Pretty: "Rocky Linux 9.4 (Blue Onyx)", Kernel: "5.14.0-427.el9.x86_64", Arch: "x86_64"}
	if *inv.OS != want {
		t.Errorf("os = %+v", *inv.OS)
	}
	if !reflect.DeepEqual(ips, []string{"192.0.2.40"}) || len(answered) != 3 {
		t.Errorf("ips = %v answered = %v", ips, answered)
	}
	if len(inv.Sources) != 0 || len(inv.Ports) != 0 || len(inv.Units) != 0 {
		t.Errorf("agent-info must claim nothing about the guest's contents: %+v", inv)
	}

	// A query the agent does not list as enabled is never sent.
	asked = nil
	inv, _, answered = agentInfoCensus(map[string]bool{"guest-get-host-name": true}, call)
	if !reflect.DeepEqual(asked, []string{"guest-get-host-name"}) || !reflect.DeepEqual(answered, []string{"guest-get-host-name"}) || inv.OS.ID != "" {
		t.Errorf("asked = %v answered = %v", asked, answered)
	}
	// None enabled: no tier result at all.
	if inv, _, _ := agentInfoCensus(map[string]bool{}, call); inv != nil {
		t.Errorf("nothing enabled must give nothing: %+v", inv)
	}
	// guest-info parsing.
	en := agentEnabledCommands(func(map[string]any) ([]byte, error) {
		return []byte(`{"return":{"version":"8.2.2","supported_commands":[{"name":"guest-exec","enabled":false,"success-response":true},{"name":"guest-get-osinfo","enabled":true,"success-response":true}]}}`), nil
	})
	if en["guest-exec"] || !en["guest-get-osinfo"] {
		t.Errorf("enabled = %v", en)
	}
}
