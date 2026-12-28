package redfish

import (
	"strings"
	"testing"
	"time"
)

// fullTree is fixtureTree with every other kind the normaliser knows: the
// manager's NICs, protocols, accounts, certificates and host interface; a
// storage controller, a volume, a power resource with supplies and
// voltages, the newer per-resource power supply, fan and sensor schemas,
// PCIe slots (one label served twice), a network adapter with a port and a
// function, a USB controller and port, a graphics controller, an
// accelerator, and a vendor resource that names a physical thing.
func fullTree(now time.Time) map[string]any {
	const r = Root
	t := fixtureTree()
	sys, ch, mgr := r+"/Systems/node01", r+"/Chassis/node01", r+"/Managers/bmc"
	obj := func(id, typ string, kv ...any) map[string]any {
		m := map[string]any{"@odata.id": id, "@odata.type": "#" + typ + ".v1_0_0." + typ}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	ok := map[string]any{"State": "Enabled", "Health": "OK"}

	// The manager: its clock reads UTC but is labelled -04:00.
	m := t[mgr].(map[string]any)
	m["DateTime"] = now.UTC().Format("2006-01-02T15:04:05") + "-04:00"
	m["UUID"] = "11aa22bb-0000-4000-8000-0000000000aa"
	m["EthernetInterfaces"] = link(mgr + "/EthernetInterfaces")
	m["NetworkProtocol"] = link(mgr + "/NetworkProtocol")
	m["HostInterfaces"] = link(mgr + "/HostInterfaces")
	m["Oem"] = map[string]any{"Vendor": link(r + "/Oem/Vendor/Board")}
	t[mgr+"/EthernetInterfaces"] = coll(mgr+"/EthernetInterfaces", mgr+"/EthernetInterfaces/eth0")
	t[mgr+"/EthernetInterfaces/eth0"] = obj(mgr+"/EthernetInterfaces/eth0", "EthernetInterface", "Id", "eth0", "Name", "eth0",
		"MACAddress", "02:00:00:00:00:01", "PermanentMACAddress", "02:00:00:00:00:02", "LinkStatus", "LinkUp", "SpeedMbps", 1000,
		"InterfaceEnabled", true, "HostName", "node01-bmc", "FQDN", "node01-bmc.infra.example",
		"IPv4Addresses", []any{map[string]any{"Address": "192.0.2.16", "SubnetMask": "255.255.255.0", "AddressOrigin": "DHCP"}, map[string]any{"Address": "0.0.0.0"}},
		"IPv6Addresses", []any{map[string]any{"Address": "fe80::1", "PrefixLength": 64}, map[string]any{"Address": "::"}},
		"VLAN", map[string]any{"VLANId": 0})
	t[mgr+"/NetworkProtocol"] = obj(mgr+"/NetworkProtocol", "ManagerNetworkProtocol", "HostName", "node01-bmc",
		"HTTPS", map[string]any{"ProtocolEnabled": true, "Port": 443}, "HTTP", map[string]any{"ProtocolEnabled": false, "Port": 80},
		"IPMI", map[string]any{"ProtocolEnabled": true, "Port": 623}, "NTP", map[string]any{"ProtocolEnabled": false, "NTPServers": []any{"pool.infra.example"}},
		"HTTPS_Certs", map[string]any{"Certificates": link(mgr + "/NetworkProtocol/HTTPS/Certificates")})
	t[mgr+"/NetworkProtocol/HTTPS/Certificates"] = coll(mgr+"/NetworkProtocol/HTTPS/Certificates", mgr+"/NetworkProtocol/HTTPS/Certificates/1")
	t[mgr+"/NetworkProtocol/HTTPS/Certificates/1"] = obj(mgr+"/NetworkProtocol/HTTPS/Certificates/1", "Certificate",
		"Subject", map[string]any{"CommonName": "node01-bmc"}, "Issuer", map[string]any{"Organization": "Example CA"},
		"ValidNotBefore", "2021-4-16T0:0:0+00:00", "ValidNotAfter", "2031-04-14T00:00:00Z", "CertificateType", "PEM", "KeyUsage", []any{"KeyEncipherment"})
	t[mgr+"/HostInterfaces"] = coll(mgr+"/HostInterfaces", mgr+"/HostInterfaces/Self")
	t[mgr+"/HostInterfaces/Self"] = obj(mgr+"/HostInterfaces/Self", "HostInterface", "Id", "Self", "Name", "Host Interface",
		"HostInterfaceType", "NetworkHostInterface", "InterfaceEnabled", true, "AuthenticationModes", []any{"BasicAuth"},
		"CredentialBootstrapping", map[string]any{"Enabled": true})
	t[r+"/Oem/Vendor/Board"] = obj(r+"/Oem/Vendor/Board", "VendorBoard", "Name", "Riser", "Manufacturer", "Example Boards", "PartNumber", "RS-1")
	root := t[r].(map[string]any)
	root["AccountService"] = link(r + "/AccountService")
	t[r+"/AccountService"] = obj(r+"/AccountService", "AccountService", "Accounts", link(r+"/AccountService/Accounts"))
	t[r+"/AccountService/Accounts"] = coll(r+"/AccountService/Accounts", r+"/AccountService/Accounts/1", r+"/AccountService/Accounts/2")
	t[r+"/AccountService/Accounts/1"] = obj(r+"/AccountService/Accounts/1", "ManagerAccount", "UserName", "ops", "RoleId", "Administrator", "Enabled", true)
	t[r+"/AccountService/Accounts/2"] = obj(r+"/AccountService/Accounts/2", "ManagerAccount", "UserName", "", "RoleId", "ReadOnly")

	// The system: an accelerator, a storage controller and a volume, a
	// host NIC, a USB controller with a port, a graphics controller.
	s := t[sys].(map[string]any)
	s["EthernetInterfaces"] = link(sys + "/EthernetInterfaces")
	s["USBControllers"] = link(sys + "/USBControllers")
	s["GraphicsControllers"] = link(sys + "/GraphicsControllers")
	t[sys+"/Processors"] = coll(sys+"/Processors", sys+"/Processors/CPU0", sys+"/Processors/FPGA0")
	t[sys+"/Processors/FPGA0"] = obj(sys+"/Processors/FPGA0", "Processor", "Id", "FPGA0", "Name", "FPGA0", "ProcessorType", "FPGA",
		"Manufacturer", "Example Logic", "Model", "EX-FPGA", "Status", ok)
	t[sys+"/Storage/S0"].(map[string]any)["Controllers"] = link(sys + "/Storage/S0/Controllers")
	t[sys+"/Storage/S0"].(map[string]any)["Volumes"] = link(sys + "/Storage/S0/Volumes")
	t[sys+"/Storage"] = coll(sys+"/Storage", sys+"/Storage/S0", sys+"/Storage/S1")
	t[sys+"/Storage/S1"] = obj(sys+"/Storage/S1", "Storage", "StorageControllers", []any{
		map[string]any{"Name": "SATA", "Model": "Example AHCI", "FirmwareVersion": "1.0", "SupportedDeviceProtocols": []any{"SATA"}}, "not an object"})
	t[sys+"/Storage/S0/Controllers"] = coll(sys+"/Storage/S0/Controllers", sys+"/Storage/S0/Controllers/0")
	t[sys+"/Storage/S0/Controllers/0"] = obj(sys+"/Storage/S0/Controllers/0", "StorageController", "Id", "0", "Name", "NVMe",
		"Model", "Example NVMe 1TB", "SerialNumber", "SN-0002", "FirmwareVersion", "2.0.2",
		"SupportedControllerProtocols", []any{"PCIe"}, "SupportedDeviceProtocols", []any{"NVMe"}, "SpeedGbps", 32)
	t[sys+"/Storage/S0/Volumes"] = coll(sys+"/Storage/S0/Volumes", sys+"/Storage/S0/Volumes/1")
	t[sys+"/Storage/S0/Volumes/1"] = obj(sys+"/Storage/S0/Volumes/1", "Volume", "Id", "1", "Name", "vol1", "CapacityBytes", 1000204886016,
		"RAIDType", "RAID0", "VolumeType", "RawDevice")
	t[sys+"/Storage/S0/Drives/D0"].(map[string]any)["Revision"] = "4B2QGXA7"
	t[sys+"/Storage/S0/Drives/D0"].(map[string]any)["PhysicalLocation"] = map[string]any{"PartLocation": map[string]any{"ServiceLabel": "M.2 slot 1"}}
	t[sys+"/EthernetInterfaces"] = coll(sys+"/EthernetInterfaces", sys+"/EthernetInterfaces/0")
	t[sys+"/EthernetInterfaces/0"] = obj(sys+"/EthernetInterfaces/0", "EthernetInterface", "Id", "0", "Name", "eno1",
		"MACAddress", "02:00:00:00:00:03", "LinkStatus", "LinkUp")
	t[sys+"/USBControllers"] = coll(sys+"/USBControllers", sys+"/USBControllers/0")
	t[sys+"/USBControllers/0"] = obj(sys+"/USBControllers/0", "USBController", "Id", "0", "Name", "xHCI", "Manufacturer", "Example USB",
		"Ports", link(sys+"/USBControllers/0/Ports"))
	t[sys+"/USBControllers/0/Ports"] = coll(sys+"/USBControllers/0/Ports", sys+"/USBControllers/0/Ports/1")
	t[sys+"/USBControllers/0/Ports/1"] = obj(sys+"/USBControllers/0/Ports/1", "Port", "Id", "1", "Name", "USB1", "PortType", "USB3")
	t[sys+"/GraphicsControllers"] = coll(sys+"/GraphicsControllers", sys+"/GraphicsControllers/0")
	t[sys+"/GraphicsControllers/0"] = obj(sys+"/GraphicsControllers/0", "GraphicsController", "Id", "0", "Name", "VGA", "Manufacturer", "Example Video")

	// Secure boot: a database with expired certificates, its Default twin.
	sb := sys + "/SecureBoot/SecureBootDatabases"
	t[sb] = coll(sb, sb+"/dbx", sb+"/KEK", sb+"/KEKDefault")
	t[sb+"/KEK"] = obj(sb+"/KEK", "SecureBootDatabase", "Certificates", link(sb+"/KEK/Certificates"))
	t[sb+"/KEK/Certificates"] = coll(sb+"/KEK/Certificates", sb+"/KEK/Certificates/1")
	t[sb+"/KEK/Certificates/1"] = obj(sb+"/KEK/Certificates/1", "Certificate", "Subject", map[string]any{"CommonName": "Example KEK CA 2011"},
		"ValidNotAfter", "2026-6-24T20:51:29+00:00", "ValidNotBefore", "2011-6-24T20:41:29+00:00", "CertificateType", "PEM")
	t[sb+"/KEKDefault"] = obj(sb+"/KEKDefault", "SecureBootDatabase", "Certificates", link(sb+"/KEKDefault/Certificates"))
	t[sb+"/KEKDefault/Certificates"] = coll(sb+"/KEKDefault/Certificates", sb+"/KEK/Certificates/1")

	// The chassis: PCIe slots, a network adapter, Power, the newer
	// per-resource power supply, fan and sensor.
	c := t[ch].(map[string]any)
	c["PCIeSlots"] = link(ch + "/PCIeSlots")
	c["NetworkAdapters"] = link(ch + "/NetworkAdapters")
	c["Power"] = link(ch + "/Power")
	c["PowerSubsystem"] = link(ch + "/PowerSubsystem")
	c["ThermalSubsystem"] = link(ch + "/ThermalSubsystem")
	c["Sensors"] = link(ch + "/Sensors")
	t[ch+"/PCIeSlots"] = obj(ch+"/PCIeSlots", "PCIeSlots", "Slots", []any{
		map[string]any{"Location": map[string]any{"PartLocation": map[string]any{"ServiceLabel": "PCIE#3", "LocationOrdinalValue": 3}},
			"Lanes": 16, "PCIeType": "Gen5", "SlotType": "FullLength", "Status": ok,
			"Links": map[string]any{"PCIeDevice": []any{link(ch + "/PCIeDevices/00_41_00")}}},
		map[string]any{"Location": map[string]any{"PartLocation": map[string]any{"ServiceLabel": "PCIE#3"}}, "Lanes": 8},
		nil})
	t[ch+"/NetworkAdapters"] = coll(ch+"/NetworkAdapters", ch+"/NetworkAdapters/0")
	t[ch+"/NetworkAdapters/0"] = obj(ch+"/NetworkAdapters/0", "NetworkAdapter", "Id", "0", "Name", "NIC0", "Manufacturer", "Example NIC Co",
		"Model", "EX-10G", "Controllers", []any{map[string]any{"FirmwarePackageVersion": "9.20",
			"ControllerCapabilities": map[string]any{"NetworkPortCount": 2},
			"Links":                  map[string]any{"PCIeDevices": []any{link(ch + "/PCIeDevices/00_03_00")}}}},
		"NetworkPorts", link(ch+"/NetworkAdapters/0/NetworkPorts"), "NetworkDeviceFunctions", link(ch+"/NetworkAdapters/0/NetworkDeviceFunctions"))
	t[ch+"/NetworkAdapters/0/NetworkPorts"] = coll(ch+"/NetworkAdapters/0/NetworkPorts", ch+"/NetworkAdapters/0/NetworkPorts/1")
	t[ch+"/NetworkAdapters/0/NetworkPorts/1"] = obj(ch+"/NetworkAdapters/0/NetworkPorts/1", "NetworkPort", "Id", "1", "Name", "port1",
		"PhysicalPortNumber", "1", "LinkStatus", "Up", "CurrentLinkSpeedMbps", 10000, "AssociatedNetworkAddresses", []any{"02:00:00:00:00:04"})
	t[ch+"/NetworkAdapters/0/NetworkDeviceFunctions"] = coll(ch+"/NetworkAdapters/0/NetworkDeviceFunctions", ch+"/NetworkAdapters/0/NetworkDeviceFunctions/1")
	t[ch+"/NetworkAdapters/0/NetworkDeviceFunctions/1"] = obj(ch+"/NetworkAdapters/0/NetworkDeviceFunctions/1", "NetworkDeviceFunction",
		"Id", "1", "Name", "fn1", "NetDevFuncType", "Ethernet", "Ethernet", map[string]any{"MACAddress": "02:00:00:00:00:04"})
	t[ch+"/Power"] = obj(ch+"/Power", "Power",
		"PowerSupplies", []any{map[string]any{"Name": "PSU1", "Manufacturer": "Example Power", "Model": "EX-1200", "SerialNumber": "SN-0005",
			"FirmwareVersion": "1.1", "PowerCapacityWatts": 1200, "PowerInputWatts": 300, "LastPowerOutputWatts": 280, "PowerSupplyType": "AC", "Status": ok}},
		"PowerControl", []any{map[string]any{"Name": "System Power", "PowerConsumedWatts": 280, "PowerCapacityWatts": 1200,
			"PowerMetrics": map[string]any{"AverageConsumedWatts": 270, "MaxConsumedWatts": 410}}},
		"Voltages", []any{map[string]any{"Name": "P12V", "ReadingVolts": 12.1, "LowerThresholdCritical": 10.8, "UpperThresholdCritical": 13.2, "Status": ok}})
	t[ch+"/PowerSubsystem"] = obj(ch+"/PowerSubsystem", "PowerSubsystem", "PowerSupplies", link(ch+"/PowerSubsystem/PowerSupplies"))
	t[ch+"/PowerSubsystem/PowerSupplies"] = coll(ch+"/PowerSubsystem/PowerSupplies", ch+"/PowerSubsystem/PowerSupplies/2")
	t[ch+"/PowerSubsystem/PowerSupplies/2"] = obj(ch+"/PowerSubsystem/PowerSupplies/2", "PowerSupply", "Id", "2", "Name", "PSU2",
		"Model", "EX-1200", "SerialNumber", "SN-0006", "PowerCapacityWatts", 1200, "PowerSupplyType", "AC", "Status", ok)
	t[ch+"/ThermalSubsystem"] = obj(ch+"/ThermalSubsystem", "ThermalSubsystem", "Fans", link(ch+"/ThermalSubsystem/Fans"))
	t[ch+"/ThermalSubsystem/Fans"] = coll(ch+"/ThermalSubsystem/Fans", ch+"/ThermalSubsystem/Fans/3")
	t[ch+"/ThermalSubsystem/Fans/3"] = obj(ch+"/ThermalSubsystem/Fans/3", "Fan", "Id", "3", "Name", "FAN3",
		"SpeedPercent", map[string]any{"Reading": 42}, "Status", ok)
	t[ch+"/Sensors"] = coll(ch+"/Sensors", ch+"/Sensors/Inlet")
	t[ch+"/Sensors/Inlet"] = obj(ch+"/Sensors/Inlet", "Sensor", "Id", "Inlet", "Name", "Inlet Temp", "Reading", 24,
		"ReadingUnits", "Cel", "ReadingType", "Temperature", "PhysicalContext", "Intake", "Status", ok)
	t[ch+"/PCIeDevices"] = coll(ch+"/PCIeDevices", ch+"/PCIeDevices/00_41_00", ch+"/PCIeDevices/00_03_00")
	t[ch+"/PCIeDevices/00_03_00"] = obj(ch+"/PCIeDevices/00_03_00", "PCIeDevice", "Id", "00_03_00", "Name", "00_03_00",
		"Manufacturer", "Example NIC Co", "FirmwareVersion", "9.20", "Slot", map[string]any{"Location": map[string]any{"PartLocation": map[string]any{"ServiceLabel": "PCIE#1"}}},
		"PCIeInterface", map[string]any{"PCIeType": "Gen3", "LanesInUse": 8})
	return t
}

func partNamed(r *Report, kind, name string) *Part {
	for i := range r.Parts {
		if r.Parts[i].Kind == kind && r.Parts[i].Name == name {
			return &r.Parts[i]
		}
	}
	return nil
}

// Every kind the normaliser knows, read from one tree, with the facts and
// notes a reader acts on.
func TestEveryKindIsNormalised(t *testing.T) {
	now := time.Now()
	r := inventoryOf(t, newFakeBMC(t, fullTree(now)), nil)
	if r.ErrorCode != "" {
		t.Fatalf("%s: %s", r.ErrorCode, r.Error)
	}
	for _, k := range []string{"system", "chassis", "manager", "cpu", "accelerator", "memory", "drive", "storage_controller", "volume",
		"pcie_device", "pcie_function", "pcie_slot", "network_adapter", "network_port", "network_function", "host_nic", "bmc_nic",
		"host_interface", "usb_controller", "usb_port", "graphics_controller", "power_supply", "power", "voltage", "fan",
		"temperature", "sensor", "secure_boot", "certificate", "account", "protocols", "other"} {
		if len(partsOf(r, k)) == 0 {
			t.Errorf("no %s part", k)
		}
	}
	checks := []struct{ kind, name, fact, want string }{
		{"bmc_nic", "eth0", "ipv4", "192.0.2.16/255.255.255.0 DHCP"},
		{"bmc_nic", "eth0", "ipv6", "fe80::1/64"},
		{"bmc_nic", "eth0", "permanent_mac", "02:00:00:00:00:02"},
		{"protocols", "node01-bmc", "enabled", "HTTPS:443,IPMI:623"},
		{"protocols", "node01-bmc", "disabled", "HTTP,NTP"},
		{"protocols", "node01-bmc", "ntp_servers", "pool.infra.example"},
		{"accelerator", "FPGA0", "type", "FPGA"},
		{"storage_controller", "NVMe", "device_protocols", "NVMe"},
		{"volume", "vol1", "raid", "RAID0"},
		{"drive", "M.2#1", "location", "M.2 slot 1"},
		{"network_adapter", "NIC0", "ports", "2"},
		{"network_port", "port1", "speed_mbps", "10000"},
		{"network_function", "fn1", "mac", "02:00:00:00:00:04"},
		{"power_supply", "PSU1", "output_w", "280"},
		{"power", "System Power", "max_w", "410"},
		{"voltage", "P12V", "reading_v", "12.1"},
		{"fan", "FAN3", "reading", "42"},
		{"sensor", "Inlet Temp", "context", "Intake"},
		{"usb_port", "USB1", "type", "USB3"},
		{"host_interface", "Host Interface", "credential_bootstrapping", "true"},
		{"account", "ops", "role", "Administrator"},
		{"pcie_device", "00_03_00", "slot", "PCIE#1"},
		{"pcie_slot", "PCIE#3", "device", "00_41_00"},
		{"secure_boot", "SecureBoot", "KEK_certificates", "1"},
		{"certificate", "secureboot:KEK/1", "expired", "yes"},
	}
	for _, c := range checks {
		p := partNamed(r, c.kind, c.name)
		if p == nil {
			t.Errorf("no %s %q", c.kind, c.name)
			continue
		}
		if got := p.Facts[c.fact]; got != c.want {
			t.Errorf("%s %s: %s = %q, want %q (facts %v)", c.kind, c.name, c.fact, got, c.want, p.Facts)
		}
	}
	if p := partNamed(r, "certificate", "Managers/bmc/NetworkProtocol/HTTPS/Certificates/1"); p == nil || p.Facts["expired"] != "" || p.Facts["issuer"] != "Example CA" {
		t.Errorf("the service certificate: %+v", p)
	}
	if n := len(partsOf(r, "account")); n != 1 {
		t.Errorf("%d accounts: one has no user name and is not an account", n)
	}
	if n := len(partsOf(r, "storage_controller")); n != 2 {
		t.Errorf("%d storage controllers, want 2 (one resource, one inline; the non-object entry skipped)", n)
	}
	fw := map[string]string{}
	for _, f := range r.Firmware {
		fw[f.Component] = f.Version
	}
	for c, v := range map[string]string{"storage controller Example NVMe 1TB": "2.0.2", "storage controller Example AHCI": "1.0",
		"drive Example NVMe 1TB": "4B2QGXA7", "pcie 00_03_00": "9.20", "BMC (Manager)": "2.0.1"} {
		if fw[c] != v {
			t.Errorf("firmware %q = %q, want %q (all: %v)", c, fw[c], v, fw)
		}
	}
	notes := strings.Join(r.Notes, "\n")
	for _, want := range []string{"reads UTC but is labelled -04:00", "slot label PCIE#3 is served for 2 slots", "credential bootstrapping is enabled"} {
		if !strings.Contains(notes, want) {
			t.Errorf("no note %q in:\n%s", want, notes)
		}
	}
}

// A clock that is simply wrong is a different note from a mislabelled one.
func TestClockSkewNote(t *testing.T) {
	tree := fixtureTree()
	tree[Root+"/Managers/bmc"].(map[string]any)["DateTime"] = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	r := inventoryOf(t, newFakeBMC(t, tree), nil)
	if notes := strings.Join(r.Notes, "\n"); !strings.Contains(notes, "differs from the reader's by -2h") {
		t.Errorf("notes:\n%s", notes)
	}
}

func TestSmallHelpers(t *testing.T) {
	// Decimal, as a drive's label states its capacity.
	for in, want := range map[float64]string{1023: "1023 B", 480103981056: "480.1 GB", 1000204886016: "1.00 TB"} {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[float64]string{12: "12", 12.5: "12.5", 0.1: "0.1"} {
		if got := fmtNum(in); got != want {
			t.Errorf("fmtNum(%v) = %q, want %q", in, got, want)
		}
	}
	if suffix("/", "") != "" || suffix("/", "24") != "/24" {
		t.Error("suffix")
	}
}

// A vendor (OEM) resource the account may not read is a blind spot and a
// warning, not an incomplete read (the owner's decision, 2026-12-10); a
// standard resource denied still makes the read incomplete.
func TestDeniedOEMResourceIsAWarning(t *testing.T) {
	tree := fixtureTree()
	tree[Root].(map[string]any)["Oem"] = map[string]any{"Vendor": map[string]any{"InventoryData": link(Root + "/Oem/Vendor/InventoryData")}}
	tree[Root+"/Oem/Vendor/InventoryData"] = map[string]any{"@odata.id": Root + "/Oem/Vendor/InventoryData"}
	f := newFakeBMC(t, tree)
	f.status[Root+"/Oem/Vendor/InventoryData"] = 403
	r := inventoryOf(t, f, nil)
	if !r.Complete {
		t.Errorf("a denied OEM resource made the read incomplete: %+v", r.Sources.BlindSpots)
	}
	if len(r.Sources.BlindSpots) != 1 || !r.Sources.BlindSpots[0].OEM || r.Sources.BlindSpots[0].Status != "denied" {
		t.Errorf("blind spots: %+v", r.Sources.BlindSpots)
	}
	if w := strings.Join(r.Warnings, "\n"); !strings.Contains(w, "the BIOS or the BMC vendor has fields this account cannot read") || !strings.Contains(w, "InventoryData") {
		t.Errorf("warnings: %q", w)
	}

	f = newFakeBMC(t, tree)
	f.status[Root+"/Oem/Vendor/InventoryData"] = 403
	f.status[Root+"/Managers/bmc"] = 403
	if r := inventoryOf(t, f, nil); r.Complete {
		t.Error("a denied standard resource did not make the read incomplete")
	}
}
