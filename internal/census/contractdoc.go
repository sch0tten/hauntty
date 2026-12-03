package census

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ContractParams are the values the contract states that are decided
// outside the census: the fan-out views of exec, the output budget of the
// agent profile, and how many answer handles are kept. The caller passes
// the ones of the build that prints the document.
type ContractParams struct {
	ByOutputVersion  string // the version of `exec by-output`
	ByOutputMin      int    // from how many targets a fan-out is shown by output
	ByOutputMaxLines int    // the lines of one result shown before it is cut
	ByOutputMaxBytes int    // the bytes of one result shown before it is cut
	ByLineVersion    string // the version of `exec by-line`
	ByOutputAutoMax  int    // the most groups the agent profile shows by output
	OutputBudget     int    // the agent profile's output budget, in bytes
	HandleKeep       int    // how many answer handles are kept
}

// ContractDoc renders the census data contract from the registry. It is what
// `hauntty inventory --contract` prints and what docs/census-contract.md
// holds (TestContractDocIsCurrent fails when that file is stale), so the
// document cannot say anything the code does not do.
func ContractDoc(cp ContractParams) string {
	var d docWriter
	contractDocScope(&d)
	contractDocGrammar(&d)
	contractDocClasses(&d)
	contractDocKinds(&d)
	contractDocGuarantees(&d)
	contractDocCompatibility(&d)
	contractDocJSON(&d)
	d.p("")
	WriteAnswerContract(&d.b, cp)
	return d.b.String()
}

// WriteAnswerContract renders §8–§15: asking, the diff, a fan-out's result,
// the caller profile, a fan-out line by line, handles, the class table and
// agreements, one blank line between sections.
func WriteAnswerContract(b *strings.Builder, cp ContractParams) {
	sections := []func(*strings.Builder){
		writeAskContract,
		writeDiffContract,
		func(b *strings.Builder) { writeByOutputContract(b, cp) },
		func(b *strings.Builder) { writeProfileContract(b, cp) },
		func(b *strings.Builder) { writeByLineContract(b, cp) },
		func(b *strings.Builder) { writeFillContract(b, cp) },
		writeClassContract,
		writeAgreeContract,
	}
	for i, section := range sections {
		if i > 0 {
			b.WriteString("\n")
		}
		section(b)
	}
}

// docWriter collects the lines of the contract document.
type docWriter struct{ b strings.Builder }

// p writes one line.
func (d *docWriter) p(format string, a ...any) { fmt.Fprintf(&d.b, format+"\n", a...) }

// contractDocScope writes the title, the notice that the file is generated, and §1: which outputs are under contract.
func contractDocScope(d *docWriter) {
	p := d.p
	p("# hauntty census data contract — %s", contractMajor)
	p("")
	p("<!-- generated from the registry in internal/census/contract.go. Do not edit: change the registry, then")
	p("     go test ./internal/census ./internal/cli -run 'TestContract|TestSchemas|TestGolden' -update -->")
	p("")
	p("What the machine-readable outputs of `hauntty inventory` contain, so that an agent or a script can")
	p("rely on them without exploring first. This document ships in the binary: `hauntty inventory --contract`")
	p("prints the contract of the build you are running.")
	p("")
	p("## 1. Scope")
	p("")
	p("Three outputs are under contract:")
	p("")
	p("| output | first line | asked with |")
	p("|---|---|---|")
	p("| flat | `# hauntty census flat %s …` | `--flat` (and every saved `.flat` file) |", contractMajor)
	p("| by-fact | `# hauntty census by-fact %s …` | `--by-fact`; the default view of a census of %d or more machines |", contractMajor, DedupMin)
	p("| ask | `# hauntty census ask %s …` | `--ask '<query>'` (§8): answers computed from the flat lines, in the by-fact grammar |", askVersion)
	p("| JSON | an object | `--json` (the census), `--by-fact --json` (the by-fact view), `--ask … --json` (the answers) — schemas: `hauntty inventory --schema [census\\|by-fact\\|ask]` |")
	p("")
	p("The tree (`--tree`, the default for one or two machines) and `--summary` are for people and are")
	p("outside the contract. `--diff` prints flat lines behind `+ `, `- ` and `~ ` (§9).")
	p("")
}

// contractDocGrammar writes §2: how a flat line, a by-fact line, the header and the totals are written.
func contractDocGrammar(d *docWriter) {
	p := d.p
	p("## 2. Grammar")
	p("")
	p("### 2.1 A flat line")
	p("")
	p("```")
	p("<machine-path> <kind> <positional…> key=value…")
	p("```")
	p("")
	p("- **machine-path**: `host[/guest[/guest]]` — a host by the name the census knows it by, a guest by its")
	p("  libvirt domain name under its hypervisor. Every line starts with the machine it is about, so")
	p("  `grep '^node02/web01 '` is one machine and `grep ' ctr '` is one kind across the fleet.")
	p("- **kind**: one of the kinds of §4. Tokens are separated by single spaces.")
	p("- **positional**: the tokens that name the entity; how many is fixed per kind (§4).")
	p("- **key=value**: in the order of §4. A field whose value is empty is not written — absent means")
	p("  empty, false or not applicable, as §4 says per field. A list is comma-separated and sorted.")
	p("- **quoting**: a token is bare unless it is empty, starts with `#`, or holds a space, `=`, a quote, a")
	p("  backslash or a non-printable character; then it is a Go/JSON-style double-quoted string")
	p("  (`desc=\"OpenSSH server\"`, `\"\"` for empty). In `key=value` only the value is quoted.")
	p("- `blind` is the one kind that ends in free text: after its positional token the rest of the line is")
	p("  the reason, unquoted.")
	p("- A line that starts with `#` is a comment: the header (first line), the totals (last line).")
	p("- **order**: machines depth first — a host, then its guests by name; within a machine by kind in the")
	p("  order of §4, then by the entity's name. Two censuses of an unchanged estate differ only in volatile")
	p("  fields (§3).")
	p("")
	p("### 2.2 A by-fact line")
	p("")
	p("```")
	p("<count>/<of> <kind> <fact>[   on: <machines> |   except: <machines>]")
	p("<count>      blind <area> <reason>   on: <machines>")
	p("```")
	p("")
	p("**Two versions.** `--by-fact --all` prints the grammar below as `by-fact v1`. The default text is")
	p("`by-fact v2` — the same lines, with three rules that put the exceptions first (and the")
	p("labels of §2.2.1). A v1 reader would misread a v2 line, which is why the header says so:")
	p("")
	p("- **A null fact is never a line**: a count of zero, `kerr=0`, a unit or package that is `absent`, a")
	p("  `health` line with no flag. What they add up to is stated, per collected facet, right after the")
	p("  level's totals line — `# kerr: 41 of 388 machines have kernel errors (2 distinct, below); 347 none;")
	p("  8 unread`, `# unit x.service: 31 active, 357 absent; 8 unread`, `# pkg openssl: 3 version(s) on 388")
	p("  machines (below), 0 absent; 8 unread`, `# ctr: …`, `# unit failed: …`, `# health: …` — so that")
	p("  \"clean\" is stated, never implied, and an empty section cannot be taken for \"not looked at\".")
	p("- **A fact every read machine of the level shares is not listed**: `# common: <n> facts on all <m>")
	p("  (--common lists them)`.")
	p("- **A majority line may print NO list although `count` < `of`**: only when every machine it leaves")
	p("  out is on the `on:` list of another line of the level that differs from it in exactly one field's")
	p("  value (the minority values). Otherwise it keeps `except:`. So: no list and `count` = `of` is every")
	p("  machine; no list and `count` < `of` is \"all but the machines the lines beside it name\".")
	p("")
	p("- **A machine set is written once** (§2.2.1 — labels): in the v2 text a machine list that occurs on")
	p("  two or more lines of a level, and is longer than %d bytes folded, is written in full only the first", labelMinBytes)
	p("  time, with a label in front — `on: [S3] hv1/vm-{014,028} hv2/vm-{008,024}` — and every later line")
	p("  with exactly the same set writes the label alone: `on: [S3]`, or `except: [S3]` (all machines read")
	p("  but those). Labels are `S1`, `S2`, … in order of first appearance, per output, never reused, and")
	p("  mean nothing in another output. There is no legend: the definition is the first use, and the")
	p("  count in front of a line is unchanged, so a label can be checked against it. `--full-names` and")
	p("  `--all` write every list out; `--json`, the flat file and `--ask` answers never use labels (an")
	p("  answer is copied into a report, so it always carries its own names).")
	p("")
	p("Unread machines are never hidden by any of this: `blind` lines are always listed. Names for the")
	p("normal side are one `--ask` away (the summary line's kind and field are the tokens to ask with). The")
	p("flat file and `--json` are unchanged.")
	p("")
	p("- A **fact** is a flat line without its machine and without what only that machine has (§3, the")
	p("  by-fact column of §4). **count** machines state it, of the **of** machines read at that level")
	p("  (for a `vm` fact: of the domains listed).")
	p("- No list = every one of them. `except:` = all but these (when most have it). `on:` = only these.")
	p("  The list starts at the last `   on: ` or `   except: ` (three spaces) of the line.")
	p("- **machines** are space-separated paths, sorted, complete — never elided. Numbered siblings are")
	p("  folded: a bare token ending in `}` expands to its prefix (the text before its first `{`) followed by")
	p("  each comma-separated member in turn — `node03/qa-n03-{008,024}` is `node03/qa-n03-008 node03/qa-n03-024`.")
	p("  A path that itself holds a brace or a comma is written double-quoted and is never folded.")
	p("  `--full-names` writes every path out; `--json` always does.")
	p("- `field=*(n)`: %d or more facts that differ only in that field's value, folded into one line — n", factWildcardMin)
	p("  distinct values. `field>0`: a count that is above zero. `bind=` is `any`, `lo` or `addr` (one of the")
	p("  machine's own addresses), comma-joined when a listener has several.")
	p("- **levels**: hosts are counted with hosts, guests with guests. With more than one level each starts")
	p("  with `# <hosts|guests|guests/<depth>>: read=<n> unread=<n> [domains=<n>]` (a level that is")
	p("  summarised instead of listed says so on that line, after ` — `).")
	p("- **order** within a level: blind facts, then by count ascending (the anomalies first), then by kind")
	p("  in the order of §4, then by text.")
	p("- A deduplicated level states its own sums once, right after its header:")
	p("  `# <level> totals running_ctr=… failed_units=… read=… unread=… with_ctr=… by_scope=… by_image=… port_tcp=… [kerr_machines=…]`")
	p("  (§2.3) — over the machines read; `unread=` machines are in no sum.")
	p("- Four things keep a fleet inside one tool result; `--all` turns the last three off, and `--json`")
	p("  applies none of them:")
	p("  1. folded machine lists (above);")
	p("  2. a level of fewer than %d machines, beside a level that is deduplicated, prints per machine its", factSmallLevel)
	p("     `blind` lines and its flagged `health` / `gpu` lines AS flat lines, then")
	p("     `<path> totals …   rest: grep '^<path> ' <saved file>`;")
	p("  3. the facts every read machine of a level shares are counted, not listed (above; `--common`);")
	p("  4. a `port` fact whose listener a container of that machine publishes (`ctr=`) reads `<proto>/*`:")
	p("     the number is in that container's `ports=`. Every listener NO container explains keeps its")
	p("     number and stands on its own line.")
	p("")
	p("### 2.3 Header and totals")
	p("")
	for _, name := range []string{"hauntty", "totals"} {
		k := kindOf(name)
		p("**`%s`** — %s", name, k.Desc)
		p("")
		if name == "hauntty" {
			p("```")
			p("# hauntty census flat %s taken=… machines=… complete=… saved=… reach=… […]", contractMajor)
			p("# hauntty census by-fact %s taken=… machines=… complete=… read=… unread=… facts=… saved=… reach=… […]", contractMajor)
			p("# hauntty census ask %s taken=… machines=… complete=… saved=… reach=… […] asks=…", askVersion)
			p("# hauntty census ask %s taken=… machines=… complete=… saved=… reach=… […] asks=… lines=… bytes=…", askVersionV2)
			p("```")
			p("")
			p("The `ask` header has five forms, by verb and profile: §8.2 lists each as printed.")
			p("")
		}
		writeFieldTable(&d.b, k, false)
		p("")
	}
}

// contractDocClasses writes §3: the three field classes and what --diff and --by-fact do with each.
func contractDocClasses(d *docWriter) {
	p := d.p
	p("## 3. Field classes")
	p("")
	p("Every field and positional token of §4 has one class. `--diff` and `--by-fact` are driven by it.")
	p("")
	p("| class | meaning | `--diff` | `--by-fact` |")
	p("|---|---|---|---|")
	p("| identity | names the entity | part of the key lines are matched by | kept |")
	p("| stable | a fact of the estate | a different value is a `~` change | kept, unless the by-fact column says otherwise |")
	p("| volatile | a reading that moves while the estate does not | never compared | dropped |")
	p("| derived | computed by the client from other lines of the same machine (a port's `ctr=`, the `count` line) | never compared: the lines it follows from are, so one change is one diff line | kept |")
	p("")
	p("A few stable fields move while nobody changes the estate — a threshold flag that flaps (`health`")
	p("and `gpu` `flags`), a memory balloon (`vm cur_mib`), a counter that only grows (`kerr count`, the")
	p("machine's `kerr`). They are facts, and the by-fact view keeps them; `--diff` reports a change of one")
	p("only with `--volatile`, and its last lines say how many it left out (§4 marks each: *moves by")
	p("itself*).")
	p("")
	p("The by-fact column of §4 names the exceptions for stable fields that say something about one machine")
	p("rather than about the estate:")
	p("")
	p("| by-fact | treatment |")
	p("|---|---|")
	p("| `dropped` | not a fact: it names this machine (its addresses, its hostname) or is free text |")
	p("| `bind` | listening addresses reduce to `bind=<any\\|lo\\|addr>` |")
	p("| `published` | the machine's own address in a published port reads `<addr>` |")
	p("| `each` | one fact per value of the list |")
	p("| `positive` | a count above zero reads `<name>>0` |")
	p("| `any-vm` | a guest's console on its hypervisor: `vm=*`, and the port reads `<proto>/*` |")
	p("| `count` | the exact value is a fact (`count ctr=3`), and a value above zero is also `count ctr>0` — the machines that have any, whatever each one's number |")
	p("| `any-port` | a listener a container publishes: the port reads `<proto>/*` (its number is in that `ctr` line's `ports=`), and a transient scope in `unit=` reads `<n>` for its number — so a fleet's published ports are a few lines and a listener NO container explains stands on its own line. `--all` and `--json` keep the port and the unit as written |")
	p("| `never *(n)` | kept, and never folded to `*(n)`: it is what the thing IS |")
	p("")
	p("A kind marked *one fact per field* (`machine`, `count`, `vm`, `health`) states each kept field as its own")
	p("fact, without the positional tokens — the entity IS the machine, so a fleet that differs in one")
	p("field differs in one line.")
	p("")
	p("**`count` facts: of two lines that would name the same machines, one is printed.** `count ctr>0` is")
	p("left out when every machine above zero has the same value (`count ctr=3` names them). `count ctr=0`")
	p("is left out when most machines are at zero — it would only repeat, behind `except:`, the list the")
	p("line above zero prints: **a machine that no line of that field names is at zero** (a machine that")
	p("was not read is in no count fact at all, and is named in a `blind` line). When most machines are")
	p("above zero, `count ctr=0   on: …` names the few that are not and the `>0` line is left out.")
	p("")
}

// contractDocKinds writes §4: every kind in the registry, with its positional tokens and its fields.
func contractDocKinds(d *docWriter) {
	p := d.p
	p("## 4. Kinds")
	p("")
	p("In the order they are written within a machine.")
	p("")
	p("| kind | asked with | one line per |")
	p("|---|---|---|")
	for _, k := range kinds {
		if k.Comment || k.Name == "totals" {
			continue
		}
		p("| `%s` | %s | %s |", k.Name, k.When, firstSentence(k.Desc))
	}
	p("")
	for _, k := range kinds {
		if k.Comment || k.Name == "totals" {
			continue
		}
		p("### `%s`", k.Name)
		p("")
		p("%s", k.Desc)
		if k.Derived {
			p("Derived: computed from the machine's other lines. `--diff` does not compare it.")
		}
		p("")
		line := "<path> " + k.Name
		for _, pos := range k.Pos {
			tok := "<" + pos.Name + ">"
			if pos.Optional {
				tok = "[" + tok + "]"
			}
			line += " " + tok
		}
		if len(k.Fields) > 0 {
			line += " key=value…"
		}
		if k.Rest != "" {
			line += " <reason…>"
		}
		p("```")
		p("%s", line)
		p("```")
		p("")
		switch k.Facts {
		case factsPerField:
			p("By-fact: one fact per field.")
			p("")
		}
		if len(k.Pos) > 0 || k.Rest != "" {
			p("| positional | form | class | meaning |")
			p("|---|---|---|---|")
			for _, pos := range k.Pos {
				name := pos.Name
				if pos.Optional {
					name += " (optional)"
				}
				p("| %s | %s | %s | %s |", name, mdCode(pos.Form), pos.Class, mdCell(pos.Desc))
			}
			if k.Rest != "" {
				p("| reason | free text to the end of the line | identity | %s |", mdCell(k.Rest))
			}
			p("")
		}
		if len(k.Fields) > 0 {
			writeFieldTable(&d.b, k, true)
			p("")
		}
	}
}

// contractDocGuarantees writes §5: what a consumer may rely on, and the exit status.
func contractDocGuarantees(d *docWriter) {
	p := d.p
	p("## 5. Guarantees")
	p("")
	p("1. **Every machine in scope appears**, read or blind: a host that could not be censused, a running")
	p("   guest that could not be reached and a guest whose agent refuses exec each have a `machine` line")
	p("   (`censused=false`) and a `blind` line that says why.")
	p("2. **A gap is expressed in exactly one way**: `complete=false` (on the header for the whole census,")
	p("   on a `machine` line for that machine) together with `blind` lines. No `blind` line and")
	p("   `complete=true` means every probe that was asked answered.")
	p("3. **Absent is never ambiguous with none.** A kind that was not asked for (`pkg`, `kerr`, `health`,")
	p("   `gpu`) is absent, and the header's `reach=` says what was asked. Asked and empty is stated:")
	p("   `kerr=0` on the machine line, `status=absent` on a `pkg` line, `state=absent` on a named `unit`.")
	p("4. **Names are never elided.** Machine lists are complete; folding (§2.2) is exact and reversible.")
	p("   What is capped says so in a line that names the flag that lifts the cap.")
	p("5. **Ordering is deterministic** (§2.1, §2.2): the same census renders to the same bytes.")
	p("6. **Volatile fields are the only difference** between two censuses of an unchanged estate; `--diff`")
	p("   does not report them.")
	p("7. **A census observes.** It writes nothing on a machine it reads, except with `--deploy`, which the")
	p("   header then counts (`deployed=`).")
	p("")
	p("### Exit status")
	p("")
	p("| status | meaning |")
	p("|---|---|")
	p("| 0 | A census was printed — complete or not: read `complete=`. |")
	p("| 1 | No census (usage, unknown session, `--vm-match` matched no domain, an older daemon that cannot honour the ask) — one line on stderr, or with `--json` one object `{\"error\",\"error_code\",\"hint\"}` on stdout. Also 1 when a census was printed with a target that could not be censused: with `--each`, or read with `--from` from a saved census that has one; that target is in it, as a `machine censused=false` line and a `blind` line. An ask has its own table (§8.2). |")
	p("")
}

// contractDocCompatibility writes §6: what may change within a major version.
func contractDocCompatibility(d *docWriter) {
	p := d.p
	p("## 6. Compatibility")
	p("")
	p("The version in the header (`%s`) is the major version of this contract. Within it, changes are", contractMajor)
	p("**additive only**:")
	p("")
	p("- a new kind;")
	p("- a new `key=value` field on an existing kind, after the fields that existed;")
	p("- a new value of an enum marked *open* in §4;")
	p("- a new header field; a new property in the JSON.")
	p("")
	p("**A consumer must ignore what it does not know**: a kind, a field, a JSON property, a value of an")
	p("open enum. (`hauntty inventory --diff` itself skips lines of a kind it does not know and compares")
	p("fields it does not know as stable.)")
	p("")
	p("Renaming or removing a kind or a field, changing the number or the order of positional tokens,")
	p("closing an open enum, or changing what a value means is a new major version: the header says `v2`,")
	p("and the CHANGELOG has an entry. A census saved by an older release of the same major version")
	p("always loads (`--from`, `--diff`).")
	p("")
}

// contractDocJSON writes §7: the --json outputs and their schemas.
func contractDocJSON(d *docWriter) {
	p := d.p
	p("## 7. JSON")
	p("")
	p("`--json` prints the census as collected — one object per host, guests nested under")
	p("`vms[].nested`; with `--each`, `{\"taken_at\",\"machines\":[…],\"errors\":[…],\"summary\":{…}}`.")
	p("`--by-fact --json` prints the by-fact view with full machine names and every fact.")
	p("The schemas are generated from the types that are marshalled:")
	p("")
	p("- `hauntty inventory --schema census` — `docs/schema/census-v1.schema.json`")
	p("- `hauntty inventory --schema by-fact` — `docs/schema/by-fact-v1.schema.json`")
	p("- `hauntty inventory --schema ask` — `docs/schema/ask-v1.schema.json`")
	p("")
	p("The same compatibility rule holds: properties are added, never renamed or removed, and a consumer")
	p("ignores the ones it does not know. The thresholds behind the health and GPU flags are in the census")
	p("object as `health_thresholds`.")
}

// writeFieldTable renders a kind's fields.
func writeFieldTable(b *strings.Builder, k *kindSpec, byFact bool) {
	if byFact {
		fmt.Fprintln(b, "| field | type | class | by-fact | meaning |")
		fmt.Fprintln(b, "|---|---|---|---|---|")
	} else {
		fmt.Fprintln(b, "| field | type | meaning |")
		fmt.Fprintln(b, "|---|---|---|")
	}
	for _, f := range k.Fields {
		typ := f.Type
		switch f.Type {
		case "enum", "flags":
			typ = mdCode(strings.Join(f.Values, " | "))
			if f.Type == "flags" {
				typ = "comma list of " + typ
			}
			if f.Open {
				typ += " (open)"
			}
		case "form":
			typ = mdCode(f.Form)
		case "bool":
			typ = mdCode("true | false")
		case "list":
			typ = "comma list"
		}
		if f.Unit != "" {
			typ += " — " + f.Unit
		}
		if !byFact {
			fmt.Fprintf(b, "| `%s` | %s | %s |\n", f.Name, typ, mdCell(f.Desc))
			continue
		}
		rule := factRule(k.Name, f.Name)
		switch {
		case f.Of != "" && factRule(k.Name, f.Of) == factBind:
			rule = "written, computed from `" + f.Of + "`; never on a flat line"
		case f.Of != "":
			// The by-fact view keeps the field it is computed from as it is
			// (a container's ports=): the key is for a question.
			rule = "a question's key, computed from `" + f.Of + "`; never written"
		case rule == factDefault && f.NoWild:
			rule = "kept, never *(n)"
		case rule == factDefault:
			rule = "kept"
		case f.NoWild:
			rule += ", never *(n)"
		}
		desc := f.Desc
		if f.Drift {
			desc = strings.TrimSpace(desc + " Moves by itself: `--diff` reports a change of it only with `--volatile`.")
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s |\n", f.Name, typ, f.Class, rule, mdCell(desc))
	}
}

// mdCell makes a text safe inside a markdown table cell.
func mdCell(s string) string { return strings.ReplaceAll(s, "|", "\\|") }

// mdCode is a code span safe inside a table cell.
func mdCode(s string) string {
	if s == "" {
		return ""
	}
	return "`" + strings.ReplaceAll(s, "|", "\\|") + "`"
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return mdCell(s[:i+1])
	}
	return mdCell(s)
}

// writeAskContract renders §8: the --ask grammar and the answer format. The
// keys of every kind come from the registry, like the rest.
func writeAskContract(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 8. Asking: `--ask`")
	p("")
	p("`hauntty inventory … --ask '<query>' [--ask '<query>' …]` answers questions from the")
	p("census instead of printing it — on the census the call takes (`--each … --guests …`), or on a saved")
	p("one (`--from <file>`: offline, no session, instant). Many `--ask` in one call are answered in order.")
	p("With any `--ask` the by-fact view is not printed unless `--by-fact` is given too. The answers are")
	p("computed from the flat lines of §4 and nothing else: no probe, no daemon involved.")
	p("")
	writeAskQuery(b)
	writeAskAnswer(b)
	writeAskJSON(b)
}

// writeAskQuery renders §8.1: the grammar of a query, its keys per kind
// and examples.
func writeAskQuery(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("### 8.1 A query")
	p("")
	p("```")
	p("[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]")
	p("```")
	p("")
	p("The words are the flat line's: nothing new to learn.")
	p("")
	p("- **kind**: one of %s.", mdCode(strings.Join(AskKinds(), " ")))
	p("- **positional**: patterns for the kind's positional tokens, in the flat line's order; leading tokens")
	p("  may be left out (`unit ssh.service` for `unit system ssh.service`, `ctr web` for")
	p("  `ctr podman/system web`). `*` is any run of characters, `?` is one: `port tcp/80*`, `ctr *redis*`.")
	p("- **key**: a field of the kind, or a positional token by its name (table below); `name` is the")
	p("  token that names the entity. A token is a condition only when it starts with a key of the kind.")
	p("  Every field an answer line prints is a key of its kind, a computed one (`bind`) included, compared")
	p("  on the value printed. A key the kind does not have that can only mean one of its keys is read as")
	p("  that key: the answer's header echoes the query as read (`read_as=`) and a `# note:` says why.")
	p("  The keys read so: %s. `%s` prints this table in about", readAsList(), AskKeysCommand)
	p("  1 KiB, with no target; it names each key by its canonical form.")
	p("- **op**: %s.", mdCode(strings.Join(askOps, " ")))
	p("  - `=` / `!=` compare text, with the same globs; a comma-list field matches when one of its")
	p("    members does. **`key=` (nothing after it) means the field is absent; `key=*` means present.**")
	p("    So `port ctr=` is \"a listener no container publishes\". A number field compared with `!=` and")
	p("    a number needs a value: where it is absent — not read, or a status a container does not have —")
	p("    `ctr exit!=0` and `count ctr.restarted!=0` do not match (unknown is not different).")
	p("  - `<` `<=` `>` `>=` compare numbers as numbers. `version` is compared as a package version, by")
	p("    the rules of that line's `mgr`: `dpkg` (epoch, `~`, revision) and `rpm` are implemented;")
	p("    any other manager is compared in plain version order and the answer carries a `# note:` that")
	p("    says so. A field that is absent is never less or greater than anything.")
	p("- **A machine matches when at least one of its lines matches.** `not` turns the query into")
	p("  absence: the machines read that have no matching line. (`not port tcp/22`: where nothing")
	p("  listens on 22.)")
	p("- **`by <key>`**: group the matching lines by that key's value — one answer line per value.")
	p("- **level**: an answer is about one level — guests with guests, hosts with hosts — the deepest")
	p("  that has %d or more machines, and its first line says which. `--level hosts|guests|guests/<n>|all`", DedupMin)
	p("  chooses; `all` is every machine together (also the default when no level has %d).", DedupMin)
	p("- A `vm` line is read on the hypervisor and is about a domain: a `vm` query answers with domain")
	p("  paths (`host/domain`), out of the domains listed — `vm state!=running` names the guests that are")
	p("  shut off, which no query about their contents can.")
	p("")
	p("| kind | positional tokens | keys |")
	p("|---|---|---|")
	for _, name := range AskKinds() {
		k := kindOf(name)
		var pos []string
		for _, ps := range k.Pos {
			pos = append(pos, "<"+ps.Name+">")
		}
		p("| `%s` | %s | %s |", name, mdCode(strings.Join(pos, " ")), mdCode(strings.Join(askKeys(k), " ")))
	}
	p("")
	p("| question | query |")
	p("|---|---|")
	p("| which machines state a fact (filter) | `port tcp/5432` · `unit state=failed` · `ctr image=*redis*` |")
	p("| two kinds of fact on one machine (join) | `port user!=root ctr=` — non-root listeners that no container publishes |")
	p("| a number per machine, and a threshold | `count ctr>=3` · `count unit.failed>0` |")
	p("| which machines do not state a fact (absence) | `not port tcp/22` · `not ctr` |")
	p("| a version below another (compare) | `pkg curl version<8.5.0-2ubuntu10.6` |")
	p("| how many per value (group) | `ctr by image` · `unit state=failed by name` · `machine by os` |")
	p("| guests that are not running | `vm state!=running` |")
	p("")
}

// writeAskAnswer renders §8.2: the text of an answer and the refusals.
func writeAskAnswer(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("### 8.2 An answer")
	p("")
	p("```")
	p("# hauntty census ask %s taken=… machines=… complete=… saved=… reach=… asks=<n>", askVersion)
	p("# [a1] not port tcp/22   level=guests read=388 unread=8   total=200 on 200")
	p("200/388 not port tcp/22   on: hv1/vm-{001,004,…} hv2/vm-{202,…}")
	p("[a1.u] unread: 8   hv1/vm-{009,023} hv2/vm-{217,244,333,378,466,511}   (not checked: say so)")
	p("```")
	p("")
	p("This is the text of the script and human profiles, and of `--all` in every profile (`%s`). The agent", askVersion)
	p("profile prints `%s` (below); `--json` is the same in every profile.", askVersionV2)
	p("")
	p("**The header**, as each verb prints it in each profile (a parser reads the first line; `[…]` is any of")
	p("the header fields of §2.3, `[age=…]` and `[from=…]` are printed when they apply; in the agent profile the")
	p("output ends its header with its own size, `lines=<n> bytes=<n>`):")
	p("")
	p("| verb | profile | header |")
	p("|---|---|---|")
	for _, h := range AskHeaderForms {
		p("| %s | %s | `%s` |", h.Verb, h.Profile, strings.ReplaceAll(h.Form, "|", `\|`)) // a bare | ends a table cell
	}
	p("")
	p("- `# [a<k>] <the query as given>   level=<level> read=<n> unread=<n>   total=<facts> on <machines>` opens each")
	p("  answer: `[a<k>]` is its handle (§13); `total=` is how many facts (lines) of the census match the query, on how")
	p("  many machines — a machine can state several, so add nothing up by hand (with `not`, both are the machines")
	p("  that lack it);")
	p("  a one-shot (`--once`), which leaves nothing behind, prints `# ask <n>: <query> …` with its position instead.")
	p("  A query read differently from how it was written (a bare port number, a key read as another) has")
	p("  `read_as=\"<the query as read>\"` first after the query.")
	p("  The `unread:` line carries the handle that writes it out (`[a<k>.u]`), a line of several its own (`[a<k>.2]`).")
	p("  (`level=<level> domains=<n>` for a `vm` query). An answer of the front door (`hauntty ask`) follows its")
	p("  `unread:` line with one `  unread reason=\"<why>\": <n>   <machines>` line per known reason (a guest shut off,")
	p("  no agent answering, a census that failed); `--json` has them as `unread_why`.")
	p("- **An answer line is `<count>/<of> <fact>   on: <machines>`** — the by-fact line (§2.2), with one")
	p("  difference: **the list is always `on:` and always the machines that satisfy the line, however")
	p("  many. An answer never says `except:`.** An answer is copied into a report, and a list that must")
	p("  be inverted first is the mistake an absence query exists to prevent. No list only when the count")
	p("  is 0. Machine lists fold as in §2.2; `--full-names` writes them out. `of` is the machines read at")
	p("  the level (the domains, for `vm`; every machine of the level, for `blind`).")
	p("- The fact is what the matching lines state, as the by-fact view prints it — so \"which process,")
	p("  which unit, which user\" is in the answer. For a kind whose entity is the machine (`machine`,")
	p("  `count`, `vm`, `health`) it is the fields the query asked about, with their values.")
	p("- When the matching lines state different facts the answer is: the query itself with all the")
	p("  machines that match, a comment line, then one line per distinct fact, most machines first (a")
	p("  machine can be on several). Over %d lines, the text prints the %d with the most machines and the", askFactsMax, askFactsMax/2)
	p("  %d with the fewest, and between them `# … +<n> more lines on <m> machines, …: --all lists them,", askFactsMax-askFactsMax/2)
	p("  --json has them all`: the rarest values (an outdated image, a stray listener) are never the ones")
	p("  left out. `--all` prints every line, within the output budget; `--json` always has every line.")
	p("- With `by <key>`: one line per value, most machines first: `<kind> <key>=<value> <what every line")
	p("  of the group shares, positional tokens as name=value> facts=<n>` — `facts` is how many facts")
	p("  (lines, entities) matched, `count` how many machines they are on.")
	p("- **A line without `ctr=` is about the machine itself**: a grouped line keeps `ctr=`, `scope=` and")
	p("  `owner=` when its facts have them (`ctr=*(n)` when they differ), never groups facts inside a")
	p("  container with the machine's own, and `not pkg …` leaves out a machine whose container has the")
	p("  package (`not pkg … ctr=` asks about the machine's own).")
	p("- `not …` and a query nothing matches are one line: `<count>/<of> <the query>` (`0/388 …`).")
	p("- **A bare port number is read as `*/<number>`** (`port 4444` is `port */4444`: tcp and udp), the")
	p("  answer lines say `*/4444`, and a `# note:` says what was read as what.")
	p("- **`0` always means none.** When a query matches nothing because a token is not in the form this")
	p("  census writes it — `unit ssh` where the unit is `ssh.service`, `ctr image=redis` where the image")
	p("  is `docker.io/library/redis:7`, `os=Debian-13` for `debian-13` — the answer is not `0/388` but")
	p("  `error: … — not answered` and `  run instead: hauntty inventory --from <file> --ask '<corrected>'`,")
	p("  and the exit status is 2 (the other queries of the call are answered). A token is *not in the")
	p("  form* when no line of the kind has it, but some have it as a whole part of a longer value or in")
	p("  another case. A well-formed token nothing has (`port tcp/80` beside `tcp/8080`) is a plain `0`.")
	p("- **`unread: <n>   <machines>   (not checked: say so)` follows every answer when a machine of the")
	p("  level was not read.** Those machines are in NO answer line, in either direction: an absence")
	p("  answer never counts one as absent. `unread above: …` names an unread machine above the level (a")
	p("  hypervisor whose census failed): the machines under it are unknown.")
	p("- **`unread (<part>): <n>   <machines>` names read machines on which a fact the query needs was not")
	p("  read**: a blind line over that part, or a facet the census collected and the machine lacks. Such a")
	p("  machine is in an answer only when a line it did report matches; otherwise it is in neither side")
	p("  and out of `of`. The parts: `containers` (the container list: `ctr`, `count ctr=`, `port … ctr=`),")
	p("  `containers/os` (the OS and package manager of listed containers: `ctr os=`, `ctr pkg=`),")
	p("  `containers/state` (what the runtime's inspect states of listed containers: `ctr restarts=`,")
	p("  `restart=`, `exit=`, `ip=`, `net=`, `count ctr.restarted=`; not read on a machine with a blind")
	p("  line over it, or with a container whose line lacks `restarts=` — for the other keys `restart=`:")
	p("  a census older than these fields, rows read from a store on disk, crictl's list),")
	p("  `packages` (the machine's own `pkg` lines), `packages/containers` (the `pkg` lines of its")
	p("  containers, read through their OS: every `pkg` query but one with `ctr=`), `ports`, `units`,")
	p("  `vms`, `kernel`, `health`, `gpus`, `k8s`. A blind line over a part covers what is read through it;")
	p("  a blind line over `containers/os` leaves the container list read, so `count ctr>=3` and `ctr by")
	p("  image` count those machines.")
	p("- `# note: …` qualifies an answer the census can only partly give — a unit that was not asked with")
	p("  `--unit` is listed only while it runs or has failed, so its absence is not \"inactive\".")
	p("")
	writeAskV2(b)
	p("**Refusals.** A query that cannot be read — an unknown kind or key, a stray token — is refused with")
	p("the offending token, the valid ones and a query that works. A query about a facet the census did not")
	p("collect (`pkg openssl` without `--pkg openssl`; `kerr` without `--kernel`; `health` / `gpu` without")
	p("`--health`) is refused the same way, naming the flag: an empty answer there would mean \"not")
	p("collected\", not \"none\". A refused query does not stop the others of the call: it is answered by")
	p("its refusal, in its place and under its handle,")
	p("")
	p("```")
	p("# [a2] ctr by owner")
	p("error: \"owner\" is not a key of a ctr line: it is a key of port and pkg lines; on a ctr line it is part of scope (…) — not answered")
	p("  valid: scope name image state ports ns pod infra os pkg restarts restart exit ip net bind")
	p("  run instead: hauntty ask <the same targets> 'ctr by scope'")
	p("  %s%s", AskSeeLabel, AskKeysCommand)
	p("```")
	p("")
	p("and the others are answered. After the last answer, `# answered <n> of <m> questions; not answered:")
	p("[a2] … (exit status 2)`; the exit status is 2. A refused query asks for nothing to be collected; a")
	p("call in which every query is refused is refused as a whole, before any probe (exit status 2, one")
	p("error). The last line, `%s%s`, closes the refusal of a kind or a key that does not exist.", AskSeeLabel, AskKeysCommand)
	p("A key that another kind has says so, with the key of this kind whose value holds it when there is one.")
	p("A kind or key with nothing near it is a fact the census does not hold: the remedy is")
	p("`%s`, one line per distinct output.", askRunForm)
	p("")
}

// writeAskV2 renders the agent profile's answer text in §8.2.
func writeAskV2(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("**The agent profile's text, `%s`.** The same answers, written so that each machine is named once", askVersionV2)
	p("where it can be and every machine of every line is read back from the text alone. `hauntty ask` (the")
	p("front door) and `inventory … --ask` print it in the agent profile, unless `--all` is given; their")
	p("headers differ (the table above: `# hauntty ask %s …` and `# hauntty census ask %s …`), the lines", askVersionV2, askVersionV2)
	p("after them do not:")
	p("")
	p("```")
	p("%s", AskHeaderForms[0].Form)
	p("[u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041")
	p("# [a1] ctr state!=running   18 of 56 read [u1]")
	p("[a1.1] 1 worker-2 image=registry.test/worker:1.0.3 state=exited   on: hv2/vm-060")
	p("[a1.2] 17 migrate image=registry.test/migrate:3 state=exited   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057}")
	p("# [a2] ctr by state   29 of 56 read [u1]")
	p("[a2.1] 11 state=running   on: hv1/vm-{004,006,008,015,021,027} hv2/vm-{033,039,045,051,056}")
	p("[a2.2] 18 state=exited,running   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,040,042,044,048,052,054,057,060}")
	p("```")
	p("")
	p("What differs from `%s`, rule by rule:", askVersion)
	p("")
	p("- **The machines not read, once per call, grouped by why.** `[u<n>] unread <n>, not checked (say so) —")
	p("  <why>: <machines>; <why>: <machines>` is printed before the answers, once for every answer that has the")
	p("  same machines not read; each of those answers' question line ends `[u<n>]`. The why is the front")
	p("  door's (`no qemu-guest-agent answering`, `the domain is shut off`, …) or, from a census alone, the")
	p("  domain's line on its hypervisor (`agent=absent`, `agent=no-exec`); a why that holds `:` or `;` is")
	p("  quoted; with no why known the line is `[u<n>] unread <n>, not checked (say so): <machines>`.")
	p("  Machines above the level that were not read (a hypervisor whose census failed: the machines under")
	p("  it are unknown) close the same line, `…; and unread above <n>, not read, so the machines under it|them")
	p("  are unknown: <machines>`, or are the line, `[u<n>] unread above <n>, not read, so the machines under")
	p("  it|them are unknown (say so): <machines>`, when no machine below was missed. One label is one line")
	p("  and one set of machines. `{{a<k>.u}}` still writes each answer's own machines not read.")
	p("- **The question line says how many machines match, of how many**: `# [a<k>] <query>   <matched> of <n>")
	p("  read|domains [u<n>]` (`level=<level>` when it is neither guests nor all). No `total=`, and no total line above the")
	p("  answer lines: a machine of a filter question is on the lines that state its facts (on several when it")
	p("  states several), never also on a line that repeats them.")
	p("- **An answer line is `[a<k>.<n>] <count> <fact>   on: <machines>`**: no kind word, no `/<of>`, no")
	p("  `facts=`. The handle numbers the lines as printed; an answer of one line has none.")
	p("- **A line states what the thing is and what the question names.** A `ctr` line: its name, `image=`;")
	p("  a `port` line: the port, the process, `user=`, `bind=`; a `unit` line: the unit, `state=`; a `pkg` line:")
	p("  the name, `version=`, `status=`, `ctr=` (a package inside a container is never one line with the")
	p("  machine's own); a `kerr` line: the message; a `vm` line: `state=`; then every key the question names")
	p("  (`ctr state!=running` adds `state=`), read from the line itself: a field the by-fact view leaves out")
	p("  (an address) is written when the question names it. Positional tokens are written bare, the rest `key=value`. Left")
	p("  out unless asked: a container's scope, ports, namespace and pod; a listener's addresses, unit,")
	p("  container, owner and origin; a unit's scope, `enabled=` and description; a package's manager and the")
	p("  scope of its container. A kind not listed here states its whole fact; `machine`, `count` and")
	p("  `health` state the fields asked. `--all` prints every field (the `%s` text), `--json` too.", askVersion)
	p("- **`by <key>` writes `<key>=<value>`**, then every other key the question names, with the line's")
	p("  value (`ctr restarts>0 by image`: `image=… restarts=3`) — or, when the question names no other key,")
	p("  some machine has several values and that is")
	p("  shorter (or leaves fewer lines without their machines, below), the set of values each machine has:")
	p("  `state=exited,running` is the machines that have exactly those two, and every machine is on one line.")
	p("- **A `blind` answer groups blind spots by cause**: the area and the reason up to ` — `")
	p("  (`containers/os present but not censused`). A machine not read at all is on the `[u]` line only, and")
	p("  the answer is out of the machines read. Which containers a blind spot left out is in `--all`.")
	p("- **Machine lists fold more**: three or more consecutive numbers are a range (`vm-{0001-0041,0043}`),")
	p("  and names that end in no number fold by their first word when two or more share it")
	p("  (`hv1/amber-{heron,otter}`), the others by their host (`hv1/{dusk,ember}`). `ExpandMachines` reads")
	p("  every list back exactly; `--full-names` writes them out.")
	p("- **`unread (<part>): …`** is printed only when the question reads that part (as in `%s`).", askVersion)
	p("- **The rarest lines first, and no line cap.** Within the output budget every line is printed with its")
	p("  machines. Over it, the lines with the most machines lose their lists first, each ending `(names:")
	p("  --json)`, and one `# note:` says how to get them (`--json`, `{{a<k>.<n>}}` in `hauntty fill`, or a")
	p("  narrower question); the rarest lines are always named. `HAUNTTY_OUTPUT_BUDGET=0` writes every list.")
	p("- A handle records the lines as printed: `{{a<k>.<n>}}` is the n-th line of this text, rarest first.")
	p("")
	p("A reader of `%s` migrates by: reading the unread machines from the `[u<n>]` line its question names", askVersion)
	p("(not from an `unread:` line under the answer); taking the matched machines from the question line")
	p("(not from `total=`, nor from a total line); reading a count as machines, of the question line's `of`;")
	p("and asking with `--all` for a field a line leaves out.")
	p("")
	p("**Exit status of an ask**, `hauntty ask` and `inventory … --ask` alike (the first row that applies):")
	p("")
	p("| status | meaning |")
	p("|---|---|")
	p("| 2 | A query was refused (§8.1): its refusal is printed where its answer would be and the other queries are answered; or every query was refused and nothing was collected. |")
	p("| 1 | The answers are printed, and a target was not read: a host whose census failed (`hauntty ask`), a target of `--each` that could not be censused, or a saved census read with `--from` that has such a target (it is named on the answers' unread line). Read the answers and the `[u<n>]` line. Also 1 when nothing was printed (usage, an unknown or unbound target, no census), with one line on stderr, and from `inventory` when an agreement rule could not be judged on this census. |")
	p("| 0 | Every query was answered, and every target was read. Machines below a target that were not read (a guest with no agent, a domain shut off) are named on the unread line, not in the status: 0 is not \"nothing was missed\". |")
	p("")
}

// writeAskJSON renders §8.3: the JSON of the answers.
func writeAskJSON(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("### 8.3 JSON")
	p("")
	p("`--ask … --json` prints `{\"taken\",\"saved\",\"reach\",\"machines\",\"complete\",\"asks\":[{\"query\",\"level\",\"read\",")
	p("\"unread\":[…],\"facts\",\"facts_on\",\"answers\":[{\"fact\",\"count\",\"of\",\"facts\",\"machines\":[…]}]}]}` — `machines` is always the")
	p("machines that state the fact, full names, every line; `total` is the query as a whole when the")
	p("answer is split; `unread_above`, `domains` and `notes` as in the text; `read_as` is the query as it")
	p("was read when that differs; a query that was not answered has `error` and `try` and no answers. A")
	p("refused query (§8.2) has `level` empty and, as they apply, `valid` (what is valid where it failed),")
	p("`try` (the query to run instead), `run` (the whole command to run instead, about the same targets in")
	p("`hauntty ask`) and `see` (`%s`).", AskKeysCommand)
}

// writeDiffContract renders §9: the text of --diff.
func writeDiffContract(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	var drift []string
	for _, k := range kinds {
		for _, f := range k.Fields {
			if f.Drift {
				drift = append(drift, "`"+k.Name+" "+f.Name+"`")
			}
		}
	}
	p("## 9. `--diff`")
	p("")
	p("`hauntty inventory … --diff [<file>]` compares the census it takes with <file>, or with the newest")
	p("saved census of the same sessions that looked as deep (`reach=`). Lines are matched by identity")
	p("(§3); a line present on one side only is `-` or `+`, a line whose stable fields differ is `~`.")
	p("")
	p("```")
	p("# hauntty census diff %s baseline=<file> baseline_taken=<t> taken=<t> saved=<file>", contractMajor)
	p("- <path> unreadable now (<why>): <n> facts not compared")
	p("+ <path> readable now (<why>): <n> facts not compared")
	p("- <flat line>")
	p("+ <flat line>")
	p("~ <old flat line> => <field>: <old> → <new>[; <field>: <old> → <new>…]")
	p("# <what was left out, and the flag that shows it>")
	p("-- <n> added, <n> removed, <n> changed[, <n> machine(s) unreadable now (…)][, <n> machine(s) readable now]")
	p("```")
	p("")
	p("- **A machine that stopped being readable is one line**, first, and none of its facts is listed as")
	p("  removed: a guest that shut off, an agent that stopped answering, a host that was lost (its")
	p("  guests are named under it). The why is the `vm` line's change on its hypervisor (`vm state:")
	p("  running → \"shut off\"`) or the `blind` line's reason. A machine that became readable is one")
	p("  line too. **Nothing is known about what changed on such a machine: it is never \"fixed\" and")
	p("  never \"clean\".**")
	p("- A machine read at neither census (unread at both, or unread at one and absent from the other) has")
	p("  no line: a change of the reason it could not be read is not a change of the machine, and the")
	p("  fields of its `vm` line that only say why (`agent`, `nested`, `note`, `info`) are not compared.")
	p("- **A fact that moves by itself is not a change**: %s, and every volatile field (§3).", strings.Join(drift, ", "))
	p("  A `# <n> change(s) of fields that move by themselves are not shown (…)` line counts and names them;")
	p("  `--volatile` reports them, readings included.")
	p("- A derived fact (§3) is never compared: the line it follows from is.")
	p("- **From %d machines the changes are grouped**: one line per distinct change with the machines it", DedupMin)
	p("  happened on, most machines first, machine lists folded as in §2.2 (`--full-names` writes them out):")
	p("")
	p("  ```")
	p("  <n> - unreadable now (<why>): <facts> facts not compared   on: <machines>")
	p("  <n> ~ <kind> <identity> => <field>: <old> → <new>   on: <machines>")
	p("  <n> + <fact>   on: <machines>")
	p("  <n> - <fact>   on: <machines>")
	p("  ```")
	p("")
	p("  `<n>` is the number of machines; a `+` / `-` line is the fact as the by-fact view states it (§3).")
	p("  So \"what changed\" on a fleet is a handful of lines, and \"did it land everywhere\" is one of")
	p("  them — beside the line that names the machines nobody could check. `--flat` beside `--diff`")
	p("  prints one line per machine and change, as a census of one or two machines always does.")
	p("- `--diff --json`: `{\"baseline\",\"added\":[…],\"removed\":[…],\"changed\":[{\"key\",\"from\",\"to\"}],")
	p("  \"readability\":[{\"machine\",\"now\",\"why\",\"facts\"}],\"groups\":[{\"sign\",\"change\",\"count\",\"machines\"}],")
	p("  \"summary\":{\"added\",\"removed\",\"changed\",\"unreadable\",\"readable\",\"volatile_skipped\"}}`.")
}

// writeByOutputContract renders §10: the text of a fan-out's result.
func writeByOutputContract(b *strings.Builder, cp ContractParams) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 10. The result of a fan-out: `exec by-output`")
	p("")
	p("Not a census output, but the same grammar, and what an agent reads right after one.")
	p("`hauntty exec --each … \"cmd\"` over %d or more machines prints, without `--json`, one line per", cp.ByOutputMin)
	p("distinct result with the machines that gave it:")
	p("")
	p("```")
	p("[targets=<n> [from=<census file> taken=<t>]]                       (--on / --on-ask / --guests-only)")
	p("# hauntty exec by-output %s targets=<n> ok=<n> failed=<n> unreachable=<n> [skipped=<n>] [queued=<n> waited=<duration>]", cp.ByOutputVersion)
	p("<count>/<targets> unreachable error=<code> reason=<quoted>   on: <machines>")
	p("<count>/<targets> timeout=1 error=guest_deadline reason=<quoted>   on: <machines>")
	p("<count>/<targets> rc=<n> [timeout=1] out=<quoted> [err=<quoted>] [ref=<quoted>]   on: <machines>")
	p("<count>           skipped reason=<quoted>   on: <machines>")
	p("```")
	p("")
	p("- Results are grouped by (`rc`, the whole stdout, the first line of stderr). `out` is the stdout,")
	p("  quoted like any token of a flat line (§2.1): lines are joined by `\\n` inside the quotes, `out=\"\"`")
	p("  is no output. `err` is the first line of stderr.")
	p("- More than %d lines or %d bytes of output are cut: `out=\"…the first lines……(+<n> lines)\"`.", cp.ByOutputMaxLines, cp.ByOutputMaxBytes)
	p("  `--per-machine` prints every machine's own output in full; `ref=` is the `hauntty read` command")
	p("  that reads it, when one session holds it.")
	p("- **A machine that could not be reached is never folded into an `rc`**: `unreachable` lines come")
	p("  first, with the error. A running guest the command could not run in (no agent, exec disabled) is a")
	p("  `skipped` line. Nothing is known about the command's effect on either.")
	p("- A guest whose command did not finish within the deadline has no `rc` (hauntty sends nothing to stop")
	p("  it: it is left running there) and is a failure where the command ran, as a host past it is")
	p("  (`rc=143 timeout=1`): `timeout=1 error=guest_deadline`, counted in `failed`, never `unreachable`.")
	p("- `queued=<n> waited=<duration>`: that many targets waited behind a command already running in")
	p("  their session (`--queue`; `hauntty run` always queues on your own session), the longest for that")
	p("  long. `--json` carries it per row: `queued_behind` (the seq waited for) and `waited_ms`.")
	p("- Then the groups that failed (`rc` not 0, or `timeout=1`), then the ones that succeeded; within")
	p("  each, most machines first. Machine lists are complete and folded as in §2.2.")
	p("- `ok` + `failed` + `unreachable` = `targets`; `--json`'s `summary.failed` is `failed` + `unreachable`.")
	p("- `--json` is one object: `{\"selection\",\"results\":[…],\"groups\":[…],\"skipped\":[…],\"summary\":{…}}`.")
	p("  `results` has one row per machine, keyed `target`; a row's **`stdout` is an array of lines** and")
	p("  `stdout_text` the same lines as one string. `groups` is the text view as data: `{\"rc\",\"stdout\":[…],")
	p("  \"stdout_text\",\"stdout_lines\",\"stderr\",\"count\",\"machines\":[…]}`, or `{\"error_code\",\"error\",…}` with no")
	p("  `rc` for machines that could not be reached.")
	p("- Fewer than %d machines, or `--per-machine`: one block per machine (`== <machine> rc=<n> lines=<n>`,", cp.ByOutputMin)
	p("  then its output).")
}

// writeProfileContract renders §11: the caller profile, and what the agent
// profile guarantees ("agent profile v1").
func writeProfileContract(b *strings.Builder, cp ContractParams) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 11. The caller profile — `agent profile v1`")
	p("")
	p("hauntty decides once per invocation who is calling, and that changes defaults and")
	p("presentation only — never what a command does:")
	p("")
	p("| profile | when (first that applies) | what it is |")
	p("|---|---|---|")
	p("| any | `--profile agent\\|human\\|script`, else `HAUNTTY_PROFILE` | the caller says so |")
	p("| `agent` | `AI_AGENT` or `CLAUDECODE` is set (an agent harness announces itself) | a model reads every byte: lines under contract, bounded, the next step named |")
	p("| `human` | stdout is a terminal | a person |")
	p("| `script` | otherwise | exactly the behaviour before profiles existed, byte for byte |")
	p("")
	p("`hauntty capabilities` prints it in every profile; every `--json` envelope carries `\"profile\"`")
	p("outside the script profile; the first line of `hauntty guide` says which is active and why")
	p("(`profile=agent (AI_AGENT)`). hauntty talking to hauntty (the daemon, a `--self` run) is always `script`.")
	p("")
	p("**An explicit format flag always wins**, in every profile: `--json`, `--raw`, `--flat`, `--tree`,")
	p("`--summary`, `--per-machine`, `--contract`, `--schema` give exactly the shape they always gave, with")
	p("none of what follows — except the budget (2), which in the agent profile still bounds `--flat` and")
	p("`--per-machine`. What the agent profile guarantees for every default output:")
	p("")
	p("1. **Nothing to parse.** Lines in a grammar this document defines:")
	p("   - `exec` on one target: `rc=<n> lines=<n> [stderr=<n>] [timeout=1] [bg=<pid,…>] [cwd=<dir>]")
	p("     [ref=<the read command>]`, then the command's stdout exactly as it printed it (its stderr goes")
	p("     to stderr). `ref=` is there when the output is over the budget.")
	p("   - a fan-out: the by-output view of §10, from 2 targets.")
	p("   - `connect` / `spawn`: `[HAUNTTY_NAME=<name>] HAUNTTY_SID=<sid> [host=<host>] status=<started|reused|spawned>`,")
	p("     one line per session. `kill`: `killed=<name> sid=<sid> host=<user@host> kind=<primary|spawned>")
	p("     daemon=<stopped|running> …`. `wait`: `state=<s> [rc=<n>] [lines=<n> stderr=<n>] [line=<quoted>]")
	p("     [path=<p>] [note=<quoted>]`. `wait --until`: `target=<machine> met=<true|false|unknown> …` per target.")
	p("   - a failure: one line on stderr, `error: <code>: <what happened> — next: <the command that works>`;")
	p("     the exit status is what it always was. (`--json`: the same as `error_code`, `error`, `hint`.)")
	p("2. **Bounded output: never a reason to redirect.** No command prints more than the output budget to")
	p("   stdout — %d KiB by default, `HAUNTTY_OUTPUT_BUDGET=<bytes>` (0 = unbounded). What does not fit is", cp.OutputBudget>>10)
	p("   cut at a line boundary and the last line of the output says how to get the rest without re-running")
	p("   anything: `# cut: <n> more lines — hauntty read …` for an exec, `# cut: <n> more facts — add --ask")
	p("   '<query>' …` for a digest. The digest and `--ask` answers state their size in the header")
	p("   (`lines=<n> bytes=<n>`). `--flat` and `--per-machine` are bounded the same way; `--json` and `--raw`")
	p("   are never cut. Documents (`guide`, `--help`, `--contract`) are never cut.")
	p("3. **The census is the buffer.** `--from last` is the newest census this user saved, and it is the")
	p("   default for `inventory --ask …` with no `--each` / `-s` / `--from` and for `exec --on-ask …` with no")
	p("   `--each` (run through the sessions that took it) — in every profile. The header says which")
	p("   (`saved=`) and how old (`age=`). Refused, with the census call to make, when there is none, when")
	p("   it is older than `--max-age` (1h for a question, 15m for a fan-out), or when a command that may")
	p("   change something (a `run` that is not `--read-only`, an `exec` fan-out) went through one of its")
	p("   sessions after it was taken.")
	p("4. **Whatever stdout is, the output is written to it once**, bounded the same way: a terminal, a")
	p("   pipe, or a regular file — an agent harness captures a command's stdout and stderr into one file on")
	p("   every call. There is still never a reason to redirect: the census is saved, and an answer is asked.")
	p("5. **An output names the next step when there is one that keeps its scope.** The last line of")
	p("   `connect`, a census, an `--ask` answer and a diff is `next: <the following step, with this call's")
	p("   sessions or targets>` — or, once an hour for a caller that has not read it, `next: hauntty guide …`.")
	p("   A `run`, a `--once` answer and a step that would widen the call end without one. One line;")
	p("   `--no-hints` omits it.")
	p("")
	p("**Why lines and not \"the JSON and its schema\".** The JSON outputs and their schemas stay (`--json`;")
	p("`hauntty inventory --schema census|by-fact|ask`, `hauntty exec --schema`): JSON is the right interface")
	p("for a program. But it does not remove a model's turn — the census of a fleet, as JSON, is more than a")
	p("context holds, and querying it takes the same local `jq` or Python call the flat file did. What")
	p("removes the turn is the tool answering the question (`--ask`) in lines that need no parser.")
}

// writeByLineContract renders §12: a fan-out's output, line by line.
func writeByLineContract(b *strings.Builder, cp ContractParams) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 12. A fan-out's output line by line: `exec by-line`")
	p("")
	p("The by-output view (§10) folds machines whose whole output is identical. Outputs that")
	p("are almost identical — the same services everywhere, a few that differ, pids and timestamps — shatter")
	p("it into one group per machine. `hauntty exec --each … --by-line \"cmd\"` applies to command output")
	p("what the census digest applies to facts:")
	p("")
	p("```")
	p("# hauntty exec by-line %s targets=<n> ok=<n> failed=<n> unreachable=<n> [skipped=<n>] [queued=<n> waited=<duration>] view=by-line order=not-preserved [masked=n,s,t] lines=<n>", cp.ByLineVersion)
	p("<count>/<targets> unreachable error=<code> reason=<quoted>   on: <machines>")
	p("<count>/<targets> timeout=1 error=guest_deadline reason=<quoted>   on: <machines>")
	p("# common: <n> lines on all <m> (--common lists them)")
	p("<count>/<of> <line>[   on: <machines> |   except: <machines>]")
	p("<count>           skipped reason=<quoted>   on: <machines>")
	p("```")
	p("")
	p("- Every distinct output line is one line, fewest machines first: `on:` names a minority, `except:`")
	p("  all but a minority, no list is every machine the command ran in (`of`). Such common lines are")
	p("  counted, not listed, unless `--common`. A machine set that repeats is written once and labelled")
	p("  (§2.2.1). `lines=` is the distinct lines, common ones included.")
	p("- A machine's lines are: its exit status as `rc=<n>` (` timeout=1` when it was killed at the")
	p("  deadline), each non-empty line of its stdout, and each line of its stderr behind `err: `.")
	p("- **Order within a machine is not kept** (`order=not-preserved`): the view is a set of lines per")
	p("  machine. `--per-machine` prints each machine's own output in order.")
	p("- **Masking** (`masked=n,s,t`, the default; `--no-mask` turns it off): before lines are compared a")
	p("  full timestamp (ISO 8601, or syslog `Dec  1 09:00:00`) reads `<t>`, a number in a process-id")
	p("  position (`pid=123`, `PID: 123`, `sshd[123]`) reads `<n>`, and a run of blanks (column padding)")
	p("  reads as one space. Nothing else is rewritten: a size, a")
	p("  duration, a count, a port or a version is never masked (`120M` and `9000M` are two lines). The")
	p("  unmasked output is `--per-machine`, `--json` (`results[]`), or `hauntty read`.")
	p("- Machines that could not be reached and guests that were skipped are lines of their own, as in")
	p("  §10: they printed nothing, and nothing is known about them.")
	p("- A machine that printed more than `--max-lines` is named in a closing comment: only the lines")
	p("  that were inlined are compared.")
	p("- **In the agent profile a fan-out picks its view and says which** (`view=` in the header): by")
	p("  output when that gives at most %d groups, by line otherwise. `--by-output`, `--by-line` and", cp.ByOutputAutoMax)
	p("  `--per-machine` always win.")
	p("- `--by-line --json` adds `\"by_line\":{\"lines\":[{\"line\",\"count\",\"of\",\"machines\":[…]}],\"common\":<n>,")
	p("  \"masked\":[…],\"partial\":[…]}` beside `results` — `lines` are the ones not every machine printed.")
}

// writeFillContract renders §13: named answers, and a report written by
// reference.
func writeFillContract(b *strings.Builder, cp ContractParams) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 13. Handles and `hauntty fill`: a report written by reference")
	p("")
	p("Machine names are most of what a fleet report is made of, and copying a list from a")
	p("tool result into an answer is where names are dropped. So an answer has a name, and the tool writes")
	p("the names out.")
	p("")
	p("### 13.1 Handles")
	p("")
	p("- **An answer**: `# [a<n>] <query>   level=…` (§8.2). When a block has several answer lines each is")
	p("  prefixed with its own, `[a<n>.<k>] <count>/<of> <fact>…`; the machines not read are `a<n>.u` (the")
	p("  `unread:`, `unread above:` and `unread (<part>):` lines). With a total line (§8.2) `a<n>` is the")
	p("  total, otherwise the union of its lines. Every answer printed is a new handle.")
	p("- **A proof**: `# [c<n>] …` after `hauntty run --change … --verify`.")
	p("- A handle is a record of what its output printed — the answer's lines and machines, the ones not")
	p("  read and why, when the census behind it was taken — kept in `~/.hauntty/census/handles.json` (the")
	p("  newest %d), numbered under a lock so that two calls never print the same one, and bound to the", cp.HandleKeep)
	p("  caller that made it: another caller's handle is refused by name. `hauntty inventory --handles`")
	p("  lists yours; `--ask --json` carries `\"handle\"` per answer.")
	p("- As a target of `ask`, `run`, `fill` or `changed`, a handle of your own from a census younger than")
	p("  15m is accepted when it names a list of machines: `{{a<n>}}`, a line of it `{{a<n>.<k>}}`, a proof")
	p("  `{{c<n>}}` (the machines it changed) and its other lists `{{c<n>.failed}}`, `{{c<n>.unchanged}}`,")
	p("  `{{c<n>.u}}`. Another form (`{{c<n>.proof}}`) is refused with the forms that are lists. Its machines")
	p("  are taken literally (a domain named `web*` is that domain) through the targets that reached their")
	p("  hosts; with a proof as the targets, a bare `--verify` checks the proof's query.")
	p("- A set label of the by-fact text (`[S<n>]`, §2.2.1) and a row of the class table (`[r<n>]`) name")
	p("  machines within one output. They are not handles: nothing records them, and no later call reads them.")
	p("")
	p("### 13.2 `hauntty fill [<targets> | --from FILE|last] <template> [-o <out>]`")
	p("")
	p("Copies a text file, replacing each `{{…}}`:")
	p("")
	p("| Reference | Becomes |")
	p("|---|---|")
	p("| `{{a1}}` | the machines of that answer, `, `-separated |")
	p("| `{{a1.count}}` · `{{a1.of}}` | how many · of how many read |")
	p("| `{{a1.line}}` | the answer line as `--ask` prints it (`<count>/<of> <fact>   on: …`) |")
	p("| `{{a1.u}}` · `{{a1.u.count}}` | the machines not read, for any reason — at all, above, or for the part asked (never part of the answer) · how many |")
	p("| `{{a1.md}}` | a Markdown block: the count, the machines (folded above 12), the not-checked line; a table for an answer by value |")
	p("| `{{a1.2}}` · `{{a1.2.count}}` · `{{a1.2.line}}` | the same, for the 2nd line of the answer |")
	p("| `{{c1}}` · `{{c1.proof}}` · `{{c1.failed}}` · `{{c1.unchanged}}` · `{{c1.u}}` · `{{c1.md}}` | a proof: the machines it changed · its lines · not verified because the command failed or did not run · unchanged · not read |")
	p("| `{{ask: <query>}}` · `{{ask.count: <query>}}` · `{{ask.u: <query>}}` … | the query of §8 evaluated right there: with targets, about their list, as `hauntty ask` answers; without, on your newest saved census (or `--from <file>`) at its default level; every form above |")
	p("")
	p("- `--names short` (default) drops the host part when every machine of the list shares it")
	p("  (`vm-008, vm-046`); `full` never does (`hv1/vm-008, hv2/vm-046`); `folded` is the tool's own form")
	p("  (`hv1/vm-{008,012}`, space-separated).")
	p("- **It fails closed.** An unknown handle or another caller's, a set label (`{{S3}}`, `{{r1}}`), a form that does not exist, a query that does not")
	p("  parse or asks for a facet the census did not collect: the whole fill fails (`error_code")
	p("  fill_failed`), every such reference is named with its line number, and nothing is written.")
	p("  `--check` validates and writes nothing.")
	p("- Text that is not a reference is copied byte for byte. The same template on the same census gives")
	p("  the same bytes.")
	p("- It prints one line, `filled <n> references, <bytes> bytes → <out>` (to stderr when the text goes to")
	p("  stdout), and no `next:` line: it is the last step.")
}

// writeClassContract renders §14: the class table.
func writeClassContract(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 14. The class table: `census by-class`")
	p("")
	p("`hauntty inventory … --by-class` (live, `--from <file>`, `--from last`) is the census by")
	p("column: per kind the distinct value sets that occur — classes, each defined once behind a code — then")
	p("one row per distinct combination of classes with the machines that have it. Every machine read is in")
	p("exactly one row, so the table holds the whole per-machine picture and names each machine once. It is")
	p("an additional view: the by-fact digest stays the default.")
	p("")
	p("```")
	p("# hauntty census by-class %s taken=<t> machines=<n> read=<n> unread=<n> level=<level> kinds=<k,…> [values=<kind>:<projection>,…] [allowed=<n> agreement=<name>] rows=<n>|per-machine|per-kind saved=<file|->", byClassVersion)
	p("# <kind>: <n> classes (<what a value is>)")
	p("<code> = <value> <value>… | (none)   [<machines in the class>]")
	p("# machines: <n> read in <n> classes, each machine once (most machines first)")
	p("[r<i>] <count>  <code> <code>…   <machines>")
	p("unread: <n>   <machines>   (not in any class: not read)")
	p("```")
	p("")
	p("- **Kind letters are fixed** and do not change without a new version of the view:")
	p("  `P` port, `C` ctr, `U` unit, `K` pkg, `E` kerr, `V` vm, `H` health, `G` gpu.")
	p("  A code is the letter and a number, numbered by descending machine count within the kind (`P0` is")
	p("  the most common port set; ties by value).")
	p("  **Codes are valid only within the output that defines them.** A code names a set; a value inside a")
	p("  definition is always written literally.")
	p("- **Values** (the default projection first; `--values <kind>:<projection>`, or bare when one kind shown")
	p("  has it; an unknown one is refused with the valid ones; the header states a non-default one):")
	for _, ck := range classKinds {
		p("  - `%s` — %s: `%s`", ck.Kind, ck.What, strings.Join(ck.Projections, "` | `"))
	}
	p("  A port value is `<port>/<process>`, or `ctr:<name>` when one of the machine's containers publishes")
	p("  it (§4, the derived `ctr` field); TCP only. A rootless container is `<name>(user:<owner>)`. A")
	p("  package inside a container (`<name>=<version>@<ctr>`) is included only with `--all`. A vm value is")
	p("  `<state>:<count>`. `health` and `gpu` contribute their flags, never a reading: a number that")
	p("  differs on every machine is not a class — a reading is a distribution line (`# health load1: min …")
	p("  median … p95 … max … (<machine>)`). A kernel error text is cut to %d bytes in a definition and", kerrCut)
	p("  given in full under `# kerr texts cut above, in full:`.")
	p("- `--kinds port[,ctr,…]` limits the columns (default: every kind that has a line at the level).")
	p("- **Rows**: most machines first, ties by code order. `[r<i>]` names the row within this output (§13.1:")
	p("  it is not kept). Machine lists are folded by prefix as in §2.2, plus ranges for three or more consecutive")
	p("  numbers of the same width: `hv1/vm-{004-009,012}` is vm-004 … vm-009 and vm-012. The range form is")
	p("  also read wherever folded names are (`--on`, `--vm-match`, `hauntty fill`). `--full-names` writes")
	p("  every name out.")
	p("- `--per-machine`: after the definitions, one line per read machine instead of rows — `<machine>")
	p("  <code> <code>…`, sorted, greppable (`rows=per-machine`).")
	p("- **Unread and shut-off machines are in no class.** They are listed once, last. A part of the census")
	p("  that could not be read on a read machine (a blind line, or a facet missing on it) is the value")
	p("  `(not read)` in its kind: such a machine is never in the class `(none)`.")
	p("- `--agree`: the values an agreement's `allow` rules match are left out of the definitions (what is")
	p("  normal is not a class); the header says how many lines, and which agreement (`allowed=<n>")
	p("  agreement=<name>`).")
	p("- The `port` projection is the port number of every listener, a published one included.")
	p("- When the rows would not fit the output budget (a fleet where nearly every machine is its own")
	p("  combination) the header says `rows=per-kind` and each class definition carries its machines")
	p("  instead: `<code> = <values>   [<n>]   <machines>` — a name once per kind, not once per fact.")
	p("- `--json`: `{\"level\",\"machines\",\"read\",\"order\":[kind…],\"kinds\":{\"port\":[{\"code\",\"values\":[…],\"count\"}]},")
	p("  \"rows\":[{\"handle\",\"classes\":{\"port\":\"P0\",…},\"machines\":[…]}],\"unread\":[…]}` — full names, texts")
	p("  whole; schema `hauntty inventory --schema by-class`.")
	p("- A question about one kind across the fleet is still `--ask` (§8): never add up rows by hand.")
}

// writeAgreeContract renders §15: agreements.
func writeAgreeContract(b *strings.Builder) {
	p := func(format string, a ...any) { fmt.Fprintf(b, format+"\n", a...) }
	p("## 15. Agreements: what the operator has declared normal (`agreements v1`)")
	p("")
	p("An agreement is a file of rules, one per line, each a verb and a query of §8.1")
	p("(positive, without `by`); `#` starts a comment:")
	p("")
	p("```")
	p("allow  <query>     matching lines are normal: not listed in the digest")
	p("every  <query>     normal when a machine has a matching line: the machines that do not are listed")
	p("no     <query>     normal when no line matches: the lines and machines that do are listed")
	p("```")
	p("")
	p("- `--agree <file>` (repeatable); with none, `~/.hauntty/agreements/default` when it exists;")
	p("  `--no-agree` ignores them all. A rule that does not parse fails the call before any probe")
	p("  (`error_code agreement_invalid`) with the file, the line number and the corrected line.")
	p("- On a live census the `every` and `no` rules imply the facets they need, as a question does:")
	p("  the agreement is also the list of what to collect. On a saved census that did not collect what a")
	p("  rule is about (a unit not asked with `--unit`, a package, kernel errors), the rule is not judged —")
	p("  neither holding nor broken — `not judged: <verb> <query> — this census did not collect <what>`, and")
	p("  the call exits 1 (`not_judged` in the JSON verdict).")
	p("- **The default by-fact text then opens with the verdict**, right after its header:")
	p("")
	p("```")
	p("# agreements: <name> (<n> rules) at level=<level> — <n> hold on all <m> read machines[; <n> broken (below)][; <n> unread not judged]")
	p("broken: <verb> <query>")
	p(" <count>/<of> <fact>   on: <machines>")
	p("not judged: <verb> <query> — this census did not collect <what>")
	p("unread: <n>   <machines>   (not judged by any rule: say so)")
	p("# not covered by any rule:")
	p("<the digest of §2.2, without the lines a rule covers>")
	p("```")
	p("")
	p("  A broken `no` rule lists the matching lines with their machines; a broken `every` rule one line,")
	p("  `not <query>`, with the machines that have no matching line. A rule that holds is not printed.")
	p("- Rules are judged at one level — the deepest with three machines or more, as an answer (§8.2) — and")
	p("  **a machine that was not read is never judged**: it is in no verdict, and is named once.")
	p("- **Covered** (left out of what follows the verdict): a line a rule's query matches; and, for an")
	p("  `every` / `no` rule that names its subject (`every unit system x.service state=active`), every")
	p("  line of that subject. The totals and the `# <kind>:` summary lines are of the whole census.")
	p("- `--ask` with an agreement leaves the lines an `allow` rule matches out of an answer and says how")
	p("  many, by which rule (`# note: <n> matching line(s) left out: allowed by <file> line <n> (<rule>)`).")
	p("  A `not` query is always answered on the whole census.")
	p("- `--all`, `--flat`, `--by-class` and the census JSON are not changed by an agreement.")
	p("- `--by-fact --json` gains `\"agreements\":{\"file\",\"level\",\"read\",\"unread\":[…],\"rules\":[{\"verb\",\"query\",")
	p("  \"holds\",\"broken\":[{\"fact\",\"count\",\"of\",\"machines\"}],\"allowed\",\"not_judged\"}],\"uncovered\":[…]}`; schema")
	p("  `hauntty inventory --schema agreements`.")
	p("- `--agree-init` writes a starting file from a census (to `--agree <file>`, else the default): one")
	p("  `allow` per port, unit or container line that every read machine has. It never replaces a file.")
	p("  **The tool never writes or widens an agreement on its own, and never treats \"most machines do")
	p("  it\" as one.**")
}

// readAsList is every key askReadAs reads as another, with the key it is
// read as, in kind and key order: `count port` → `count port.tcp`.
func readAsList() string {
	var out []string
	for _, kind := range slices.Sorted(maps.Keys(askReadAs)) {
		for _, from := range slices.Sorted(maps.Keys(askReadAs[kind])) {
			out = append(out, fmt.Sprintf("`%s %s` → `%s %s`", kind, from, kind, askReadAs[kind][from].to))
		}
	}
	return strings.Join(out, ", ")
}
