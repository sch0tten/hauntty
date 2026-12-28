package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/redfish"
)

// tinyBMC is a TLS Redfish service of one system, enough for the verb's own
// paths: the reading itself is tested in package redfish.
func tinyBMC(t *testing.T) (addr, pin string, methods func() []string) {
	t.Helper()
	const r = redfish.Root
	tree := map[string]string{
		r:              `{"@odata.id":"/redfish/v1","@odata.type":"#ServiceRoot.v1_7_0.ServiceRoot","Vendor":"Example","RedfishVersion":"1.11.0","Systems":{"@odata.id":"/redfish/v1/Systems"}}`,
		r + "/Systems": `{"@odata.id":"/redfish/v1/Systems","@odata.type":"#ComputerSystemCollection.ComputerSystemCollection","Members":[{"@odata.id":"/redfish/v1/Systems/node01"}],"Members@odata.count":1}`,
		r + "/Systems/node01": `{"@odata.id":"/redfish/v1/Systems/node01","@odata.type":"#ComputerSystem.v1_15_0.ComputerSystem","Id":"node01","Name":"System",` +
			`"Manufacturer":"Example","Model":"EX-1U","SerialNumber":"SN-0001","UUID":"22BB33CC-0000-4000-8000-000000000002","BiosVersion":"1.2.3","PowerState":"On",` +
			`"Status":{"State":"Enabled","Health":"OK"},"Bios":{"@odata.id":"/redfish/v1/Systems/node01/Bios"}}`,
		r + "/Systems/node01/Bios": `{"@odata.id":"/redfish/v1/Systems/node01/Bios","@odata.type":"#Bios.v1_1_0.Bios","Attributes":{"A":1}}`,
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		mu.Lock()
		seen = append(seen, q.Method)
		mu.Unlock()
		if u, p, ok := q.BasicAuth(); q.URL.Path != r && (!ok || u != "ops" || p != "SECRET-pw-1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := tree[strings.TrimSuffix(q.URL.Path, "/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	return strings.TrimPrefix(srv.URL, "https://"), "sha256:" + hex.EncodeToString(sum[:]), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func bmcCredFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bmc.cred")
	if err := os.WriteFile(p, []byte("ops:SECRET-pw-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The verb end to end in this process: text, --json, -o and the staged
// protocol's --self --json, against a pinned TLS service. The password is
// in no output, and only GETs were sent.
func TestBMCLocalReadEndToEnd(t *testing.T) {
	addr, pin, methods := tinyBMC(t)
	cred := bmcCredFile(t)
	base := func() *bmcOptions {
		return &bmcOptions{stdinFile: cred, pins: []string{pin}, maxResources: 100}
	}

	var err error
	text := captureStdoutOf(t, func() { err = runBMC(base(), []string{addr}) })
	if err != nil {
		t.Fatalf("text: %v", err)
	}
	for _, want := range []string{"bmc " + addr, "tls=pinned", "system", "SN-0001", "uuid=22bb33cc-0000-4000-8000-000000000002", "firmware", "bios_settings"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}

	o := base()
	o.json = true
	out := captureStdoutOf(t, func() { err = runBMC(o, []string{addr, addr}) })
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	var f bmcFleet
	if e := json.Unmarshal([]byte(out), &f); e != nil || len(f.BMCs) != 2 || f.Summary.Complete != 2 {
		t.Fatalf("json fleet: %v %+v\n%s", e, f.Summary, out)
	}

	o = base()
	o.self, o.json = true, true
	out = captureStdoutOf(t, func() { err = runBMC(o, []string{addr}) })
	if r, ok := parseBMCReport(out); err != nil || !ok || !r.Complete {
		t.Fatalf("--self --json: %v %v\n%s", err, ok, out)
	}

	o = base()
	o.output = filepath.Join(t.TempDir(), "r.json")
	out = captureStdoutOf(t, func() { err = runBMC(o, []string{addr}) })
	if err != nil || !strings.Contains(out, "-> "+o.output) || !strings.Contains(out, "complete") {
		t.Fatalf("-o: %v\n%s", err, out)
	}
	saved, _ := os.ReadFile(o.output)

	for what, s := range map[string]string{"text": text, "json": out, "file": string(saved)} {
		if strings.Contains(s, "SECRET-pw-1") {
			t.Errorf("the password is in the %s output", what)
		}
	}
	for _, m := range methods() {
		if m != http.MethodGet {
			t.Errorf("a %s reached the BMC", m)
		}
	}
}

// What the verb says when the read fails: an unpinned certificate (with
// the fingerprint to check) and a wrong account; both exit 1, and
// --self --json still exits 0 with the report.
func TestBMCLocalFailures(t *testing.T) {
	addr, pin, _ := tinyBMC(t)
	cred := bmcCredFile(t)

	var err error
	out := captureStdoutOf(t, func() { err = runBMC(&bmcOptions{stdinFile: cred, maxResources: 100}, []string{addr}) })
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Errorf("unverified: err = %v", err)
	}
	if !strings.Contains(out, "bmc_tls_unverified") || !strings.Contains(out, pin) {
		t.Errorf("the refusal does not give the fingerprint %s:\n%s", pin, out)
	}

	bad := filepath.Join(t.TempDir(), "bad.cred")
	os.WriteFile(bad, []byte("ops:wrong-password\n"), 0o600)
	out = captureStdoutOf(t, func() {
		err = runBMC(&bmcOptions{stdinFile: bad, pins: []string{pin}, maxResources: 100}, []string{addr})
	})
	if !errors.As(err, &ee) || !strings.Contains(out, "bmc_auth_failed") || strings.Contains(out, "wrong-password") {
		t.Errorf("auth: err = %v\n%s", err, out)
	}

	o := &bmcOptions{stdinFile: bad, pins: []string{pin}, maxResources: 100, self: true, json: true}
	out = captureStdoutOf(t, func() { err = runBMC(o, []string{addr}) })
	if r, ok := parseBMCReport(out); err != nil || !ok || r.ErrorCode != "bmc_auth_failed" {
		t.Errorf("--self --json on a failure: err = %v, report ok = %v\n%s", err, ok, out)
	}

	if err := runBMC(&bmcOptions{stdinFile: filepath.Join(t.TempDir(), "missing"), maxResources: 1}, []string{addr}); err == nil {
		t.Error("a missing credentials file was accepted")
	}
}
