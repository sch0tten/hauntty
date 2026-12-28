package redfish

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Schema names the report's format. Within bmc/v1 fields are only added.
const Schema = "bmc/v1"

// Report is one BMC's inventory: what `hauntty bmc --json` prints per BMC.
type Report struct {
	Schema     string `json:"schema"`
	BMC        string `json:"bmc"`               // the address as dialled (host or host:port)
	Via        string `json:"via"`               // "client" (in-process) or "staged-binary"
	Vantage    string `json:"vantage,omitempty"` // the session host a staged run read from
	ReadAt     string `json:"read_at,omitempty"` // RFC 3339, when the crawl started (the reader's clock)
	DurationMS int64  `json:"duration_ms"`
	Requests   int    `json:"requests"` // GETs attempted, including any the transport refused
	TLS        TLS    `json:"tls"`
	Auth       string `json:"auth"` // "basic" or "none"

	Service  Service    `json:"service"`
	Counts   []Count    `json:"counts"`             // parts per kind, in kind order
	Parts    []Part     `json:"parts"`              // the inventory, in kind order then path order
	Firmware []Firmware `json:"firmware"`           // every firmware version the BMC reports, on any part
	BIOS     []BIOS     `json:"bios,omitempty"`     // per system: current and pending BIOS settings
	Logs     []Log      `json:"logs,omitempty"`     // log services and their entry counts
	Sources  Sources    `json:"sources"`            // what was read, and the blind spots
	Complete bool       `json:"complete"`           // false: a resource was denied, failed or cut by a budget
	Notes    []string   `json:"notes,omitempty"`    // what the reader should know (a stale or blank claim)
	Warnings []string   `json:"warnings,omitempty"` // e.g. tls unverified

	// Resources is every body read, by path (--all).
	Resources map[string]json.RawMessage `json:"resources,omitempty"`

	ErrorCode string `json:"error_code,omitempty"` // the call failed as a whole (tls, connect, auth)
	Error     string `json:"error,omitempty"`
	Hint      string `json:"hint,omitempty"`
}

// TLS is the verdict on the BMC's certificate.
type TLS struct {
	Mode        string `json:"mode,omitempty"`        // verified | pinned | unverified
	Fingerprint string `json:"fingerprint,omitempty"` // sha256 of the leaf certificate's DER, as presented
}

// Service is the service root's identity.
type Service struct {
	Vendor         string `json:"vendor,omitempty"`
	Product        string `json:"product,omitempty"`
	RedfishVersion string `json:"redfish_version,omitempty"`
	UUID           string `json:"uuid,omitempty"`
}

// Count is the number of parts of one kind.
type Count struct {
	Kind string `json:"kind"`
	N    int    `json:"n"`
}

// Part is one thing the BMC reports: a system, a DIMM slot, a drive, a fan.
// Identity fields that the BMC serves as only spaces are left empty and
// named in Blank, so "blank" and "not reported" stay apart.
type Part struct {
	Kind         string            `json:"kind"`
	Path         string            `json:"path"`
	Name         string            `json:"name,omitempty"` // the location or label: P0_CHA_DIM1, PCIE#2, SYS_FAN_2
	Manufacturer string            `json:"manufacturer,omitempty"`
	Model        string            `json:"model,omitempty"`
	Serial       string            `json:"serial,omitempty"`
	PartNumber   string            `json:"part_number,omitempty"`
	SKU          string            `json:"sku,omitempty"`
	Firmware     string            `json:"firmware,omitempty"`
	State        string            `json:"state,omitempty"`  // Redfish Status.State: Enabled, Absent, …
	Health       string            `json:"health,omitempty"` // Redfish Status.Health: OK, Warning, Critical
	Blank        []string          `json:"blank,omitempty"`
	Facts        map[string]string `json:"facts,omitempty"`
}

// Firmware is one firmware version, from the firmware inventory or from a
// part that carries one.
type Firmware struct {
	Component  string `json:"component"`
	Version    string `json:"version"`
	Source     string `json:"source"` // "firmware_inventory" or the part's kind
	Path       string `json:"path"`
	Updateable *bool  `json:"updateable,omitempty"`
	ReleaseAt  string `json:"release_date,omitempty"`
}

// BIOS is one system's BIOS settings as the BMC holds them.
type BIOS struct {
	Path       string         `json:"path"`
	Registry   string         `json:"registry,omitempty"`
	Attributes map[string]any `json:"attributes,omitempty"`
	// Pending are staged settings (the @Redfish.Settings object) that differ
	// from the current ones: what the next POST would apply.
	Pending map[string]any `json:"pending,omitempty"`
}

// Log is one log service.
type Log struct {
	Path       string `json:"path"`
	Name       string `json:"name,omitempty"`
	Type       string `json:"type,omitempty"`
	Entries    *int   `json:"entries,omitempty"` // Members@odata.count of its Entries collection
	MaxRecords *int   `json:"max_records,omitempty"`
	Overwrite  string `json:"overwrite,omitempty"`
	Enabled    *bool  `json:"enabled,omitempty"`
}

// Sources says what was read and what was not.
type Sources struct {
	Read       int         `json:"read"`                // resources answered 200
	BlindSpots []BlindSpot `json:"blind_spots"`         // resources not read, and why
	Unvisited  int         `json:"unvisited,omitempty"` // linked paths left when a budget ran out
	Budget     string      `json:"budget,omitempty"`    // which budget ran out
}

// BlindSpot is a resource that could not be read.
type BlindSpot struct {
	Path   string `json:"path"`
	Status string `json:"status"` // denied | absent | error | truncated | refused
	// OEM: a vendor resource (under an /Oem/ path). One that is denied is
	// reported and warned about, and does not make the read incomplete:
	// the standard inventory does not depend on it.
	OEM   bool   `json:"oem,omitempty"`
	HTTP  int    `json:"http,omitempty"`
	Error string `json:"error,omitempty"`
}

// Meta is what the caller knows that the crawl does not.
type Meta struct {
	BMC     string
	Via     string
	Vantage string
	Start   time.Time
	TLS     TLS
	Auth    string
	All     bool
}

// Build turns a crawl into the report.
func Build(c *Crawl, m Meta) *Report {
	r := &Report{
		Schema: Schema, BMC: m.BMC, Via: m.Via, Vantage: m.Vantage, TLS: m.TLS, Auth: m.Auth,
		DurationMS: c.Duration.Milliseconds(), Requests: c.Requests,
		Parts: []Part{}, Firmware: []Firmware{}, Counts: []Count{},
	}
	if !m.Start.IsZero() {
		r.ReadAt = m.Start.UTC().Format(time.RFC3339)
	}
	r.Sources.BlindSpots = []BlindSpot{}
	for _, res := range c.Resources {
		if bs, ok := blindSpot(res); ok {
			r.Sources.BlindSpots = append(r.Sources.BlindSpots, bs)
			continue
		}
		r.Sources.Read++
	}
	r.Sources.Unvisited, r.Sources.Budget = c.Unvisited, c.Budget
	if root := c.Get(Root); root != nil && root.Status == 200 {
		o := object(root.Body)
		r.Service = Service{Vendor: str(o, "Vendor"), Product: str(o, "Product"),
			RedfishVersion: str(o, "RedfishVersion"), UUID: str(o, "UUID")}
	}
	n := newNormalizer(c)
	for _, res := range c.Resources {
		if res.Status == 200 && res.Body != nil {
			n.resource(res.Path, object(res.Body))
		}
	}
	n.finish()
	r.BIOS, r.Logs, r.Notes = n.bios, n.logs, n.notes
	if n.parts != nil {
		r.Parts = n.parts // else the [] set above: never null in --json
	}
	if n.firmware != nil {
		r.Firmware = n.firmware
	}
	sortParts(r.Parts)
	sort.SliceStable(r.Firmware, func(i, j int) bool {
		a, b := r.Firmware[i], r.Firmware[j]
		if (a.Source == "firmware_inventory") != (b.Source == "firmware_inventory") {
			return a.Source == "firmware_inventory"
		}
		return naturalLess(a.Path, b.Path)
	})
	for _, k := range kindOrder {
		cnt := 0
		for _, p := range r.Parts {
			if p.Kind == k {
				cnt++
			}
		}
		if cnt > 0 {
			r.Counts = append(r.Counts, Count{Kind: k, N: cnt})
		}
	}
	r.Complete = true
	var oemDenied []string
	for _, b := range r.Sources.BlindSpots {
		switch {
		case b.Status == "absent":
		case b.Status == "denied" && b.OEM:
			oemDenied = append(oemDenied, lastSegment(b.Path))
		default:
			r.Complete = false
		}
	}
	if len(oemDenied) > 0 {
		r.Warnings = append(r.Warnings, fmt.Sprintf("the BIOS or the BMC vendor has fields this account cannot read: %d vendor (OEM) resource(s) answered 401/403 (%s); "+
			"the standard Redfish inventory does not depend on them, so the read still counts as complete. On AMI they are written by the BIOS at boot through its own host-interface account",
			len(oemDenied), strings.Join(oemDenied, ", ")))
	}
	if c.Budget != "" {
		r.Complete = false
	}
	if m.All {
		r.Resources = map[string]json.RawMessage{}
		for _, res := range c.Resources {
			if res.Body != nil {
				r.Resources[res.Path] = res.Body
			}
		}
	}
	if m.TLS.Mode == TLSUnverified {
		r.Warnings = append(r.Warnings, "tls unverified (--insecure): the certificate was not checked, so the credentials may have gone to another server; pin it with --pin "+m.TLS.Fingerprint)
	}
	return r
}

// blindSpot classifies a resource that was not read. 404 on a linked path is
// "absent": the BMC links to something it does not serve, which is the
// BMC's error and not a gap in what it serves.
func blindSpot(r *Resource) (BlindSpot, bool) {
	b := BlindSpot{Path: r.Path, HTTP: r.Status, Error: r.Err, OEM: isOEM(r.Path)}
	switch {
	case r.Truncated:
		b.Status = "truncated"
	case r.Status == 200 && r.Body != nil:
		return b, false
	case r.Status == 401 || r.Status == 403:
		b.Status = "denied"
	case r.Status == 404:
		b.Status = "absent"
	case r.Status == 405:
		b.Status = "refused"
	default:
		b.Status = "error"
	}
	if b.Error == "" && r.Status != 0 && r.Status != 200 {
		b.Error = bmcMessage(r.Body)
	}
	return b, true
}

// isOEM says whether a path is a vendor's own resource: under an Oem segment.
func isOEM(p string) bool {
	return strings.Contains(p+"/", "/Oem/")
}

// bmcMessage is the first message of a Redfish error body, bounded.
func bmcMessage(body json.RawMessage) string {
	o := object(body)
	e, _ := o["error"].(map[string]any)
	msg := str(e, "message")
	if ext, ok := e["@Message.ExtendedInfo"].([]any); ok && len(ext) > 0 {
		if m, ok := ext[0].(map[string]any); ok && str(m, "Message") != "" {
			msg = str(m, "Message")
		}
	}
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:197]) + "..."
	}
	return msg
}

// kindOrder is the order of parts in the report and in the text form.
var kindOrder = []string{
	"system", "chassis", "manager",
	"cpu", "accelerator", "memory", "storage_controller", "drive", "volume",
	"pcie_slot", "pcie_device", "pcie_function", "gpu",
	"network_adapter", "network_port", "network_function", "host_nic", "bmc_nic", "host_interface",
	"usb_controller", "usb_port", "graphics_controller",
	"power_supply", "power", "voltage", "fan", "temperature", "sensor",
	"secure_boot", "certificate", "account", "protocols",
	"other",
}

func kindRank(k string) int {
	for i, x := range kindOrder {
		if x == k {
			return i
		}
	}
	return len(kindOrder)
}

func sortParts(ps []Part) {
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if ra, rb := kindRank(a.Kind), kindRank(b.Kind); ra != rb {
			return ra < rb
		}
		if a.Path != b.Path {
			return naturalLess(a.Path, b.Path)
		}
		return naturalLess(a.Name, b.Name)
	})
}

// naturalLess orders "DIMM2" before "DIMM10".
func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		da, db := digitsPrefix(a), digitsPrefix(b)
		if da != "" && db != "" {
			ta, tb := strings.TrimLeft(da, "0"), strings.TrimLeft(db, "0")
			if len(ta) != len(tb) {
				return len(ta) < len(tb)
			}
			if ta != tb {
				return ta < tb
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digitsPrefix(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}
