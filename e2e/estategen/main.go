//go:build e2e

// Command estategen writes one generated estate to a directory:
//
//	estate.json                 the definition and the answer key
//	nodes.tsv                   name, address, extra capabilities — for run.sh
//	nodes/<name>/provision.sh   what each node runs before sshd starts
//	client/ssh_config           the client's ssh configuration
//
// Usage: go run -tags e2e ./e2e/estategen -seed 1 -nodes 3 -out DIR
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sch0tten/hauntty/e2e/estate"
)

func main() {
	seed := flag.Uint64("seed", 1, "estate seed")
	nodes := flag.Int("nodes", 3, "number of nodes")
	subnet := flag.String("subnet-prefix", estate.DefaultSubnetPrefix, "first three octets of the estate's /24")
	out := flag.String("out", "", "output directory (required)")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "estategen: -out is required")
		os.Exit(2)
	}
	if err := run(*seed, *nodes, *subnet, *out); err != nil {
		fmt.Fprintln(os.Stderr, "estategen:", err)
		os.Exit(1)
	}
}

func run(seed uint64, nodes int, subnet, out string) error {
	e, err := estate.Generate(seed, nodes, subnet)
	if err != nil {
		return err
	}
	// The estate is copied into the test containers, where accounts other
	// than the one that generated it read it: directories are 0755 and
	// files at least 0644.
	write := func(rel string, mode os.FileMode, data []byte) error {
		p := filepath.Join(out, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, data, mode)
	}

	key, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	if err := write("estate.json", 0o644, append(key, '\n')); err != nil {
		return err
	}

	var tsv, cfg strings.Builder
	for _, n := range e.Nodes {
		fmt.Fprintf(&tsv, "%s\t%s\t%s\n", n.Name, n.Address, n.ContainerCaps())
		fmt.Fprintf(&cfg, "Host %s\n  HostName %s\n", n.Name, n.Address)
		if err := write(filepath.Join("nodes", n.Name, "provision.sh"), 0o755, []byte(n.ProvisionScript(seed))); err != nil {
			return err
		}
	}
	// Strict host key checking against the run's own known_hosts: the suite
	// never trusts a key on first use and never reads the caller's ~/.ssh.
	fmt.Fprintf(&cfg, "Host *\n  User %s\n  IdentityFile ~/.ssh/id_ed25519\n  IdentitiesOnly yes\n  StrictHostKeyChecking yes\n  BatchMode yes\n  ConnectTimeout 10\n", e.User)
	if err := write("nodes.tsv", 0o644, []byte(tsv.String())); err != nil {
		return err
	}
	return write(filepath.Join("client", "ssh_config"), 0o644, []byte(cfg.String()))
}
