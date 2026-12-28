package redfish

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeBMC is a stand-in Redfish service over TLS. It serves a fixed tree,
// requires Basic auth for everything but the service root, and records every
// request it receives (method, path, whether it carried credentials).
type fakeBMC struct {
	t    *testing.T
	srv  *httptest.Server
	tree map[string]any // path (with query, if any) → body

	mu       sync.Mutex
	requests []fakeReq

	user, pass string
	status     map[string]int                                    // path → status to answer instead of the body
	headers    map[string]http.Header                            // path → extra response headers
	hook       func(w http.ResponseWriter, r *http.Request) bool // handled: true
}

type fakeReq struct {
	Method, Path string
	Auth         bool
}

const fakeUser, fakePass = "ops", "s3cret-Pa55:with:colons"

func newFakeBMC(t *testing.T, tree map[string]any) *fakeBMC {
	t.Helper()
	f := &fakeBMC{t: t, tree: tree, user: fakeUser, pass: fakePass, status: map[string]int{}, headers: map[string]http.Header{}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are what some tests are about
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeBMC) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if r.URL.RawQuery != "" {
		p += "?" + r.URL.RawQuery
	}
	u, pw, ok := r.BasicAuth()
	f.mu.Lock()
	f.requests = append(f.requests, fakeReq{Method: r.Method, Path: p, Auth: ok})
	f.mu.Unlock()
	if f.hook != nil && f.hook(w, r) {
		return
	}
	for k, vs := range f.headers[p] {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if p != Root && (!ok || u != f.user || pw != f.pass) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"authentication required"}}`))
		return
	}
	if st, ok := f.status[p]; ok {
		w.WriteHeader(st)
		_, _ = w.Write([]byte(`{"error":{"message":"refused by the fake","@Message.ExtendedInfo":[{"Message":"insufficient privileges"}]}}`))
		return
	}
	body, ok := f.tree[p]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// addr is the fake's host:port, as `hauntty bmc` takes it.
func (f *fakeBMC) addr() string { return strings.TrimPrefix(f.srv.URL, "https://") }

// pin is the fake's certificate, as --pin takes it.
func (f *fakeBMC) pin() string {
	sum := sha256.Sum256(f.srv.Certificate().Raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (f *fakeBMC) reqs() []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReq(nil), f.requests...)
}

func (f *fakeBMC) requested(path string) bool {
	for _, r := range f.reqs() {
		if r.Path == path {
			return true
		}
	}
	return false
}

func link(p string) map[string]any { return map[string]any{"@odata.id": p} }

func members(ps ...string) []any {
	out := make([]any, len(ps))
	for i, p := range ps {
		out[i] = link(p)
	}
	return out
}

func coll(id string, ps ...string) map[string]any {
	return map[string]any{"@odata.id": id, "@odata.type": "#Collection.Collection", "Members": members(ps...), "Members@odata.count": len(ps)}
}

// fixtureTree is a small server in the public cast: one system with a blank
// FRU, two DIMM slots (one empty), a drive, a GPU with two functions, the
// firmware inventory, BIOS settings with one pending change, a log with
// entries, a fan header with nothing on it, and the paths a crawl must
// never request (an action target, the schema store, log entries,
// secure-boot signatures).
func fixtureTree() map[string]any {
	const r = Root
	blank := "                                "
	return map[string]any{
		r: map[string]any{"@odata.id": r, "@odata.type": "#ServiceRoot.v1_7_0.ServiceRoot", "Vendor": "Example", "Product": "Example Redfish",
			"RedfishVersion": "1.11.0", "UUID": "11aa22bb-0000-4000-8000-000000000001",
			"Systems": link(r + "/Systems"), "Chassis": link(r + "/Chassis"), "Managers": link(r + "/Managers"),
			"UpdateService": link(r + "/UpdateService"), "JsonSchemas": link(r + "/JsonSchemas")},
		r + "/JsonSchemas": coll(r+"/JsonSchemas", r+"/JsonSchemas/Memory"),
		r + "/Systems":     coll(r+"/Systems", r+"/Systems/node01"),
		r + "/Systems/node01": map[string]any{"@odata.id": r + "/Systems/node01", "@odata.type": "#ComputerSystem.v1_15_0.ComputerSystem",
			"Id": "node01", "Name": "System", "Manufacturer": blank, "Model": blank, "SerialNumber": blank,
			"UUID": "22BB33CC-0000-4000-8000-000000000002", "BiosVersion": "1.2.3", "PowerState": "On",
			"Status":            map[string]any{"State": "Enabled", "Health": "OK"},
			"Memory":            link(r + "/Systems/node01/Memory"),
			"Processors":        link(r + "/Systems/node01/Processors"),
			"Storage":           link(r + "/Systems/node01/Storage"),
			"Bios":              link(r + "/Systems/node01/Bios"),
			"SecureBoot":        link(r + "/Systems/node01/SecureBoot"),
			"LogServices":       link(r + "/Systems/node01/LogServices"),
			"@Redfish.Settings": map[string]any{"SettingsObject": link(r + "/Systems/node01/SD")},
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
				"target": r + "/Systems/node01/Actions/ComputerSystem.Reset", "@odata.id": r + "/Systems/node01/Actions/ComputerSystem.Reset"}}},
		r + "/Systems/node01/SD":         map[string]any{"@odata.id": r + "/Systems/node01/SD", "@odata.type": "#ComputerSystem.v1_15_0.ComputerSystem", "Id": "SD"},
		r + "/Systems/node01/Processors": coll(r+"/Systems/node01/Processors", r+"/Systems/node01/Processors/CPU0"),
		r + "/Systems/node01/Processors/CPU0": map[string]any{"@odata.id": r + "/Systems/node01/Processors/CPU0", "@odata.type": "#Processor.v1_10_0.Processor",
			"Id": "CPU0", "Name": "CPU0", "Manufacturer": "Example CPU Co", "Model": "Example 16-Core", "TotalCores": 16, "TotalThreads": 32,
			"ProcessorType": "CPU", "ProcessorId": map[string]any{"MicrocodeInfo": "0x0a0b0c0d"},
			"Status": map[string]any{"State": "Enabled", "Health": "OK"}},
		r + "/Systems/node01/Memory": coll(r+"/Systems/node01/Memory", r+"/Systems/node01/Memory/DIMM0", r+"/Systems/node01/Memory/DIMM1"),
		r + "/Systems/node01/Memory/DIMM0": map[string]any{"@odata.id": r + "/Systems/node01/Memory/DIMM0", "@odata.type": "#Memory.v1_10_0.Memory",
			"Id": "DIMM0", "Name": "DIMM0", "DeviceLocator": "P0_CHA_DIM0", "Manufacturer": "Example RAM", "PartNumber": "EX-16G   ",
			"SerialNumber": "SN-0001", "CapacityMiB": 16384, "OperatingSpeedMhz": 4800, "Status": map[string]any{"State": "Enabled", "Health": "OK"}},
		r + "/Systems/node01/Memory/DIMM1": map[string]any{"@odata.id": r + "/Systems/node01/Memory/DIMM1", "@odata.type": "#Memory.v1_10_0.Memory",
			"Id": "DIMM1", "Name": "DIMM1", "DeviceLocator": "P0_CHB_DIM0", "Manufacturer": "Unknown", "PartNumber": "Unknown",
			"SerialNumber": "Unknown", "CapacityMiB": 0, "Status": map[string]any{"State": "Absent"}},
		r + "/Systems/node01/Storage": coll(r+"/Systems/node01/Storage", r+"/Systems/node01/Storage/S0"),
		r + "/Systems/node01/Storage/S0": map[string]any{"@odata.id": r + "/Systems/node01/Storage/S0", "@odata.type": "#Storage.v1_9_0.Storage",
			"Drives": members(r + "/Systems/node01/Storage/S0/Drives/D0")},
		r + "/Systems/node01/Storage/S0/Drives/D0": map[string]any{"@odata.id": r + "/Systems/node01/Storage/S0/Drives/D0", "@odata.type": "#Drive.v1_9_0.Drive",
			"Id": "D0", "Name": "M.2#1", "Model": "Example NVMe 1TB", "Manufacturer": "N/A", "SerialNumber": "SN-0002", "Revision": "NVMe Spec v2.0",
			"CapacityBytes": 1000204886016, "Protocol": "NVMe", "Status": map[string]any{"State": "Enabled", "Health": "OK"}},
		r + "/Systems/node01/Bios": map[string]any{"@odata.id": r + "/Systems/node01/Bios", "@odata.type": "#Bios.v1_1_0.Bios",
			"AttributeRegistry": "ExampleRegistry", "Attributes": map[string]any{"FanFloor": 60, "SRIOV": "Enabled"},
			"@Redfish.Settings": map[string]any{"SettingsObject": link(r + "/Systems/node01/Bios/SD")}},
		r + "/Systems/node01/Bios/SD": map[string]any{"@odata.id": r + "/Systems/node01/Bios/SD", "@odata.type": "#Bios.v1_1_0.Bios",
			"Attributes": map[string]any{"FanFloor": 30, "SRIOV": "Enabled"}},
		r + "/Systems/node01/SecureBoot": map[string]any{"@odata.id": r + "/Systems/node01/SecureBoot", "@odata.type": "#SecureBoot.v1_1_0.SecureBoot",
			"SecureBootEnable": false, "SecureBootCurrentBoot": "Disabled",
			"SecureBootDatabases": link(r + "/Systems/node01/SecureBoot/SecureBootDatabases")},
		r + "/Systems/node01/SecureBoot/SecureBootDatabases": coll(r+"/Systems/node01/SecureBoot/SecureBootDatabases", r+"/Systems/node01/SecureBoot/SecureBootDatabases/dbx"),
		r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx": map[string]any{"@odata.id": r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx",
			"@odata.type": "#SecureBootDatabase.v1_0_0.SecureBootDatabase", "Signatures": link(r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx/Signatures")},
		r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx/Signatures": map[string]any{
			"@odata.id": r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx/Signatures", "@odata.type": "#SignatureCollection.SignatureCollection",
			"Members": members(r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx/Signatures/1"), "Members@odata.count": 430,
			"Members@odata.nextLink": r + "/Systems/node01/SecureBoot/SecureBootDatabases/dbx/Signatures?$skip=1"},
		r + "/Systems/node01/LogServices": coll(r+"/Systems/node01/LogServices", r+"/Systems/node01/LogServices/SEL"),
		r + "/Systems/node01/LogServices/SEL": map[string]any{"@odata.id": r + "/Systems/node01/LogServices/SEL", "@odata.type": "#LogService.v1_1_3.LogService",
			"Name": "IPMI SEL", "LogEntryType": "SEL", "MaxNumberOfRecords": 4096, "ServiceEnabled": true,
			"Entries": link(r + "/Systems/node01/LogServices/SEL/Entries"),
			"Actions": map[string]any{"#LogService.ClearLog": map[string]any{"target": r + "/Systems/node01/LogServices/SEL/Actions/LogService.ClearLog"}}},
		r + "/Systems/node01/LogServices/SEL/Entries": map[string]any{"@odata.id": r + "/Systems/node01/LogServices/SEL/Entries",
			"@odata.type": "#LogEntryCollection.LogEntryCollection", "Members@odata.count": 202,
			"Members":                members(r + "/Systems/node01/LogServices/SEL/Entries/1"),
			"Members@odata.nextLink": r + "/Systems/node01/LogServices/SEL/Entries?$skip=1"},
		r + "/Systems/node01/LogServices/SEL/Entries/1": map[string]any{"@odata.id": r + "/Systems/node01/LogServices/SEL/Entries/1", "@odata.type": "#LogEntry.v1_4_3.LogEntry", "Message": "a log line"},
		r + "/Chassis": coll(r+"/Chassis", r+"/Chassis/node01"),
		r + "/Chassis/node01": map[string]any{"@odata.id": r + "/Chassis/node01", "@odata.type": "#Chassis.v1_15_0.Chassis", "Id": "node01",
			"Name": "Chassis", "ChassisType": "RackMount", "Manufacturer": "Example Boards", "Model": "EX-1U", "SerialNumber": "SN-0003",
			"PCIeDevices": link(r + "/Chassis/node01/PCIeDevices"), "Thermal": link(r + "/Chassis/node01/Thermal")},
		r + "/Chassis/node01/PCIeDevices": coll(r+"/Chassis/node01/PCIeDevices", r+"/Chassis/node01/PCIeDevices/00_41_00"),
		r + "/Chassis/node01/PCIeDevices/00_41_00": map[string]any{"@odata.id": r + "/Chassis/node01/PCIeDevices/00_41_00", "@odata.type": "#PCIeDevice.v1_9_0.PCIeDevice",
			"Id": "00_41_00", "Name": "00_41_00", "DeviceType": "MultiFunction",
			"PCIeInterface": map[string]any{"PCIeType": "Gen5", "LanesInUse": 16, "MaxPCIeType": "Gen5", "MaxLanes": 16},
			"PCIeFunctions": link(r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions")},
		r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions": coll(r+"/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions",
			r+"/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/0", r+"/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/1"),
		r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/0": map[string]any{"@odata.id": r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/0",
			"@odata.type": "#PCIeFunction.v1_2_3.PCIeFunction", "Id": "0", "FunctionId": 0, "VendorId": "0x10DE", "DeviceId": "0x2BB4", "DeviceClass": "DisplayController"},
		r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/1": map[string]any{"@odata.id": r + "/Chassis/node01/PCIeDevices/00_41_00/PCIeFunctions/1",
			"@odata.type": "#PCIeFunction.v1_2_3.PCIeFunction", "Id": "1", "FunctionId": 1, "VendorId": "0x10DE", "DeviceId": "0x22E8", "DeviceClass": "MultimediaController"},
		r + "/Chassis/node01/Thermal": map[string]any{"@odata.id": r + "/Chassis/node01/Thermal", "@odata.type": "#Thermal.v1_7_0.Thermal",
			"Fans": []any{
				map[string]any{"Name": "FAN1", "Reading": 1680, "ReadingUnits": "RPM", "Status": map[string]any{"State": "Enabled", "Health": "OK"}},
				map[string]any{"Name": "FAN2", "Reading": nil, "ReadingUnits": "RPM", "Status": map[string]any{"State": "Absent"}}},
			"Temperatures": []any{map[string]any{"Name": "CPU", "ReadingCelsius": 41, "Status": map[string]any{"State": "Enabled", "Health": "OK"}}}},
		r + "/Managers": coll(r+"/Managers", r+"/Managers/bmc"),
		r + "/Managers/bmc": map[string]any{"@odata.id": r + "/Managers/bmc", "@odata.type": "#Manager.v1_13_0.Manager", "Id": "bmc", "Name": "Manager",
			"ManagerType": "BMC", "FirmwareVersion": "2.0.1", "Model": "EX-BMC"},
		r + "/UpdateService": map[string]any{"@odata.id": r + "/UpdateService", "@odata.type": "#UpdateService.v1_8_0.UpdateService",
			"FirmwareInventory": link(r + "/UpdateService/FirmwareInventory")},
		r + "/UpdateService/FirmwareInventory": coll(r+"/UpdateService/FirmwareInventory", r+"/UpdateService/FirmwareInventory/BMC", r+"/UpdateService/FirmwareInventory/CPLD"),
		r + "/UpdateService/FirmwareInventory/BMC": map[string]any{"@odata.id": r + "/UpdateService/FirmwareInventory/BMC",
			"@odata.type": "#SoftwareInventory.v1_2_3.SoftwareInventory", "Id": "BMC", "Name": "BMC", "Version": "2.0.1", "Updateable": true},
		r + "/UpdateService/FirmwareInventory/CPLD": map[string]any{"@odata.id": r + "/UpdateService/FirmwareInventory/CPLD",
			"@odata.type": "#SoftwareInventory.v1_2_3.SoftwareInventory", "Id": "CPLD", "Name": "CPLD", "Version": "0.06", "Updateable": true},
	}
}
