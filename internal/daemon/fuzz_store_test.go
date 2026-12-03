package daemon

import (
	"reflect"
	"strings"
	"testing"
)

// FuzzParseStorageConf: storage.conf of another user's rootless container
// store is that user's file, read by the census. Only the [storage] table
// is read: what any other table says changes nothing, a key is one trimmed
// line and a value one line, and a value never keeps the quotes around it.
func FuzzParseStorageConf(f *testing.F) {
	for _, s := range []string{
		"[storage]\ndriver = \"vfs\"\ngraphroot = \"$HOME/.local/share/containers/storage\" # comment\n",
		"[storage.options]\ngraphroot = \"/elsewhere\"\n[storage]\nrunroot='/run/user/1000/containers'\n",
		"graphroot = \"/before/any/table\"\n[ storage ]\ngraphroot=/x\n",
		"[storage]\n= no key\nkey without value\n  # comment\n[storage]\ngraphroot = \"\"\n",
		"[storage\ngraphroot=/x\n",
		"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		kv := parseStorageConf(text)
		for k, v := range kv {
			if strings.Contains(k+v, "\n") || k != strings.TrimSpace(k) {
				t.Fatalf("entry %q = %q", k, v)
			}
			if v != strings.Trim(v, `"'`) {
				t.Fatalf("value %q kept its quotes", v)
			}
		}
		// Another table after the text, with a key of its own and the key
		// that matters: nothing changes.
		again := parseStorageConf(text + "\n[storage.options]\ngraphroot = \"/planted\"\nzz_injected = 1\n")
		if !reflect.DeepEqual(kv, again) {
			t.Fatalf("a table other than [storage] changed the result:\n%v\n%v", kv, again)
		}
		if !strings.Contains(text, "[") && len(kv) != 0 {
			t.Fatalf("text with no table header produced %v", kv)
		}
	})
}
