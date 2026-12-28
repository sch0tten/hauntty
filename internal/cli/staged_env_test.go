package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A staged run sets HAUNTTY_* variables for the binary it starts. Each one
// must be one the binary reads: a variable that nothing reads promises a
// behaviour (once, "skip every write") that no code has. The source of the
// module is searched for a read of each name.
func TestStagedRunSetsOnlyVariablesTheBinaryReads(t *testing.T) {
	t.Parallel()
	line := stagedCommand(&protocol.StagedInfo{Path: "/tmp/hauntty-staged-1000-v-x", SHA256: "deadbeef"}, "inventory --self --json")
	set := regexp.MustCompile(`\b(HAUNTTY_[A-Z0-9_]+)=`).FindAllStringSubmatch(line, -1)
	if len(set) == 0 {
		t.Fatalf("no HAUNTTY_ variable in %s: the test would prove nothing", line)
	}
	var source strings.Builder
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, err := os.ReadFile(p)
		source.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range set {
		name := m[1]
		read := regexp.MustCompile(`(Getenv|LookupEnv|envOn)\("` + name + `"\)`)
		if !read.MatchString(source.String()) {
			t.Errorf("a staged run sets %s, which nothing in the binary reads", name)
		}
	}
}
