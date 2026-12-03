// Package census turns a census into what is read from it. A census is
// what package daemon collects on a host and its guests
// (protocol.InventoryInfo), or a fleet of them (Fleet); this package holds
// everything the client derives from one: the flat view and its grammar,
// the by-fact view, the summary, the diff of two censuses, the class table,
// the answers to --ask queries, the operator's agreements, and the contract
// registry from which the census data contract (docs/census-contract.md)
// and the JSON Schemas (docs/schema/) are generated.
//
// It is named for what it is about, not for a verb: the collectors that
// take a census live in package daemon, and the verbs that ask for one,
// save it and print it live in package cli. This package links neither.
// What it shares with the collectors (the tiers a guest was censused by,
// the trust kinds of a guest binary, the parts a census can be narrowed
// to, the rule that derives visibility from the sources, the unit and
// package name rules) is the census vocabulary of package protocol, which
// both sides import. Every function here is a function of a census and
// explicit options, so a view can be tested against a fixture, and the
// same view is what `inventory`, `ask`, `fill`, `changed` and a fan-out
// print.
//
// What this package must never do:
//
//   - import package daemon, cli, sshx or cobra, open a socket, run a
//     command, or read or write a file. A caller hands it a census (Doc,
//     DecodeDoc) and an io.Writer; where the census came from, where it is
//     saved and which flags shaped it are the caller's
//     (TestCensusReadsNothing, and TestCensusLinksNothing over every package
//     it links);
//   - read a package-level variable that a caller sets. What a call
//     depends on is in its arguments: the header of a call that answered
//     from a saved census is in Doc, the agent profile's layout in
//     FactOpts, the numbers the contract states about the client in
//     ContractParams;
//   - report a machine that was not read as having nothing. A view names
//     what it could not read (blind lines, unread machines, parts not
//     read), and an answer counts a machine only when the part of it the
//     query is about was read.
//
// Invariants:
//
//   - The flat and by-fact formats, the answers and the JSON outputs are a
//     contract (ADR-0009). They are generated from one registry
//     (contract.go), and within v1 the registry only grows: renaming,
//     removing or reordering a field is v2. The tests regenerate the
//     contract document, the schemas and the golden files under testdata/
//     and fail when any of them is stale.
//   - The $defs keys of the published schemas are part of them: a type's
//     key does not follow a rename of the type (defKeys, schema.go).
//   - The text views are bounded by construction: machine lists are folded,
//     common facts are counted and not listed, and what was cut says how to
//     get it.
package census
