// Package censustest holds the census fixtures and checks that the tests of
// package census and of package cli share: the synthetic fleets (two
// hypervisors of numbered guests, built in code, nothing copied from a real
// host), the flat, facet and health fixtures, the golden-file comparison
// behind -update, and the validator of the published JSON Schemas.
//
// It is imported by tests only, and so is never linked into the hauntty
// binary (`go list -deps .` from the module root does not list it).
//
// What this package must never do:
//
//   - import package census or cli. The tests of package census are in
//     that package, and an import of census here would be a cycle; what is
//     built from a census type (a Fleet, a Doc, a query) stays a small
//     helper in each test package, on top of the machines built here;
//   - hold a value a test sets. Every fixture is built fresh on each call,
//     so a test may change what it gets.
//
// It imports package daemon for one value, the health thresholds a census
// carries (HealthFixture): they are the daemon's, beside the comparisons
// that use them, and a fixture that states them itself could drift from
// what a census really carries.
package censustest
