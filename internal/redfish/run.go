package redfish

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Request is one BMC to read.
type Request struct {
	Address string
	Options Options
	Limits  Limits
	All     bool   // keep every body in Report.Resources
	Via     string // "client" or "staged-binary"
	Vantage string
}

// Error codes of a call that failed as a whole.
const (
	CodeTLS      = "bmc_tls_unverified"
	CodeConnect  = "bmc_unreachable"
	CodeAuth     = "bmc_auth_failed"
	CodeNotRF    = "bmc_not_redfish"
	CodeAddress  = "bmc_bad_address"
	CodeOption   = "bmc_bad_option" // a --pin or --ca-file that cannot be used
	CodeTimedOut = "bmc_timeout"
)

// Inventory reads one BMC and returns its report. It never returns nil: a
// call that failed as a whole is a report with ErrorCode set.
func Inventory(ctx context.Context, req Request) *Report {
	start := time.Now()
	fail := func(code, msg, hint string) *Report {
		return &Report{Schema: Schema, BMC: req.Address, Via: req.Via, Vantage: req.Vantage,
			ReadAt: start.UTC().Format(time.RFC3339), DurationMS: time.Since(start).Milliseconds(),
			Parts: []Part{}, Firmware: []Firmware{}, Counts: []Count{}, Sources: Sources{BlindSpots: []BlindSpot{}},
			ErrorCode: code, Error: msg, Hint: hint}
	}
	ep, err := ParseEndpoint(req.Address)
	if err != nil {
		return fail(CodeAddress, err.Error(), "")
	}
	c, err := NewClient(ep, req.Options)
	if err != nil {
		return fail(CodeOption, err.Error(), "")
	}
	// The service root first: it settles TLS, reachability and whether this
	// is a Redfish service at all before a crawl starts.
	root := c.Get(ctx, Root)
	if root.Err != nil {
		var te *TLSError
		switch {
		case errors.As(root.Err, &te):
			r := fail(CodeTLS, te.Error(), "check that fingerprint out of band, then: --pin "+te.Fingerprint)
			r.TLS = TLS{Fingerprint: te.Fingerprint}
			return r
		case ctx.Err() != nil:
			return fail(CodeTimedOut, "no answer from the service root before the deadline", "")
		}
		return fail(CodeConnect, root.Err.Error(), "")
	}
	mode, fp := c.TLSState()
	if root.Status != 200 && root.Status != 401 {
		r := fail(CodeNotRF, fmt.Sprintf("%s answered HTTP %d", Root, root.Status), "is this the BMC's address?")
		r.TLS = TLS{Mode: mode, Fingerprint: fp}
		return r
	}
	crawl := Walk(ctx, c, req.Limits)
	auth := "none"
	if !req.Options.Creds.IsZero() {
		auth = "basic"
	}
	rep := Build(crawl, Meta{BMC: ep.Host, Via: req.Via, Vantage: req.Vantage, Start: start,
		TLS: TLS{Mode: mode, Fingerprint: fp}, Auth: auth, All: req.All})
	rep.DurationMS = time.Since(start).Milliseconds()
	rep.Requests++ // the root probe
	if rep.Sources.Read <= 1 && denied(rep) {
		rep.ErrorCode = CodeAuth
		if req.Options.Creds.IsZero() {
			rep.Error = "the BMC serves nothing beyond the service root without an account"
			rep.Hint = "give one: --stdin-file F (one line user:password; - reads stdin)"
		} else {
			rep.Error = "the BMC refused the account (HTTP 401/403 on every resource)"
		}
	}
	return rep
}

func denied(r *Report) bool {
	for _, b := range r.Sources.BlindSpots {
		if b.Status == "denied" {
			return true
		}
	}
	return false
}
