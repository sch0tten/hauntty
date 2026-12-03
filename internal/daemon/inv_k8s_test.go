package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

const crictlJSON = `{"containers":[
 {"id":"6f1c2d3e4f5a6b7c8d9e","podSandboxId":"aa","metadata":{"name":"redis","attempt":0},
  "image":{"image":"docker.io/library/redis:7"},"imageRef":"sha256:1","state":"CONTAINER_RUNNING",
  "labels":{"io.kubernetes.container.name":"redis","io.kubernetes.pod.name":"bench-cache-5d9","io.kubernetes.pod.namespace":"bench-inv"}},
 {"id":"0011223344556677","metadata":{"name":"old"},"image":{"image":"nginx:1"},"state":"CONTAINER_EXITED",
  "labels":{"io.kubernetes.pod.name":"web","io.kubernetes.pod.namespace":"default"}},
 {"id":"9999","metadata":{"name":"POD"},"image":{"image":"registry.k8s.io/pause:3.9"},"state":"CONTAINER_RUNNING"}
]}`

func TestParseCrictlPS(t *testing.T) {
	cs, err := parseCrictlPS([]byte(crictlJSON), "containerd")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("want 2 rows (pause dropped), got %+v", cs)
	}
	c := cs[0]
	if c.Runtime != "containerd" || c.Scope != "k8s" || c.Name != "redis" || c.Pod != "bench-cache-5d9" ||
		c.Namespace != "bench-inv" || c.State != "running" || c.ID != "6f1c2d3e4f5a" {
		t.Errorf("row = %+v", c)
	}
	if cs[1].State != "exited" || cs[1].Name != "old" {
		t.Errorf("exited row = %+v", cs[1])
	}
	if _, err := parseCrictlPS([]byte("not json"), "x"); err == nil {
		t.Error("garbage must be an error, not an empty list")
	}
}

const kubectlJSON = `{"items":[
 {"metadata":{"name":"etcd-node03","namespace":"kube-system"},"spec":{"nodeName":"node03"},
  "status":{"containerStatuses":[{"name":"etcd","image":"registry.k8s.io/etcd:3.5","containerID":"containerd://abcdef0123456789",
   "state":{"running":{"startedAt":"2026-11-30T22:30:54Z"}}}]}},
 {"metadata":{"name":"web-1","namespace":"default"},"spec":{"nodeName":"NODE03.infra.example"},
  "status":{"containerStatuses":[{"name":"nginx","image":"nginx","containerID":"cri-o://ff00",
   "state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}},
 {"metadata":{"name":"elsewhere","namespace":"default"},"spec":{"nodeName":"node9"},
  "status":{"containerStatuses":[{"name":"x","image":"x","containerID":"containerd://1","state":{"running":{}}}]}}
]}`

func TestParseKubectlPodsFiltersToThisNode(t *testing.T) {
	cs, matched, total, err := parseKubectlPods([]byte(kubectlJSON), "node03")
	if err != nil {
		t.Fatal(err)
	}
	if !matched || total != 3 || len(cs) != 2 {
		t.Fatalf("matched=%v total=%d rows=%+v", matched, total, cs)
	}
	if cs[0].Runtime != "containerd" || cs[0].ID != "abcdef012345" || cs[0].State != "running" || cs[0].Pod != "etcd-node03" {
		t.Errorf("row0 = %+v", cs[0])
	}
	if cs[1].Runtime != "cri-o" || cs[1].State != "waiting" || cs[1].Status != "CrashLoopBackOff" {
		t.Errorf("row1 = %+v", cs[1])
	}
	_, matched, _, _ = parseKubectlPods([]byte(kubectlJSON), "ai99")
	if matched {
		t.Error("no pod is on ai99")
	}
}

func fakeRunner(responses map[string]struct {
	out string
	err error
}) func(string, ...string) (string, string, error) {
	return func(name string, args ...string) (string, string, error) {
		key := name + " " + strings.Join(args, " ")
		for prefix, r := range responses {
			if strings.HasPrefix(key, prefix) {
				if r.err != nil {
					return "", r.err.Error(), r.err
				}
				return r.out, "", nil
			}
		}
		return "", "not found", errors.New("not found")
	}
}

type resp = struct {
	out string
	err error
}

func TestCollectK8sTiers(t *testing.T) {
	// A plain Docker host: containerd socket, no kubelet, no crictl → absent,
	// NOT a blind spot.
	inv := &protocol.InventoryInfo{}
	collectK8s(inv, k8sEnv{criSock: "/run/containerd/containerd.sock", criRuntime: "containerd"})
	if inv.Sources[0].Status != "absent" {
		t.Errorf("docker host: %+v", inv.Sources)
	}

	// The node03 shape: containerd + kubelet, no crictl, user kubeconfig → kubectl tier.
	inv = &protocol.InventoryInfo{}
	collectK8s(inv, k8sEnv{criSock: "/run/containerd/containerd.sock", criRuntime: "containerd", kubelet: true,
		kubectl: "/usr/bin/kubectl", kubeconfig: "/home/u/.kube/config", hostname: "node03",
		runner: fakeRunner(map[string]resp{"/usr/bin/kubectl --kubeconfig /home/u/.kube/config get pods": {out: kubectlJSON}})})
	if s := inv.Sources[0]; s.Status != "ok" || s.Source != "kubectl" || len(inv.Containers) != 2 {
		t.Errorf("kubectl tier: %+v %+v", inv.Sources, inv.Containers)
	}

	// crictl first, under sudo, endpoint passed when there is no crictl.yaml.
	var called string
	inv = &protocol.InventoryInfo{}
	collectK8s(inv, k8sEnv{criSock: "/run/crio/crio.sock", criRuntime: "cri-o", crictl: "/usr/bin/crictl", sudoOK: true,
		runner: func(name string, args ...string) (string, string, error) {
			called = name + " " + strings.Join(args, " ")
			return crictlJSON, "", nil
		}})
	if called != "sudo -n /usr/bin/crictl --runtime-endpoint unix:///run/crio/crio.sock ps -a -o json" {
		t.Errorf("crictl call = %q", called)
	}
	if s := inv.Sources[0]; s.Status != "ok" || s.Source != "sudo-crictl" || inv.Containers[0].Runtime != "cri-o" {
		t.Errorf("crictl tier: %+v", inv.Sources)
	}

	// The honesty fix: a k8s node nothing could read is a blind spot.
	inv = &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	collectK8s(inv, k8sEnv{criSock: "/run/containerd/containerd.sock", criRuntime: "containerd", kubelet: true})
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete || !strings.Contains(strings.Join(inv.Visibility.BlindSpots, " "), "pods not enumerated") {
		t.Errorf("unreadable k8s node must be a blind spot: %+v / %+v", inv.Sources, inv.Visibility)
	}

	// kubectl whose pods are all on other nodes: an error, not "0 containers".
	inv = &protocol.InventoryInfo{}
	collectK8s(inv, k8sEnv{kubelet: true, kubectl: "kubectl", kubeconfig: "k", hostname: "ai99",
		runner: fakeRunner(map[string]resp{"kubectl": {out: kubectlJSON}})})
	if inv.Sources[0].Status != "error" || !strings.Contains(inv.Sources[0].Note, "none on node") {
		t.Errorf("node mismatch: %+v", inv.Sources)
	}
}

// containerd's default socket was probed first, so a node
// whose kubelet runs on cri-dockerd (containerd present as Docker's plumbing)
// asked the wrong runtime. The kubelet's own configured endpoint wins.
func TestKubeletConfiguredEndpointWins(t *testing.T) {
	for text, want := range map[string]string{
		`KUBELET_KUBEADM_ARGS="--container-runtime-endpoint=unix:///var/run/cri-dockerd.sock --pod-infra-container-image=x"`: "/var/run/cri-dockerd.sock",
		"/usr/bin/kubelet --container-runtime-endpoint /run/crio/crio.sock --v=2":                                            "/run/crio/crio.sock",
		"apiVersion: kubelet.config.k8s.io/v1beta1\ncontainerRuntimeEndpoint: \"unix:///run/containerd/containerd.sock\"\n":  "/run/containerd/containerd.sock",
		"--container-runtime-endpoint=npipe://./pipe/x":                                                                      "",
		"nothing here": "",
	} {
		if got := parseKubeletEndpoint(text); got != want {
			t.Errorf("parseKubeletEndpoint(%q) = %q, want %q", text, got, want)
		}
	}
	present := map[string]bool{"/run/containerd/containerd.sock": true, "/run/cri-dockerd.sock": true}
	has := func(p string) bool { return present[p] }
	if s, r := pickCRISocket("/var/run/cri-dockerd.sock", has); s != "/run/cri-dockerd.sock" || r != "docker" {
		t.Errorf("configured cri-dockerd (via /var/run) = %s %s", s, r)
	}
	if s, r := pickCRISocket("", has); s != "/run/containerd/containerd.sock" || r != "containerd" {
		t.Errorf("unconfigured = %s %s", s, r)
	}
	if s, _ := pickCRISocket("/run/gone.sock", has); s != "/run/containerd/containerd.sock" {
		t.Errorf("a configured endpoint that is not there falls back: %s", s)
	}

	// The same rule inside a guest, over the agent.
	e := guestK8sEnv("node1", func(name string, args ...string) (string, string, error) {
		return "/run/containerd/containerd.sock\n/var/lib/kubelet/config.yaml\ncrictl=/usr/bin/crictl\nkubectl=\nkubelet-endpoint=/run/cri-dockerd.sock\n", "", nil
	})
	if e.criSock != "/run/cri-dockerd.sock" || e.criRuntime != "docker" || !e.kubelet {
		t.Errorf("guest env = %+v", e)
	}
	if out, err := exec.Command("/bin/sh", "-n", "-c", guestKubeletEndpointProbe).CombinedOutput(); err != nil {
		t.Errorf("guest endpoint probe is not valid sh: %v %s", err, out)
	}
}

// Any process whose comm is "kubelet" — which any
// user can start — steered which CRI socket a (root) census asked. Only a
// root kubelet, a root-owned config file and a root-owned socket count.
func TestKubeletEndpointOnlyRootSteers(t *testing.T) {
	proc := t.TempDir()
	mkProc := func(pid, uid, cmdline string) {
		d := filepath.Join(proc, pid)
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "comm"), []byte("kubelet\n"), 0o644)
		os.WriteFile(filepath.Join(d, "status"), []byte("Name:\tkubelet\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.ReplaceAll(cmdline, " ", "\x00")), 0o644)
	}
	mkProc("100", "1000", "/home/eve/kubelet --container-runtime-endpoint=unix:///tmp/evil.sock")
	mkProc("200", "0", "/usr/bin/kubelet --container-runtime-endpoint=unix:///run/cri-dockerd.sock")
	saved := procRoot
	procRoot = proc
	t.Cleanup(func() { procRoot = saved })
	cmdlines := rootKubeletCmdlines()
	if len(cmdlines) != 1 || !strings.Contains(cmdlines[0], "cri-dockerd") {
		t.Fatalf("root kubelets = %q", cmdlines)
	}
	if statusUIDRoot("Uid:\t1000\t0\t0\t0\n") || statusUIDRoot("Uid:\t0\t1000\t0\t0\n") || !statusUIDRoot("Uid:\t0\t0\t0\t0\n") {
		t.Error("statusUIDRoot: both real and effective must be 0")
	}

	rootSocks := map[string]bool{"/run/cri-dockerd.sock": true}
	rootSock := func(p string) bool { return rootSocks[p] }
	files := map[string]string{"/etc/default/kubelet": "--container-runtime-endpoint=/run/crio/crio.sock"}
	read := func(f string) (string, bool) { t, ok := files[f]; return t, ok }

	// A user's "kubelet" pointing at a user socket never wins; the root one does.
	evil := []string{"/home/eve/kubelet --container-runtime-endpoint=unix:///tmp/evil.sock"}
	if got := pickKubeletEndpoint(append(evil, cmdlines...), nil, read, rootSock); got != "/run/cri-dockerd.sock" {
		t.Errorf("endpoint = %q, want the root kubelet's", got)
	}
	// An endpoint that is not a root-owned socket is ignored: the root-owned
	// config file's endpoint answers next, else nothing (the defaults).
	if got := pickKubeletEndpoint(evil, []string{"/etc/default/kubelet"}, read, rootSock); got != "" {
		t.Errorf("non-root socket accepted: %q", got)
	}
	rootSocks["/run/crio/crio.sock"] = true
	if got := pickKubeletEndpoint(evil, []string{"/etc/default/kubelet"}, read, rootSock); got != "/run/crio/crio.sock" {
		t.Errorf("fallback to the config file = %q", got)
	}
	// /var/run is /run.
	if got := pickKubeletEndpoint([]string{"--container-runtime-endpoint /var/run/cri-dockerd.sock"}, nil, read, rootSock); got != "/run/cri-dockerd.sock" {
		t.Errorf("/var toggle = %q", got)
	}
	// ownedByRoot on a real user-owned file and socket.
	if os.Geteuid() != 0 {
		f := filepath.Join(t.TempDir(), "f")
		os.WriteFile(f, nil, 0o644)
		if ownedByRoot(f, false) {
			t.Error("a user file is not root-owned")
		}
	}
	if !ownedByRoot("/", false) || ownedByRoot("/", true) {
		t.Error("ownedByRoot(/): root-owned, not a socket")
	}
}

// The containers/state facet of pod containers. These lists are written
// from the documented shapes of `kubectl get pods -o json` (PodStatus,
// ContainerStatus) and `crictl ps -a -o json` (ContainerMetadata.attempt),
// not captured from a cluster.
const kubectlStateJSON = `{"items":[
 {"metadata":{"name":"cache-0","namespace":"shop"},"spec":{"nodeName":"x-node02","restartPolicy":"Always"},
  "status":{"podIP":"192.0.2.31","podIPs":[{"ip":"192.0.2.31"},{"ip":"2001:db8::31"}],"containerStatuses":[
   {"name":"redis","image":"docker.io/library/redis:7","containerID":"containerd://aaaaaaaaaaaa1111","restartCount":0,
    "state":{"running":{"startedAt":"2026-12-01T08:00:00Z"}}},
   {"name":"exporter","image":"example/exporter:1","containerID":"containerd://bbbbbbbbbbbb2222","restartCount":17,
    "state":{"waiting":{"reason":"CrashLoopBackOff"}},
    "lastState":{"terminated":{"exitCode":2,"reason":"Error","startedAt":"2026-12-01T08:10:00Z","finishedAt":"2026-12-01T08:10:01Z"}}}]}},
 {"metadata":{"name":"migrate-x","namespace":"shop"},"spec":{"nodeName":"x-node02","restartPolicy":"OnFailure"},
  "status":{"podIP":"192.0.2.32","containerStatuses":[
   {"name":"migrate","image":"example/migrate:1","containerID":"containerd://cccccccccccc3333","restartCount":1,
    "state":{"terminated":{"exitCode":0,"reason":"Completed","startedAt":"2026-12-01T07:00:00Z","finishedAt":"2026-12-01T07:01:00Z"}}}]}}
]}`

func TestKubectlPodsCarryTheStateFacet(t *testing.T) {
	cs, _, _, err := parseKubectlPods([]byte(kubectlStateJSON), "x-node02")
	if err != nil || len(cs) != 3 {
		t.Fatalf("rows %+v, err %v", cs, err)
	}
	redis, exporter, migrate := cs[0], cs[1], cs[2]
	if redis.Restarts == nil || *redis.Restarts != 0 || redis.RestartPolicy != "always" || redis.ExitCode != nil ||
		!reflect.DeepEqual(redis.Networks, []protocol.ContainerNet{{IP: "192.0.2.31", IPv6: "2001:db8::31"}}) || redis.StartedAt != "2026-12-01T08:00:00Z" {
		t.Errorf("running = %+v", redis)
	}
	// Waiting to run again: the exit status is the last termination's.
	if exporter.State != "waiting" || exporter.Restarts == nil || *exporter.Restarts != 17 || exporter.ExitCode == nil || *exporter.ExitCode != 2 ||
		exporter.Networks != nil || exporter.FinishedAt != "2026-12-01T08:10:01Z" {
		t.Errorf("crash-looping = %+v", exporter)
	}
	if migrate.RestartPolicy != "on-failure" || migrate.ExitCode == nil || *migrate.ExitCode != 0 || *migrate.Restarts != 1 {
		t.Errorf("completed = %+v", migrate)
	}
}

func TestCrictlAttemptIsTheRestartCount(t *testing.T) {
	cs, err := parseCrictlPS([]byte(`{"containers":[
 {"id":"dddddddddddd4444","metadata":{"name":"exporter","attempt":17},"image":{"image":"example/exporter:1"},"state":"CONTAINER_EXITED",
  "labels":{"io.kubernetes.pod.name":"cache-0","io.kubernetes.pod.namespace":"shop"}}]}`), "containerd")
	if err != nil || len(cs) != 1 {
		t.Fatalf("rows %+v, err %v", cs, err)
	}
	// The list carries the attempt and nothing else of the facet: the
	// policy, the exit status and the address stay absent (not read).
	if c := cs[0]; c.Restarts == nil || *c.Restarts != 17 || c.RestartPolicy != "" || c.ExitCode != nil || c.Networks != nil {
		t.Errorf("row = %+v", c)
	}
}
