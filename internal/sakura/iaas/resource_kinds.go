package iaas

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/jpeg" // with PNG, the two icon formats that the control panel documents
	"image/png"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

type setter = func(*resource, any) error

// kind is one resource type: its names, its local limit, the answer type that a search
// reads its keys from, and the only fields that it accepts.
type kind struct {
	one, many string
	limit     int64
	row       any
	indexed   bool // the rows of a search have the documented Index
	set       map[string]setter
	once      map[string]setter // accepted at creation only
	to        []string          // the kinds that /to/<kind> connects and disconnects
}

var (
	setName  = setText("Name", 1, 64, func(r *resource) *string { return &r.name })
	setNotes = func(max int) setter {
		return setText("Description", 0, max, func(r *resource) *string { return &r.description })
	}
	// The limits of switches, bridges and SSH keys are the documented quotas; the others are local bounds.
	kinds = map[string]kind{
		"switch": {one: "Switch", many: "Switches", limit: 20, row: switchRow{}, indexed: true, to: []string{"bridge"},
			set: map[string]setter{"Name": setName, "Description": setNotes(512), "Tags": setTags, "Icon": setIcon, "UserSubnet": setUserSubnet}},
		"interface": {one: "Interface", many: "Interfaces", limit: 1000, row: interfaceRow{}, indexed: true, to: []string{"switch", "packetfilter"},
			set: map[string]setter{"UserIPAddress": setUserIP, "Index": setNothing, "UpstreamType": setNothing}, once: map[string]setter{"Server": setServer}},
		"packetfilter": {one: "PacketFilter", many: "PacketFilters", limit: 100, row: filterRow{}, indexed: true,
			set: map[string]setter{"Name": setName, "Description": setNotes(512), "Expression": setExpression, "CreatedAt": setNothing}},
		"bridge": {one: "Bridge", many: "Bridges", limit: 4, row: bridgeRow{}, indexed: true,
			set: map[string]setter{"Name": setName, "Description": setNotes(512)}, once: map[string]setter{"Region": setNothing}},
		"note": {one: "Note", many: "Notes", limit: 100, row: noteRow{}, indexed: true,
			set: map[string]setter{"Name": setName, "Description": setNotes(1000), "Tags": setTags, "Icon": setIcon, "Class": setClass, "Content": setContent}},
		"icon": {one: "Icon", many: "Icons", limit: 100, row: iconRow{}, indexed: true,
			set: map[string]setter{"Name": setName, "Tags": setTags, "ID": setNothing}, once: map[string]setter{"Image": setImage}},
		"sshkey": {one: "SSHKey", many: "SSHKeys", limit: 200, row: keyRow{}, indexed: true,
			set: map[string]setter{"Name": setName, "Description": setNotes(512)}, once: map[string]setter{"PublicKey": setPublicKey}},
	}
	// Servers and disks have their own handlers and share only the search.
	serverKind = kind{many: "Servers", limit: 100, row: serverRow{}}
	diskKind   = kind{many: "Disks", limit: 100, row: diskRow{}}
)

// apply writes only the fields that the request has, then requires a complete resource.
func (r *resource) apply(fields map[string]any, create bool) error {
	k := kinds[r.kind]
	for name := range fields {
		if k.set[name] == nil && (k.once[name] == nil || !create) {
			return unsupported("%s.%s is not supported by this operation", k.one, name)
		}
	}
	for name, v := range fields {
		set := k.set[name]
		if set == nil {
			set = k.once[name]
		}
		if e := set(r, v); e != nil {
			return e
		}
	}
	for field, absent := range map[string]bool{
		"Name":      k.set["Name"] != nil && r.name == "",
		"Content":   r.kind == "note" && r.spec.Content == "",
		"Image":     r.kind == "icon" && len(r.spec.Images) == 0,
		"PublicKey": r.kind == "sshkey" && r.spec.PublicKey == "",
	} {
		if absent {
			return invalid("%s.%s is required", k.one, field)
		}
	}
	return nil
}

func setText(name string, min, max int, field func(*resource) *string) setter {
	return func(r *resource, v any) error {
		s, ok := v.(string)
		if !ok || !textOK(s, min, max) {
			return invalid("%s must be a text of %d to %d characters", name, min, max)
		}
		*field(r) = s
		return nil
	}
}
func parseTags(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok || len(list) > maxTags {
		return nil, invalid("Tags must be an array of at most %d texts", maxTags)
	}
	tags := make([]string, len(list))
	for i, item := range list {
		if tags[i], ok = item.(string); !ok || !textOK(tags[i], 1, 64) {
			return nil, invalid("A tag must be a text of 1 to 64 characters")
		}
	}
	return tags, nil
}
func setTags(r *resource, v any) (e error) {
	r.tags, e = parseTags(v)
	return e
}

// reference reads {"ID": …}. The SDK writes ID 0 for "none", like null and an empty object.
func reference(name string, v any) (int64, error) {
	if neutralIcon(v) {
		return 0, nil
	}
	m, ok := v.(map[string]any)
	if !ok || keys(m, "ID", "Description", "Tags", "WaitDiskMigration") != nil {
		return 0, invalid("%s must be an object with an ID", name)
	}
	for key, member := range m { // the SDK writes the empty members of the resource beside its ID
		if key != "ID" && member != "" && member != false && !neutralArray(member) {
			return 0, invalid("%s must have only an ID", name)
		}
	}
	id, e := numericID(m["ID"])
	if e != nil {
		return 0, invalid("%s.ID must be a resource ID", name)
	}
	return id, nil
}
func setIcon(r *resource, v any) error {
	id, e := reference("Icon", v)
	r.links = map[string]link{"icon": {ID: id}}
	return e
}
func setServer(r *resource, v any) (e error) {
	r.server.ID, e = reference("Server", v)
	return e
}

// setNothing accepts the empty members that the SDK always writes, such as the zero time.
func setNothing(_ *resource, v any) error {
	if n, ok := v.(json.Number); neutralObject(v) || v == "" || v == "0001-01-01T00:00:00Z" || ok && n == "0" {
		return nil
	}
	return unsupported("ID, Index, UpstreamType, CreatedAt and Region are set by the service")
}
func ipv4(v any) (string, bool) {
	if v == nil || v == "" {
		return "", true
	}
	s, _ := v.(string)
	a, e := netip.ParseAddr(s)
	return s, e == nil && a.Is4()
}
func setUserIP(r *resource, v any) error {
	s, ok := ipv4(v)
	if !ok {
		return invalid("UserIPAddress must be an IPv4 address")
	}
	r.spec.UserIPAddress = s
	return nil
}
func setUserSubnet(r *resource, v any) error {
	r.spec.DefaultRoute, r.spec.NetworkMaskLen = "", 0
	if neutralObject(v) {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok || keys(m, "DefaultRoute", "NetworkMaskLen") != nil {
		return invalid("UserSubnet has only DefaultRoute and NetworkMaskLen")
	}
	route, ok := ipv4(m["DefaultRoute"])
	length, e := integer(m["NetworkMaskLen"])
	if route == "" && ok && (length == 0 && e == nil || m["NetworkMaskLen"] == nil) {
		return nil // what the SDK writes for a switch without a subnet
	}
	if !ok || route == "" || e != nil || length < 1 || length > 32 {
		return invalid("UserSubnet needs an IPv4 DefaultRoute and a NetworkMaskLen of 1 to 32")
	}
	r.spec.DefaultRoute, r.spec.NetworkMaskLen = route, length
	return nil
}
func setClass(r *resource, v any) error {
	if v != "shell" && v != "yaml_cloud_config" {
		return invalid("Class must be shell or yaml_cloud_config")
	}
	r.spec.Class = v.(string)
	return nil
}
func setContent(r *resource, v any) error {
	s, ok := v.(string)
	if n := utf8.RuneCountInString(s); !ok || n < 1 || n > 10000 || strings.ContainsRune(s, 0) {
		return invalid("Content must be a text of 1 to 10000 characters")
	}
	r.spec.Content = s
	return nil
}

// iconSizes are the documented values of Size and their pixels.
var iconSizes = map[string]int{"small": 16, "medium": 32, "large": 64}

// maxScans bounds the work of one JPEG: a scan can take 14 bytes of a request and still cost
// a pass over the whole image. A usual progressive JPEG has about 10.
const maxScans = 20

// setImage decodes the image once, when it arrives, and keeps only the documented sizes. So a
// damaged image is refused at once, and no later read has to decode anything.
func setImage(r *resource, v any) error {
	s, _ := v.(string)
	b, e := base64.StdEncoding.DecodeString(s)
	if e != nil {
		return invalid("Image must be Base64")
	}
	c, format, e := image.DecodeConfig(bytes.NewReader(b))
	if e != nil || format != "png" && format != "jpeg" || c.Width < 1 || c.Height < 1 || c.Width > 1024 || c.Height > 1024 {
		return invalid("Image must be a PNG or JPEG of at most 1024 x 1024 pixels")
	}
	// Compressed data never holds these two bytes, so the count is at least that of the scans.
	if format == "jpeg" && bytes.Count(b, []byte{0xFF, 0xDA}) > maxScans {
		return invalid("A JPEG image must have at most %d scans", maxScans)
	}
	from, _, e := image.Decode(bytes.NewReader(b))
	if e != nil {
		return invalid("Image is damaged or incomplete")
	}
	r.spec.Images = map[string][]byte{}
	for name, side := range iconSizes {
		to, all := image.NewNRGBA(image.Rect(0, 0, side, side)), from.Bounds()
		for y := range side {
			for x := range side {
				to.Set(x, y, from.At(all.Min.X+x*all.Dx()/side, all.Min.Y+y*all.Dy()/side))
			}
		}
		var out bytes.Buffer
		if e = png.Encode(&out, to); e != nil {
			return e
		}
		r.spec.Images[name] = out.Bytes()
	}
	return nil
}
func setPublicKey(r *resource, v any) error {
	s, _ := v.(string)
	bad := invalid("PublicKey must be one OpenSSH public key of at most 2048 characters")
	if len(s) > 2048 || strings.ContainsAny(strings.TrimSpace(s), "\r\n") {
		return bad
	}
	if _, _, options, _, e := ssh.ParseAuthorizedKey([]byte(s)); e != nil || len(options) > 0 {
		return bad
	}
	r.spec.PublicKey = s
	return nil
}

// expression is one packet filter rule. The rules are stored in order and never applied to traffic.
type expression struct{ Protocol, SourceNetwork, SourcePort, DestinationPort, Action, Description string }

func setExpression(r *resource, v any) error {
	list, ok := v.([]any)
	if v != nil && !ok || len(list) > 30 {
		return invalid("Expression must be an array of at most 30 rules")
	}
	rules := make([]expression, len(list))
	for i, item := range list {
		rule, e := parseRule(item)
		if e != nil {
			return e
		}
		rules[i] = rule
	}
	if b, _ := json.Marshal(rules); len(b) > 8192 {
		return invalid("Expression must be at most 8192 characters of JSON")
	}
	r.spec.Expression = rules
	return nil
}
func parseRule(v any) (expression, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return expression{}, invalid("A rule must be an object")
	}
	field := map[string]string{}
	for name, v := range m {
		switch name {
		case "Protocol", "SourceNetwork", "SourcePort", "DestinationPort", "Action", "Description":
		default:
			return expression{}, unsupported("Expression.%s is not supported", name)
		}
		switch v := v.(type) {
		case nil:
		case string:
			field[name] = v
		case json.Number: // the reference sends a port as a number
			field[name] = v.String()
		default:
			return expression{}, invalid("Expression.%s must be a text", name)
		}
	}
	x := expression{field["Protocol"], field["SourceNetwork"], field["SourcePort"], field["DestinationPort"], field["Action"], field["Description"]}
	fromRange, fromOK := portRange(x.SourcePort)
	toRange, toOK := portRange(x.DestinationPort)
	ports := x.Protocol == "tcp" || x.Protocol == "udp"
	switch {
	case !ports && x.Protocol != "icmp" && x.Protocol != "fragment" && x.Protocol != "ip":
		return x, invalid("Protocol must be tcp, udp, icmp, fragment or ip")
	case x.Action != "allow" && x.Action != "deny":
		return x, invalid("Action must be allow or deny")
	case !ports && x.SourcePort+x.DestinationPort != "":
		return x, invalid("Only tcp and udp rules have ports")
	case !fromOK || !toOK:
		return x, invalid("A port must be 0 to 65535 or a range such as 1024-2048")
	case fromRange && toRange:
		return x, invalid("Only one of SourcePort and DestinationPort can be a range")
	case !network(x.SourceNetwork):
		return x, invalid("SourceNetwork must be an IPv4 address or network")
	case !textOK(x.Description, 0, 512):
		return x, invalid("A rule description must be a text of at most 512 characters")
	}
	return x, nil
}
func portRange(s string) (isRange, ok bool) {
	if s == "" {
		return false, true
	}
	first, last, isRange := strings.Cut(s, "-")
	from, e := strconv.ParseUint(first, 10, 16)
	if e != nil || !isRange {
		return false, e == nil
	}
	to, e := strconv.ParseUint(last, 10, 16)
	return true, e == nil && from <= to
}

// network accepts an address, address/length and address/mask, as the reference does.
func network(s string) bool {
	host, mask, masked := strings.Cut(s, "/")
	if _, ok := ipv4(host); !ok || host == "" {
		return s == ""
	}
	if !masked {
		return true
	}
	if n, e := strconv.ParseUint(mask, 10, 8); e == nil {
		return n <= 32
	}
	_, bits := net.IPMask(net.ParseIP(mask).To4()).Size()
	return bits == 32
}
