// Package redfish reads a server's baseboard management controller (BMC)
// over its Redfish service (DMTF DSP0266) and turns what it serves into a
// hardware and firmware inventory: `hauntty bmc`.
//
// The client (client.go) authenticates with HTTP Basic on each request,
// verifies or pins the BMC's TLS certificate, and follows redirects only on
// the same host and port. The crawl (crawl.go) walks the resource tree from
// the service root, one request at a time, within a budget of requests,
// bytes and time. The report (report.go, parts.go) normalises the resources
// by their @odata.type into parts, firmware rows and BIOS settings, and
// records every resource that could not be read as a blind spot.
//
// What this package must never do:
//
//   - send any request but GET. Nothing it sends may power, reset, flash,
//     clear a log or change a setting on the BMC or the server, so it can be
//     pointed at a production server with an administrator's account. The
//     transport refuses any other method before a byte is sent
//     (getOnlyTransport), no path under /Actions/ is requested, no Redfish
//     session is created (that is a POST, and leaves state on the BMC), and
//     TestNoWriteMethodInSource keeps the write methods' names out of the
//     package;
//   - send the credentials anywhere but the address it was given, or over
//     anything but TLS: http:// is refused and a redirect to another host or
//     port is not followed;
//   - put the credentials in an error, a warning or the report;
//   - report an empty list for something it could not read. A resource that
//     answered 401/403, failed, or was cut by a budget is a blind spot, and
//     Report.Complete is false; except a vendor (/Oem/) resource that
//     answered 401/403, which is a blind spot and a warning (the standard
//     inventory does not depend on it).
//
// It knows nothing of sessions, daemons or the census: package cli runs it
// in-process or in a staged binary on a vantage host (ADR-0005).
package redfish
