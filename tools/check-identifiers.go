//go:build ignore

// check-identifiers.go: every code identifier a reference document names in
// backticks exists in the code.
//
//	go run tools/check-identifiers.go [FILE.md ...]
//
// With no arguments it reads the documents listed in docFiles and docGlobs
// below. It is run by `make check-docs`.
//
// A document names a function, type, field or constant in an inline code
// span, and nothing else holds that name to the code: a rename leaves the
// document pointing at nothing. This tool parses every Go file of the module
// (tests included, build tags ignored) and collects
//
//   - every identifier that occurs in the code (comments are not code);
//   - Type.Member for each method, struct field and interface method;
//   - pkg.Name for each name declared at the top level of a package, and
//     every selector X.Name that occurs in the code (os.Exit, purego.Dlopen).
//
// It then reads each document's inline code spans (not fenced blocks) and
// checks those that are shaped like a Go identifier and could not be a plain
// word, a flag or a file name:
//
//   - a single name with an inner capital (compressMachines, ContractDoc),
//     or any name written as a call (Start());
//   - a qualified name A.B whose B starts with a capital or has an inner
//     capital, or whose A is a package or type of this module.
//
// A span that fails is printed as file:line: `name` and the exit status is 1.
// Names that a document may use and that are not this project's code are in
// notOurs, each with the reason.
package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
)

// docFiles and docGlobs are the documents checked when no argument is given.
var (
	docFiles = []string{
		"docs/components.md",
		"docs/architecture.md",
		"docs/security-model.md",
		"docs/agent-guide.md",
		"internal/cli/guide_contract.md",
	}
	docGlobs = []string{"docs/adr/*.md"}
)

// notOurs are names written in backticks in the checked documents that are
// not identifiers of this module's code, so the code cannot hold them.
var notOurs = map[string]string{
	"BatchMode":                   "an ssh_config option",
	"ServerAliveInterval":         "an ssh_config option",
	"ClientAliveInterval":         "an sshd_config option",
	"StrictModes":                 "an sshd_config option",
	"UnitFileState":               "a systemd unit property",
	"virDomainInterfaceAddresses": "a libvirt API call",
	"libSystem":                   "the macOS system library purego loads",
	"os.Root":                     "a Go standard library type, used through os.OpenRoot",
	"cpuN":                        "the cpu0, cpu1, … lines of /proc/stat",
}

// fileExt are the last parts of a dotted span that make it a file name, not
// a qualified identifier (main.go, census.go).
var fileExt = map[string]bool{"go": true, "md": true, "mod": true, "sum": true, "json": true, "jsonl": true,
	"sh": true, "py": true, "yml": true, "yaml": true, "txt": true, "log": true, "sock": true, "out": true}

var (
	codeSpan = regexp.MustCompile("(`+)([^`]+?)`+")
	fence    = regexp.MustCompile("^ {0,3}(```|~~~)")
	single   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	camel    = regexp.MustCompile(`[a-z0-9][A-Z]`)
	upper    = regexp.MustCompile(`^[A-Z]`)
)

// code is what the module's Go files declare and use.
type code struct {
	idents    map[string]bool            // every identifier that occurs
	members   map[string]bool            // Type.Member, pkg.Name, X.Sel
	pkgs      map[string]bool            // package names of the module
	types     map[string]bool            // type names of the module
	pkgDecls  map[string]map[string]bool // package name → top-level names
	fileCount int
}

func main() {
	c, err := collect(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "check-identifiers:", err)
		os.Exit(2)
	}
	docs := os.Args[1:]
	if len(docs) == 0 {
		docs = append(docs, docFiles...)
		for _, g := range docGlobs {
			m, _ := filepath.Glob(g)
			docs = append(docs, m...)
		}
	}
	bad, checked := 0, 0
	for _, d := range docs {
		n, k, err := checkDoc(c, d)
		if err != nil {
			fmt.Fprintln(os.Stderr, "check-identifiers:", err)
			os.Exit(2)
		}
		bad += n
		checked += k
	}
	fmt.Printf("check-identifiers: %d document(s), %d name(s) checked against %d Go file(s), %d missing\n", len(docs), checked, c.fileCount, bad)
	if bad > 0 {
		os.Exit(1)
	}
}

func collect(root string) (*code, error) {
	c := &code{idents: map[string]bool{}, members: map[string]bool{}, pkgs: map[string]bool{},
		types: map[string]bool{}, pkgDecls: map[string]map[string]bool{}}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		c.fileCount++
		c.add(f)
		return nil
	})
	return c, err
}

func recvType(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return recvType(t.X)
	case *ast.IndexExpr:
		return recvType(t.X)
	case *ast.IndexListExpr:
		return recvType(t.X)
	case *ast.Ident:
		return t.Name
	}
	return ""
}

func (c *code) add(f *ast.File) {
	pkg := f.Name.Name
	c.pkgs[pkg] = true
	if c.pkgDecls[pkg] == nil {
		c.pkgDecls[pkg] = map[string]bool{}
	}
	top := c.pkgDecls[pkg]
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 {
				if r := recvType(d.Recv.List[0].Type); r != "" {
					c.members[r+"."+d.Name.Name] = true
				}
			} else {
				top[d.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					top[sp.Name.Name] = true
					c.types[sp.Name.Name] = true
					var fields *ast.FieldList
					switch t := sp.Type.(type) {
					case *ast.StructType:
						fields = t.Fields
					case *ast.InterfaceType:
						fields = t.Methods
					}
					if fields != nil {
						for _, fl := range fields.List {
							for _, n := range fl.Names {
								c.members[sp.Name.Name+"."+n.Name] = true
							}
							// A field is also named by its JSON key
							// (InventoryInfo.os), as the output shows it.
							if fl.Tag != nil {
								tag := reflect.StructTag(strings.Trim(fl.Tag.Value, "`"))
								if k, _, _ := strings.Cut(tag.Get("json"), ","); k != "" && k != "-" {
									c.members[sp.Name.Name+"."+k] = true
								}
							}
							if len(fl.Names) == 0 { // embedded
								if r := recvType(fl.Type); r != "" {
									c.members[sp.Name.Name+"."+r] = true
								}
							}
						}
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						top[n.Name] = true
					}
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			c.idents[x.Name] = true
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				c.members[id.Name+"."+x.Sel.Name] = true
			}
		}
		return true
	})
}

// candidate returns the name a code span holds when it is to be checked.
func (c *code) candidate(span string) (string, bool) {
	s := strings.TrimSpace(span)
	call := strings.HasSuffix(s, "()")
	s = strings.TrimSuffix(s, "()")
	s = strings.TrimPrefix(s, "*")
	if single.MatchString(s) {
		if call || (camel.MatchString(s) && strings.ToUpper(s) != s && !strings.Contains(s, "_")) {
			return s, true
		}
		return "", false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 2 || !single.MatchString(parts[0]) || !single.MatchString(parts[1]) || len(parts[1]) < 2 {
		return "", false
	}
	a, b := parts[0], parts[1]
	if fileExt[b] {
		return "", false
	}
	if call || upper.MatchString(b) && strings.ToUpper(b) != b || camel.MatchString(b) || c.pkgs[a] || c.types[a] {
		return s, true
	}
	return "", false
}

func (c *code) exists(name string) bool {
	if _, ok := notOurs[name]; ok {
		return true
	}
	a, b, qualified := strings.Cut(name, ".")
	if !qualified {
		return c.idents[name]
	}
	if c.members[name] {
		return true
	}
	// pkg.Name declared in that package, used only inside it.
	return c.pkgDecls[a][b]
}

// checkDoc prints each missing name of one document and returns how many
// were missing and how many were checked.
func checkDoc(c *code, path string) (bad, checked int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	inFence := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for no := 1; sc.Scan(); no++ {
		line := sc.Text()
		if fence.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range codeSpan.FindAllStringSubmatch(line, -1) {
			name, ok := c.candidate(m[2])
			if !ok {
				continue
			}
			checked++
			if c.exists(name) {
				continue
			}
			bad++
			fmt.Printf("%s:%d: `%s` is not in the code\n", path, no, name)
		}
	}
	return bad, checked, sc.Err()
}
