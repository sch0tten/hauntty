//go:build !linux

package daemon

import "github.com/sch0tten/hauntty/internal/protocol"

// gatherContainerFacts: per-container OS and packages are read through
// procfs (/proc/<pid>/root), which only Linux has. Elsewhere nothing is
// claimed about a container's contents.
func gatherContainerFacts(inv *protocol.InventoryInfo, pkgs []string, sudoOK bool) {}
