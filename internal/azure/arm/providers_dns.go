package arm

import (
	"net/netip"
	"strings"
	"unicode/utf8"
)

// Reviewed bounded specifications of Azure DNS and Azure Private DNS: zones,
// record sets and virtual network links as records. No name server answers.

const (
	recordSetLimit      = 500 // of the simulator; Azure allows 10,000 and 25,000
	recordsPerSet       = 20
	textRecordsPerSet   = 400
	textCharactersOfSet = 4096
	linkLimit           = 100
	maxTTL              = 1<<31 - 1
)

var (
	zoneName   = name(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+$`)
	recordName = name(`^(@|\*|(\*\.)?[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)$`)
	hostName   = name(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*\.?$`)

	// The names are in the reserved top-level domain "invalid", so that no
	// delegation can point to a server of Azure or of anyone else.
	nameServers = []string{"ns1.tenkacloud.invalid.", "ns2.tenkacloud.invalid.", "ns3.tenkacloud.invalid.", "ns4.tenkacloud.invalid."}

	// The private zone names that Azure documents as blocked from creation.
	reservedZones = []string{"azclient.ms", "azclient.us", "azclient.cn", "azure.com", "azure.us", "azure.cn",
		"cloudapp.net", "usgovcloudapp.net", "chinacloudapp.cn", "core.windows.net", "core.usgovcloudapi.net", "core.chinacloudapi.cn",
		"microsoft.com", "microsoft.us", "microsoft.cn", "msidentity.com", "msidentity.us", "msidentity.cn",
		"trafficmanager.net", "usgovtrafficmanager.net", "trafficmanager.cn", "windows.net", "usgovcloudapi.net", "chinacloudapi.cn"}
)

// dnsFlavor holds what the two official definitions spell differently.
type dnsFlavor struct {
	zones      string // type of the zone
	ttl        string
	minimumTTL string
	members    map[string]string // record type to member of the properties
}

var (
	publicDNS = dnsFlavor{"dnsZones", "TTL", "minimumTTL", map[string]string{"A": "ARecords", "AAAA": "AAAARecords", "CAA": "caaRecords", "CNAME": "CNAMERecord",
		"MX": "MXRecords", "NS": "NSRecords", "PTR": "PTRRecords", "SOA": "SOARecord", "SRV": "SRVRecords", "TXT": "TXTRecords"}}
	privateDNS = dnsFlavor{"privateDnsZones", "ttl", "minimumTtl", map[string]string{"A": "aRecords", "AAAA": "aaaaRecords", "CNAME": "cnameRecord",
		"MX": "mxRecords", "PTR": "ptrRecords", "SOA": "soaRecord", "SRV": "srvRecords", "TXT": "txtRecords"}}
)

var dns = &Provider{
	Namespace: "Microsoft.Network", Model: "Microsoft.Network.dns", APIVersion: "2018-05-01", Title: "DNS zones", Issues: catalogIssue,
	Types: append([]*ResourceType{{Name: "dnsZones", Title: "DNS zones", Limit: 50, NamePattern: zoneName, Global: true,
		Generate: map[string]any{"properties.zoneType": "Public", "properties.maxNumberOfRecordSets": int64(recordSetLimit),
			"properties.maxNumberOfRecordsPerRecordSet": int64(recordsPerSet), "properties.nameServers": nameServerList("")},
		Unsupported: map[string]string{
			"properties.registrationVirtualNetworks": "use a private DNS zone (Microsoft.Network/privateDnsZones) with virtual network links.",
			"properties.resolutionVirtualNetworks":   "use a private DNS zone (Microsoft.Network/privateDnsZones) with virtual network links.",
		},
		Check: zoneCheck,
		First: []FirstChild{{Type: "dnsZones/SOA", Name: "@", Body: publicDNS.authority, Fixed: true}, {Type: "dnsZones/NS", Name: "@", Fixed: true,
			Body: func() map[string]any {
				return map[string]any{"properties": map[string]any{"TTL": int64(172800), "NSRecords": nameServerList("nsdname")}}
			}}},
		Derived: map[string]Derive{"properties.numberOfRecordSets": counted(publicDNS.types()...)},
		Form:    []string{"location"}, Defaults: map[string]any{"location": "global"}}},
		publicDNS.recordTypes(map[string]string{"properties.targetResource": "alias record sets are not simulated."})...),
	Bindings: append(standard("dnsZones", "Zones_CreateOrUpdate", "Zones_Get", "Zones_Update", "Zones_Delete", "Zones_ListByResourceGroup", "Zones_List",
		map[string][]string{"Zones_ListByResourceGroup": {"$top"}, "Zones_List": {"$top"}}),
		publicDNS.bindings("RecordSets_ListByDnsZone", "RecordSets_ListAllByDnsZone")...),
	Bounds: []string{
		"Zones and record sets are records: no name server answers a query, and the four name server names end in tenkacloud.invalid, which can never be delegated to.",
		"A zone is created with an SOA and an NS record set at '@'. Both exist as long as the zone; the host of the SOA and the four name servers cannot be changed.",
		"A record set carries only records of its own type: at most 20, or 400 for TXT, whose strings have at most 255 characters each and 4,096 in one record set. A CNAME record set shares its name with no other record set and cannot be at '@'. The simulator allows 500 record sets for each zone.",
		"If-Match and If-None-Match are compared with the ETag of the zone or record set (HTTP 412 PreconditionFailed).",
		"Alias record sets (targetResource), DNSSEC, zones of type Private and the lookup of alias references are not simulated.",
	},
}

var privateDNSProvider = &Provider{
	Namespace: "Microsoft.Network", Model: "Microsoft.Network.privateDns", APIVersion: "2024-06-01", Title: "Private DNS zones", Issues: catalogIssue,
	Types: append([]*ResourceType{{Name: "privateDnsZones", Title: "Private DNS zones", Limit: 50, NamePattern: zoneName, Global: true,
		Generate: map[string]any{"properties.maxNumberOfRecordSets": int64(recordSetLimit), "properties.maxNumberOfVirtualNetworkLinks": int64(linkLimit),
			"properties.maxNumberOfVirtualNetworkLinksWithRegistration": int64(0), "properties.numberOfVirtualNetworkLinksWithRegistration": int64(0)},
		Check: zoneCheck,
		First: []FirstChild{{Type: "privateDnsZones/SOA", Name: "@", Body: privateDNS.authority, Fixed: true}},
		Derived: map[string]Derive{"properties.numberOfRecordSets": counted(privateDNS.types()...),
			"properties.numberOfVirtualNetworkLinks": counted("microsoft.network/privatednszones/virtualnetworklinks")},
		Form: []string{"location"}, Defaults: map[string]any{"location": "global"}},
		{Name: "privateDnsZones/virtualNetworkLinks", Title: "Virtual network links", Limit: linkLimit, NamePattern: networkName, Global: true, Holds: "CannotDeleteResource",
			Generate: map[string]any{"properties.virtualNetworkLinkState": "Completed", "properties.registrationEnabled": false, "properties.resolutionPolicy": "Default"},
			Refs:     []Ref{{Path: "properties.virtualNetwork.id", Type: "Microsoft.Network/virtualNetworks", Cascade: true}},
			Check:    linkCheck, Form: []string{"location", "properties.virtualNetwork.id"}, Defaults: map[string]any{"location": "global"}}},
		privateDNS.recordTypes(nil)...),
	Bindings: append(append(standard("privateDnsZones", "PrivateZones_CreateOrUpdate", "PrivateZones_Get", "PrivateZones_Update", "PrivateZones_Delete", "PrivateZones_ListByResourceGroup", "PrivateZones_List",
		map[string][]string{"PrivateZones_ListByResourceGroup": {"$top"}, "PrivateZones_List": {"$top"}}),
		Binding{Operation: "VirtualNetworkLinks_CreateOrUpdate", Kind: Put, Type: "privateDnsZones/virtualNetworkLinks"},
		Binding{Operation: "VirtualNetworkLinks_Get", Kind: Get, Type: "privateDnsZones/virtualNetworkLinks"},
		Binding{Operation: "VirtualNetworkLinks_Update", Kind: Patch, Type: "privateDnsZones/virtualNetworkLinks"},
		Binding{Operation: "VirtualNetworkLinks_Delete", Kind: Delete, Type: "privateDnsZones/virtualNetworkLinks"},
		Binding{Operation: "VirtualNetworkLinks_List", Kind: List, Type: "privateDnsZones/virtualNetworkLinks", Query: []string{"$top"}}),
		privateDNS.bindings("RecordSets_List")...),
	Bounds: []string{
		"Zones, record sets and links are records: nothing in the simulator resolves a name through them. The rules of record sets are those of the public DNS zones, without CAA and NS.",
		"A zone has 2 to 34 labels, and the names that Azure reserves, such as azure.com or windows.net, are refused.",
		"A virtual network link names an existing virtual network, once for each zone, and is deleted together with the network. A zone with links cannot be deleted. Automatic registration (registrationEnabled: true) is refused, because the catalog has no virtual machine to register.",
		"If-Match and If-None-Match are compared with the ETag of the zone, record set or link (HTTP 412 PreconditionFailed).",
	},
}

func nameServerList(member string) []any {
	out := make([]any, len(nameServers))
	for i, server := range nameServers {
		out[i] = server
		if member != "" {
			out[i] = map[string]any{member: server}
		}
	}
	return out
}

// types lists the lower-case full record set types.
func (f dnsFlavor) types() []string {
	var out []string
	for _, kind := range sortedKeys(f.members) {
		out = append(out, strings.ToLower("Microsoft.Network/"+f.zones+"/"+kind))
	}
	return out
}

// recordTypes returns one resource type for each record type, which together
// are the record sets of a zone.
func (f dnsFlavor) recordTypes(unsupported map[string]string) []*ResourceType {
	var out []*ResourceType
	for _, kind := range sortedKeys(f.members) {
		form := []string{"properties." + f.ttl}
		if kind == "CNAME" {
			form = append(form, "properties."+f.members[kind]+".cname")
		}
		out = append(out, &ResourceType{Name: f.zones + "/" + kind, Title: kind + " record sets", Limit: recordSetLimit, Set: "record sets", NamePattern: recordName,
			Unsupported: unsupported, Check: func(c *Change) error { return f.recordCheck(c, kind) },
			Form: form, Defaults: map[string]any{"properties." + f.ttl: int64(3600)}})
	}
	return out
}

// bindings binds the operations with a {recordType} segment to every record
// type, and the lists of the whole zone.
func (f dnsFlavor) bindings(lists ...string) []Binding {
	page := []string{"$top", recordSuffix}
	var out []Binding
	for _, kind := range sortedKeys(f.members) {
		at := f.zones + "/" + kind
		out = append(out, Binding{Operation: "RecordSets_CreateOrUpdate", Kind: Put, Type: at}, Binding{Operation: "RecordSets_Get", Kind: Get, Type: at},
			Binding{Operation: "RecordSets_Update", Kind: Patch, Type: at}, Binding{Operation: "RecordSets_Delete", Kind: Delete, Type: at},
			Binding{Operation: "RecordSets_ListByType", Kind: List, Type: at, Query: page})
	}
	for _, list := range lists {
		out = append(out, Binding{Operation: list, Kind: List, Type: f.zones + "/A", Query: page})
	}
	return out
}

func badRecord(format string, args ...any) error { return fail(400, "BadRequest", format, args...) }

func labelsFit(text string) bool {
	for _, label := range strings.Split(text, ".") {
		if len(label) > 63 {
			return false
		}
	}
	return true
}

func zoneCheck(c *Change) error {
	if c.Previous == nil && (len(c.Name) > 63 || strings.Count(c.Name, ".") > 33) {
		return fail(400, "InvalidResourceName", "A zone name has at most 63 characters and 34 labels.")
	}
	if strings.HasSuffix(text(c.Document, "type"), "/dnsZones") {
		if !strings.EqualFold(text(c.Document, "properties.zoneType"), "Public") {
			return refuse("Member 'properties.zoneType' must be Public; private zones are Microsoft.Network/privateDnsZones.")
		}
		return nil
	}
	if equalsAny(c.Name, reservedZones...) {
		return badRecord("The private DNS zone name '%s' is reserved.", c.Name)
	}
	return nil
}

func linkCheck(c *Change) error {
	if registration, _ := lookup(c.Document, "properties.registrationEnabled"); registration == true {
		return refuse("Member 'properties.registrationEnabled' must be false: the simulator has no virtual machine to register.")
	}
	network := text(c.Document, "properties.virtualNetwork.id")
	if network == "" {
		return refuse("Member 'properties.virtualNetwork.id' must name a virtual network.")
	}
	if before := text(c.Previous, "properties.virtualNetwork.id"); before != "" && !strings.EqualFold(before, network) {
		return fail(400, "PropertyChangeNotAllowed", "Changing property 'properties.virtualNetwork' is not allowed.")
	}
	for _, sibling := range c.Siblings {
		if strings.EqualFold(text(sibling, "properties.virtualNetwork.id"), network) {
			return fail(409, "Conflict", "The virtual network is already linked to this zone by '%s'.", sibling["name"])
		}
	}
	if text(c.Document, "properties.resolutionPolicy") == "NxDomainRedirect" && !strings.HasPrefix(strings.ToLower(text(c.Parent, "name")), "privatelink.") {
		return badRecord("The resolution policy NxDomainRedirect is only for private link zones (privatelink.*).")
	}
	return nil
}

// authority is the body of the SOA record set of a new zone.
func (f dnsFlavor) authority() map[string]any {
	return map[string]any{"properties": map[string]any{f.ttl: int64(3600), f.members["SOA"]: map[string]any{
		"host": nameServers[0], "email": "hostmaster.tenkacloud.invalid", "serialNumber": int64(1),
		"refreshTime": int64(3600), "retryTime": int64(300), "expireTime": int64(2419200), f.minimumTTL: int64(300)}}}
}

func (f dnsFlavor) recordCheck(c *Change, kind string) error {
	zone := text(c.Parent, "name")
	if c.Previous == nil {
		if err := f.recordNameCheck(c, kind, zone); err != nil {
			return err
		}
	}
	properties, _ := c.Document["properties"].(map[string]any)
	for other, member := range f.members {
		if _, ok := properties[member]; ok && other != kind {
			return badRecord("A record set of type %s cannot have the member '%s'.", kind, member)
		}
	}
	if ttl, ok := number(properties, f.ttl); !ok || ttl < 1 || ttl > maxTTL {
		return badRecord("The member '%s' of a record set must be between 1 and %d.", f.ttl, maxTTL)
	}
	properties["fqdn"] = c.Name + "." + zone + "."
	if c.Name == "@" {
		properties["fqdn"] = zone + "."
	}
	if c.Parent["type"] == "Microsoft.Network/privateDnsZones" {
		properties["isAutoRegistered"] = false
	}
	switch kind {
	case "CNAME":
		record, _ := properties[f.members[kind]].(map[string]any)
		return targetHost(kind, record, "cname")
	case "SOA":
		return f.authorityCheck(c, properties)
	}
	records, _ := properties[f.members[kind]].([]any)
	limit := recordsPerSet
	if kind == "TXT" {
		limit = textRecordsPerSet
	}
	if len(records) > limit {
		return badRecord("A record set of type %s has at most %d records.", kind, limit)
	}
	seen, characters := map[string]bool{}, 0
	for _, item := range records {
		record, _ := item.(map[string]any)
		if err := recordValue(kind, record, &characters); err != nil {
			return err
		}
		written, err := encode(record)
		if err != nil {
			return err
		}
		if written = strings.ToLower(written); kind != "TXT" && seen[written] {
			return badRecord("The record set has the same record twice.")
		}
		seen[written] = true
	}
	if kind == "NS" && c.Name == "@" {
		for _, server := range nameServers {
			if !seen[`{"nsdname":"`+server+`"}`] {
				return badRecord("The name server '%s' of the zone cannot be removed from the NS record set at '@'.", server)
			}
		}
	}
	return nil
}

// recordNameCheck applies the rules of a new record set name, among them that
// a CNAME record set shares its name with no other record set.
func (f dnsFlavor) recordNameCheck(c *Change, kind, zone string) error {
	if len(c.Name)+len(zone)+1 > 253 || !labelsFit(c.Name) {
		return fail(400, "InvalidResourceName", "A name has at most 253 characters with its zone, and 63 in each label.")
	}
	switch wildcard := strings.HasPrefix(c.Name, "*"); {
	case kind == "SOA" && c.Name != "@", kind == "CNAME" && c.Name == "@":
		return badRecord("A record set of type %s cannot have the name '%s'.", kind, c.Name)
	case kind == "NS" && wildcard:
		return badRecord("A record set of type NS cannot be a wildcard.")
	case kind == "SRV" && !serviceName(c.Name):
		return badRecord("The name of an SRV record set must start with a service and a protocol, such as _sip._tcp.")
	}
	id := text(c.Parent, "id")
	for other := range f.members {
		if other == kind || kind != "CNAME" && other != "CNAME" {
			continue
		}
		taken, err := c.Resource(id + "/" + other + "/" + c.Name)
		if err != nil {
			return err
		}
		if taken != nil {
			return fail(409, "Conflict", "A record set of type %s cannot be created: '%s' already has a record set of type %s, and a CNAME record set must be the only one with its name.", kind, c.Name, other)
		}
	}
	return nil
}

func serviceName(name string) bool {
	labels := strings.Split(name, ".")
	return len(labels) >= 2 && len(labels[0]) > 1 && len(labels[1]) > 1 && labels[0][0] == '_' && labels[1][0] == '_'
}

// authorityCheck keeps the host of the zone and every member that the request
// leaves out.
func (f dnsFlavor) authorityCheck(c *Change, properties map[string]any) error {
	member := f.members["SOA"]
	record, _ := properties[member].(map[string]any)
	if record == nil {
		record = map[string]any{}
		properties[member] = record
	}
	before, _ := lookup(c.Previous, "properties."+member)
	stored, _ := before.(map[string]any)
	for field, value := range stored {
		if _, ok := record[field]; !ok {
			record[field] = value
		}
	}
	if !strings.EqualFold(text(record, "host"), nameServers[0]) {
		return badRecord("The host of the SOA record cannot be changed.")
	}
	if email := text(record, "email"); len(email) > 253 || !hostName.MatchString(email) || !labelsFit(email) {
		return badRecord("The email of the SOA record must be written as a domain name, such as hostmaster.example.com.")
	}
	for _, field := range []string{"serialNumber", "refreshTime", "retryTime", "expireTime", f.minimumTTL} {
		if n, _ := number(record, field); n < 0 || n > 1<<32-1 {
			return badRecord("The member '%s' of the SOA record is out of range.", field)
		}
	}
	return nil
}

func targetHost(kind string, record map[string]any, member string) error {
	host := text(record, member)
	if len(host) > 254 || !hostName.MatchString(host) || !labelsFit(host) {
		return badRecord("The member '%s' of a %s record must be a domain name.", member, kind)
	}
	return nil
}

// recordValue validates one record of a list; characters counts the text of
// the whole record set.
func recordValue(kind string, record map[string]any, characters *int) error {
	short := func(members ...string) error {
		for _, member := range members {
			if n, ok := number(record, member); !ok || n < 0 || n > 65535 {
				return badRecord("The member '%s' of a %s record must be between 0 and 65535.", member, kind)
			}
		}
		return nil
	}
	switch kind {
	case "A":
		if address, err := netip.ParseAddr(text(record, "ipv4Address")); err != nil || !address.Is4() {
			return badRecord("An A record needs an IPv4 address.")
		}
	case "AAAA":
		if address, err := netip.ParseAddr(text(record, "ipv6Address")); err != nil || !address.Is6() || address.Zone() != "" {
			return badRecord("An AAAA record needs an IPv6 address.")
		}
	case "CAA":
		if flags, ok := number(record, "flags"); !ok || flags < 0 || flags > 255 {
			return badRecord("The flags of a CAA record must be between 0 and 255.")
		}
		if value := text(record, "value"); !equalsAny(text(record, "tag"), "issue", "issuewild", "iodef") || value == "" || len(value) > 1024 {
			return badRecord("A CAA record needs a tag issue, issuewild or iodef and a value of at most 1,024 characters.")
		}
	case "MX":
		if err := short("preference"); err != nil {
			return err
		}
		return targetHost(kind, record, "exchange")
	case "NS":
		return targetHost(kind, record, "nsdname")
	case "PTR":
		return targetHost(kind, record, "ptrdname")
	case "SRV":
		if err := short("priority", "weight", "port"); err != nil {
			return err
		}
		return targetHost(kind, record, "target")
	case "TXT":
		values := strings_(record, "value")
		if len(values) == 0 {
			return badRecord("A TXT record needs at least one string.")
		}
		for _, value := range values {
			length := utf8.RuneCountInString(value)
			if *characters += length; length > 255 || *characters > textCharactersOfSet {
				return badRecord("A string of a TXT record has at most 255 characters, and a TXT record set at most %d.", textCharactersOfSet)
			}
		}
	}
	return nil
}
