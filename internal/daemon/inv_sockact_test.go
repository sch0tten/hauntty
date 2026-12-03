package daemon

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// A census never starts a service, and a runtime's API socket that only
// systemd listens on starts one on the first connection (podman.socket,
// docker.socket). These tests stand a real listener behind a process table
// that says who holds it, and count the connections it accepts.

// fakeRuntimeSocket is a unix socket that answers the containers list and
// counts every connection made to it.
func fakeRuntimeSocket(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	sock := filepath.Join(testenv.ShortDir(t), "podman.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }),
		ConnState: func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				accepted.Add(1)
			}
		}}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	return sock, &accepted
}

// fakeProcTable stands in /proc: pid 1 is init, /proc/net/unix lists sock as
// listening on inode 4242 (when listening), and each holder is a process
// with that name whose fd 3 is the socket.
func fakeProcTable(t *testing.T, init, sock string, listening bool, holders ...string) {
	t.Helper()
	dir := t.TempDir()
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("1/comm", init+"\n")
	write("1/status", "Name:\t"+init+"\nUid:\t0\t0\t0\t0\n")
	unix := "Num       RefCount Protocol Flags    Type St Inode Path\n"
	unix += "0000000000000000: 00000002 00000000 00010000 0001 01 1111 /run/other.sock\n"
	if listening {
		unix += "0000000000000000: 00000002 00000000 00010000 0001 01 4242 " + sock + "\n"
		unix += "0000000000000000: 00000003 00000000 00000000 0001 03 4243 " + sock + "\n"
	}
	write("net/unix", unix)
	for i, h := range holders {
		pid := fmt.Sprint(100 + i)
		if h == "systemd" && i == 0 {
			pid = "1"
		}
		write(pid+"/comm", h+"\n")
		write(pid+"/status", "Name:\t"+h+"\nUid:\t0\t0\t0\t0\n")
		write(pid+"/cmdline", h+"\x00")
		if err := os.MkdirAll(filepath.Join(dir, pid, "fd"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("socket:[4242]", filepath.Join(dir, pid, "fd", "3")); err != nil {
			t.Fatal(err)
		}
	}
	saved := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = saved })
}

func TestRuntimeSocketIsNeverActivated(t *testing.T) {
	for _, tc := range []struct {
		name      string
		init      string
		listening bool
		holders   []string
		connect   bool
		why       string
	}{
		{name: "only systemd holds it: socket activation", init: "systemd", listening: true, holders: []string{"systemd"}, why: "only systemd listens on"},
		{name: "a user's systemd holds it", init: "systemd", listening: true, holders: []string{"systemd", "systemd"}, why: "only systemd listens on"},
		{name: "the service runs and holds it", init: "systemd", listening: true, holders: []string{"systemd", "podman"}, connect: true},
		{name: "a runtime that bound it itself", init: "systemd", listening: true, holders: []string{"dockerd"}, connect: true},
		{name: "nothing listens on it", init: "systemd", listening: false, why: "nothing listens on"},
		{name: "no systemd: nothing activates on connection", init: "init", listening: true, connect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, accepted := fakeRuntimeSocket(t)
			fakeProcTable(t, tc.init, sock, tc.listening, tc.holders...)
			body, err := unixGetter(sock)("/containers/json?all=true")
			if tc.connect {
				if err != nil || string(body) != "[]" || accepted.Load() == 0 {
					t.Errorf("a served socket was not read: %q %v (accepted %d)", body, err, accepted.Load())
				}
				return
			}
			if n := accepted.Load(); n != 0 {
				t.Fatalf("the census connected %d time(s) to a socket that would start a service", n)
			}
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Errorf("err = %v, want %q", err, tc.why)
			}
		})
	}
}

// Holders that cannot be read (another account's processes): the process
// table decides, and a podman CLI that happens to run is not the service.
func TestRuntimeSocketHoldersUnreadable(t *testing.T) {
	sock := "/run/podman/podman.sock"
	fakeProcTable(t, "systemd", sock, true)
	if served, why := socketServed(sock); served || !strings.Contains(why, "no podman is running") {
		t.Errorf("served=%v why=%q", served, why)
	}
	p := filepath.Join(procRoot, "200")
	for f, s := range map[string]string{"comm": "podman\n", "status": "Uid:\t0\t0\t0\t0\n", "cmdline": "podman\x00ps\x00"} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, f), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if served, _ := socketServed(sock); served {
		t.Error("a podman ps was taken for podman's service")
	}
	if err := os.WriteFile(filepath.Join(p, "cmdline"), []byte("/usr/bin/podman\x00--log-level=info\x00system\x00service\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if served, why := socketServed(sock); !served {
		t.Errorf("podman system service runs: %q", why)
	}
}

// crictl is not run against a CRI socket that only systemd listens on.
func TestCrictlNotRunAgainstAnActivationSocket(t *testing.T) {
	var ran []string
	e := k8sEnv{kubelet: true, crictl: "/usr/bin/crictl", criSock: "/run/cri-dockerd.sock", criRuntime: "docker", root: true,
		criIdle: socketIdleWhy("/run/cri-dockerd.sock", idleSystemd),
		runner: func(name string, args ...string) (string, string, error) {
			ran = append(ran, name)
			return "", "", fmt.Errorf("not run")
		}}
	inv := &protocol.InventoryInfo{}
	collectK8s(inv, e)
	for _, n := range ran {
		if strings.HasSuffix(n, "crictl") {
			t.Errorf("crictl ran: %v", ran)
		}
	}
	if len(inv.Sources) != 1 || !strings.Contains(inv.Sources[0].Note, "crictl: not run: only systemd listens on /run/cri-dockerd.sock") {
		t.Errorf("%+v", inv.Sources)
	}
	// In a guest, the probe's line says so.
	g := k8sEnvFromProbe("app01", "/run/cri-dockerd.sock\n/var/lib/kubelet/config.yaml\ncrictl=/usr/bin/crictl\ncri-idle /run/cri-dockerd.sock systemd\n", nil)
	if g.criSock != "/run/cri-dockerd.sock" || !strings.Contains(g.criIdle, "only systemd listens on") {
		t.Errorf("%+v", g)
	}
}

// The shell probe runs no docker CLI against a docker socket only systemd
// listens on, and reports docker absent in the host's words.
func TestShellProbeDockerSocketActivation(t *testing.T) {
	script := probeContainerLists()
	if !strings.Contains(script, `di=$(__si "$ds")`) || !strings.Contains(script, `[ -z "$di" ] && { [ -n "$ds" ] || [ -n "$dd" ]; }`) {
		t.Error("docker ps is not guarded by the socket's holders")
	}
	if !strings.Contains(guestK8sProbe(), `echo "cri-idle $p $__k"`) {
		t.Error("the guest's k8s probe does not say which CRI socket is idle")
	}
	inv := &protocol.InventoryInfo{}
	p := &guestProbe{sections: map[string]*probeSection{
		"ctr": {lines: []string{"docker.sock /run/docker.sock", "docker.idle systemd", "docker.cli 1"}},
	}}
	probeContainers(inv, p, nil)
	var docker *protocol.SourceInfo
	for i := range inv.Sources {
		if inv.Sources[i].Area == "containers/docker-system" {
			docker = &inv.Sources[i]
		}
	}
	if docker == nil || docker.Status != "absent" || docker.Note != socketIdleWhy("/run/docker.sock", idleSystemd) {
		t.Errorf("%+v", docker)
	}
}
