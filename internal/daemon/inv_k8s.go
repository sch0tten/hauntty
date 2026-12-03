package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Kubernetes / CRI containers (ADR-0002, amended by ADR-0005).
//
// Tiers, like every other probe: the node's own CRI view through crictl
// (`sudo -n crictl ps -a -o json`), then the API server's view through kubectl
// (`kubectl get pods -A -o json`, with the user's kubeconfig, else the node's
// /etc/kubernetes/admin.conf via sudo -n), then honestly "not enumerated".
//
// Both CLIs are found by LookPath and only then run (the probe invariant:
// detect by artifact, never invoke a tool that might install itself). Neither
// tier links gRPC or the CRI types; both parse the tools' JSON.
//
// The honesty rule: a CRI runtime that is present and could not be read is a
// blind spot (visibility.complete=false), never an empty list. "Present"
// means a CRI-O or cri-dockerd socket, or a containerd socket ON A NODE THAT
// RUNS A KUBELET (or has crictl to ask it) — plain Docker hosts run containerd
// too, and treating every one of them as a k8s node would make every Docker
// census incomplete for containers that do not exist.

// k8sArea is the source area this collector reports under.
const k8sArea = "containers/k8s"

// criEndpoints are the well-known CRI sockets, with the runtime each one is.
var criEndpoints = []struct{ sock, runtime string }{
	{"/run/containerd/containerd.sock", "containerd"},
	{"/var/run/crio/crio.sock", "cri-o"},
	{"/run/crio/crio.sock", "cri-o"},
	{"/run/cri-dockerd.sock", "docker"},
}

// kubeletConfigFiles are where a node states its kubelet's CRI endpoint
// (--container-runtime-endpoint in the kubeadm/distro flag files, or
// containerRuntimeEndpoint in the KubeletConfiguration).
var kubeletConfigFiles = []string{
	"/var/lib/kubelet/kubeadm-flags.env",
	"/etc/default/kubelet",
	"/etc/sysconfig/kubelet",
	"/var/lib/kubelet/config.yaml",
}

var kubeletEndpointRe = regexp.MustCompile(`(?:--container-runtime-endpoint(?:=|\s+)|containerRuntimeEndpoint:\s*)["']?([^\s"']+)`)

// parseKubeletEndpoint finds the first CRI endpoint a kubelet is configured
// with in text (its command line, then its config files) and returns it as
// a socket path ("" none).
func parseKubeletEndpoint(text string) string {
	m := kubeletEndpointRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	ep := strings.TrimPrefix(m[1], "unix://")
	if !strings.HasPrefix(ep, "/") {
		return ""
	}
	return ep
}

// criRuntimeFor names the runtime behind a CRI socket path.
func criRuntimeFor(sock string) string {
	norm := strings.TrimPrefix(sock, "/var")
	for _, c := range criEndpoints {
		if strings.TrimPrefix(c.sock, "/var") == norm {
			return c.runtime
		}
	}
	switch {
	case strings.Contains(sock, "cri-dockerd"):
		return "docker"
	case strings.Contains(sock, "crio"):
		return "cri-o"
	case strings.Contains(sock, "containerd"):
		return "containerd"
	}
	return "cri"
}

// pickCRISocket prefers the endpoint the kubelet is configured with — on a
// node with both containerd (Docker's plumbing) and cri-dockerd, the
// kubelet's pods live behind cri-dockerd, and containerd's default socket
// would answer with an empty k8s namespace. Then the well-known sockets.
func pickCRISocket(configured string, present func(string) bool) (string, string) {
	if configured != "" {
		for _, p := range []string{configured, "/var" + configured, strings.TrimPrefix(configured, "/var")} {
			if strings.HasPrefix(p, "/") && present(p) {
				return p, criRuntimeFor(p)
			}
		}
	}
	for _, c := range criEndpoints {
		if present(c.sock) {
			return c.sock, c.runtime
		}
	}
	return "", ""
}

// The kubelet-configured endpoint steers which socket the census asks, and
// the census can run as root. So only root may steer it: the command line of
// a kubelet whose real and effective uid are 0 (any user can start a process
// named "kubelet"), a config file owned by root, and only an endpoint that is
// a socket owned by root. Anything else is ignored and the well-known sockets
// answer instead.

// procRoot is /proc, a variable so tests can stand in a fake process table.
var procRoot = "/proc"

// rootKubeletCmdlines are the command lines of running kubelets owned by root.
func rootKubeletCmdlines() []string {
	var out []string
	dirs, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*"))
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "comm"))
		if err != nil || strings.TrimSpace(string(b)) != "kubelet" {
			continue
		}
		st, err := os.ReadFile(filepath.Join(d, "status"))
		if err != nil || !statusUIDRoot(string(st)) {
			continue
		}
		if c, err := os.ReadFile(filepath.Join(d, "cmdline")); err == nil {
			out = append(out, strings.ReplaceAll(string(c), "\x00", " "))
		}
	}
	return out
}

// statusUIDRoot reads /proc/<pid>/status: true when the real and effective
// uids are both 0.
func statusUIDRoot(status string) bool {
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) >= 3 && f[0] == "Uid:" {
			return f[1] == "0" && f[2] == "0"
		}
	}
	return false
}

// ownedByRoot says whether path (followed) is owned by uid 0 and, when
// socket is set, is a unix socket.
func ownedByRoot(path string, socket bool) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if socket && fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

// pickKubeletEndpoint is the first endpoint, from the root kubelets' command
// lines and then the root-owned config files, that is a root-owned socket
// (as written, or with /var toggled — /var/run is /run). "" none.
func pickKubeletEndpoint(cmdlines, files []string, read func(string) (string, bool), rootSock func(string) bool) string {
	texts := append([]string{}, cmdlines...)
	for _, f := range files {
		if t, ok := read(f); ok {
			texts = append(texts, t)
		}
	}
	for _, t := range texts {
		ep := parseKubeletEndpoint(t)
		if ep == "" {
			continue
		}
		for _, p := range []string{ep, "/var" + ep, strings.TrimPrefix(ep, "/var")} {
			if strings.HasPrefix(p, "/") && rootSock(p) {
				return p
			}
		}
	}
	return ""
}

// localKubeletEndpoint is this machine's kubelet-configured CRI endpoint,
// under the root-only rule above.
func localKubeletEndpoint() string {
	return pickKubeletEndpoint(rootKubeletCmdlines(), kubeletConfigFiles,
		func(f string) (string, bool) {
			if !ownedByRoot(f, false) {
				return "", false
			}
			b, err := os.ReadFile(f)
			return string(b), err == nil
		},
		func(p string) bool { return ownedByRoot(p, true) })
}

// kubeletEvidence are artifacts only a Kubernetes node has.
var kubeletEvidence = []string{
	"/var/lib/kubelet/config.yaml",
	"/etc/kubernetes/kubelet.conf",
	"/sys/fs/cgroup/kubepods.slice",
	"/sys/fs/cgroup/kubepods",
}

// k8sEnv is what the collector found on the machine, gathered once so the
// decision logic is testable without a node.
type k8sEnv struct {
	criSock     string // first CRI socket present ("" none)
	criRuntime  string
	kubelet     bool   // a kubelet artifact exists
	crictl      string // LookPath result ("" none)
	kubectl     string
	kubeconfig  string // the running user's readable kubeconfig ("" none)
	adminConf   bool   // /etc/kubernetes/admin.conf exists
	root        bool
	sudoOK      bool
	hostname    string
	runner      cmdRunner
	crictlConfd bool // /etc/crictl.yaml exists (else the endpoint is passed explicitly)
	// criIdle says why criSock is not to be connected to: only systemd
	// listens on it, so crictl would start its runtime (inv_sockact.go).
	criIdle string
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func probeK8sEnv(sudoOK bool) k8sEnv {
	e := k8sEnv{root: os.Geteuid() == 0, sudoOK: sudoOK, runner: invRun, crictlConfd: exists("/etc/crictl.yaml")}
	e.hostname, _ = os.Hostname()
	e.criSock, e.criRuntime = pickCRISocket(localKubeletEndpoint(), exists)
	if e.criSock != "" {
		if served, why := socketServed(e.criSock); !served {
			e.criIdle = why
		}
	}
	for _, p := range kubeletEvidence {
		if exists(p) {
			e.kubelet = true
			break
		}
	}
	if p, err := exec.LookPath("crictl"); err == nil {
		e.crictl = p
	}
	if p, err := exec.LookPath("kubectl"); err == nil {
		e.kubectl = p
	}
	e.kubeconfig = userKubeconfig()
	e.adminConf = exists("/etc/kubernetes/admin.conf")
	return e
}

// userKubeconfig is the running identity's kubeconfig, if one is readable:
// $KUBECONFIG's first entry, else ~/.kube/config.
func userKubeconfig() string {
	var cands []string
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		cands = append(cands, strings.Split(kc, string(os.PathListSeparator))[0])
	}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".kube", "config"))
	}
	for _, c := range cands {
		if f, err := os.Open(c); err == nil {
			f.Close()
			return c
		}
	}
	return ""
}

// relevant says whether this machine could be running Kubernetes containers
// at all — the gate between "absent" and "must be read or reported blind".
func (e k8sEnv) relevant() bool {
	if e.kubelet {
		return true
	}
	if e.criSock == "" {
		return false
	}
	// containerd alone is Docker's plumbing on most hosts; CRI-O and
	// cri-dockerd exist only to serve a kubelet.
	return e.criRuntime != "containerd" || e.crictl != ""
}

func gatherK8s(inv *protocol.InventoryInfo, sudoOK bool) {
	e := probeK8sEnv(sudoOK)
	collectK8s(inv, e)
	collectK8sServices(inv, e)
}

// collectK8s runs the tiers and records exactly one source entry for the area.
func collectK8s(inv *protocol.InventoryInfo, e k8sEnv) {
	if !e.relevant() {
		note := "no CRI socket, no kubelet"
		if e.criSock != "" {
			note = "containerd socket without a kubelet or crictl — not a Kubernetes node"
		}
		addSource(inv, k8sArea, "", "absent", note)
		return
	}
	var tried []string

	// Tier 1: crictl — the node's own runtime view, which also sees static
	// pods and containers the API server has lost track of. Never against a
	// socket that would start its runtime.
	if e.crictl != "" && e.criIdle != "" {
		tried = append(tried, "crictl: not run: "+e.criIdle)
	}
	if e.crictl != "" && e.criIdle == "" {
		args := []string{}
		if !e.crictlConfd && e.criSock != "" {
			args = append(args, "--runtime-endpoint", "unix://"+e.criSock)
		}
		args = append(args, "ps", "-a", "-o", "json")
		name, src := e.crictl, "crictl"
		switch {
		case e.root:
		case e.sudoOK:
			name, args, src = "sudo", append([]string{"-n", e.crictl}, args...), "sudo-crictl"
		}
		out, errb, err := e.runner(name, args...)
		if err == nil {
			cs, perr := parseCrictlPS([]byte(out), orDefault(e.criRuntime, "cri"))
			if perr == nil {
				inv.Containers = append(inv.Containers, cs...)
				addSource(inv, k8sArea, src, "ok", "")
				return
			}
			tried = append(tried, src+": "+firstLine(perr.Error()))
		} else {
			tried = append(tried, src+": "+firstLine(orDefault(errb, errString(err))))
		}
	}

	// Tier 2: kubectl — the API server's view of this node's pods.
	if e.kubectl != "" {
		attempts := e.kubectlAttempts("get", "pods", "-A", "-o", "json", "--request-timeout=5s")
		if len(attempts) == 0 {
			tried = append(tried, "kubectl: no readable kubeconfig (~/.kube/config, $KUBECONFIG) and no admin.conf reachable")
		}
		for _, a := range attempts {
			out, errb, err := e.runner(a.name, a.args...)
			if err != nil {
				tried = append(tried, a.src+": "+firstLine(orDefault(errb, errString(err))))
				continue
			}
			cs, matched, total, perr := parseKubectlPods([]byte(out), e.hostname)
			if perr != nil {
				tried = append(tried, a.src+": "+firstLine(perr.Error()))
				continue
			}
			if total > 0 && !matched {
				addSource(inv, k8sArea, a.src, "error", fmt.Sprintf(
					"the API server lists %d pod(s) but none on node %q (hostname override?) — this node's containers are not enumerated", total, e.hostname))
				return
			}
			inv.Containers = append(inv.Containers, cs...)
			addSource(inv, k8sArea, a.src, "ok", "API server view (no crictl on this node)")
			return
		}
	}

	// Nothing could read it: a blind spot, stated with what was tried.
	what := "kubelet present"
	if e.criSock != "" {
		what = "CRI socket " + e.criSock + " present"
	}
	status := "detected"
	if len(tried) > 0 {
		status = "error"
		for _, t := range tried {
			if looksDenied(t, nil) {
				status = "denied"
			}
		}
	}
	note := what + " — pods not enumerated"
	if len(tried) == 0 {
		note += ": no crictl or kubectl on this node"
	} else {
		note += ": " + strings.Join(tried, "; ")
	}
	addSource(inv, k8sArea, "", status, note)
}

// kubectlAttempt is one way to ask the API server: a kubeconfig and the
// privilege needed to read it.
type kubectlAttempt struct {
	name string
	args []string
	src  string
}

// kubectlAttempts are the kubectl invocations to try, in order: the running
// user's kubeconfig, then the node's admin.conf (as root, else sudo -n).
func (e k8sEnv) kubectlAttempts(base ...string) []kubectlAttempt {
	var attempts []kubectlAttempt
	if e.kubeconfig != "" {
		attempts = append(attempts, kubectlAttempt{e.kubectl, append([]string{"--kubeconfig", e.kubeconfig}, base...), "kubectl"})
	}
	if e.adminConf {
		switch {
		case e.root:
			attempts = append(attempts, kubectlAttempt{e.kubectl, append([]string{"--kubeconfig", "/etc/kubernetes/admin.conf"}, base...), "kubectl-admin"})
		case e.sudoOK:
			attempts = append(attempts, kubectlAttempt{"sudo", append([]string{"-n", e.kubectl, "--kubeconfig", "/etc/kubernetes/admin.conf"}, base...), "sudo-kubectl-admin"})
		}
	}
	return attempts
}

// --------------------------------------------------------------- services

// k8sServicesArea is the source area for the node's exposed Services.
const k8sServicesArea = "k8s/services"

// maxK8sServices bounds the list a census carries. A node exposes a handful;
// a cluster past this is described by its own tooling, not by a host census.
const maxK8sServices = 500

// collectK8sServices lists the Services that expose something outside the
// cluster network — type NodePort or LoadBalancer, or any Service with
// externalIPs. kube-proxy implements them with NAT rules, not a listening
// socket, so the port census never shows a NodePort; this is the only place
// a census says "30080 answers on this node". ClusterIP-only Services are
// left out: they are reachable only from inside the cluster, which is what
// the pod rows already describe.
//
// Only a machine that is a Kubernetes node (relevant()) is asked, so a
// workstation whose kubeconfig points at a remote cluster never credits
// itself with that cluster's Services. The kubectl tiers are the pods
// collector's; crictl cannot answer (Services are an API-server object).
func collectK8sServices(inv *protocol.InventoryInfo, e k8sEnv) {
	if !e.relevant() {
		addSource(inv, k8sServicesArea, "", "absent", "not a Kubernetes node")
		return
	}
	if e.kubectl == "" {
		addSource(inv, k8sServicesArea, "", "detected",
			"Kubernetes node without kubectl — Services (NodePorts: NAT rules, no listening socket) not enumerated")
		return
	}
	attempts := e.kubectlAttempts("get", "svc", "-A", "-o", "json", "--request-timeout=5s")
	if len(attempts) == 0 {
		addSource(inv, k8sServicesArea, "", "detected",
			"Kubernetes node, but no readable kubeconfig (~/.kube/config, $KUBECONFIG) and no admin.conf reachable — Services not enumerated")
		return
	}
	var tried []string
	for _, a := range attempts {
		out, errb, err := e.runner(a.name, a.args...)
		if err != nil {
			tried = append(tried, a.src+": "+firstLine(orDefault(errb, errString(err))))
			continue
		}
		svcs, total, perr := parseKubectlServices([]byte(out))
		if perr != nil {
			tried = append(tried, a.src+": "+firstLine(perr.Error()))
			continue
		}
		note := fmt.Sprintf("%d of %d service(s) exposed outside the cluster (NodePort, LoadBalancer, externalIPs)", len(svcs), total)
		if len(svcs) > maxK8sServices {
			note += fmt.Sprintf("; first %d listed", maxK8sServices)
			svcs = svcs[:maxK8sServices]
		}
		inv.K8sServices = append(inv.K8sServices, svcs...)
		addSource(inv, k8sServicesArea, a.src, "ok", note)
		return
	}
	status := "error"
	for _, t := range tried {
		if looksDenied(t, nil) {
			status = "denied"
		}
	}
	addSource(inv, k8sServicesArea, "", status, "Services not enumerated: "+strings.Join(tried, "; "))
}

// kubeServices is the subset of `kubectl get svc -A -o json` the census reads.
type kubeServices struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec struct {
			Type        string   `json:"type"`
			ClusterIP   string   `json:"clusterIP"`
			ExternalIPs []string `json:"externalIPs"`
			Ports       []struct {
				Protocol   string          `json:"protocol"`
				Port       int             `json:"port"`
				NodePort   int             `json:"nodePort"`
				TargetPort json.RawMessage `json:"targetPort"`
			} `json:"ports"`
		} `json:"spec"`
		Status struct {
			LoadBalancer struct {
				Ingress []struct {
					IP       string `json:"ip"`
					Hostname string `json:"hostname"`
				} `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	} `json:"items"`
}

// parseKubectlServices keeps the externally reachable Services, sorted by
// namespace then name; total is how many Services the list held.
// ExternalIPs carries spec.externalIPs and then any load-balancer ingress
// addresses (what kubectl's EXTERNAL-IP column shows), deduplicated.
func parseKubectlServices(body []byte) (svcs []protocol.K8sService, total int, err error) {
	var list kubeServices
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, 0, fmt.Errorf("parse kubectl json: %w", err)
	}
	svcs = []protocol.K8sService{}
	for _, it := range list.Items {
		sp := it.Spec
		if sp.Type != "NodePort" && sp.Type != "LoadBalancer" && len(sp.ExternalIPs) == 0 {
			continue
		}
		s := protocol.K8sService{
			Namespace: it.Metadata.Namespace,
			Name:      it.Metadata.Name,
			Type:      orDefault(sp.Type, "ClusterIP"),
		}
		if sp.ClusterIP != "None" {
			s.ClusterIP = sp.ClusterIP
		}
		seen := map[string]bool{}
		addIP := func(ip string) {
			if ip != "" && !seen[ip] {
				seen[ip] = true
				s.ExternalIPs = append(s.ExternalIPs, ip)
			}
		}
		for _, ip := range sp.ExternalIPs {
			addIP(ip)
		}
		for _, in := range it.Status.LoadBalancer.Ingress {
			addIP(orDefault(in.IP, in.Hostname))
		}
		for _, p := range sp.Ports {
			s.Ports = append(s.Ports, protocol.K8sServicePort{
				Protocol:   orDefault(p.Protocol, "TCP"),
				Port:       p.Port,
				NodePort:   p.NodePort,
				TargetPort: intOrString(p.TargetPort),
			})
		}
		svcs = append(svcs, s)
	}
	sort.SliceStable(svcs, func(i, j int) bool {
		if svcs[i].Namespace != svcs[j].Namespace {
			return svcs[i].Namespace < svcs[j].Namespace
		}
		return svcs[i].Name < svcs[j].Name
	})
	return svcs, len(list.Items), nil
}

// intOrString renders a Kubernetes IntOrString (a JSON number or string) as
// text; "" when unset.
func intOrString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

// crictlPS is the subset of `crictl ps -a -o json` the census reads.
type crictlPS struct {
	Containers []struct {
		ID       string `json:"id"`
		Metadata struct {
			Name    string `json:"name"`
			Attempt int    `json:"attempt"` // the kubelet's restart count for this container when it was created
		} `json:"metadata"`
		Image struct {
			Image string `json:"image"`
		} `json:"image"`
		ImageRef string            `json:"imageRef"`
		State    string            `json:"state"`
		Labels   map[string]string `json:"labels"`
	} `json:"containers"`
}

// parseCrictlPS turns crictl's container list into census rows. crictl ps
// lists containers, not sandboxes, so pause containers do not appear; a pause
// image is dropped anyway in case a runtime reports one.
func parseCrictlPS(body []byte, runtime string) ([]protocol.ContainerInfo, error) {
	var ps crictlPS
	if err := json.Unmarshal(body, &ps); err != nil {
		return nil, fmt.Errorf("parse crictl json: %w", err)
	}
	out := []protocol.ContainerInfo{}
	for _, c := range ps.Containers {
		image := c.Image.Image
		if image == "" {
			image = c.ImageRef
		}
		if isPauseImage(image) {
			continue
		}
		state := strings.ToLower(strings.TrimPrefix(c.State, "CONTAINER_"))
		// The attempt is all of the state facet crictl's list carries: the
		// pod's restart policy, the exit status and the pod's address are
		// not in it (kubectl's view has them).
		restarts := c.Metadata.Attempt
		out = append(out, protocol.ContainerInfo{
			Runtime:   runtime,
			Scope:     "k8s",
			ID:        shortID(c.ID),
			Name:      orDefault(c.Labels["io.kubernetes.container.name"], c.Metadata.Name),
			Image:     image,
			State:     state,
			Status:    state,
			Namespace: c.Labels["io.kubernetes.pod.namespace"],
			Pod:       c.Labels["io.kubernetes.pod.name"],
			Restarts:  &restarts,
		})
	}
	return out, nil
}

func isPauseImage(image string) bool {
	return strings.Contains(image, "/pause:") || strings.HasPrefix(image, "pause:") ||
		strings.Contains(image, "podman-pause")
}

// kubePods is the subset of `kubectl get pods -A -o json` the census reads.
type kubePods struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec struct {
			NodeName      string `json:"nodeName"`
			RestartPolicy string `json:"restartPolicy"`
		} `json:"spec"`
		Status struct {
			ContainerStatuses []kubeContainerStatus `json:"containerStatuses"`
			PodIP             string                `json:"podIP"`
			PodIPs            []struct {
				IP string `json:"ip"`
			} `json:"podIPs"`
		} `json:"status"`
	} `json:"items"`
}

type kubeContainerStatus struct {
	Name         string             `json:"name"`
	Image        string             `json:"image"`
	ContainerID  string             `json:"containerID"`
	RestartCount int                `json:"restartCount"`
	State        kubeContainerState `json:"state"`
	LastState    kubeContainerState `json:"lastState"` // the previous run's end, for a container that restarted
}

type kubeContainerState struct {
	Running *struct {
		StartedAt string `json:"startedAt"`
	} `json:"running"`
	Waiting *struct {
		Reason string `json:"reason"`
	} `json:"waiting"`
	Terminated *kubeTerminated `json:"terminated"`
}

type kubeTerminated struct {
	Reason     string `json:"reason"`
	ExitCode   int    `json:"exitCode"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
}

// kubeStateFacet is the containers/state facet of one pod container from
// the API server's view: its restart count, its pod's policy, the exit
// status of the run that ended last (the current one when it terminated,
// else the previous one, for a container waiting to run again), the times,
// and the pod's addresses on its (unnamed) network.
func kubeStateFacet(c *protocol.ContainerInfo, st kubeContainerStatus, policy string, podIPs []string) {
	n := st.RestartCount
	c.Restarts = &n
	if policy != "" {
		c.RestartPolicy = restartPolicy(policy)
	}
	ended := st.State.Terminated
	if ended == nil && st.State.Waiting != nil {
		ended = st.LastState.Terminated
	}
	if ended != nil && c.State != "running" {
		e := ended.ExitCode
		c.ExitCode = &e
		c.FinishedAt = inspectTime(ended.FinishedAt)
	}
	switch {
	case st.State.Running != nil:
		c.StartedAt = inspectTime(st.State.Running.StartedAt)
	case st.State.Terminated != nil:
		c.StartedAt = inspectTime(st.State.Terminated.StartedAt)
	}
	if c.State == "running" {
		var net protocol.ContainerNet
		for _, ip := range podIPs {
			switch {
			case strings.Contains(ip, ":") && net.IPv6 == "":
				net.IPv6 = ip
			case !strings.Contains(ip, ":") && net.IP == "":
				net.IP = ip
			}
		}
		if net.IP != "" || net.IPv6 != "" {
			c.Networks = []protocol.ContainerNet{net}
		}
	}
}

// parseKubectlPods turns the API server's pod list into census rows for the
// pods scheduled on THIS node (a census describes one machine; a cluster-wide
// list would credit it with other nodes' containers). matched reports whether
// any pod named this node; total is how many pods the list held. Init
// containers are not listed: they have finished by the time a pod runs.
func parseKubectlPods(body []byte, hostname string) (cs []protocol.ContainerInfo, matched bool, total int, err error) {
	var pods kubePods
	if err := json.Unmarshal(body, &pods); err != nil {
		return nil, false, 0, fmt.Errorf("parse kubectl json: %w", err)
	}
	cs = []protocol.ContainerInfo{}
	total = len(pods.Items)
	for _, p := range pods.Items {
		if !sameNode(p.Spec.NodeName, hostname) {
			continue
		}
		matched = true
		podIPs := []string{}
		for _, ip := range p.Status.PodIPs {
			podIPs = append(podIPs, ip.IP)
		}
		if len(podIPs) == 0 && p.Status.PodIP != "" {
			podIPs = append(podIPs, p.Status.PodIP)
		}
		for _, st := range p.Status.ContainerStatuses {
			if isPauseImage(st.Image) {
				continue
			}
			runtime, id, _ := strings.Cut(st.ContainerID, "://")
			if id == "" {
				runtime, id = "cri", st.ContainerID
			}
			state, status := "unknown", ""
			switch {
			case st.State.Running != nil:
				state, status = "running", "running since "+st.State.Running.StartedAt
			case st.State.Waiting != nil:
				state, status = "waiting", st.State.Waiting.Reason
			case st.State.Terminated != nil:
				state, status = "exited", st.State.Terminated.Reason
			}
			c := protocol.ContainerInfo{
				Runtime:   runtime,
				Scope:     "k8s",
				ID:        shortID(id),
				Name:      st.Name,
				Image:     st.Image,
				State:     state,
				Status:    status,
				Namespace: p.Metadata.Namespace,
				Pod:       p.Metadata.Name,
			}
			kubeStateFacet(&c, st, p.Spec.RestartPolicy, podIPs)
			cs = append(cs, c)
		}
	}
	return cs, matched, total, nil
}

// sameNode compares a k8s node name with a hostname, case-insensitively and
// tolerating one side being fully qualified.
func sameNode(node, host string) bool {
	if node == "" || host == "" {
		return false
	}
	n, h := strings.ToLower(node), strings.ToLower(host)
	if n == h {
		return true
	}
	ns, _, _ := strings.Cut(n, ".")
	hs, _, _ := strings.Cut(h, ".")
	return ns == hs
}
