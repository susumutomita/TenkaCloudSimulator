package iaas

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"golang.org/x/crypto/ssh"
)

func idText(id int64) string { return strconv.FormatInt(id, 10) }

// orNull keeps a key in the answer while it says that there is no value.
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// view is the API form of a resource. Every key of a kind is always present, null when there
// is no value, so a search can tell an unknown key from an empty one.
func (u unit) view(r resource) (map[string]any, error) {
	v := map[string]any{"ID": idText(r.id), "CreatedAt": r.created}
	if kinds[r.kind].set["Name"] != nil {
		v["Name"] = r.name
	}
	if kinds[r.kind].set["Description"] != nil {
		v["Description"] = r.description
	}
	if kinds[r.kind].set["Tags"] != nil {
		v["Tags"] = append([]string{}, r.tags...)
		v["ModifiedAt"] = r.modified
	}
	var e error
	if kinds[r.kind].set["Icon"] != nil {
		if v["Icon"], e = u.iconView(r.links["icon"]); e != nil {
			return nil, e
		}
	}
	switch r.kind {
	case "switch":
		v["Scope"], v["Zone"], v["UserSubnet"], v["Bridge"] = "user", map[string]any{"Name": u.zone}, r.subnet(), nil
		// No router or appliance can exist here, so these are facts, not placeholders.
		v["Subnets"], v["Internet"], v["HybridConnection"], v["ApplianceCount"] = []any{}, nil, nil, 0
		if v["ServerCount"], e = u.serverCount(r.id); e != nil {
			return nil, e
		}
		if id := r.links["bridge"]; id != 0 {
			bridge, e := u.resource("bridge", id)
			if e != nil {
				return nil, e
			}
			v["Bridge"] = map[string]any{"ID": idText(id), "Name": bridge.name}
		}
	case "interface":
		// The address repeats the ID, so it is unique and never returns after a deletion.
		// 02 marks it as locally administered; no device answers to it.
		v["MACAddress"] = fmt.Sprintf("02:%02X:%02X:%02X:%02X:%02X", byte(r.id>>32), byte(r.id>>24), byte(r.id>>16), byte(r.id>>8), byte(r.id))
		v["IPAddress"], v["HostName"], v["UserIPAddress"], v["Server"] = nil, nil, orNull(r.spec.UserIPAddress), nil
		if v["Switch"], e = u.switchOf(r); e != nil {
			return nil, e
		}
		if v["PacketFilter"], e = u.filterOf(r); e != nil {
			return nil, e
		}
		if r.server != 0 {
			if v["Server"], e = u.serverRef(r.server); e != nil {
				return nil, e
			}
		}
	case "packetfilter":
		v["Expression"], v["ExpressionHash"] = append([]expression{}, r.spec.Expression...), r.expressionHash()
	case "bridge":
		v["Info"], v["SwitchInZone"] = nil, nil
		id, e := u.number("SELECT COALESCE(MAX(id),0) FROM sakura_links WHERE kind='bridge' AND target=?", r.id)
		if e != nil {
			return nil, e
		}
		if id != 0 {
			sw, e := u.resource("switch", id)
			if e != nil {
				return nil, e
			}
			servers, e := u.serverCount(id)
			if e != nil {
				return nil, e
			}
			v["SwitchInZone"] = map[string]any{"ID": idText(id), "Name": sw.name, "Scope": "user", "ServerCount": servers, "ApplianceCount": 0}
		}
	case "note":
		v["Class"], v["Content"], v["Scope"], v["Availability"] = r.spec.Class, r.spec.Content, "user", "available"
	case "icon":
		v["Scope"], v["Availability"] = "user", "available"
	case "sshkey":
		v["PublicKey"], v["Fingerprint"] = r.spec.PublicKey, nil
		if key, _, _, _, e := ssh.ParseAuthorizedKey([]byte(r.spec.PublicKey)); e == nil {
			v["Fingerprint"] = ssh.FingerprintLegacyMD5(key)
		}
	}
	return v, nil
}
func (u unit) views(all []resource) ([]map[string]any, error) {
	views := make([]map[string]any, len(all))
	for i, r := range all {
		var e error
		if views[i], e = u.view(r); e != nil {
			return nil, e
		}
	}
	return views, nil
}

func (r resource) subnet() any {
	if r.spec.DefaultRoute == "" {
		return nil
	}
	return map[string]any{"DefaultRoute": r.spec.DefaultRoute, "NetworkMaskLen": r.spec.NetworkMaskLen}
}

// expressionHash identifies one version of the rules. Its algorithm is local: clients only compare it.
func (r resource) expressionHash() string {
	b, _ := json.Marshal(r.spec.Expression)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}
func (u unit) serverCount(id int64) (int64, error) {
	return u.number("SELECT count(DISTINCT r.server) FROM sakura_links l JOIN sakura_resources r ON r.id=l.id WHERE l.kind='switch' AND l.target=?", id)
}
func (u unit) iconView(id int64) (any, error) {
	if id == 0 {
		return nil, nil
	}
	icon, e := u.resource("icon", id)
	if e != nil {
		return nil, e
	}
	return map[string]any{"ID": idText(id), "Name": icon.name, "Scope": "user"}, nil
}

// sharedSegmentID is a local ID that no switch can get. The SDK skips the disconnection of
// an interface whose switch has no ID.
const sharedSegmentID = "100000000000"

// switchOf describes where an interface is connected. The shared segment has no Subnet:
// there is no global address to give, and none is made up.
func (u unit) switchOf(r resource) (any, error) {
	id, connected := r.links["switch"]
	if !connected {
		return nil, nil
	}
	if id == 0 {
		return map[string]any{"ID": sharedSegmentID, "Scope": "shared", "Subnet": nil}, nil
	}
	sw, e := u.resource("switch", id)
	if e != nil {
		return nil, e
	}
	return map[string]any{"ID": idText(id), "Name": sw.name, "Scope": "user", "Subnet": nil, "UserSubnet": sw.subnet()}, nil
}
func (u unit) filterOf(r resource) (any, error) {
	id := r.links["packetfilter"]
	if id == 0 {
		return nil, nil
	}
	filter, e := u.resource("packetfilter", id)
	if e != nil {
		return nil, e
	}
	return map[string]any{"ID": idText(id), "Name": filter.name}, nil
}
