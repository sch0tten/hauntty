package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/osguard"
)

// Every census the CLIENT takes is saved locally, so it can be grepped
// instead of re-taken, re-rendered offline (--from) and compared later
// (--diff) — the baseline plain SSH never has:
//
//	~/.hauntty/census/<label>/<UTC-ts>.json   the census (inventory --json shape, or the --each object)
//	~/.hauntty/census/<label>/<UTC-ts>.flat   its flat view (inventory --flat)
//
// label = the -s ref, or the --each refs sorted and joined by "+",
// sanitised to [a-z0-9._+-]. Directories 0700, files 0600; the newest
// censusKeep per label are kept. --self (which runs on the remote side) and
// --from never save; --no-save opts out.

const censusKeep = 50

// censusTSLayout names a saved census; it sorts lexically by time.
const censusTSLayout = "20060102T150405.000Z"

// reachWithAsk appends what else shaped a census to its reach: the
// --vm-match filter and the asked-for facets. Two censuses are comparable
// (--diff) only when these agree too — a census scoped to qa-* against an
// unscoped one would report every other guest as removed. A census with no
// filter and no facets keeps the reach it always had, so a baseline saved
// without either still matches.
func reachWithAsk(reach string, a censusAsk) string {
	if a.Scope.filtered() {
		reach += "+match=" + a.Scope.globList()
	}
	if a.Health {
		reach += "+health"
	}
	if a.Kernel {
		reach += "+kernel"
	}
	if len(a.Pkgs) > 0 {
		reach += "+pkg=" + strings.Join(a.Pkgs, ",")
	}
	if len(a.Units) > 0 {
		reach += "+unit=" + strings.Join(a.Units, ",")
	}
	if len(a.Collect) > 0 {
		// A census narrowed to some parts says which: a later question about
		// another part is a new collection, never a "none".
		reach += "+collect=" + strings.Join(a.Collect, ",")
	}
	return reach
}

// censusLabel names the saved-census directory for a set of refs.
func censusLabel(refs []string) string {
	s := append([]string{}, refs...)
	sort.Strings(s)
	var b strings.Builder
	for _, c := range strings.ToLower(strings.Join(s, "+")) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '+' || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	l := strings.TrimLeft(b.String(), ".") // never a hidden or parent directory
	if len(l) > 120 {
		l = l[:120]
	}
	if l == "" {
		l = "census"
	}
	return l
}

// censusRoot is ~/.hauntty/census.
func censusRoot() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "census"), nil
}

func censusDir(label string) (string, error) {
	root, err := censusRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, label), nil
}

// isCensusName says whether a file base name (without extension) is a
// saved-census timestamp — pruning touches nothing else.
func isCensusName(base string) bool {
	_, err := time.Parse(censusTSLayout, base)
	return err == nil && len(base) == len(censusTSLayout)
}

// saveCensus writes <ts>.json and <ts>.flat under the label's directory and
// prunes the oldest beyond censusKeep. It returns the .flat path.
func saveCensus(label string, doc census.Doc, now time.Time) (string, error) {
	if doc.Fleet != nil {
		doc.Fleet.Reach = doc.Reach
	}
	dir, err := censusDir(label)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		_ = os.Chmod(d, 0o700) // MkdirAll leaves an existing directory's mode alone; the files in it are 0600 either way
	}
	base := filepath.Join(dir, now.UTC().Format(censusTSLayout))
	js, err := marshalNoEscape(doc.Value())
	if err != nil {
		return "", err
	}
	flatPath := base + ".flat"
	var flat bytes.Buffer
	census.WriteFlat(&flat, headed(doc).FlatHdr(flatPath), doc.Entries())
	if err := writePrivate(base+".json", append(js, '\n')); err != nil {
		return "", err
	}
	if err := writePrivate(flatPath, flat.Bytes()); err != nil {
		return "", err
	}
	pruneCensus(dir, censusKeep)
	return flatPath, nil
}

// writePrivate writes a 0600 file atomically (temp + rename).
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".census-*")
	if err != nil {
		return err
	}
	defer osguard.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return osguard.Rename(tmp.Name(), path)
}

// savedCensuses lists a label directory's census base paths (no extension),
// oldest first.
func savedCensuses(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range ents {
		name := e.Name()
		ext := filepath.Ext(name)
		if ext != ".json" && ext != ".flat" {
			continue
		}
		b := strings.TrimSuffix(name, ext)
		if !isCensusName(b) || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, filepath.Join(dir, b))
	}
	sort.Strings(out)
	return out
}

// pruneCensus removes all but the newest keep censuses of one label.
func pruneCensus(dir string, keep int) {
	all := savedCensuses(dir)
	for i := 0; i < len(all)-keep; i++ {
		if fileExists(all[i] + ".baseline") {
			continue // a baseline of `hauntty changed`: kept whatever its age
		}
		osguard.Remove(all[i] + ".json")
		osguard.Remove(all[i] + ".flat")
		osguard.Remove(all[i] + ".handles") // its named answers go with it
	}
}

// latestCensus is the newest saved census of a label that looked as deep as
// reach (its .json when present, else its .flat), or "". other names the
// newest saved census of the label at ANY reach when none matched, so the
// caller can say it exists and how to compare with it anyway.
func latestCensus(label, reach string) (path, other string) {
	dir, err := censusDir(label)
	if err != nil {
		return "", ""
	}
	all := savedCensuses(dir)
	for i := len(all) - 1; i >= 0; i-- {
		b := all[i]
		p := b + ".flat"
		if _, err := os.Stat(b + ".json"); err == nil {
			p = b + ".json"
		}
		if r := flatHeaderField(b+".flat", "reach"); r != "" && reach != "" && r != reach {
			if other == "" {
				other = p
			}
			continue
		}
		return p, ""
	}
	return "", other
}

// loadCensusDoc reads a saved census JSON: an --each object (has
// "machines") or one host's census (inventory --json). A .flat path is read
// through its sibling .json.
func loadCensusDoc(path string) (census.Doc, error) {
	if strings.HasSuffix(path, ".flat") {
		path = strings.TrimSuffix(path, ".flat") + ".json"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return census.Doc{}, err
	}
	doc, err := census.DecodeDoc(data)
	if err != nil {
		return census.Doc{}, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Single != nil {
		doc.Reach = flatHeaderField(strings.TrimSuffix(path, ".json")+".flat", "reach")
	}
	return doc, nil
}

// loadBaseline reads a --diff baseline: a census JSON (rendered with THIS
// build's flat renderer, so a format change never reads as a change in the
// estate), or a .flat file with no JSON beside it.
func loadBaseline(path string) ([]census.FlatEntry, string, error) {
	jsonPath := path
	if strings.HasSuffix(path, ".flat") {
		jsonPath = strings.TrimSuffix(path, ".flat") + ".json"
	}
	if _, err := os.Stat(jsonPath); err == nil {
		doc, err := loadCensusDoc(jsonPath)
		if err != nil {
			return nil, "", err
		}
		return doc.Entries(), doc.Taken(), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	es, err := census.ParseFlat(f)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	return es, flatHeaderField(path, "taken"), nil
}

// flatHeaderField reads key= from a .flat file's header line ("" if absent).
func flatHeaderField(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	first, _ := bufio.NewReader(f).ReadString('\n')
	if !strings.HasPrefix(first, "# hauntty census flat ") {
		return ""
	}
	for _, tok := range strings.Fields(first) {
		if v, ok := strings.CutPrefix(tok, key+"="); ok {
			return v
		}
	}
	return ""
}
