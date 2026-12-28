package redfish

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// normalizer turns resources into parts, by their @odata.type. It is
// vendor-neutral: it reads the standard schema's properties and never a
// path a vendor chose (/Systems/Self, /Systems/1, /Systems/System.Embedded.1
// are all the same to it).
type normalizer struct {
	c        *Crawl
	now      time.Time
	settings map[string]bool // paths that are another resource's @Redfish.Settings object
	parts    []Part
	firmware []Firmware
	bios     []BIOS
	logs     []Log
	notes    []string
}

func newNormalizer(c *Crawl) *normalizer {
	n := &normalizer{c: c, now: time.Now(), settings: map[string]bool{}}
	for _, r := range c.Resources {
		if r.Status != 200 || r.Body == nil {
			continue
		}
		o := object(r.Body)
		if s, ok := o["@Redfish.Settings"].(map[string]any); ok {
			if so, ok := s["SettingsObject"].(map[string]any); ok {
				if p := cleanLink(str(so, "@odata.id")); p != "" && p != r.Path {
					n.settings[p] = true
				}
			}
		}
	}
	return n
}

// odataType is the bare type name: "#Processor.v1_4_0.Processor" → "Processor".
func odataType(o map[string]any) string {
	t := strings.TrimPrefix(str(o, "@odata.type"), "#")
	if i := strings.LastIndex(t, "."); i >= 0 {
		return t[i+1:]
	}
	return t
}

func (n *normalizer) resource(path string, o map[string]any) {
	if n.settings[path] {
		return // a staged-settings object: read through its owner (Bios: pending)
	}
	switch odataType(o) {
	case "ComputerSystem":
		n.system(path, o)
	case "Chassis":
		p := n.identity("chassis", path, o)
		fact(p, "type", str(o, "ChassisType"))
		fact(p, "power_state", str(o, "PowerState"))
		fact(p, "indicator_led", str(o, "IndicatorLED"))
		n.idField(p, "asset_tag", o, "AssetTag")
		n.add(p)
	case "Manager":
		n.manager(path, o)
	case "Processor":
		n.processor(path, o)
	case "Memory":
		n.memory(path, o)
	case "Storage":
		if _, ok := o["Controllers"]; ok {
			return // the controllers are resources of their own (StorageController); the inline array repeats them
		}
		for i, sc := range list(o, "StorageControllers") {
			m, _ := sc.(map[string]any)
			n.storageController(fmt.Sprintf("%s#/StorageControllers/%d", path, i), m)
		}
	case "StorageController":
		n.storageController(path, o)
	case "Drive":
		n.drive(path, o)
	case "Volume":
		p := n.identity("volume", path, o)
		fact(p, "capacity_bytes", num(o, "CapacityBytes"))
		fact(p, "raid", str(o, "RAIDType"))
		fact(p, "volume_type", str(o, "VolumeType"))
		n.add(p)
	case "PCIeDevice":
		n.pcieDevice(path, o)
	case "PCIeFunction":
		p := n.identity("pcie_function", path, o)
		p.Name = firstStr(str(o, "Id"), p.Name)
		fact(p, "ids", pciIDs(o))
		fact(p, "class", str(o, "DeviceClass"))
		fact(p, "class_code", lowerHex(str(o, "ClassCode")))
		fact(p, "function", num(o, "FunctionId"))
		fact(p, "function_type", str(o, "FunctionType"))
		fact(p, "revision", lowerHex(str(o, "RevisionId")))
		n.add(p)
	case "PCIeSlots":
		for i, s := range list(o, "Slots") {
			m, _ := s.(map[string]any)
			if m == nil {
				continue
			}
			p := &Part{Kind: "pcie_slot", Path: fmt.Sprintf("%s#/Slots/%d", path, i)}
			p.Name = firstStr(str(m, "Location", "PartLocation", "ServiceLabel"), fmt.Sprintf("slot %d", i))
			p.State, p.Health = str(m, "Status", "State"), str(m, "Status", "Health")
			fact(p, "lanes", num(m, "Lanes"))
			fact(p, "pcie_type", str(m, "PCIeType"))
			fact(p, "slot_type", str(m, "SlotType"))
			fact(p, "ordinal", num(m, "Location", "PartLocation", "LocationOrdinalValue"))
			var devs []string
			for _, d := range list(m, "Links", "PCIeDevice") {
				if dm, ok := d.(map[string]any); ok {
					devs = append(devs, lastSegment(str(dm, "@odata.id")))
				}
			}
			fact(p, "device", strings.Join(devs, ","))
			n.add(p)
		}
	case "NetworkAdapter":
		p := n.identity("network_adapter", path, o)
		var fws []string
		ports := 0
		for _, c := range list(o, "Controllers") {
			m, _ := c.(map[string]any)
			if v := clean(str(m, "FirmwarePackageVersion")); v != "" {
				fws = append(fws, v)
			}
			if x, ok := numVal(m, "ControllerCapabilities", "NetworkPortCount"); ok {
				ports += int(x)
			}
			for _, d := range list(m, "Links", "PCIeDevices") {
				if dm, ok := d.(map[string]any); ok {
					fact(p, "pcie_device", lastSegment(str(dm, "@odata.id")))
				}
			}
		}
		if p.Firmware == "" && len(fws) > 0 {
			p.Firmware = strings.Join(fws, ",")
		}
		if ports > 0 {
			fact(p, "ports", strconv.Itoa(ports))
		}
		n.add(p)
	case "NetworkPort", "Port":
		if strings.Contains(path, "/USBControllers/") {
			p := n.identity("usb_port", path, o)
			fact(p, "type", str(o, "PortType"))
			n.add(p)
			return
		}
		p := n.identity("network_port", path, o)
		fact(p, "port", firstStr(str(o, "PhysicalPortNumber"), str(o, "PortId")))
		fact(p, "link", firstStr(str(o, "LinkStatus"), str(o, "LinkState")))
		fact(p, "speed_mbps", num(o, "CurrentLinkSpeedMbps"))
		fact(p, "speed_gbps", num(o, "CurrentSpeedGbps"))
		fact(p, "mac", strings.Join(strList(o, "AssociatedNetworkAddresses"), ","))
		n.add(p)
	case "NetworkDeviceFunction":
		p := n.identity("network_function", path, o)
		fact(p, "mac", firstStr(str(o, "Ethernet", "MACAddress"), str(o, "Ethernet", "PermanentMACAddress")))
		fact(p, "type", strings.Join(strList(o, "NetDevFuncType"), ","))
		if t := str(o, "NetDevFuncType"); t != "" {
			fact(p, "type", t)
		}
		n.add(p)
	case "EthernetInterface":
		n.ethernet(path, o)
	case "HostInterface":
		p := n.identity("host_interface", path, o)
		fact(p, "type", str(o, "HostInterfaceType"))
		fact(p, "enabled", boolStr(o, "InterfaceEnabled"))
		fact(p, "auth_modes", strings.Join(strList(o, "AuthenticationModes"), ","))
		fact(p, "credential_bootstrapping", boolStr(o, "CredentialBootstrapping", "Enabled"))
		n.add(p)
	case "USBController":
		p := n.identity("usb_controller", path, o)
		n.add(p)
	case "GraphicsController":
		p := n.identity("graphics_controller", path, o)
		n.add(p)
	case "Power":
		n.power(path, o)
	case "PowerSupply":
		p := n.identity("power_supply", path, o)
		fact(p, "capacity_w", num(o, "PowerCapacityWatts"))
		fact(p, "type", str(o, "PowerSupplyType"))
		n.add(p)
	case "Thermal":
		n.thermal(path, o)
	case "Fan":
		p := n.identity("fan", path, o)
		fact(p, "reading", num(o, "SpeedPercent", "Reading"))
		fact(p, "units", firstStr(str(o, "SpeedPercent", "ReadingUnits"), "%"))
		n.add(p)
	case "Sensor":
		p := n.identity("sensor", path, o)
		fact(p, "reading", num(o, "Reading"))
		fact(p, "units", str(o, "ReadingUnits"))
		fact(p, "type", str(o, "ReadingType"))
		fact(p, "context", str(o, "PhysicalContext"))
		n.add(p)
	case "SoftwareInventory":
		fw := Firmware{Component: firstStr(clean(str(o, "Name")), str(o, "Id"), lastSegment(path)), Version: clean(str(o, "Version")),
			Source: "firmware_inventory", Path: path, ReleaseAt: str(o, "ReleaseDate")}
		if b, ok := o["Updateable"].(bool); ok {
			fw.Updateable = &b
		}
		if fw.Version != "" {
			n.firmware = append(n.firmware, fw)
		}
	case "SecureBoot":
		p := &Part{Kind: "secure_boot", Path: path, Name: firstStr(str(o, "Id"), "SecureBoot")}
		fact(p, "enabled", boolStr(o, "SecureBootEnable"))
		fact(p, "current_boot", str(o, "SecureBootCurrentBoot"))
		fact(p, "mode", str(o, "SecureBootMode"))
		n.add(p)
	case "Certificate":
		n.certificate(path, o)
	case "ManagerAccount":
		if u := str(o, "UserName"); u != "" {
			p := &Part{Kind: "account", Path: path, Name: u}
			fact(p, "role", str(o, "RoleId"))
			fact(p, "enabled", boolStr(o, "Enabled"))
			fact(p, "locked", boolStr(o, "Locked"))
			fact(p, "type", strings.Join(strList(o, "AccountTypes"), ","))
			n.add(p)
		}
	case "ManagerNetworkProtocol":
		n.protocols(path, o)
	case "Bios":
		n.biosSettings(path, o)
	case "LogService":
		n.logService(path, o)
	default:
		n.other(path, o)
	}
}

// system is a ComputerSystem.
func (n *normalizer) system(path string, o map[string]any) {
	if str(o, "UUID") == "" && str(o, "PowerState") == "" {
		return // a template (a composition zone's "Capabilities"), not a machine
	}
	p := n.identity("system", path, o)
	// Lowercase: the host reports the same SMBIOS UUID in lowercase
	// (/sys/class/dmi/id/product_uuid), and it is the key that joins the two.
	fact(p, "uuid", strings.ToLower(str(o, "UUID")))
	fact(p, "bios_version", str(o, "BiosVersion"))
	fact(p, "power_state", str(o, "PowerState"))
	fact(p, "system_type", str(o, "SystemType"))
	fact(p, "hostname", str(o, "HostName"))
	fact(p, "processors", num(o, "ProcessorSummary", "Count"))
	fact(p, "processor_model", clean(str(o, "ProcessorSummary", "Model")))
	fact(p, "memory_gib", num(o, "MemorySummary", "TotalSystemMemoryGiB"))
	fact(p, "power_restore_policy", str(o, "PowerRestorePolicy"))
	fact(p, "boot_mode", str(o, "Boot", "BootSourceOverrideMode"))
	fact(p, "last_reset", str(o, "LastResetTime"))
	fact(p, "indicator_led", str(o, "IndicatorLED"))
	n.idField(p, "asset_tag", o, "AssetTag")
	if v := str(o, "BiosVersion"); v != "" {
		n.firmware = append(n.firmware, Firmware{Component: "BIOS (" + p.Name + ")", Version: v, Source: "system", Path: path})
	}
	n.add(p)
}

func (n *normalizer) manager(path string, o map[string]any) {
	p := n.identity("manager", path, o)
	fact(p, "type", str(o, "ManagerType"))
	fact(p, "uuid", str(o, "UUID"))
	fact(p, "power_state", str(o, "PowerState"))
	fact(p, "datetime", str(o, "DateTime"))
	if d := str(o, "DateTime"); d != "" {
		if t, ok := parseTime(d); ok {
			skew := t.Sub(n.now).Round(time.Second)
			fact(p, "clock_skew_s", strconv.Itoa(int(skew.Seconds())))
			_, off := t.Zone()
			wall := skew + time.Duration(off)*time.Second // the skew if the stated offset were ignored
			switch {
			case skew <= 5*time.Minute && skew >= -5*time.Minute:
			case off != 0 && wall <= 5*time.Minute && wall >= -5*time.Minute:
				n.notes = append(n.notes, fmt.Sprintf("%s: the BMC's clock reads UTC but is labelled %s, so its times are off by %s; its log times are UTC", path, t.Format("-07:00"), skew))
			default:
				n.notes = append(n.notes, fmt.Sprintf("%s: the BMC's clock differs from the reader's by %s; its log times are its own", path, skew))
			}
		}
	}
	if p.Firmware != "" {
		n.firmware = append(n.firmware, Firmware{Component: "BMC (" + p.Name + ")", Version: p.Firmware, Source: "manager", Path: path})
	}
	n.add(p)
}

func (n *normalizer) processor(path string, o map[string]any) {
	if strings.Contains(path, "/SubProcessors/") {
		return // counted on the socket (finish)
	}
	kind := "cpu"
	switch t := str(o, "ProcessorType"); t {
	case "", "CPU":
	case "GPU":
		kind = "gpu"
	default: // FPGA, Accelerator, DSP, Core, Thread, OEM: its type stays in facts["type"]
		kind = "accelerator"
	}
	p := n.identity(kind, path, o)
	fact(p, "type", str(o, "ProcessorType"))
	fact(p, "socket", str(o, "Socket"))
	fact(p, "cores", num(o, "TotalCores"))
	fact(p, "threads", num(o, "TotalThreads"))
	fact(p, "max_mhz", num(o, "MaxSpeedMHz"))
	fact(p, "operating_mhz", num(o, "OperatingSpeedMHz"))
	fact(p, "arch", str(o, "ProcessorArchitecture"))
	fact(p, "isa", str(o, "InstructionSet"))
	fact(p, "family", str(o, "ProcessorId", "EffectiveFamily"))
	fact(p, "model_id", str(o, "ProcessorId", "EffectiveModel"))
	fact(p, "step", str(o, "ProcessorId", "Step"))
	fact(p, "identification", str(o, "ProcessorId", "IdentificationRegisters"))
	if mc := clean(str(o, "ProcessorId", "MicrocodeInfo")); mc != "" {
		fact(p, "microcode", mc)
		n.firmware = append(n.firmware, Firmware{Component: "microcode (" + p.Name + ")", Version: mc, Source: kind, Path: path})
	}
	n.add(p)
}

func (n *normalizer) memory(path string, o map[string]any) {
	p := n.identity("memory", path, o)
	p.Name = firstStr(clean(str(o, "DeviceLocator")), str(o, "Location", "PartLocation", "ServiceLabel"), p.Name)
	if p.State != "Absent" {
		fact(p, "capacity_mib", num(o, "CapacityMiB"))
		fact(p, "operating_mhz", num(o, "OperatingSpeedMhz"))
		fact(p, "allowed_mhz", joinNums(o, "AllowedSpeedsMHz"))
		fact(p, "type", str(o, "MemoryDeviceType"))
		fact(p, "module", str(o, "BaseModuleType"))
		fact(p, "ranks", num(o, "RankCount"))
		fact(p, "data_width", num(o, "DataWidthBits"))
		fact(p, "ecc", str(o, "ErrorCorrection"))
	}
	n.add(p)
}

func (n *normalizer) storageController(path string, o map[string]any) {
	if o == nil {
		return
	}
	p := n.identity("storage_controller", path, o)
	fact(p, "protocols", strings.Join(strList(o, "SupportedControllerProtocols"), ","))
	fact(p, "device_protocols", strings.Join(strList(o, "SupportedDeviceProtocols"), ","))
	fact(p, "speed_gbps", num(o, "SpeedGbps"))
	if p.Firmware != "" {
		n.firmware = append(n.firmware, Firmware{Component: "storage controller " + firstStr(p.Model, p.Name), Version: p.Firmware, Source: "storage_controller", Path: path})
	}
	n.add(p)
}

func (n *normalizer) drive(path string, o map[string]any) {
	p := n.identity("drive", path, o)
	if rev := clean(str(o, "Revision")); p.Firmware == "" && rev != "" {
		// Revision is the drive's firmware in the schema; some BMCs put the
		// interface specification's version there ("NVMe Spec v1.3").
		if strings.Contains(strings.ToLower(rev), "spec") {
			fact(p, "revision", rev)
		} else {
			p.Firmware = rev
		}
	}
	fact(p, "capacity_bytes", num(o, "CapacityBytes"))
	if b, ok := numVal(o, "CapacityBytes"); ok && b > 0 {
		fact(p, "capacity", humanBytes(b))
	}
	fact(p, "media", str(o, "MediaType"))
	fact(p, "protocol", str(o, "Protocol"))
	fact(p, "block_size", num(o, "BlockSizeBytes"))
	fact(p, "life_left_pct", num(o, "PredictedMediaLifeLeftPercent"))
	fact(p, "speed_gbps", num(o, "NegotiatedSpeedGbs"))
	fact(p, "location", firstStr(str(o, "PhysicalLocation", "PartLocation", "ServiceLabel"), locationList(o)))
	fact(p, "encryption", str(o, "EncryptionStatus"))
	fact(p, "failure_predicted", boolStr(o, "FailurePredicted"))
	if p.Firmware != "" {
		n.firmware = append(n.firmware, Firmware{Component: "drive " + firstStr(p.Model, p.Name), Version: p.Firmware, Source: "drive", Path: path})
	}
	n.add(p)
}

func (n *normalizer) pcieDevice(path string, o map[string]any) {
	p := n.identity("pcie_device", path, o)
	fact(p, "device_type", str(o, "DeviceType"))
	if t, l := str(o, "PCIeInterface", "PCIeType"), num(o, "PCIeInterface", "LanesInUse"); t != "" || l != "" {
		fact(p, "link", strings.TrimSpace(t+" x"+l))
	}
	if t, l := str(o, "PCIeInterface", "MaxPCIeType"), num(o, "PCIeInterface", "MaxLanes"); t != "" || l != "" {
		fact(p, "max_link", strings.TrimSpace(t+" x"+l))
	}
	fact(p, "slot", firstStr(str(o, "Slot", "Location", "PartLocation", "ServiceLabel"), str(o, "Slot", "SlotType")))
	if p.Firmware != "" {
		n.firmware = append(n.firmware, Firmware{Component: "pcie " + firstStr(p.Model, p.Name), Version: p.Firmware, Source: "pcie_device", Path: path})
	}
	n.add(p)
}

func (n *normalizer) ethernet(path string, o map[string]any) {
	kind := "host_nic"
	if strings.Contains(path, "/Managers/") {
		kind = "bmc_nic"
	}
	p := n.identity(kind, path, o)
	fact(p, "mac", str(o, "MACAddress"))
	if pm := str(o, "PermanentMACAddress"); pm != "" && !strings.EqualFold(pm, str(o, "MACAddress")) {
		fact(p, "permanent_mac", pm)
	}
	fact(p, "link", str(o, "LinkStatus"))
	fact(p, "speed_mbps", num(o, "SpeedMbps"))
	fact(p, "enabled", boolStr(o, "InterfaceEnabled"))
	fact(p, "hostname", str(o, "HostName"))
	fact(p, "fqdn", str(o, "FQDN"))
	var v4, v6 []string
	for _, a := range list(o, "IPv4Addresses") {
		if m, ok := a.(map[string]any); ok && str(m, "Address") != "" && str(m, "Address") != "0.0.0.0" {
			v4 = append(v4, str(m, "Address")+suffix("/", str(m, "SubnetMask"))+suffix(" ", str(m, "AddressOrigin")))
		}
	}
	for _, a := range list(o, "IPv6Addresses") {
		if m, ok := a.(map[string]any); ok && str(m, "Address") != "" && str(m, "Address") != "::" {
			v6 = append(v6, str(m, "Address")+suffix("/", num(m, "PrefixLength")))
		}
	}
	fact(p, "ipv4", strings.Join(v4, ","))
	fact(p, "ipv6", strings.Join(v6, ","))
	fact(p, "vlan", num(o, "VLAN", "VLANId"))
	n.add(p)
}

func (n *normalizer) power(path string, o map[string]any) {
	for i, ps := range list(o, "PowerSupplies") {
		m, _ := ps.(map[string]any)
		if m == nil {
			continue
		}
		p := n.identity("power_supply", fmt.Sprintf("%s#/PowerSupplies/%d", path, i), m)
		fact(p, "capacity_w", num(m, "PowerCapacityWatts"))
		fact(p, "input_w", num(m, "PowerInputWatts"))
		fact(p, "output_w", num(m, "LastPowerOutputWatts"))
		fact(p, "type", str(m, "PowerSupplyType"))
		n.add(p)
	}
	for i, pc := range list(o, "PowerControl") {
		m, _ := pc.(map[string]any)
		if m == nil {
			continue
		}
		p := &Part{Kind: "power", Path: fmt.Sprintf("%s#/PowerControl/%d", path, i), Name: firstStr(str(m, "Name"), "power")}
		p.State, p.Health = str(m, "Status", "State"), str(m, "Status", "Health")
		fact(p, "consumed_w", num(m, "PowerConsumedWatts"))
		fact(p, "capacity_w", num(m, "PowerCapacityWatts"))
		fact(p, "avg_w", num(m, "PowerMetrics", "AverageConsumedWatts"))
		fact(p, "max_w", num(m, "PowerMetrics", "MaxConsumedWatts"))
		n.add(p)
	}
	for i, v := range list(o, "Voltages") {
		m, _ := v.(map[string]any)
		if m == nil {
			continue
		}
		p := &Part{Kind: "voltage", Path: fmt.Sprintf("%s#/Voltages/%d", path, i), Name: str(m, "Name")}
		p.State, p.Health = str(m, "Status", "State"), str(m, "Status", "Health")
		fact(p, "reading_v", num(m, "ReadingVolts"))
		fact(p, "lower_critical", num(m, "LowerThresholdCritical"))
		fact(p, "upper_critical", num(m, "UpperThresholdCritical"))
		n.add(p)
	}
}

func (n *normalizer) thermal(path string, o map[string]any) {
	for i, f := range list(o, "Fans") {
		m, _ := f.(map[string]any)
		if m == nil {
			continue
		}
		p := &Part{Kind: "fan", Path: fmt.Sprintf("%s#/Fans/%d", path, i), Name: firstStr(str(m, "Name"), str(m, "FanName"))}
		p.State, p.Health = str(m, "Status", "State"), str(m, "Status", "Health")
		fact(p, "reading", num(m, "Reading"))
		fact(p, "units", str(m, "ReadingUnits"))
		fact(p, "lower_critical", num(m, "LowerThresholdCritical"))
		n.add(p)
	}
	for i, t := range list(o, "Temperatures") {
		m, _ := t.(map[string]any)
		if m == nil {
			continue
		}
		p := &Part{Kind: "temperature", Path: fmt.Sprintf("%s#/Temperatures/%d", path, i), Name: str(m, "Name")}
		p.State, p.Health = str(m, "Status", "State"), str(m, "Status", "Health")
		fact(p, "reading_c", num(m, "ReadingCelsius"))
		fact(p, "upper_critical", num(m, "UpperThresholdCritical"))
		fact(p, "context", str(m, "PhysicalContext"))
		n.add(p)
	}
}

func (n *normalizer) certificate(path string, o map[string]any) {
	p := &Part{Kind: "certificate", Path: path}
	// The name says where it is: the secure-boot database, or the service.
	rel := strings.TrimPrefix(path, Root+"/")
	if i := strings.Index(rel, "SecureBootDatabases/"); i >= 0 {
		p.Name = "secureboot:" + strings.Replace(rel[i+len("SecureBootDatabases/"):], "/Certificates/", "/", 1)
	} else {
		p.Name = rel
	}
	fact(p, "subject", firstStr(str(o, "Subject", "CommonName"), str(o, "Subject", "Organization")))
	fact(p, "issuer", firstStr(str(o, "Issuer", "CommonName"), str(o, "Issuer", "Organization")))
	fact(p, "not_before", str(o, "ValidNotBefore"))
	fact(p, "not_after", str(o, "ValidNotAfter"))
	fact(p, "type", str(o, "CertificateType"))
	fact(p, "key_usage", strings.Join(strList(o, "KeyUsage"), ","))
	if t, ok := parseTime(str(o, "ValidNotAfter")); ok && t.Before(n.now) {
		fact(p, "expired", "yes")
	}
	n.add(p)
}

func (n *normalizer) protocols(path string, o map[string]any) {
	p := &Part{Kind: "protocols", Path: path, Name: firstStr(str(o, "HostName"), "network protocols")}
	var on, off []string
	keys := make([]string, 0, len(o))
	for k := range o {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		m, ok := o[k].(map[string]any)
		if !ok {
			continue
		}
		en, ok := m["ProtocolEnabled"].(bool)
		if !ok {
			continue
		}
		label := k + suffix(":", num(m, "Port"))
		if en {
			on = append(on, label)
		} else {
			off = append(off, k)
		}
	}
	fact(p, "enabled", strings.Join(on, ","))
	fact(p, "disabled", strings.Join(off, ","))
	fact(p, "hostname", str(o, "HostName"))
	fact(p, "fqdn", str(o, "FQDN"))
	fact(p, "ntp_servers", strings.Join(strList(o, "NTP", "NTPServers"), ","))
	n.add(p)
}

func (n *normalizer) biosSettings(path string, o map[string]any) {
	b := BIOS{Path: path, Registry: str(o, "AttributeRegistry")}
	attrs, _ := o["Attributes"].(map[string]any)
	b.Attributes = attrs
	if s, ok := o["@Redfish.Settings"].(map[string]any); ok {
		if so, ok := s["SettingsObject"].(map[string]any); ok {
			if r := n.c.Get(cleanLink(str(so, "@odata.id"))); r != nil && r.Status == 200 {
				staged, _ := object(r.Body)["Attributes"].(map[string]any)
				for k, v := range staged {
					if cur, ok := attrs[k]; !ok || !reflect.DeepEqual(cur, v) {
						if b.Pending == nil {
							b.Pending = map[string]any{}
						}
						b.Pending[k] = v
					}
				}
			}
		}
	}
	n.bios = append(n.bios, b)
}

func (n *normalizer) logService(path string, o map[string]any) {
	l := Log{Path: path, Name: str(o, "Name"), Type: firstStr(str(o, "LogEntryType"), str(o, "Id")), Overwrite: str(o, "OverWritePolicy")}
	if x, ok := numVal(o, "MaxNumberOfRecords"); ok {
		v := int(x)
		l.MaxRecords = &v
	}
	if b, ok := o["ServiceEnabled"].(bool); ok {
		l.Enabled = &b
	}
	entries := path + "/Entries"
	if e, ok := o["Entries"].(map[string]any); ok && str(e, "@odata.id") != "" {
		entries = cleanLink(str(e, "@odata.id"))
	}
	if r := n.c.Get(entries); r != nil && r.Status == 200 {
		if x, ok := numVal(object(r.Body), "Members@odata.count"); ok {
			v := int(x)
			l.Entries = &v
		}
	}
	n.logs = append(n.logs, l)
}

// other keeps any resource that names a physical thing (a manufacturer, a
// model, a serial or a part number), so a vendor's own types are not lost.
func (n *normalizer) other(path string, o map[string]any) {
	if strings.HasSuffix(odataType(o), "Collection") {
		return
	}
	has := false
	for _, k := range []string{"Manufacturer", "Model", "SerialNumber", "PartNumber"} {
		if clean(str(o, k)) != "" {
			has = true
		}
	}
	if !has {
		return
	}
	p := n.identity("other", path, o)
	fact(p, "type", odataType(o))
	n.add(p)
}

// finish attaches what is known only once every resource has been seen: a
// PCIe device's function ids, a socket's listed cores and threads, the
// notes about blank FRUs.
func (n *normalizer) finish() {
	n.slotLabels()
	funcs := map[string][]Part{}
	for _, p := range n.parts {
		if p.Kind == "pcie_function" {
			dev := p.Path[:max(0, strings.Index(p.Path, "/PCIeFunctions/"))]
			funcs[dev] = append(funcs[dev], p)
		}
	}
	for i := range n.parts {
		p := &n.parts[i]
		switch p.Kind {
		case "pcie_device":
			fs := funcs[p.Path]
			if len(fs) == 0 {
				continue
			}
			sort.SliceStable(fs, func(a, b int) bool { return naturalLess(fs[a].Facts["function"], fs[b].Facts["function"]) })
			fact(p, "functions", strconv.Itoa(len(fs)))
			var ids []string
			seen := map[string]bool{}
			for _, f := range fs {
				if id := f.Facts["ids"]; id != "" && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			fact(p, "ids", strings.Join(ids, ","))
			fact(p, "class", fs[0].Facts["class"])
		case "cpu", "gpu", "accelerator":
			cores, threads, other := 0, 0, 0
			for _, r := range n.c.Resources {
				if r.Status != 200 || !strings.HasPrefix(r.Path, p.Path+"/SubProcessors/") {
					continue
				}
				o := object(r.Body)
				if odataType(o) != "Processor" {
					continue
				}
				switch str(o, "ProcessorType") {
				case "Core":
					cores++
				case "Thread":
					threads++
				default:
					other++
				}
			}
			if cores > 0 {
				fact(p, "cores_listed", strconv.Itoa(cores))
			}
			if threads > 0 {
				fact(p, "threads_listed", strconv.Itoa(threads))
			}
			if other > 0 {
				fact(p, "sub_processors_listed", strconv.Itoa(other))
			}
		case "secure_boot":
			// How many keys and hashes each database holds (a dbx holds
			// hundreds; its members are read only with --all).
			for _, r := range n.c.Resources {
				if r.Status != 200 || !strings.HasPrefix(r.Path, p.Path+"/SecureBootDatabases/") {
					continue
				}
				rest := strings.TrimPrefix(r.Path, p.Path+"/SecureBootDatabases/")
				db, coll, ok := strings.Cut(rest, "/")
				if !ok || strings.Contains(coll, "/") || strings.HasSuffix(db, "Default") || (coll != "Signatures" && coll != "Certificates") {
					continue
				}
				if x, ok := numVal(object(r.Body), "Members@odata.count"); ok && x > 0 {
					fact(p, db+"_"+strings.ToLower(coll), fmtNum(x))
				}
			}
		case "host_interface":
			if p.Facts["credential_bootstrapping"] == "true" && p.Facts["enabled"] != "false" {
				n.notes = append(n.notes, p.Path+": credential bootstrapping is enabled: software on the host can request a BMC account over the host interface without knowing a password")
			}
		case "system", "chassis":
			if len(p.Blank) > 0 {
				n.notes = append(n.notes, fmt.Sprintf("%s %s: %s served blank (the FRU was never written); identify it by its UUID", p.Kind, p.Name, strings.Join(p.Blank, ", ")))
			}
		}
	}
}

// slotLabels notes a slot label the BMC serves for more than one slot.
func (n *normalizer) slotLabels() {
	seen := map[string]int{}
	var order []string
	for _, p := range n.parts {
		if p.Kind == "pcie_slot" {
			if seen[p.Name] == 0 {
				order = append(order, p.Name)
			}
			seen[p.Name]++
		}
	}
	for _, l := range order {
		if seen[l] > 1 {
			n.notes = append(n.notes, fmt.Sprintf("slot label %s is served for %d slots: the BMC's slot labels cannot be trusted to name a slot", l, seen[l]))
		}
	}
}

func (n *normalizer) add(p *Part) {
	if p.State == "Absent" {
		// An empty slot: where it is and that it is empty; the placeholder
		// identity a BMC serves for it ("Unknown", 0 MiB) is not a part's.
		p.Manufacturer, p.Model, p.Serial, p.PartNumber, p.SKU, p.Firmware, p.Blank = "", "", "", "", "", "", nil
		for k := range p.Facts {
			if k != "slot" && k != "location" && k != "units" && k != "context" {
				delete(p.Facts, k)
			}
		}
		if len(p.Facts) == 0 {
			p.Facts = nil
		}
	}
	n.parts = append(n.parts, *p)
}

// identity reads the fields every part shares.
func (n *normalizer) identity(kind, path string, o map[string]any) *Part {
	p := &Part{Kind: kind, Path: path}
	p.Name = firstStr(clean(str(o, "Name")), str(o, "Id"), lastSegment(path))
	p.State, p.Health = str(o, "Status", "State"), str(o, "Status", "Health")
	p.Manufacturer = n.idValue(p, "manufacturer", o, "Manufacturer")
	p.Model = n.idValue(p, "model", o, "Model")
	p.Serial = n.idValue(p, "serial", o, "SerialNumber")
	p.PartNumber = n.idValue(p, "part_number", o, "PartNumber")
	p.SKU = n.idValue(p, "sku", o, "SKU")
	p.Firmware = clean(str(o, "FirmwareVersion"))
	return p
}

// idValue returns an identity field, or "" with the field named in Blank
// when the BMC served only spaces or a placeholder for it.
func (n *normalizer) idValue(p *Part, name string, o map[string]any, key string) string {
	var raw string
	switch t := o[key].(type) {
	case string:
		raw = t
	case float64: // a serial number served as a JSON number
		raw = fmtNum(t)
	default:
		return ""
	}
	v := clean(raw)
	if v == "" {
		p.Blank = append(p.Blank, name)
	}
	return v
}

func (n *normalizer) idField(p *Part, name string, o map[string]any, key string) {
	if v := n.idValue(p, name, o, key); v != "" {
		fact(p, name, v)
	}
}

// clean trims a value and drops the placeholders BMCs serve for "unknown".
func clean(s string) string {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "n/a", "na", "unknown", "nil", "null", "none", "not available", "not specified",
		"to be filled by o.e.m.", "default string", "empty", "0x0000", "0000000000":
		return ""
	}
	return s
}

func fact(p *Part, k, v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	if p.Facts == nil {
		p.Facts = map[string]string{}
	}
	p.Facts[k] = v
}

// ---- JSON access ----

func object(b json.RawMessage) map[string]any {
	var o map[string]any
	_ = json.Unmarshal(b, &o)
	return o
}

func lookup(o map[string]any, keys ...string) (any, bool) {
	var cur any = o
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func str(o map[string]any, keys ...string) string {
	v, ok := lookup(o, keys...)
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return fmtNum(t)
	case bool:
		return strconv.FormatBool(t)
	}
	return ""
}

func numVal(o map[string]any, keys ...string) (float64, bool) {
	v, ok := lookup(o, keys...)
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return t, true
	case string: // some BMCs serve numbers as strings ("16384")
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func num(o map[string]any, keys ...string) string {
	if f, ok := numVal(o, keys...); ok {
		return fmtNum(f)
	}
	return ""
}

func fmtNum(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func boolStr(o map[string]any, keys ...string) string {
	v, ok := lookup(o, keys...)
	if !ok {
		return ""
	}
	if b, ok := v.(bool); ok {
		return strconv.FormatBool(b)
	}
	return ""
}

func list(o map[string]any, keys ...string) []any {
	v, _ := lookup(o, keys...)
	l, _ := v.([]any)
	return l
}

func strList(o map[string]any, keys ...string) []string {
	var out []string
	for _, x := range list(o, keys...) {
		if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func joinNums(o map[string]any, keys ...string) string {
	var out []string
	for _, x := range list(o, keys...) {
		if f, ok := x.(float64); ok {
			out = append(out, fmtNum(f))
		}
	}
	return strings.Join(out, ",")
}

func firstStr(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func suffix(sep, v string) string {
	if v == "" {
		return ""
	}
	return sep + v
}

func lastSegment(p string) string {
	p, _, _ = strings.Cut(p, "#")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// pciIDs is "vendor:device" (and the subsystem's) in lowercase hex, as
// lspci -nn prints them.
func pciIDs(o map[string]any) string {
	v, d := lowerHex(str(o, "VendorId")), lowerHex(str(o, "DeviceId"))
	if v == "" && d == "" {
		return ""
	}
	id := v + ":" + d
	if sv, sd := lowerHex(str(o, "SubsystemVendorId")), lowerHex(str(o, "SubsystemId")); sv != "" || sd != "" {
		id += " sub " + sv + ":" + sd
	}
	return id
}

func lowerHex(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.TrimPrefix(s, "0x")
}

func locationList(o map[string]any) string {
	var out []string
	for _, l := range list(o, "Location") {
		if m, ok := l.(map[string]any); ok {
			out = append(out, firstStr(str(m, "Info"), str(m, "PartLocation", "ServiceLabel")))
		}
	}
	return strings.Join(out, ",")
}

// parseTime reads a Redfish date-time. Some BMCs serve it without zero
// padding ("2026-6-24T20:51:29+00:00"), which RFC 3339 does not allow.
func parseTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-1-2T15:4:5Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func humanBytes(b float64) string {
	const tb, gb = 1e12, 1e9
	switch {
	case b >= tb:
		return strconv.FormatFloat(b/tb, 'f', 2, 64) + " TB"
	case b >= gb:
		return strconv.FormatFloat(b/gb, 'f', 1, 64) + " GB"
	}
	return fmtNum(b) + " B"
}
