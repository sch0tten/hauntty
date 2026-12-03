package cli

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a daemon reports is printed in the form protocol.TermEscape gives it:
// a session's name, its working directory, its host and account, a command
// line, a version, a GPU's name, a guest's name, an error. Escape sequences
// and line breaks a hostile daemon puts there arrive on the operator's
// terminal as visible \xHH text, and one row of output stays one row.
//
// The output of a command (exec, read, peek, attach, logs, wait --match) is
// not escaped: it is what the operator asked to see, colors included.
// --json output needs nothing more: JSON escapes every control character.

// shown is a daemon's text as it is printed.
func shown(s string) string { return protocol.TermEscape(s) }

// shownCommand is a command line as it is printed: escaped like shown, but
// a backslash is left as one, since a command line is full of them and is
// only read, never parsed back.
func shownCommand(s string) string { return strings.ReplaceAll(protocol.TermEscape(s), `\\`, `\`) }

// shownCopy returns a copy of a decoded report with every string in it, at
// any depth, as shown returns it: for renderers that print many fields of
// one report (health, capabilities, a guest list), so that no field is
// missed. The original is left as it is for anything that acts on it.
func shownCopy[T any](v *T) *T {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	out := new(T)
	if err := json.Unmarshal(b, out); err != nil {
		return v
	}
	escapeStrings(reflect.ValueOf(out).Elem())
	return out
}

// escapeStrings replaces every settable string reachable from v.
func escapeStrings(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		if v.CanSet() {
			v.SetString(shown(v.String()))
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			escapeStrings(v.Elem())
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				escapeStrings(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			escapeStrings(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		fresh := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			k := reflect.New(v.Type().Key()).Elem()
			k.Set(iter.Key())
			escapeStrings(k)
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(iter.Value())
			escapeStrings(e)
			fresh.SetMapIndex(k, e)
		}
		v.Set(fresh)
	}
}

// ErrorText is how an error is printed on stderr: ErrorLine (one line with
// its remedy for an agent, the error's own text otherwise) with every
// control character but newline and tab escaped, because an error can carry
// a daemon's own message.
func ErrorText(err error) string { return protocol.TermEscapeLines(ErrorLine(err)) }
