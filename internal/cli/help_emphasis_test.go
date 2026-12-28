package cli

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Help text states what a flag or a verb does at one level of emphasis: a
// word in capitals to make it louder reads as shouting, and an agent that
// reads the help gives it a weight no other sentence has. Capitals are kept
// for what is written in capitals anyway: acronyms, environment variables
// and the placeholders of a usage line.
func TestHelpTextHasNoEmphasisCapitals(t *testing.T) {
	word := regexp.MustCompile(`\b[A-Z][A-Z]{2,}\b`)
	// Written in capitals wherever they appear.
	allowed := map[string]bool{}
	for _, w := range strings.Fields(`API CPU CSV DNS EOF GPU GPUS JSON NVML PID PSI PTY RSS SHA SID SIDS SSH TCP TTY UDP UID URL UTC UUID VM VMS NIC PCI MIG ECC TSV YAML CLI RAM DMA OOM IPV4 IPV6 HTTP HTTPS SUDO TLS DSN PEM RHEL LXC LXD CRI PVC MAC ARP POSIX ERROR WARN INFO CRIT ALERT EMERG NOTICE DEBUG XID FIFO GID ACL LLM CUDA NVIDIA ADR BMC BIOS GET DER CPLD FRU NVME PCIE OEM`) {
		allowed[w] = true
	}
	var found []string
	check := func(where, text string) {
		for _, m := range word.FindAllStringIndex(text, -1) {
			w := text[m[0]:m[1]]
			if allowed[w] || strings.HasPrefix(w, "HAUNTTY") {
				continue
			}
			// $NAME, NAME=…, <NAME> and 'A|B' are variables, placeholders and
			// literal text, not emphasis.
			if m[0] > 0 && strings.ContainsAny(text[m[0]-1:m[0]], "$<_'|") {
				continue
			}
			if m[1] < len(text) && strings.ContainsAny(text[m[1]:m[1]+1], "=_>|'") {
				continue
			}
			found = append(found, where+": "+w)
		}
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		path := c.CommandPath()
		check(path+" (short)", c.Short)
		check(path+" (long)", c.Long)
		c.LocalFlags().VisitAll(func(f *pflag.Flag) { check(path+" --"+f.Name, f.Usage) })
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	sort.Strings(found)
	for _, f := range found {
		t.Errorf("help text written in emphasis capitals: %s", f)
	}
}
