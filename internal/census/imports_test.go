package census

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/sch0tten/hauntty"

// The package reads nothing and reaches nothing: a census and options in,
// text and data out. Two checks hold that, each at the level where it
// means something.
//
// Directly, in this package's own files: no import of a way to the machine
// or the network (os, os/exec, syscall, x/sys/unix, net/http) or of the
// command line (cobra), and no call that dials or listens. These are
// direct-only because the standard library itself imports os and syscall
// (fmt does), and package protocol, which this package shares with the
// daemon, imports net and x/sys/unix for the socket it dials; a transitive
// ban on them would be a ban on fmt.
//
// Transitively, over every package this one links (TestCensusLinksNothing
// below): no package of this module but protocol, so not the collectors
// (daemon, which owns the PTYs, the libvirt connection and NVML), the
// client (cli), the ssh layer (sshx) or osguard; and nothing that starts a
// process or speaks HTTP (os/exec, net/http) anywhere in the closure.
func TestCensusReadsNothing(t *testing.T) {
	banned := map[string]bool{
		"os": true, "os/exec": true, "syscall": true, "golang.org/x/sys/unix": true,
		"net/http": true, "github.com/spf13/cobra": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); banned[path] {
				t.Errorf("%s imports %s", name, path)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "net" && (strings.HasPrefix(sel.Sel.Name, "Dial") || strings.HasPrefix(sel.Sel.Name, "Listen")) {
				t.Errorf("%s calls net.%s", name, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestCensusLinksNothing walks the import graph of this package's non-test
// files for this platform: the module's packages by their directories, the
// standard library's (and the copies of golang.org/x it vendors) under
// GOROOT. A package outside all three (x/sys) is a leaf: no package outside
// the module imports one of the module's, and the direct check above
// already names the one this package may reach that way.
func TestCensusLinksNothing(t *testing.T) {
	allowedModule := map[string]bool{module + "/internal/census": true, module + "/internal/protocol": true}
	bannedAnywhere := map[string]bool{"os/exec": true, "net/http": true}
	goroot := filepath.Join(build.Default.GOROOT, "src")
	deps := map[string][]string{} // package → the packages that import it
	seen := map[string]bool{}
	var walk func(path, dir string, std bool)
	walk = func(path, dir string, std bool) {
		if seen[path] {
			return
		}
		seen[path] = true
		p, err := build.Default.ImportDir(dir, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, imp := range p.Imports {
			deps[imp] = append(deps[imp], path)
			dotted := strings.Contains(strings.Split(imp, "/")[0], ".")
			switch {
			case imp == "C" || imp == "unsafe":
			case strings.HasPrefix(imp, module+"/"):
				walk(imp, filepath.Join("..", "..", strings.TrimPrefix(imp, module+"/")), false)
			case !dotted:
				walk(imp, filepath.Join(goroot, imp), true)
			case std:
				walk(imp, filepath.Join(goroot, "vendor", imp), true)
			default:
				seen[imp] = true // outside the module and the standard library
			}
		}
	}
	walk(module+"/internal/census", ".", false)
	var all []string
	for p := range seen {
		all = append(all, p)
	}
	sort.Strings(all)
	for _, p := range all {
		if strings.HasPrefix(p, module+"/") && !allowedModule[p] || bannedAnywhere[p] {
			t.Errorf("census links %s (imported by %v)", p, deps[p])
		}
	}
	if !seen[module+"/internal/protocol"] || !seen["fmt"] || !seen["golang.org/x/sys/unix"] {
		t.Fatalf("the walk missed what census is known to link: %v", all)
	}
}
