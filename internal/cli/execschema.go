package cli

import "github.com/sch0tten/hauntty/internal/census"

// eachOutputShape is exec --each's --json object as a consumer sees it:
// eachOutput with its rows typed (the struct itself holds them as `any`,
// because --lean re-encodes each row).
type eachOutputShape struct {
	Selection *fanSelection `json:"selection,omitempty"`
	Results   []eachResult  `json:"results"`
	Groups    []eachGroup   `json:"groups,omitempty"`
	Skipped   []eachSkip    `json:"skipped,omitempty"`
	Summary   eachSummary   `json:"summary"`
	Warnings  []string      `json:"warnings,omitempty"`
}

// execSchema describes `exec --json`: one command's result, or — with
// --each — the fan-out object. So that every JSON shape is one command away
// (`hauntty exec --schema`).
func execSchema() map[string]any {
	return census.Schema("exec-v1.schema.json", "hauntty exec --json: one command's result, or with --each the fan-out object",
		"exec -s <session> --json prints one result object (errors too: state \"error\" with error_code). exec --each … --json prints {selection, results[], groups[], skipped[], summary}: results has one row per machine, keyed target, whose stdout is an array of lines and stdout_text the same lines as one string; groups is the same per distinct result. --lean drops zero values. Outside the script profile the envelope also carries \"profile\". Properties are only ever added; ignore the ones you do not know.",
		execResult{}, eachOutputShape{})
}

// ensureSchema describes `ensure --json` and `undo --json`: a plan, a
// rehearsal, or a roll-out (an undo is one, with undo_of).
func ensureSchema() map[string]any {
	return census.Schema("ensure-v1.schema.json", "hauntty ensure --json: a plan, a rehearsal, or a roll-out (and hauntty undo --json)",
		"ensure <targets> <change> --json prints a plan {handle, name, spec, lines[], unread[], machines{}}; --rehearse --json a rehearsal {machine, cohort, held, failed_at, proof}; --yes --json (and undo --yes --json) a roll-out {handle, waves[], stopped, proof[], not_shown, machines[]}, one proof per machine with its steps, file digests and state digests. Properties are only ever added; ignore the ones you do not know.",
		planOutput{}, rehearsalOutput{}, rolloutOutput{})
}

// schemaText is the schema `--schema <which>` prints: the exec and ensure
// envelopes here, the census outputs from the registry.
func schemaText(which string) (string, error) {
	switch which {
	case "exec":
		return census.SchemaJSON(execSchema())
	case "ensure":
		return census.SchemaJSON(ensureSchema())
	}
	return census.SchemaText(which)
}
