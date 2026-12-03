package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sch0tten/hauntty/internal/census"
)

// defaultAgreement is ~/.hauntty/agreements/default.
func defaultAgreement() string {
	dir, err := stateDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "agreements", "default")
}

// loadAgreements reads --agree FILE… (or the default file when it exists).
func loadAgreements(files []string, none bool) ([]census.AgreeRule, string, error) {
	if none {
		return nil, "", nil
	}
	if len(files) == 0 {
		d := defaultAgreement()
		if d == "" || !fileExists(d) {
			return nil, "", nil
		}
		files = []string{d}
	}
	var rules []census.AgreeRule
	var names []string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, "", &codedError{Code: "agreement_missing", Msg: fmt.Sprintf("--agree %s: %v", f, err),
				Hint: "write one from what this fleet runs: hauntty inventory --from last --agree-init --agree " + f}
		}
		rs, err := census.ParseAgreement(f, string(raw))
		if err != nil {
			return nil, "", err
		}
		rules = append(rules, rs...)
		names = append(names, filepath.Base(f))
	}
	return rules, strings.Join(names, "+"), nil
}

// agreeInit writes a starting agreement from a census (agreementDraft). It
// refuses to replace a file: an agreement is the operator's, and is only
// ever edited by hand.
func agreeInit(file string, doc census.Doc, level string) (int, error) {
	if fileExists(file) {
		return 0, &codedError{Code: "agreement_exists", Msg: file + " exists: an agreement is yours, and is never rewritten by the tool",
			Hint: "edit it by hand, or write a new one beside it: --agree-init --agree " + file + ".new"}
	}
	text, n, err := census.AgreementDraft(doc, level)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return 0, err
	}
	return n, writePrivate(file, []byte(text))
}
