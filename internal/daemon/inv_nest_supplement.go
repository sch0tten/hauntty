package daemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Filling in what a guest's own census lacks: the collectors an older
// guest-side hauntty does not have are run from the hypervisor, over the
// guest agent, reading only.

// guestRunner adapts the guest agent's shell (root, /bin/sh) to the
// collectors' runner signature, so a collector can run INSIDE a guest from
// the hypervisor with the same code it runs locally. A collector's output
// is an answer of any size (kubectl's pod list), so it is bounded in the
// guest (agentShReply); output cut at the bound is an error, never a
// shorter answer.
func guestRunner(c *virtConn, dom libvirt.Domain) cmdRunner {
	return func(name string, args ...string) (string, string, error) {
		script := shellQuote(name)
		if len(args) > 0 {
			script += " " + strings.Join(quoteAll(args), " ")
		}
		r, err := agentShReply(c.l, dom, script, 20*time.Second)
		switch {
		case err != nil:
		case r.truncated:
			err = fmt.Errorf("its output was cut at the guest reply bound (%d bytes)", protocol.MaxGuestReply)
		case r.rc != 0:
			err = fmt.Errorf("exit status %d", r.rc)
		}
		return r.stdout, r.stderr, err
	}
}

// supplementNote marks a source an older guest binary could not produce.
const supplementNote = "read over the guest agent: the guest's hauntty predates this collector"

// supplementGuestCensus fills the areas a guest's OLDER hauntty did not
// collect (units, containers/k8s) by running the same collectors
// over the guest agent, as root. Read-only: list-units, stat, crictl/kubectl
// reads — no binary is shipped, nothing is started. A guest whose hauntty is
// current already has both areas and is left alone.
func supplementGuestCensus(nested *protocol.InventoryInfo, run cmdRunner) {
	if len(nested.Sources) == 0 {
		return
	}
	before := len(nested.Sources)
	if !hasArea(nested, unitsArea) {
		if _, _, err := run("sh", "-c", "command -v systemctl"); err != nil {
			addSource(nested, unitsArea, "", "absent", "no systemctl (not a systemd machine)")
		} else {
			collectUnits(nested, run, false, true, func(uid string) string {
				out, _, err := run("sh", "-c", "getent passwd "+shellQuote(uid)+" | cut -d: -f1")
				if err != nil {
					return ""
				}
				return strings.TrimSpace(out)
			}, nil)
		}
	}
	if !hasArea(nested, k8sArea) {
		collectK8s(nested, guestK8sEnv(nested.Hostname, run))
	}
	for i := before; i < len(nested.Sources); i++ {
		s := &nested.Sources[i]
		if s.Note == "" {
			s.Note = supplementNote
		} else {
			s.Note += " (" + supplementNote + ")"
		}
	}
	protocol.BuildVisibility(nested)
}

// guestK8sEnv is probeK8sEnv for a guest: the same artifacts, stat'ed in one
// agent round trip, as root.
func guestK8sEnv(hostname string, run cmdRunner) k8sEnv {
	out, _, _ := run("sh", "-c", guestK8sProbe())
	return k8sEnvFromProbe(hostname, out, run)
}

// guestK8sProbe is the sh that prints a guest's Kubernetes artifacts: one
// line per path that exists, then "crictl=<path>", "kubectl=<path>" and, when
// a root kubelet names one, "kubelet-endpoint=<socket>".
func guestK8sProbe() string {
	var paths []string
	for _, c := range criEndpoints {
		paths = append(paths, c.sock)
	}
	paths = append(paths, kubeletEvidence...)
	paths = append(paths, "/etc/crictl.yaml", "/etc/kubernetes/admin.conf", "/root/.kube/config")
	return "for p in " + strings.Join(quoteAll(paths), " ") + `; do [ -e "$p" ] && echo "$p"; done; ` +
		`echo "crictl=$(command -v crictl)"; echo "kubectl=$(command -v kubectl)"; ` + guestKubeletEndpointProbe + "\n" +
		sockIdleShell + `for p in ` + strings.Join(quoteAll(paths[:len(criEndpoints)]), " ") + ` "$__ke"; do [ -S "$p" ] && __k=$(__si "$p") && [ -n "$__k" ] && echo "cri-idle $p $__k"; done; true`
}

// k8sEnvFromProbe reads guestK8sProbe's output into the collectors'
// environment; run is how they then reach the guest (root, over the agent).
func k8sEnvFromProbe(hostname, out string, run cmdRunner) k8sEnv {
	present := map[string]bool{}
	idle := map[string]string{}
	endpoint := ""
	e := k8sEnv{root: true, hostname: hostname, runner: run}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "crictl="):
			e.crictl = strings.TrimPrefix(l, "crictl=")
		case strings.HasPrefix(l, "kubectl="):
			e.kubectl = strings.TrimPrefix(l, "kubectl=")
		case strings.HasPrefix(l, "cri-idle "):
			// A CRI socket only systemd listens on (or nothing does).
			if f := strings.Fields(l); len(f) == 3 && (f[2] == idleSystemd || f[2] == idleNone) {
				idle[f[1]] = f[2]
			}
		case strings.HasPrefix(l, "kubelet-endpoint="):
			// The probe only prints a configured endpoint that is a socket.
			endpoint = strings.TrimPrefix(l, "kubelet-endpoint=")
			present[endpoint] = true
		case l != "":
			present[l] = true
		}
	}
	e.criSock, e.criRuntime = pickCRISocket(endpoint, func(p string) bool { return present[p] })
	if kind := idle[e.criSock]; e.criSock != "" && kind != "" {
		e.criIdle = socketIdleWhy(e.criSock, kind)
	}
	for _, p := range kubeletEvidence {
		if present[p] {
			e.kubelet = true
		}
	}
	e.crictlConfd = present["/etc/crictl.yaml"]
	e.adminConf = present["/etc/kubernetes/admin.conf"]
	if present["/root/.kube/config"] {
		e.kubeconfig = "/root/.kube/config"
	}
	return e
}

// guestKubeletEndpointProbe prints "kubelet-endpoint=<socket>" for the first
// CRI endpoint — from a root kubelet's command line (real and effective uid
// 0), then from the root-owned flag/config files — that is a socket owned by
// root. Same rule as localKubeletEndpoint: a process any guest user can name
// "kubelet" never steers what root asks.
var guestKubeletEndpointProbe = `__ke=$( { for p in /proc/[0-9]*; do [ "$(cat "$p/comm" 2>/dev/null)" = kubelet ] && [ "$(awk '/^Uid:/ { print $2 " " $3; exit }' "$p/status" 2>/dev/null)" = "0 0" ] && tr '\000' ' ' < "$p/cmdline" 2>/dev/null && echo; done; ` +
	`for f in ` + strings.Join(quoteAll(kubeletConfigFiles), " ") + `; do [ -f "$f" ] && [ -n "$(find "$f" -prune -user 0 2>/dev/null)" ] && cat "$f" 2>/dev/null && echo; done; } | ` +
	`grep -o -E -e '--container-runtime-endpoint[= ]+[^ ]+' -e 'containerRuntimeEndpoint: *[^ ]+' | tr -d "\"'" | sed -e 's#.*unix://##' -e 's#^[^/]*##' | ` +
	`while read -r s; do for c in "$s" "/var$s" "${s#/var}"; do [ "${c#/}" != "$c" ] && [ -S "$c" ] && [ -n "$(find "$c" -prune -user 0 2>/dev/null)" ] && { echo "$c"; exit 0; }; done; done); ` +
	`[ -n "$__ke" ] && echo "kubelet-endpoint=$__ke"`

func hasArea(inv *protocol.InventoryInfo, area string) bool {
	for _, s := range inv.Sources {
		if s.Area == area {
			return true
		}
	}
	return false
}
