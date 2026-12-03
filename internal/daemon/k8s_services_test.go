package daemon

import (
	"errors"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The Kubernetes Services the port census cannot see (NodePorts are
// kube-proxy NAT rules, not listening sockets).

const kubectlSvcJSON = `{"apiVersion":"v1","items":[
 {"metadata":{"name":"kubernetes","namespace":"default"},"spec":{"type":"ClusterIP","clusterIP":"192.0.2.15",
  "ports":[{"name":"https","port":443,"protocol":"TCP","targetPort":6443}]}},
 {"metadata":{"name":"bench-web","namespace":"bench-inv"},"spec":{"type":"NodePort","clusterIP":"203.0.113.10",
  "ports":[{"port":80,"protocol":"TCP","targetPort":80,"nodePort":30080}]},"status":{"loadBalancer":{}}},
 {"metadata":{"name":"lb","namespace":"apps"},"spec":{"type":"LoadBalancer","clusterIP":"203.0.113.4",
  "ports":[{"name":"http","port":8080,"targetPort":"http","nodePort":31000},{"port":53,"protocol":"UDP","targetPort":5353,"nodePort":31001}]},
  "status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.10"},{"hostname":"lb.example"}]}}},
 {"metadata":{"name":"ext","namespace":"apps"},"spec":{"type":"ClusterIP","clusterIP":"192.0.2.40","externalIPs":["203.0.113.4","203.0.113.4"],
  "ports":[{"port":9000,"protocol":"TCP","targetPort":9000}]}},
 {"metadata":{"name":"dns","namespace":"kube-system"},"spec":{"type":"ClusterIP","clusterIP":"192.0.2.10",
  "ports":[{"port":53,"protocol":"UDP","targetPort":53}]}}
],"kind":"List"}`

func TestParseKubectlServices(t *testing.T) {
	svcs, total, err := parseKubectlServices([]byte(kubectlSvcJSON))
	if err != nil || total != 5 {
		t.Fatalf("parse: %v total=%d", err, total)
	}
	var keys []string
	for _, s := range svcs {
		keys = append(keys, s.Namespace+"/"+s.Name)
	}
	if strings.Join(keys, " ") != "apps/ext apps/lb bench-inv/bench-web" {
		t.Fatalf("kept/sorted = %v", keys)
	}
	ext, lb, web := svcs[0], svcs[1], svcs[2]
	if web.Type != "NodePort" || web.ClusterIP != "203.0.113.10" || len(web.Ports) != 1 ||
		web.Ports[0] != (protocol.K8sServicePort{Protocol: "TCP", Port: 80, NodePort: 30080, TargetPort: "80"}) {
		t.Errorf("bench-web = %+v", web)
	}
	if lb.Type != "LoadBalancer" || strings.Join(lb.ExternalIPs, ",") != "203.0.113.10,lb.example" ||
		lb.Ports[0].TargetPort != "http" || lb.Ports[0].Protocol != "TCP" || lb.Ports[1].Protocol != "UDP" || lb.Ports[1].NodePort != 31001 {
		t.Errorf("lb = %+v", lb)
	}
	if ext.Type != "ClusterIP" || strings.Join(ext.ExternalIPs, ",") != "203.0.113.4" || ext.Ports[0].NodePort != 0 {
		t.Errorf("externalIPs = %+v", ext)
	}
	if _, _, err := parseKubectlServices([]byte("nope")); err == nil {
		t.Error("garbage must be an error")
	}
	if svcs, total, err := parseKubectlServices([]byte(`{"items":[]}`)); err != nil || total != 0 || svcs == nil || len(svcs) != 0 {
		t.Errorf("empty list: %v %d %v", svcs, total, err)
	}
}

func TestCollectK8sServicesTiers(t *testing.T) {
	// Not a node: absent, and never asks a kubeconfig that may point at a
	// remote cluster.
	inv := &protocol.InventoryInfo{}
	collectK8sServices(inv, k8sEnv{kubectl: "kubectl", kubeconfig: "k",
		runner: func(string, ...string) (string, string, error) {
			t.Error("kubectl ran on a non-node")
			return "", "", nil
		}})
	if s := inv.Sources[0]; s.Area != k8sServicesArea || s.Status != "absent" {
		t.Errorf("non-node: %+v", inv.Sources)
	}

	// A node with no kubectl: an honest blind spot.
	inv = &protocol.InventoryInfo{}
	collectK8sServices(inv, k8sEnv{kubelet: true, crictl: "/usr/bin/crictl"})
	if s := inv.Sources[0]; s.Status != "detected" || !strings.Contains(s.Note, "NodePorts") {
		t.Errorf("no kubectl: %+v", inv.Sources)
	}

	// A node with a kubelet and a user kubeconfig: the user kubeconfig fails,
	// admin.conf via sudo -n answers.
	var calls []string
	inv = &protocol.InventoryInfo{}
	collectK8sServices(inv, k8sEnv{kubelet: true, kubectl: "/usr/bin/kubectl", kubeconfig: "/home/u/.kube/config", adminConf: true, sudoOK: true,
		runner: func(name string, args ...string) (string, string, error) {
			c := name + " " + strings.Join(args, " ")
			calls = append(calls, c)
			if strings.HasPrefix(c, "sudo -n /usr/bin/kubectl --kubeconfig /etc/kubernetes/admin.conf get svc -A -o json") {
				return kubectlSvcJSON, "", nil
			}
			return "", "Unable to connect to the server", errors.New("exit status 1")
		}})
	if len(calls) != 2 {
		t.Errorf("calls = %q", calls)
	}
	if s := inv.Sources[0]; s.Status != "ok" || s.Source != "sudo-kubectl-admin" || !strings.Contains(s.Note, "3 of 5") || len(inv.K8sServices) != 3 {
		t.Errorf("admin tier: %+v %+v", inv.Sources, inv.K8sServices)
	}

	// Every tier denied: a blind spot that says so.
	inv = &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	collectK8sServices(inv, k8sEnv{kubelet: true, kubectl: "kubectl", kubeconfig: "k",
		runner: fakeRunner(map[string]resp{"kubectl": {err: errors.New(`services is forbidden: User "x" cannot list resource "services": access denied`)}})})
	protocol.BuildVisibility(inv)
	if s := inv.Sources[1]; s.Status != "denied" || inv.Visibility.Complete {
		t.Errorf("denied: %+v %+v", inv.Sources, inv.Visibility)
	}
}
