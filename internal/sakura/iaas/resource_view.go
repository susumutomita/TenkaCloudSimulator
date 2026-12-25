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

// The answers of every kind. Their fields are also the keys that Filter and Sort accept, so
// no second list can disagree with them. A member that is always null says that no router,
// guest or global address exists here.
type (
	ref     struct{ ID, Name string }
	iconRef struct{ ID, Name, Scope string }
	subnet  struct {
		DefaultRoute   string
		NetworkMaskLen int64
	}
	switchRow struct {
		ID, Name, Description string
		Tags                  []string
		Icon                  *iconRef
		Scope                 string
		Zone                  struct{ Name string }
		UserSubnet            *subnet
		Bridge                *ref
		Subnets               []any
		Internet              any
		HybridConnection      any
		ServerCount           int64
		ApplianceCount        int64
		CreatedAt, ModifiedAt string
	}
	switchRef struct {
		ID         string
		Name       string `json:",omitempty"`
		Scope      string
		Subnet     any
		UserSubnet *subnet
	}
	// nic is an interface inside the answer of its server.
	nic struct {
		ID, MACAddress                     string
		IPAddress, HostName, UserIPAddress any
		Switch                             *switchRef
		PacketFilter                       *ref
		CreatedAt                          string
	}
	interfaceRow struct {
		nic
		Server *ref
	}
	filterRow struct {
		ID, Name, Description string
		Expression            []expression
		ExpressionHash        string
		CreatedAt             string
	}
	bridgeRow struct {
		ID, Name, Description string
		Info                  any
		SwitchInZone          *bridged
		CreatedAt             string
	}
	bridged struct {
		ref
		Scope                       string
		ServerCount, ApplianceCount int64
	}
	noteRow struct {
		ID, Name, Description               string
		Tags                                []string
		Icon                                *iconRef
		Class, Content, Scope, Availability string
		CreatedAt, ModifiedAt               string
	}
	iconRow struct {
		ID, Name              string
		Tags                  []string
		Scope, Availability   string
		CreatedAt, ModifiedAt string
	}
	keyRow struct {
		ID, Name, Description string
		PublicKey             string
		Fingerprint           any
		CreatedAt             string
	}
)

// view is the answer for a resource that was read from the store.
func (u unit) view(r resource) (any, error) {
	id, tags, icon := idText(r.id), append([]string{}, r.tags...), r.links["icon"].icon()
	switch r.kind {
	case "switch":
		row := switchRow{ID: id, Name: r.name, Description: r.description, Tags: tags, Icon: icon, Scope: "user",
			UserSubnet: r.spec.subnet(), Bridge: r.links["bridge"].ref(), Subnets: []any{}, CreatedAt: r.created, ModifiedAt: r.modified}
		row.Zone.Name = u.zone
		var e error
		row.ServerCount, e = u.serverCount(r.id)
		return row, e
	case "interface":
		return interfaceRow{r.nic(), r.server.ref()}, nil
	case "packetfilter":
		return filterRow{id, r.name, r.description, append([]expression{}, r.spec.Expression...), r.expressionHash(), r.created}, nil
	case "bridge":
		row := bridgeRow{ID: id, Name: r.name, Description: r.description, CreatedAt: r.created}
		connected, e := u.resources("switch", " AND r.id IN (SELECT id FROM sakura_links WHERE kind='bridge' AND target=?)", r.id)
		if e != nil || len(connected) == 0 {
			return row, e
		}
		servers, e := u.serverCount(connected[0].id)
		row.SwitchInZone = &bridged{ref{idText(connected[0].id), connected[0].name}, "user", servers, 0}
		return row, e
	case "note":
		return noteRow{id, r.name, r.description, tags, icon, r.spec.Class, r.spec.Content, "user", "available", r.created, r.modified}, nil
	case "icon":
		return iconRow{id, r.name, tags, "user", "available", r.created, r.modified}, nil
	case "sshkey":
		row := keyRow{id, r.name, r.description, r.spec.PublicKey, nil, r.created}
		if key, _, _, _, e := ssh.ParseAuthorizedKey([]byte(r.spec.PublicKey)); e == nil {
			row.Fingerprint = ssh.FingerprintLegacyMD5(key)
		}
		return row, nil
	}
	return nil, ErrCorrupt
}
func (u unit) views(all []resource) ([]any, error) {
	views := make([]any, len(all))
	for i, r := range all {
		var e error
		if views[i], e = u.view(r); e != nil {
			return nil, e
		}
	}
	return views, nil
}

// nic describes an interface. Its address repeats the ID, so it is unique and never returns
// after a deletion. 02 marks it as locally administered; no device answers to it.
func (r resource) nic() nic {
	row := nic{ID: idText(r.id), UserIPAddress: orNull(r.spec.UserIPAddress), PacketFilter: r.links["packetfilter"].ref(), CreatedAt: r.created,
		MACAddress: fmt.Sprintf("02:%02X:%02X:%02X:%02X:%02X", byte(r.id>>32), byte(r.id>>24), byte(r.id>>16), byte(r.id>>8), byte(r.id))}
	if to, connected := r.links["switch"]; connected && to.ID == 0 {
		// There is no global address to give, and none is made up.
		row.Switch = &switchRef{ID: sharedSegmentID, Scope: "shared"}
	} else if connected {
		row.Switch = &switchRef{ID: idText(to.ID), Name: to.Name, Scope: "user", UserSubnet: to.Spec.subnet()}
	}
	return row
}

// sharedSegmentID is a local ID that no switch can get. The SDK skips the disconnection of
// an interface whose switch has no ID.
const sharedSegmentID = "100000000000"

func (s spec) subnet() *subnet {
	if s.DefaultRoute == "" {
		return nil
	}
	return &subnet{s.DefaultRoute, s.NetworkMaskLen}
}
func (l link) icon() *iconRef {
	if l.ID == 0 {
		return nil
	}
	return &iconRef{idText(l.ID), l.Name, "user"}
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
