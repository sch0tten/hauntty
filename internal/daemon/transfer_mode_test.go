package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The push mode is a Unix mode on the wire and was cast to a Go FileMode,
// which shares only the permission bits with it. 04755 came back in the
// result as the file's mode while the file was 0755, and the number that is
// Go's setuid bit made a setuid file. A mode with anything above 0777 is
// refused, and nothing is written.
func TestPushRefusesAModeBeyondPermissionBits(t *testing.T) {
	dir := t.TempDir()
	sess := &Session{Dir: dir}
	sess.SetCWD(dir)
	for _, mode := range []uint32{0o4755, 0o2755, 0o1777, 0o10644, uint32(os.ModeSetuid) | 0o755, uint32(os.ModeSymlink) | 0o644, 1 << 31} {
		path := filepath.Join(dir, "target")
		info, err := handlePushFile(sess, &protocol.Request{Op: protocol.OpPush, Path: path, Data: []byte("x"), Mode: mode})
		if err == nil || !strings.Contains(err.Error(), "permission bits only") {
			t.Errorf("mode %#o: accepted (%+v, %v)", mode, info, err)
		}
		if _, serr := os.Lstat(path); serr == nil {
			t.Errorf("mode %#o: a file was written", mode)
			os.Remove(path)
		}
	}
	// Every permission mode still goes through, and the result reports what
	// the file has.
	for _, mode := range []uint32{0o777, 0o600, 0o440, 0o755} {
		path := filepath.Join(dir, "ok")
		info, err := handlePushFile(sess, &protocol.Request{Op: protocol.OpPush, Path: path, Data: []byte("x"), Mode: mode})
		if err != nil {
			t.Fatalf("mode %#o: %v", mode, err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if uint32(st.Mode()) != mode || info.Mode != mode {
			t.Errorf("mode %#o: the file has %v and the result says %#o", mode, st.Mode(), info.Mode)
		}
		os.Remove(path)
	}
}
