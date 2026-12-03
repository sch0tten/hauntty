package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guides are compiled into the binary and say what this build does.
// What they cannot say is anything about the place the build is used in:
// where problems are reported, which hosts are off limits, which session
// names a team keeps. A site adds that in one file in the client state
// directory, and `hauntty guide` appends it to whichever guide it prints,
// under a heading that names the file, so no site has to build a binary of
// its own to give its agents a rule.
//
// The file is instructions to an agent, and an agent follows what the guide
// says. So it is accepted only as what the operator of this account wrote: a
// regular file (not a symlink), owned by the calling account, that neither
// group nor others can write, and small. Anything else is named on stderr
// with the reason and left out; the guide is printed without it.

// guideLocalName is the addendum's file name inside the client state
// directory (~/.hauntty).
const guideLocalName = "guide.local.md"

// guideLocalMax is the largest addendum that is accepted. A larger file is
// ignored, not cut: half of a rule is not the rule.
const guideLocalMax = 16 << 10

// guideLocalPath is where the addendum is looked for, or "" when this
// account has no state directory to look in.
func guideLocalPath() string {
	dir, err := stateDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, guideLocalName)
}

// withLocalGuide returns guide followed by the site's addendum. With no
// addendum file the result is guide itself, byte for byte. A file that is
// there and is not accepted is named on warn with the reason.
func withLocalGuide(guide string, warn io.Writer) string {
	path := guideLocalPath()
	if path == "" {
		return guide
	}
	text, err := readLocalGuide(path)
	if err != nil {
		fmt.Fprintf(warn, "hauntty guide: ignoring %s: %v\n", path, err)
		return guide
	}
	if strings.TrimSpace(text) == "" {
		return guide
	}
	var b strings.Builder
	b.WriteString(guide)
	if !strings.HasSuffix(guide, "\n") {
		b.WriteString("\n")
	}
	b.WriteString(localGuideHeading(path))
	b.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// localGuideHeading separates the addendum from the guide above it and says
// where the text below came from: a reader must be able to tell the rules of
// the build from the rules of the site.
func localGuideHeading(path string) string {
	return fmt.Sprintf("\n---\n\n# Site-local addendum (not part of hauntty)\n\n"+
		"From %s on this machine, appended by `hauntty guide`. Written by whoever runs this site, not shipped with the build; it changes nothing the binary does.\n\n", path)
}

// readLocalGuide returns the addendum at path, "" when there is no file, and
// an error that says why when there is one that is not accepted.
func readLocalGuide(path string) (string, error) {
	li, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if err := checkLocalGuide(li, protocol.EUID()); err != nil {
		return "", err
	}
	return openLocalGuide(path)
}

// openLocalGuide reads the addendum through a descriptor on which the rule
// is checked again, so that what was checked is what is read. The lstat
// before it gives the plain reasons; this is what holds if the name is
// replaced between the two: O_NOFOLLOW refuses a symlink, O_NONBLOCK keeps a
// FIFO from blocking the open, and fstat sees what was actually opened.
func openLocalGuide(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", errors.New("it is a symbolic link; the addendum must be a regular file")
		}
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if err := checkLocalGuide(fi, protocol.EUID()); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, guideLocalMax+1))
	if err != nil {
		return "", err
	}
	if len(data) > guideLocalMax { // it grew after the fstat
		return "", fmt.Errorf("it is larger than the limit of %d bytes", guideLocalMax)
	}
	return string(data), nil
}

// checkLocalGuide is the acceptance rule, on what lstat or fstat reported:
// a regular file, owned by uid me, not writable by group or others, of at
// most guideLocalMax bytes.
func checkLocalGuide(fi fs.FileInfo, me uint32) error {
	switch mode := fi.Mode(); {
	case mode&fs.ModeSymlink != 0:
		return errors.New("it is a symbolic link; the addendum must be a regular file")
	case mode.IsDir():
		return errors.New("it is a directory; the addendum must be a regular file")
	case !mode.IsRegular():
		return fmt.Errorf("it is not a regular file (%s)", mode.Type())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read")
	}
	if st.Uid != me {
		return fmt.Errorf("it is owned by uid %d, not by you (uid %d)", st.Uid, me)
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("it is writable by group or others (mode %04o); run: chmod go-w %s", perm, guideLocalName)
	}
	if fi.Size() > guideLocalMax {
		return fmt.Errorf("it is %d bytes; the limit is %d", fi.Size(), guideLocalMax)
	}
	return nil
}
