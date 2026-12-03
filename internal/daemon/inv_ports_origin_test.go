package daemon

import (
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What started a listener, from its cgroup.
func TestOriginFromCgroup(t *testing.T) {
	for cg, want := range map[string]string{
		"0::/system.slice/systemd-resolved.service": "unit",
		"0::/init.scope":                 "socket",
		"0::/system.slice/front.service": "unit", // a quadlet's conmon: the ctr= join names the container
		"0::/user.slice/user-1000.slice/user@1000.service/user.slice/podman-1219.scope":                       "user-unit",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/web1.service":                             "user-unit",
		"0::/user.slice/user-1000.slice/user@1000.service/init.scope":                                         "socket", // the user's own manager
		"0::/machine.slice/libpod-3f7c2a9d1e5b8046a2c9f3d17b4e0c85d6a1f92b3c4e5d6a7b8c9d0e1f2a3b4c.scope":     "container",
		"0::/machine.slice/libpod-conmon-4e5f6a7b8c9d.scope":                                                  "container",
		"0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-4e5f6a7b8c9d.scope":               "container",
		"0::/system.slice/docker-4e5f6a7b8c9d0e1f.scope":                                                      "container",
		"0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod1.slice/cri-containerd-ab.scope": "container",
		"0::/user.slice/user-1000.slice/session-3.scope":                                                      "session",
		"0::/machine.slice/machine-qemu\\x2d9\\x2dgw01.scope/libvirt/emulator":                                "unit",
		"0::/":           "none",
		"0::/user.slice": "none",
		// cgroup v1: systemd's own hierarchy decides, whatever the others say.
		"12:pids:/system.slice/ssh.service\n1:name=systemd:/user.slice/user-1000.slice/session-2.scope\n0::/":         "session",
		"11:memory:/docker/4f6c1d2e3a4b5c6d7e8f901234567890\n1:name=systemd:/docker/4f6c1d2e3a4b5c6d7e8f901234567890": "container",
		"": "",
	} {
		if got := originFromCgroup(cg); got != want {
			t.Errorf("originFromCgroup(%q) = %q, want %q", cg, got, want)
		}
	}
	for _, o := range protocol.OriginValues {
		if o == "" {
			t.Error("an empty origin value")
		}
	}
}
