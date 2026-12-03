package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/spf13/cobra"
)

// corpusMaxLine bounds one entry of the corpus log. An entry is one ended
// command; a longer one (a long --script command line) is skipped and
// counted, and the entries after it are still read.
const corpusMaxLine = 1 << 20

// corpusOptions are the flags of `hauntty corpus`.
type corpusOptions struct {
	since  string
	host   string
	failed bool
	sid    string
}

// corpusFilter is what an entry must match to be printed.
type corpusFilter struct {
	cutoff    time.Time // zero: any time
	host, sid string    // "": any
	failed    bool
}

func (f corpusFilter) keep(e daemon.CorpusEntry) bool {
	switch {
	case f.host != "" && e.Host != f.host,
		f.sid != "" && e.SID != f.sid,
		f.failed && e.RC == 0:
		return false
	}
	if !f.cutoff.IsZero() {
		ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
		if err != nil || ts.Before(f.cutoff) {
			return false
		}
	}
	return true
}

// corpusSkipped counts the lines of the log that are not entries.
type corpusSkipped struct {
	oversized int // longer than corpusMaxLine
	malformed int // not a JSON entry
}

func (s corpusSkipped) total() int { return s.oversized + s.malformed }

// scanCorpus writes to w, one per line and as written, every entry of the
// log r that f keeps. Memory is bounded by corpusMaxLine whatever the log
// holds: a longer line is read through and counted, never held.
func scanCorpus(r io.Reader, w io.Writer, f corpusFilter) (corpusSkipped, error) {
	var sk corpusSkipped
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	over := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !over {
			if len(line)+len(chunk) > corpusMaxLine+1 { // +1: the newline
				over, line = true, line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue // the same line goes on
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return sk, err
		}
		switch text := bytes.TrimRight(line, "\r\n"); {
		case over:
			sk.oversized++
		case len(bytes.TrimSpace(text)) == 0:
		default:
			var e daemon.CorpusEntry
			if json.Unmarshal(text, &e) != nil {
				sk.malformed++
			} else if f.keep(e) {
				if _, werr := w.Write(append(text, '\n')); werr != nil {
					return sk, werr
				}
			}
		}
		line, over = line[:0], false
		if err != nil {
			return sk, nil // end of the log
		}
	}
}

// openCorpus opens the log for reading if it is a regular file. A FIFO or a
// device in its place is refused rather than read, so the query cannot
// block on it.
func openCorpus(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

// newCorpusCmd is `hauntty corpus`, its flags bound to o.
func newCorpusCmd(o *corpusOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "corpus",
		Short: "Query the command log of the machine it runs on",
		Long: `Print the entries of ~/.hauntty/corpus.jsonl on the machine this command
runs on, one JSON object per line as the daemon wrote it, filtered by the
flags.

The log is written by the daemon on each remote host: one line per command
that ended there. It is not collected anywhere, so on the operator's machine
there is none unless a daemon ran there. To query a host's log, run this
verb on that host through a session:

  hauntty exec -s <ref> --raw '/tmp/hauntty corpus --failed --since 24h'

An entry longer than 1 MiB, or a line that is not a JSON entry, is skipped;
the count of skipped lines is printed on stderr and the rest is still read.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			baseDir := daemon.DefaultBaseDir()
			if baseDir == "" {
				return fmt.Errorf("corpus: this account has no home directory ($HOME is not set), so it has no ~/.hauntty")
			}
			corpusPath := filepath.Join(baseDir, "corpus.jsonl")

			filter := corpusFilter{host: o.host, sid: o.sid, failed: o.failed}
			if o.since != "" {
				dur, err := time.ParseDuration(o.since)
				if err != nil {
					return fmt.Errorf("invalid --since duration: %w (use e.g. 1h, 30m, 24h)", err)
				}
				filter.cutoff = time.Now().UTC().Add(-dur)
			}

			f, err := openCorpus(corpusPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					// The log is written by DAEMONS, on the hosts they run on;
					// a client machine has one only if a daemon ever ran here.
					fmt.Printf("no corpus log at %s: the log lives on each remote host (~/.hauntty/corpus.jsonl, written by its daemon).\n", corpusPath)
					fmt.Println("  to see what a session ran: hauntty read -s <ref> --seq N  (or --last), hauntty list --last-cmd")
					fmt.Println("  to query a host's log:     hauntty exec -s <ref> --raw '/tmp/hauntty corpus --failed --since 24h'")
					return nil
				}
				return fmt.Errorf("corpus: %w", err)
			}
			defer f.Close()

			out := bufio.NewWriter(os.Stdout)
			skipped, err := scanCorpus(f, out, filter)
			if ferr := out.Flush(); err == nil {
				err = ferr
			}
			if skipped.total() > 0 {
				fmt.Fprintf(os.Stderr, "corpus: skipped %d entries of %s: %d over 1 MiB, %d not a JSON entry\n",
					skipped.total(), corpusPath, skipped.oversized, skipped.malformed)
			}
			if err != nil {
				return fmt.Errorf("corpus: read %s: %w", corpusPath, err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&o.since, "since", "", "Show entries from the last duration (e.g. 1h, 30m, 24h)")
	cmd.Flags().StringVar(&o.host, "host", "", "Only entries whose host is this name (the host the daemon that wrote the entry ran on)")
	cmd.Flags().StringVar(&o.sid, "sid", "", "Filter by session ID")
	cmd.Flags().BoolVar(&o.failed, "failed", false, "Show only failed commands (rc != 0)")
	return cmd
}

var corpusCmd = newCorpusCmd(&corpusOptions{})
