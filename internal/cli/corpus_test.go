package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
)

// writeTestCorpus creates a corpus.jsonl with test entries and returns the base dir.
func writeTestCorpus(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	now := time.Now().UTC()
	entries := []daemon.CorpusEntry{
		{SID: "aaa", Host: "server01", User: "deploy", Seq: 1, Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), CWD: "/home", Cmd: "echo hello", RC: 0, StdoutLines: 1, ElapsedS: 0.05},
		{SID: "aaa", Host: "server01", User: "deploy", Seq: 2, Timestamp: now.Add(-1 * time.Hour).Format(time.RFC3339Nano), CWD: "/home", Cmd: "make build", RC: 2, StdoutLines: 0, StderrLines: 5, ElapsedS: 3.2},
		{SID: "bbb", Host: "server02", User: "deploy", Seq: 1, Timestamp: now.Add(-30 * time.Minute).Format(time.RFC3339Nano), CWD: "/opt", Cmd: "nvidia-smi", RC: 0, StdoutLines: 20, ElapsedS: 0.1},
		{SID: "bbb", Host: "server02", User: "deploy", Seq: 2, Timestamp: now.Add(-5 * time.Minute).Format(time.RFC3339Nano), CWD: "/opt", Cmd: "python train.py", RC: 1, StdoutLines: 100, StderrLines: 3, ElapsedS: 45.0},
	}

	var buf bytes.Buffer
	for _, e := range entries {
		data, _ := json.Marshal(e)
		buf.Write(data)
		buf.WriteByte('\n')
	}

	os.WriteFile(filepath.Join(dir, "corpus.jsonl"), buf.Bytes(), 0644)
	return dir
}

func TestCorpusNoFilter(t *testing.T) {
	dir := writeTestCorpus(t)
	entries := runCorpusFilter(t, dir, "", "", "", false)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(entries))
	}
}

func TestCorpusFilterByHost(t *testing.T) {
	dir := writeTestCorpus(t)
	entries := runCorpusFilter(t, dir, "", "server02", "", false)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries for server02, got %d", len(entries))
	}
	for _, e := range entries {
		if e.Host != "server02" {
			t.Errorf("expected host server02, got %q", e.Host)
		}
	}
}

func TestCorpusFilterBySID(t *testing.T) {
	dir := writeTestCorpus(t)
	entries := runCorpusFilter(t, dir, "", "", "aaa", false)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries for SID aaa, got %d", len(entries))
	}
	for _, e := range entries {
		if e.SID != "aaa" {
			t.Errorf("expected sid aaa, got %q", e.SID)
		}
	}
}

func TestCorpusFilterFailed(t *testing.T) {
	dir := writeTestCorpus(t)
	entries := runCorpusFilter(t, dir, "", "", "", true)
	if len(entries) != 2 {
		t.Fatalf("expected 2 failed entries, got %d", len(entries))
	}
	for _, e := range entries {
		if e.RC == 0 {
			t.Errorf("expected rc != 0, got 0 for cmd %q", e.Cmd)
		}
	}
}

func TestCorpusFilterSince(t *testing.T) {
	dir := writeTestCorpus(t)
	// Only entries from last 45 minutes (should get the server02 entries)
	entries := runCorpusFilter(t, dir, "45m", "", "", false)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries within 45m, got %d", len(entries))
	}
}

func TestCorpusFilterCombined(t *testing.T) {
	dir := writeTestCorpus(t)
	// Failed on server02
	entries := runCorpusFilter(t, dir, "", "server02", "", true)
	if len(entries) != 1 {
		t.Fatalf("expected 1 failed entry on server02, got %d", len(entries))
	}
	if entries[0].Cmd != "python train.py" {
		t.Errorf("expected 'python train.py', got %q", entries[0].Cmd)
	}
}

func TestCorpusEmptyFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "corpus.jsonl"), []byte{}, 0644)
	entries := runCorpusFilter(t, dir, "", "", "", false)
	if len(entries) != 0 {
		t.Fatalf("expected 0 entries for empty corpus, got %d", len(entries))
	}
}

// runCorpusFilter runs the corpus reader over the log in dir with the given
// filters and returns the entries it prints.
func runCorpusFilter(t *testing.T, dir, since, host, sid string, failed bool) []daemon.CorpusEntry {
	t.Helper()
	f, err := openCorpus(filepath.Join(dir, "corpus.jsonl"))
	if err != nil {
		t.Fatalf("open corpus: %v", err)
	}
	defer f.Close()
	filter := corpusFilter{host: host, sid: sid, failed: failed}
	if since != "" {
		dur, err := time.ParseDuration(since)
		if err != nil {
			t.Fatalf("parse duration: %v", err)
		}
		filter.cutoff = time.Now().UTC().Add(-dur)
	}
	var out bytes.Buffer
	if _, err := scanCorpus(f, &out, filter); err != nil {
		t.Fatalf("scan: %v", err)
	}
	var results []daemon.CorpusEntry
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var entry daemon.CorpusEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("printed a line that is not an entry: %q", line)
		}
		results = append(results, entry)
	}
	return results
}

// The bound is exact: an entry of corpusMaxLine bytes is read, one byte more
// is skipped, and a last entry with no newline is read. A FIFO in place of
// the log is refused, not read.
func TestCorpusLineBound(t *testing.T) {
	entry := func(n int) []byte {
		b, _ := json.Marshal(daemon.CorpusEntry{SID: "aaaa1111", Cmd: ""})
		pad := n - len(b)
		b, _ = json.Marshal(daemon.CorpusEntry{SID: "aaaa1111", Cmd: strings.Repeat("y", pad)})
		return b
	}
	var log bytes.Buffer
	log.Write(entry(corpusMaxLine))
	log.WriteByte('\n')
	log.Write(entry(corpusMaxLine + 1))
	log.WriteByte('\n')
	log.Write(entry(400))
	var out bytes.Buffer
	sk, err := scanCorpus(&log, &out, corpusFilter{})
	if err != nil || sk.oversized != 1 || sk.malformed != 0 || strings.Count(out.String(), "\n") != 2 {
		t.Errorf("skipped %+v, %v, printed %d lines", sk, err, strings.Count(out.String(), "\n"))
	}
	fifo := filepath.Join(t.TempDir(), "corpus.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	if f, err := openCorpus(fifo); err == nil {
		f.Close()
		t.Error("a FIFO was opened as the log")
	}
}

// One entry over the line bound (a long --script command line) and one that
// is not JSON do not end the query: the entries around them are printed,
// and stderr says how many were skipped and why.
func TestCorpusSkipsAnOversizedOrMalformedEntry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".hauntty")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(seq int, cmd string) []byte {
		b, _ := json.Marshal(daemon.CorpusEntry{SID: "aaaa1111", Host: "node01", Seq: seq, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Cmd: cmd, RC: 1})
		return append(b, '\n')
	}
	var buf bytes.Buffer
	buf.Write(line(1, "before"))
	buf.Write(line(2, strings.Repeat("x", 2<<20)))
	buf.WriteString("{not json\n")
	buf.Write(line(4, "after"))
	if err := os.WriteFile(filepath.Join(dir, "corpus.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runCLI(t, "corpus", "--failed")
	if err != nil {
		t.Fatalf("corpus: %v\n%s", err, stderr)
	}
	var cmds []string
	for _, l := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var e daemon.CorpusEntry
		if json.Unmarshal([]byte(l), &e) == nil {
			cmds = append(cmds, e.Cmd)
		}
	}
	if strings.Join(cmds, ",") != "before,after" {
		t.Errorf("printed %v, want before and after", cmds)
	}
	if !strings.Contains(stderr, "skipped 2 entries") || !strings.Contains(stderr, "1 over 1 MiB") || !strings.Contains(stderr, "1 not a JSON entry") {
		t.Errorf("stderr does not count the skipped entries: %q", stderr)
	}
}
