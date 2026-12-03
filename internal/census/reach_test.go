package census

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// A header that is read writes each list of the reach short; the flat
// view, which a later --diff reads back, writes it whole.
func TestShortReach(t *testing.T) {
	for in, want := range map[string]string{
		"nest+agent":                          "nest+agent",
		"nest+agent+match=web-*,db-0?+kernel": "nest+agent+match=web-*,db-0?+kernel",
		"host+health+pkg=openssl,curl+nosudo": "host+health+pkg=openssl,curl+nosudo",
	} {
		if got := ShortReach(in); got != want {
			t.Errorf("ShortReach(%q) = %q, want it unchanged", in, got)
		}
	}
	var names []string
	for i := 1; i <= 2500; i++ {
		names = append(names, fmt.Sprintf("guest-%04d", i))
	}
	long := "nest+agent+match=" + strings.Join(names, ",") + "+kernel+pkg=openssl"
	got := ShortReach(long)
	if len(got) > len("nest+agent+match=")+reachListMax+len("…(+2500)")+len("+kernel+pkg=openssl") {
		t.Errorf("ShortReach of 2500 names is %d bytes", len(got))
	}
	if !strings.HasPrefix(got, "nest+agent+match="+names[0]+","+names[1]+",") || !strings.HasSuffix(got, ",…(+2490)+kernel+pkg=openssl") {
		t.Errorf("ShortReach = %q", got)
	}
	if got := ShortReach("nest+match=" + strings.Repeat("x", 200)); got != "nest+match=…(+1)" {
		t.Errorf("one name longer than the bound: %q", got)
	}

	// Whatever the reach is made of, the header's form of it is bounded: a
	// name that holds the divider of the parts, or many lists.
	plus := "nest+pkg=" + strings.Repeat("lib+,", 2500) + "x"
	many := "nest" + strings.Repeat("+unit="+strings.Repeat("u", 100), 50)
	for _, in := range []string{plus, many} {
		if got := ShortReach(in); len(got) > reachMax+len("…") || !strings.HasSuffix(got, "…") {
			t.Errorf("ShortReach of %d bytes is %d bytes: %.80s", len(in), len(got), got)
		}
	}

	doc := synthDoc(2, false)
	doc.Reach = long
	doc.Fleet.Reach = long
	var flat, facts, asks bytes.Buffer
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	WriteFactView(&facts, FactViewOf(doc, ""), FactOpts{})
	res, err := RunAsks([]*AskQuery{mustAsk(t, "port tcp/22")}, doc, "", "")
	if err != nil {
		t.Fatal(err)
	}
	WriteAsks(&asks, res, FactOpts{})
	firstLine := func(s string) string { l, _, _ := strings.Cut(s, "\n"); return l + " " }
	if !strings.Contains(firstLine(flat.String()), "reach="+long+" ") {
		t.Error("the flat header does not carry the reach whole")
	}
	for name, text := range map[string]string{"by-fact": facts.String(), "ask": asks.String()} {
		if l := firstLine(text); !strings.Contains(l, "reach="+got+" ") {
			t.Errorf("the %s header does not write the reach short: %.300s", name, l)
		}
	}
}
