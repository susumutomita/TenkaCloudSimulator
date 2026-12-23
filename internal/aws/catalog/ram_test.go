package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const ramOther = "111111111111"

func newRAM(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, ram)
	// A clock with milliseconds shows that stored times keep them.
	h.now = h.now.Add(123 * time.Millisecond)
	return h
}

func (h *harness) ramIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "ram", region)
	return h.do(req)
}

func (h *harness) ramCall(op string, input any) reply {
	h.t.Helper()
	return h.ramIn("us-east-1", "POST", "/"+strings.ToLower(op), input)
}

func (h *harness) ramShare(name string, principals ...string) string {
	h.t.Helper()
	in := map[string]any{"name": name}
	if len(principals) > 0 {
		in["principals"] = principals
	}
	r := h.ramCall("CreateResourceShare", in)
	expect(h.t, r, 200, "")
	return str(r.body["resourceShare"].(map[string]any)["resourceShareArn"])
}

func (h *harness) ramCount(table string) (n int) {
	h.t.Helper()
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// ramState is every row the service owns, to prove that a refusal changed nothing.
func (h *harness) ramState() string {
	h.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn,document,tags,generation FROM aws_catalog_resources WHERE service='ram' ORDER BY arn",
		"SELECT share,principal,created_ms,updated_ms FROM aws_ram_associations ORDER BY seq",
		"SELECT share,resource,created_ms,updated_ms FROM aws_ram_resources ORDER BY seq",
		"SELECT id,share,receiver,sent_ms,status FROM aws_ram_invitations ORDER BY seq",
		"SELECT region,operation,token,fingerprint,result FROM aws_ram_tokens ORDER BY token",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			h.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				h.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func ramItems(t *testing.T, r reply, member string) []map[string]any {
	t.Helper()
	items, ok := r.body[member].([]any)
	if !ok {
		t.Fatalf("%s missing: %s", member, r.raw)
	}
	out := []map[string]any{}
	for _, item := range items {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestRAMShareWithPrincipalsInvitationAndAcceptance(t *testing.T) {
	h := newRAM(t)
	r := h.ramCall("CreateResourceShare", map[string]any{"name": "team-share", "principals": []string{ramOther, "000000000000"}, "clientToken": "token-one", "tags": []any{map[string]any{"key": "env", "value": "dev"}}})
	expect(t, r, 200, "")
	share := r.body["resourceShare"].(map[string]any)
	arn := str(share["resourceShareArn"])
	if !strings.HasPrefix(arn, "arn:aws:ram:us-east-1:000000000000:resource-share/") || share["status"] != "ACTIVE" || share["owningAccountId"] != "000000000000" || share["allowExternalPrincipals"] != true || r.body["clientToken"] != "token-one" {
		t.Fatalf("created share: %s", r.raw)
	}
	// Timestamps are epoch seconds on the wire and keep the clock's milliseconds.
	if got, ok := share["creationTime"].(json.Number); !ok || got.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("creationTime on the wire: %v in %s", share["creationTime"], r.raw)
	}
	assoc := h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL"})
	expect(t, assoc, 200, "")
	got := ramItems(t, assoc, "resourceShareAssociations")
	if len(got) != 2 || got[0]["associatedEntity"] != ramOther || got[0]["status"] != "ASSOCIATED" || got[0]["associationType"] != "PRINCIPAL" || got[0]["resourceShareName"] != "team-share" || got[0]["resourceShareArn"] != arn || got[0]["external"] != true {
		t.Fatalf("associations: %s", assoc.raw)
	}
	if n, _ := got[0]["creationTime"].(json.Number); n.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("association time: %v", got[0]["creationTime"])
	}
	principals := h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF"})
	expect(t, principals, 200, "")
	if p := ramItems(t, principals, "principals"); len(p) != 2 || p[1]["id"] != "000000000000" || p[1]["resourceShareArn"] != arn {
		t.Fatalf("principals: %s", principals.raw)
	}
	// Only the invitation addressed to the simulator account is visible.
	inv := h.ramCall("GetResourceShareInvitations", map[string]any{})
	expect(t, inv, 200, "")
	invitations := ramItems(t, inv, "resourceShareInvitations")
	if len(invitations) != 1 || invitations[0]["status"] != "PENDING" || invitations[0]["receiverAccountId"] != "000000000000" || invitations[0]["senderAccountId"] != "000000000000" || invitations[0]["resourceShareArn"] != arn || invitations[0]["resourceShareName"] != "team-share" {
		t.Fatalf("invitations: %s", inv.raw)
	}
	invArn := str(invitations[0]["resourceShareInvitationArn"])
	if !strings.HasPrefix(invArn, "arn:aws:ram:us-east-1:000000000000:resource-share-invitation/") {
		t.Fatal(invArn)
	}
	h.now = h.now.Add(time.Minute)
	accepted := h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn, "clientToken": "accept-1"})
	expect(t, accepted, 200, "")
	if inv := accepted.body["resourceShareInvitation"].(map[string]any); inv["status"] != "ACCEPTED" || accepted.body["clientToken"] != "accept-1" {
		t.Fatalf("accepted: %s", accepted.raw)
	} else if n, _ := inv["invitationTimestamp"].(json.Number); n.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("the invitation timestamp is the time of the answer: %v", inv["invitationTimestamp"])
	}
	expect(t, h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 400, "ResourceShareInvitationAlreadyAcceptedException")
	expect(t, h.ramCall("RejectResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 400, "ResourceShareInvitationAlreadyAcceptedException")
	again := h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn, "clientToken": "accept-1"})
	expect(t, again, 200, "")
	if again.raw != accepted.raw {
		t.Fatalf("a repeated client token replays the first result:\n%s\n%s", accepted.raw, again.raw)
	}
	// The answer persists across a restart.
	reopened, err := New(h.db, h.engine.cfg, []*Service{ram})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	inv = h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{invArn}})
	expect(t, inv, 200, "")
	if ramItems(t, inv, "resourceShareInvitations")[0]["status"] != "ACCEPTED" {
		t.Fatal(inv.raw)
	}
}

func TestRAMRejectionAndDisassociation(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("reject", "000000000000", ramOther)
	invArn := str(ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")[0]["resourceShareInvitationArn"])
	rejected := h.ramCall("RejectResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn})
	expect(t, rejected, 200, "")
	if rejected.body["resourceShareInvitation"].(map[string]any)["status"] != "REJECTED" || str(rejected.body["clientToken"]) == "" {
		t.Fatalf("rejected: %s", rejected.raw)
	}
	expect(t, h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 400, "ResourceShareInvitationAlreadyRejectedException")
	expect(t, h.ramCall("RejectResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 400, "ResourceShareInvitationAlreadyRejectedException")
	// A rejection leaves the association in place.
	if got := ramItems(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL"}), "resourceShareAssociations"); len(got) != 2 {
		t.Fatalf("associations after rejection: %v", got)
	}
	h.now = h.now.Add(time.Hour)
	gone := h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}})
	expect(t, gone, 200, "")
	view := ramItems(t, gone, "resourceShareAssociations")
	if len(view) != 1 || view[0]["status"] != "DISASSOCIATED" || view[0]["associatedEntity"] != "000000000000" {
		t.Fatalf("disassociated: %s", gone.raw)
	}
	if h.ramCount("aws_ram_associations") != 1 || h.ramCount("aws_ram_invitations") != 1 {
		t.Fatal("a disassociated principal keeps neither its association nor its invitation")
	}
	expect(t, h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 400, "ResourceShareInvitationArnNotFoundException")
	// A principal that is not associated is refused and nothing changes.
	before := h.ramState()
	expect(t, h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther, "222222222222"}}), 400, "UnknownResourceException")
	if h.ramState() != before {
		t.Fatal("a refused disassociation changed state")
	}
	// Re-associating after removal sends a fresh pending invitation.
	re := h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000", "000000000000"}})
	expect(t, re, 200, "")
	if len(ramItems(t, re, "resourceShareAssociations")) != 1 {
		t.Fatalf("a duplicate principal in one request is one association: %s", re.raw)
	}
	if got := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations"); len(got) != 1 || got[0]["status"] != "PENDING" {
		t.Fatalf("invitations: %v", got)
	}
}

func TestRAMInvitationsForOtherAccountsAreInvisible(t *testing.T) {
	h := newRAM(t)
	h.ramShare("other", ramOther)
	if got := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations"); len(got) != 0 {
		t.Fatalf("invitations addressed to another account must not be listed: %v", got)
	}
	var id string
	if err := h.db.QueryRow("SELECT id FROM aws_ram_invitations").Scan(&id); err != nil {
		t.Fatal(err)
	}
	arn := "arn:aws:ram:us-east-1:000000000000:resource-share-invitation/" + id
	before := h.ramState()
	for _, op := range []string{"AcceptResourceShareInvitation", "RejectResourceShareInvitation"} {
		expect(t, h.ramCall(op, map[string]any{"resourceShareInvitationArn": arn}), 400, "ResourceShareInvitationArnNotFoundException")
	}
	expect(t, h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{arn}}), 400, "ResourceShareInvitationArnNotFoundException")
	if h.ramState() != before {
		t.Fatal("answering an invitation of another account changed state")
	}
}

func TestRAMRefusesWhatItCannotDo(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("base", "000000000000")
	before := h.ramState()
	bad := []struct {
		op    string
		input map[string]any
		code  string
	}{
		{"CreateResourceShare", map[string]any{"name": "x", "resourceArns": []string{"arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "permissionArns": []string{"arn:aws:ram::aws:permission/AWSRAMDefaultPermissionSubnet"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "sources": []string{"000000000000"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "principals": []string{"arn:aws:organizations::000000000000:organization/o-abcdefghij"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "principals": []string{"arn:aws:iam::000000000000:role/r"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "principals": []string{"12345678901"}}, "InvalidParameterException"},
		{"CreateResourceShare", map[string]any{"name": "x", "principals": []string{ramOther}, "allowExternalPrincipals": false}, "InvalidParameterException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": arn}, "InvalidParameterException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}, "resourceArns": []string{"arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0"}}, "InvalidParameterException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"not-an-account"}}, "InvalidParameterException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": "arn:aws:ram:us-east-1:000000000000:resource-share/not-a-uuid", "principals": []string{ramOther}}, "MalformedArnException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": "arn:aws:ram:us-east-1:000000000000:resource-share/00000000-0000-4000-8000-000000000000", "principals": []string{ramOther}}, "UnknownResourceException"},
		{"AssociateResourceShare", map[string]any{"resourceShareArn": strings.Replace(arn, "us-east-1", "ap-northeast-1", 1), "principals": []string{ramOther}}, "UnknownResourceException"},
		{"DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "resourceArns": []string{"arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0"}}, "InvalidParameterException"},
		{"DisassociateResourceShare", map[string]any{"resourceShareArn": arn}, "InvalidParameterException"},
		{"AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": "nonsense"}, "MalformedArnException"},
		{"RejectResourceShareInvitation", map[string]any{"resourceShareInvitationArn": "arn:aws:ram:us-east-1:000000000000:resource-share-invitation/00000000-0000-4000-8000-000000000000"}, "ResourceShareInvitationArnNotFoundException"},
		{"GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "resourceArn": "arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0"}, "InvalidParameterException"},
		{"GetResourceShareAssociations", map[string]any{"associationType": "RESOURCE", "principal": ramOther}, "InvalidParameterException"},
		{"GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "resourceShareArns": []string{"arn:aws:ram:us-east-1:000000000000:resource-share/00000000-0000-4000-8000-000000000000"}}, "UnknownResourceException"},
		{"GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "resourceShareArns": []string{"x"}}, "MalformedArnException"},
		{"GetResourceShareAssociations", map[string]any{"associationType": "SOMETHING"}, ""},
		{"ListPrincipals", map[string]any{"resourceOwner": "SELF", "resourceArn": "nonsense"}, "MalformedArnException"},
		{"ListPrincipals", map[string]any{"resourceOwner": "SELF", "resourceType": "ec2:Subnet"}, "InvalidParameterException"},
		{"GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{"nonsense"}}, "MalformedArnException"},
		{"GetResourceShareInvitations", map[string]any{"nextToken": "forged"}, "InvalidNextTokenException"},
	}
	for _, c := range bad {
		r := h.ramCall(c.op, c.input)
		if r.status != 400 || c.code != "" && r.code() != c.code {
			t.Errorf("%s %v: want 400 %s, got %d %s: %s", c.op, c.input, c.code, r.status, r.code(), r.raw)
		}
	}
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
	// An unbound operation is reported, never faked.
	expect(t, h.ramCall("ListPendingInvitationResources", map[string]any{"resourceShareInvitationArn": "x"}), 501, "UnknownOperationException")
	expect(t, h.ramCall("CreatePermission", map[string]any{"name": "p", "resourceType": "ec2:Subnet", "policyTemplate": "{}"}), 501, "UnknownOperationException")
}

func TestRAMQuotas(t *testing.T) {
	h := newRAM(t)
	many := func(from, to int) []string {
		out := []string{}
		for i := from; i < to; i++ {
			out = append(out, fmt.Sprintf("%012d", 100000000000+i))
		}
		return out
	}
	// 250 pending invitations per Region.
	arn := h.ramShare("full", many(0, 250)...)
	before := h.ramState()
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": many(250, 251)}), 400, "ResourceShareLimitExceededException")
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "over", "principals": many(250, 251)}), 400, "ResourceShareLimitExceededException")
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
	// An already associated principal needs no new invitation, and another Region has its own quota.
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": many(0, 250)}), 200, "")
	other := h.ramIn("ap-northeast-1", "POST", "/createresourceshare", map[string]any{"name": "eu", "principals": many(0, 250)})
	expect(t, other, 200, "")
	// Removing a pending principal frees its slot.
	expect(t, h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": many(0, 1)}), 200, "")
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": many(250, 251)}), 200, "")
	// 5,000 principals per share: the pending quota is lifted by answering rows directly.
	if _, err := h.db.Exec("UPDATE aws_ram_invitations SET status='ACCEPTED'"); err != nil {
		t.Fatal(err)
	}
	big := h.ramShare("big")
	for from := 1000; from < 6000; from += 200 {
		expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": big, "principals": many(from, from+200)}), 200, "")
		if _, err := h.db.Exec("UPDATE aws_ram_invitations SET status='ACCEPTED'"); err != nil {
			t.Fatal(err)
		}
	}
	before = h.ramState()
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": big, "principals": []string{"999999999999"}}), 400, "ResourceShareLimitExceededException")
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
	// The limit of one share does not stop the rest of the service.
	h.ramShare("small")
	expect(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "maxResults": 5}), 200, "")
}

func TestRAMResourceShareQuotaIs25000PerRegion(t *testing.T) {
	h := newRAM(t)
	h.ramShare("first")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<24999)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'ram','us-east-1','resourceShare','',printf('filler-%d',i),'f',printf('arn:aws:ram:us-east-1:000000000000:resource-share/filler-%d',i),'{}','{}',1000+i,1 FROM n`); err != nil {
		t.Fatal(err)
	}
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "over"}), 400, "ResourceShareLimitExceededException")
	expect(t, h.ramIn("ap-northeast-1", "POST", "/createresourceshare", map[string]any{"name": "elsewhere"}), 200, "")
}

func TestRAMRegionsAreIsolated(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("east", "000000000000")
	west := h.ramIn("ap-northeast-1", "POST", "/createresourceshare", map[string]any{"name": "west", "principals": []string{"000000000000"}})
	expect(t, west, 200, "")
	expect(t, h.ramIn("ap-northeast-1", "POST", "/associateresourceshare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}}), 400, "UnknownResourceException")
	invs := ramItems(t, h.ramIn("ap-northeast-1", "POST", "/getresourceshareinvitations", map[string]any{}), "resourceShareInvitations")
	if len(invs) != 1 || invs[0]["resourceShareName"] != "west" || !strings.Contains(str(invs[0]["resourceShareInvitationArn"]), ":ap-northeast-1:") {
		t.Fatalf("west invitations: %v", invs)
	}
	// An invitation of one Region cannot be answered from another.
	east := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")
	if len(east) != 1 || east[0]["resourceShareName"] != "east" {
		t.Fatalf("east invitations: %v", east)
	}
	crossed := strings.Replace(str(east[0]["resourceShareInvitationArn"]), "us-east-1", "ap-northeast-1", 1)
	expect(t, h.ramIn("ap-northeast-1", "POST", "/acceptresourceshareinvitation", map[string]any{"resourceShareInvitationArn": crossed}), 400, "ResourceShareInvitationArnNotFoundException")
	expect(t, h.ramIn("ap-northeast-1", "POST", "/acceptresourceshareinvitation", map[string]any{"resourceShareInvitationArn": east[0]["resourceShareInvitationArn"]}), 400, "ResourceShareInvitationArnNotFoundException")
}

func TestRAMListsPageWithBoundTokens(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("paged")
	principals := []string{}
	for i := 0; i < 5; i++ {
		principals = append(principals, fmt.Sprintf("22222222222%d", i))
	}
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": principals}), 200, "")
	collect := func(op, member string, input map[string]any) []string {
		var seen []string
		token := ""
		for pages := 0; ; pages++ {
			in := map[string]any{"maxResults": 2}
			for k, v := range input {
				in[k] = v
			}
			if token != "" {
				in["nextToken"] = token
			}
			r := h.ramCall(op, in)
			expect(t, r, 200, "")
			for _, item := range ramItems(t, r, member) {
				id := str(item["associatedEntity"])
				if id == "" {
					id = str(item["id"])
				}
				seen = append(seen, id)
			}
			if token = str(r.body["nextToken"]); token == "" {
				if pages != 2 {
					t.Fatalf("%s took %d pages", op, pages+1)
				}
				return seen
			}
		}
	}
	for op, c := range map[string]struct {
		member string
		input  map[string]any
	}{
		"GetResourceShareAssociations": {"resourceShareAssociations", map[string]any{"associationType": "PRINCIPAL"}},
		"ListPrincipals":               {"principals", map[string]any{"resourceOwner": "SELF"}},
	} {
		got := collect(op, c.member, c.input)
		if strings.Join(got, ",") != strings.Join(principals, ",") {
			t.Fatalf("%s paged %v, want %v", op, got, principals)
		}
	}
	first := h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF", "maxResults": 1})
	token := str(first.body["nextToken"])
	if token == "" {
		t.Fatal("no token")
	}
	// A token is bound to the operation, the filters and the Region.
	expect(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF", "principals": []string{"222222222220"}, "nextToken": token}), 400, "InvalidNextTokenException")
	expect(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "nextToken": token}), 400, "InvalidNextTokenException")
	expect(t, h.ramIn("ap-northeast-1", "POST", "/listprincipals", map[string]any{"resourceOwner": "SELF", "nextToken": token}), 400, "InvalidNextTokenException")
	expect(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF", "nextToken": token + "0"}), 400, "InvalidNextTokenException")
	// A token with no more rows behind it is still honoured.
	expect(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "OTHER-ACCOUNTS"}), 200, "")
	expect(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "OTHER-ACCOUNTS", "nextToken": token}), 400, "InvalidNextTokenException")
	// Filters.
	one := ramItems(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF", "principals": []string{"222222222223"}}), "principals")
	if len(one) != 1 || one[0]["id"] != "222222222223" {
		t.Fatalf("principal filter: %v", one)
	}
	none := h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF", "principals": []string{"arn:aws:organizations::000000000000:organization/o-abcdefghij"}})
	expect(t, none, 200, "")
	if len(ramItems(t, none, "principals")) != 0 {
		t.Fatal("an organization principal cannot match")
	}
	if got := ramItems(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "RESOURCE"}), "resourceShareAssociations"); len(got) != 0 {
		t.Fatalf("resource associations: %v", got)
	}
	if got := ramItems(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "associationStatus": "DISASSOCIATED"}), "resourceShareAssociations"); len(got) != 0 {
		t.Fatalf("status filter: %v", got)
	}
	if got := ramItems(t, h.ramCall("GetResourceShareAssociations", map[string]any{"associationType": "PRINCIPAL", "principal": "222222222221", "resourceShareArns": []string{arn}}), "resourceShareAssociations"); len(got) != 1 {
		t.Fatalf("principal filter: %v", got)
	}
}

func TestRAMAuthorization(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("guarded", "000000000000")
	invArn := str(ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")[0]["resourceShareInvitationArn"])
	before := h.ramState()
	unknown := "arn:aws:ram:us-east-1:000000000000:resource-share/00000000-0000-4000-8000-000000000000"
	unknownInv := "arn:aws:ram:us-east-1:000000000000:resource-share-invitation/00000000-0000-4000-8000-000000000000"
	cases := []struct {
		op, action, resource string
		input                map[string]any
	}{
		{"CreateResourceShare", "ram:CreateResourceShare", "", map[string]any{"name": "denied", "principals": []string{ramOther}}},
		{"AssociateResourceShare", "ram:AssociateResourceShare", arn, map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}}},
		{"AssociateResourceShare", "ram:AssociateResourceShare", unknown, map[string]any{"resourceShareArn": unknown, "principals": []string{ramOther}}},
		{"DisassociateResourceShare", "ram:DisassociateResourceShare", arn, map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}}},
		{"AcceptResourceShareInvitation", "ram:AcceptResourceShareInvitation", invArn, map[string]any{"resourceShareInvitationArn": invArn}},
		{"RejectResourceShareInvitation", "ram:RejectResourceShareInvitation", invArn, map[string]any{"resourceShareInvitationArn": invArn}},
		{"AcceptResourceShareInvitation", "ram:AcceptResourceShareInvitation", unknownInv, map[string]any{"resourceShareInvitationArn": unknownInv}},
		{"GetResourceShareAssociations", "ram:GetResourceShareAssociations", "*", map[string]any{"associationType": "PRINCIPAL", "resourceShareArns": []string{unknown}}},
		{"ListPrincipals", "ram:ListPrincipals", "*", map[string]any{"resourceOwner": "SELF", "resourceShareArns": []string{unknown}}},
		{"GetResourceShareInvitations", "ram:GetResourceShareInvitations", "*", map[string]any{"resourceShareInvitationArns": []string{unknownInv}}},
		{"GetResourceShares", "ram:GetResourceShares", "*", map[string]any{"resourceOwner": "SELF"}},
	}
	for _, c := range cases {
		key := c.action
		if c.resource != "" {
			key += " " + c.resource
		}
		h.policy.deny[key] = true
		r := h.ramCall(c.op, c.input)
		if r.status != 403 || r.code() != "AccessDeniedException" {
			t.Errorf("%s on %s: want an explicit denial, got %d %s %s", c.op, c.resource, r.status, r.code(), r.raw)
		}
		delete(h.policy.deny, key)
	}
	if h.ramState() != before {
		t.Fatal("a denied call changed state")
	}
	// An implicit deny is refused the same way, and an allow reaches the handler.
	var seen []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		seen = append(seen, action+" "+resource)
		return "implicitDeny", nil
	}
	expect(t, h.ramCall("ListPrincipals", map[string]any{"resourceOwner": "SELF"}), 403, "AccessDeniedException")
	expect(t, h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn}), 403, "AccessDeniedException")
	if len(seen) != 2 || seen[0] != "ram:ListPrincipals *" || seen[1] != "ram:AcceptResourceShareInvitation "+invArn {
		t.Fatalf("authorization targets: %v", seen)
	}
	if h.ramState() != before {
		t.Fatal("a denied call changed state")
	}
}

func TestRAMClientTokensReplayAndMismatch(t *testing.T) {
	h := newRAM(t)
	create := map[string]any{"name": "idem", "principals": []string{ramOther}, "clientToken": "same"}
	first := h.ramCall("CreateResourceShare", create)
	expect(t, first, 200, "")
	second := h.ramCall("CreateResourceShare", create)
	expect(t, second, 200, "")
	if first.raw != second.raw || h.ramCount("aws_ram_associations") != 1 {
		t.Fatalf("a repeated token must replay the first result:\n%s\n%s", first.raw, second.raw)
	}
	before := h.ramState()
	changed := map[string]any{"name": "idem", "principals": []string{ramOther, "000000000000"}, "clientToken": "same"}
	expect(t, h.ramCall("CreateResourceShare", changed), 400, "IdempotentParameterMismatchException")
	if h.ramState() != before {
		t.Fatal("a mismatched token changed state")
	}
	arn := str(first.body["resourceShare"].(map[string]any)["resourceShareArn"])
	assoc := map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}, "clientToken": "assoc"}
	a := h.ramCall("AssociateResourceShare", assoc)
	expect(t, a, 200, "")
	expect(t, h.ramCall("AssociateResourceShare", assoc), 200, "")
	if h.ramCount("aws_ram_associations") != 2 || h.ramCount("aws_ram_invitations") != 2 {
		t.Fatal("a replayed association created more rows")
	}
	assoc["principals"] = []string{"333333333333"}
	expect(t, h.ramCall("AssociateResourceShare", assoc), 400, "IdempotentParameterMismatchException")
	// A token is scoped to the operation and the Region.
	expect(t, h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}, "clientToken": "assoc"}), 200, "")
	expect(t, h.ramIn("ap-northeast-1", "POST", "/createresourceshare", create), 200, "")
	// Results are kept for 24 hours only.
	h.now = h.now.Add(25 * time.Hour)
	again := h.ramCall("CreateResourceShare", create)
	expect(t, again, 200, "")
	if again.raw == first.raw {
		t.Fatal("an expired token must create a new share")
	}
	// Every call without a token still returns one.
	if str(h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}}).body["clientToken"]) == "" {
		t.Fatal("the generated client token is missing")
	}
}

func TestRAMDeletingAShareRemovesItsAssociationsAndInvitations(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("doomed", "000000000000", ramOther)
	keep := h.ramShare("kept", ramOther)
	expect(t, h.ramIn("us-east-1", "DELETE", "/deleteresourceshare?resourceShareArn="+url.QueryEscape(arn), nil), 200, "")
	if h.ramCount("aws_ram_associations") != 1 || h.ramCount("aws_ram_invitations") != 1 {
		t.Fatal("deleting a share must remove its associations and invitations")
	}
	if got := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations"); len(got) != 0 {
		t.Fatalf("invitations of a deleted share: %v", got)
	}
	expect(t, h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}}), 400, "UnknownResourceException")
	expect(t, h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": keep, "principals": []string{ramOther}}), 200, "")
}

// Rows written by the previous version are plain shares with no association
// tables behind them. They keep loading, and gain principals through the new operations.
func TestRAMSharesStoredByThePreviousVersionKeepWorking(t *testing.T) {
	store, err := core.New(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 11, 6, 12, 0, 0, 123000000, time.UTC)
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }, Now: func() time.Time { return now }}
	// Version zero: only the catalog tables exist.
	if _, err := New(store.Database(), cfg, []*Service{ram}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"aws_ram_associations", "aws_ram_invitations", "aws_ram_tokens"} {
		if _, err := store.Database().Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	arn := "arn:aws:ram:us-east-1:000000000000:resource-share/6f4f1c52-9a6b-4a52-a1b4-0f0a7d5f3c11"
	legacy := `{"allowExternalPrincipals":true,"creationTime":"2026-11-01T00:00:00Z","featureSet":"STANDARD","lastUpdatedTime":"2026-11-01T00:00:00Z","name":"legacy","owningAccountId":"000000000000","resourceOwner":"SELF","resourceShareArn":"` + arn + `","status":"ACTIVE"}`
	if _, err := store.Database().Exec("INSERT INTO aws_catalog_resources VALUES('ram','us-east-1','resourceShare','','6f4f1c52-9a6b-4a52-a1b4-0f0a7d5f3c11','legacy',?,?,'{}',77,1)", arn, legacy); err != nil {
		t.Fatal(err)
	}
	engine, err := New(store.Database(), cfg, []*Service{ram})
	if err != nil {
		t.Fatalf("start-up with a share stored by the previous version: %v", err)
	}
	h := &harness{t: t, engine: engine, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: now}
	got := h.ramCall("GetResourceShares", map[string]any{"resourceOwner": "SELF"})
	expect(t, got, 200, "")
	if shares := ramItems(t, got, "resourceShares"); len(shares) != 1 || shares[0]["name"] != "legacy" {
		t.Fatalf("legacy share: %s", got.raw)
	}
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}}), 200, "")
	if inv := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations"); len(inv) != 1 || inv[0]["resourceShareName"] != "legacy" {
		t.Fatalf("invitations: %v", inv)
	}
	if n := h.ramCount("aws_catalog_resources"); n != 1 {
		t.Fatalf("start-up and use must store no extra catalog row, found %d", n)
	}
}

func TestRAMConcurrentWritersNeverFail(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("busy")
	var wg sync.WaitGroup
	statuses := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			principal := fmt.Sprintf("44444444444%d", i%4)
			for _, op := range []string{"AssociateResourceShare", "DisassociateResourceShare", "AssociateResourceShare"} {
				r := h.ramCall(op, map[string]any{"resourceShareArn": arn, "principals": []string{principal}})
				if r.status >= 500 {
					statuses <- fmt.Sprintf("%s %d %s", op, r.status, r.raw)
				}
			}
			r := h.ramCall("CreateResourceShare", map[string]any{"name": fmt.Sprint("c", i), "principals": []string{principal}, "clientToken": fmt.Sprint("t", i%3)})
			if r.status >= 500 {
				statuses <- fmt.Sprintf("create %d %s", r.status, r.raw)
			}
		}(i)
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		t.Error(s)
	}
	var orphans int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_ram_associations a WHERE NOT EXISTS(SELECT 1 FROM aws_ram_invitations i WHERE i.share=a.share AND i.receiver=a.principal)").Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("every association keeps its invitation: %d %v", orphans, err)
	}
}

func TestRAMWritesAreAtomicUnderStorageFaults(t *testing.T) {
	setup := func(which int) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
			engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{ram})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			arn := h.ramShare("faulty", ramOther)
			expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"000000000000"}}), 200, "")
			invArn := str(ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")[0]["resourceShareInvitationArn"])
			step := 0
			return func(context.Context) error {
				step++
				calls := []func() reply{
					func() reply {
						return h.ramCall("CreateResourceShare", map[string]any{"name": "more", "principals": []string{ramOther}, "clientToken": fmt.Sprint("c", step)})
					},
					func() reply {
						return h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{"555555555555"}, "clientToken": fmt.Sprint("a", step)})
					},
					func() reply {
						return h.ramCall("DisassociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}, "clientToken": fmt.Sprint("d", step)})
					},
					func() reply {
						return h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": invArn, "clientToken": fmt.Sprint("p", step)})
					},
				}
				if r := calls[which](); r.status != 200 {
					return fmt.Errorf("status %d: %s", r.status, r.raw)
				}
				return nil
			}
		}
	}
	for which, name := range []string{"create", "associate", "disassociate", "accept"} {
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup(which)) })
	}
}

func TestRAMInvitationFilters(t *testing.T) {
	h := newRAM(t)
	first := h.ramShare("first", "000000000000")
	second := h.ramShare("second", "000000000000")
	all := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")
	if len(all) != 2 {
		t.Fatalf("invitations: %v", all)
	}
	byShare := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareArns": []string{second}}), "resourceShareInvitations")
	if len(byShare) != 1 || byShare[0]["resourceShareArn"] != second || byShare[0]["resourceShareArn"] == first {
		t.Fatalf("share filter: %v", byShare)
	}
	byArn := ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{str(all[0]["resourceShareInvitationArn"])}}), "resourceShareInvitations")
	if len(byArn) != 1 || byArn[0]["resourceShareArn"] != all[0]["resourceShareArn"] {
		t.Fatalf("invitation filter: %v", byArn)
	}
}

func TestRAMTagsOnCreateNeedTagResource(t *testing.T) {
	h := newRAM(t)
	tags := []any{map[string]any{"key": "env", "value": "dev"}}
	for _, deny := range []string{"ram:TagResource", "ram:CreateResourceShare"} {
		h.policy.deny[deny] = true
		before := h.ramState()
		expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "tagged", "tags": tags}), 403, "AccessDeniedException")
		if h.ramState() != before {
			t.Fatal("a denied create changed state")
		}
		delete(h.policy.deny, deny)
	}
	// Without tags ram:TagResource is not consulted.
	h.policy.deny["ram:TagResource"] = true
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "plain"}), 200, "")
	delete(h.policy.deny, "ram:TagResource")
	var seen []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		seen = append(seen, action)
		return "implicitDeny", nil
	}
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "tagged", "tags": tags}), 403, "AccessDeniedException")
	if len(seen) != 1 || seen[0] != "ram:CreateResourceShare" {
		t.Fatalf("create is checked first: %v", seen)
	}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if action == "ram:TagResource" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "tagged", "tags": tags}), 403, "AccessDeniedException")
}

func TestRAMInvitationARNsMustNameThisAccountAndRegion(t *testing.T) {
	h := newRAM(t)
	h.ramShare("only", "000000000000")
	good := str(ramItems(t, h.ramCall("GetResourceShareInvitations", map[string]any{}), "resourceShareInvitations")[0]["resourceShareInvitationArn"])
	for _, wrong := range []string{strings.Replace(good, ":000000000000:", ":999999999999:", 1), strings.Replace(good, "us-east-1", "ap-northeast-1", 1)} {
		expect(t, h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{wrong}}), 400, "ResourceShareInvitationArnNotFoundException")
		expect(t, h.ramCall("AcceptResourceShareInvitation", map[string]any{"resourceShareInvitationArn": wrong}), 400, "ResourceShareInvitationArnNotFoundException")
	}
	expect(t, h.ramCall("GetResourceShareInvitations", map[string]any{"resourceShareInvitationArns": []string{good}}), 200, "")
}

func TestRAMPrincipalAssociationQuotaIs25000PerRegion(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("wide")
	other := h.ramShare("other")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25000)
		INSERT INTO aws_ram_associations(share,principal,created_ms,updated_ms) SELECT ?, printf('%012d', i), 1, 1 FROM n`, arn); err != nil {
		t.Fatal(err)
	}
	before := h.ramState()
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": other, "principals": []string{"999999999999"}}), 400, "ResourceShareLimitExceededException")
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
	// Another Region has its own quota.
	expect(t, h.ramIn("ap-northeast-1", "POST", "/createresourceshare", map[string]any{"name": "elsewhere", "principals": []string{"999999999999"}}), 200, "")
}

func TestRAMShareRefusingExternalPrincipalsAcceptsNoPrincipal(t *testing.T) {
	h := newRAM(t)
	arn := h.ramShare("internal-only")
	expect(t, h.ramCall("UpdateResourceShare", map[string]any{"resourceShareArn": arn, "allowExternalPrincipals": false}), 200, "")
	before := h.ramState()
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": arn, "principals": []string{ramOther}}), 400, "InvalidParameterException")
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
}

func TestRAMClientTokenBudgetIsBounded(t *testing.T) {
	h := newRAM(t)
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_ram_tokens SELECT 'us-east-1','CreateResourceShare',printf('t%d',i),'f','{}',? FROM n`, maxIdempotencyRows, h.now.Unix()); err != nil {
		t.Fatal(err)
	}
	before := h.ramState()
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "budget", "clientToken": "new"}), 400, "ResourceShareLimitExceededException")
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}
	// A call without a token needs no budget.
	expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "budget"}), 200, "")
}

func TestRAMInvitationPagesCarryTokens(t *testing.T) {
	h := newRAM(t)
	for i := 0; i < 3; i++ {
		h.ramShare(fmt.Sprint("share", i), "000000000000")
	}
	first := h.ramCall("GetResourceShareInvitations", map[string]any{"maxResults": 2})
	expect(t, first, 200, "")
	if len(ramItems(t, first, "resourceShareInvitations")) != 2 || str(first.body["nextToken"]) == "" {
		t.Fatalf("first page: %s", first.raw)
	}
	second := h.ramCall("GetResourceShareInvitations", map[string]any{"maxResults": 2, "nextToken": first.body["nextToken"]})
	expect(t, second, 200, "")
	if len(ramItems(t, second, "resourceShareInvitations")) != 1 || second.body["nextToken"] != nil {
		t.Fatalf("second page: %s", second.raw)
	}
}

func TestRAMReadsReportStorageFaults(t *testing.T) {
	setup := func(op string, input map[string]any) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
			engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{ram})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			arn := h.ramShare("faulty", "000000000000")
			if input["resourceShareArns"] != nil {
				input["resourceShareArns"] = []string{arn}
			}
			return func(context.Context) error {
				if r := h.ramCall(op, input); r.status != 200 {
					return fmt.Errorf("status %d", r.status)
				}
				return nil
			}
		}
	}
	for op, input := range map[string]map[string]any{
		"GetResourceShareAssociations": {"associationType": "PRINCIPAL", "resourceShareArns": []string{}},
		"ListPrincipals":               {"resourceOwner": "SELF", "resourceShareArns": []string{}},
		"GetResourceShareInvitations":  {"resourceShareArns": []string{}},
	} {
		t.Run(op, func(t *testing.T) { sweepFaultsMode(t, faultReported, setup(op, input)) })
	}
}

// A share holds resources that the account really has, says that nobody else can
// use them, and loses them with the resource.
func TestRAMSharesHoldExistingResourcesUntilTheyAreDeleted(t *testing.T) {
	h := newHarness(t, ram, ec2Networking, vpcLattice)
	ec2 := func(form string) string {
		t.Helper()
		request := httptest.NewRequest("POST", "/", strings.NewReader("Version=2016-11-15&Action="+form))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		sign(request, "ec2", "us-east-1")
		r := h.send(request)
		if r.status != 200 {
			t.Fatalf("%s: %d %s", form, r.status, r.raw)
		}
		_, id, _ := strings.Cut(r.raw, "<transitGatewayId>")
		id, _, _ = strings.Cut(id, "<")
		return id
	}
	call := func(op, member string, input map[string]any) []map[string]any {
		t.Helper()
		r := h.ramCall(op, input)
		expect(t, r, 200, "")
		return ramItems(t, r, member)
	}
	hub := ec2("CreateTransitGateway")
	hubARN := "arn:aws:ec2:us-east-1:000000000000:transit-gateway/" + hub
	lattice := h.latticeBase("orders")

	created := h.ramCall("CreateResourceShare", map[string]any{"name": "network", "principals": []string{ramOther}, "resourceArns": []string{hubARN, hubARN}})
	expect(t, created, 200, "")
	share := str(created.body["resourceShare"].(map[string]any)["resourceShareArn"])
	h.ramShare("empty", "000000000000")
	both := map[string]any{"resourceShareArn": share, "resourceArns": []string{lattice.serviceARN, lattice.networkARN, hubARN}}
	if added := call("AssociateResourceShare", "resourceShareAssociations", both); len(added) != 3 || added[0]["associationType"] != "RESOURCE" ||
		added[0]["associatedEntity"] != lattice.serviceARN || added[0]["status"] != "ASSOCIATED" || added[0]["external"] != false || added[0]["statusMessage"] != ramNoConsumer {
		t.Fatalf("associated: %v", added)
	}
	list := call("ListResources", "resources", map[string]any{"resourceOwner": "SELF", "resourceType": "EC2:transitgateway", "principal": ramOther})
	if len(list) != 1 || list[0]["arn"] != hubARN || list[0]["type"] != "ec2:TransitGateway" || list[0]["resourceShareArn"] != share ||
		list[0]["status"] != "UNAVAILABLE" || list[0]["statusMessage"] != ramNoConsumer || list[0]["resourceRegionScope"] != "REGIONAL" {
		t.Fatalf("resources: %v", list)
	}
	for _, none := range []map[string]any{{"resourceOwner": "OTHER-ACCOUNTS"}, {"resourceOwner": "SELF", "resourceRegionScope": "GLOBAL"}, {"resourceOwner": "SELF", "principal": "000000000000"}} {
		if got := call("ListResources", "resources", none); len(got) != 0 {
			t.Fatalf("%v selects %v", none, got)
		}
	}
	if got := call("ListPrincipals", "principals", map[string]any{"resourceOwner": "SELF", "resourceArn": hubARN}); len(got) != 1 || got[0]["id"] != ramOther {
		t.Fatalf("principals of the transit gateway: %v", got)
	}
	types := call("ListResourceTypes", "resourceTypes", map[string]any{})
	if len(types) != 3 || types[0]["resourceType"] != "ec2:TransitGateway" || types[0]["serviceName"] != "ec2" || types[2]["resourceType"] != "vpc-lattice:ServiceNetwork" {
		t.Fatalf("types: %v", types)
	}

	// Each refusal leaves the whole request undone.
	before := h.ramState()
	missing := hubARN[:len(hubARN)-1] + "g"
	for resource, code := range map[string]string{
		missing: "UnknownResourceException", "nonsense": "MalformedArnException",
		"arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0": "InvalidParameterException",
		strings.Replace(hubARN, "000000000000", ramOther, 1):                 "InvalidParameterException",
		strings.Replace(hubARN, "us-east-1", "ap-northeast-1", 1):            "InvalidParameterException",
		lattice.serviceARN + "/listener/" + lattice.listener:                 "InvalidParameterException",
	} {
		expect(t, h.ramCall("CreateResourceShare", map[string]any{"name": "x", "principals": []string{ramOther}, "resourceArns": []string{hubARN, resource}}), 400, code)
	}
	expect(t, h.ramCall("AssociateResourceShare", map[string]any{"resourceShareArn": share, "resourceArns": slices.Repeat([]string{hubARN}, 101)}), 400, "ResourceShareLimitExceededException")
	expect(t, h.ramCall("ListResources", map[string]any{"resourceOwner": "SELF", "resourceType": "ec2:Subnet"}), 400, "InvalidResourceTypeException")
	for op, input := range map[string]map[string]any{"ListResources": {"resourceOwner": "SELF"}, "ListResourceTypes": {}, "AssociateResourceShare": both} {
		h.policy.deny["ram:"+op] = true
		expect(t, h.ramCall(op, input), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if h.ramState() != before {
		t.Fatal("a refused call changed state")
	}

	// A deleted resource leaves its shares, and a disassociated one stays.
	ec2("DeleteTransitGateway&TransitGatewayId=" + hub)
	h.latticeOK("DELETE", "/services/"+lattice.service, nil)
	held := map[string]any{"associationType": "RESOURCE", "resourceShareArns": []string{share}}
	if left := call("GetResourceShareAssociations", "resourceShareAssociations", held); len(left) != 1 || left[0]["associatedEntity"] != lattice.networkARN {
		t.Fatalf("after the deletion: %v", left)
	}
	drop := map[string]any{"resourceShareArn": share, "resourceArns": []string{lattice.networkARN}}
	if gone := call("DisassociateResourceShare", "resourceShareAssociations", drop); len(gone) != 1 || gone[0]["status"] != "DISASSOCIATED" || gone[0]["statusMessage"] != nil {
		t.Fatalf("disassociated: %v", gone)
	}
	expect(t, h.ramCall("DisassociateResourceShare", drop), 400, "UnknownResourceException")
	if h.ramCount("aws_ram_resources") != 0 || h.ramCount("aws_ram_associations") != 2 || h.latticeRows("serviceNetwork") != 1 {
		t.Fatal("only the resource association may go")
	}
}

// Adding a resource also needs the action that AWS asks for in the service of
// the resource, and a refusal does not tell whether the resource exists.
func TestRAMAddingAResourceNeedsTheActionOfItsService(t *testing.T) {
	h := newHarness(t, ram, ec2Networking, vpcLattice)
	lattice := h.latticeBase("orders")
	share := h.ramShare("network", "000000000000")
	change := func(op, member string, values ...string) reply {
		input := map[string]any{"resourceShareArn": share, member: values}
		if op == "CreateResourceShare" {
			input = map[string]any{"name": "x", member: values}
		}
		return h.ramCall(op, input)
	}
	expect(t, change("AssociateResourceShare", "resourceArns", lattice.serviceARN), 200, "")
	h.policy.deny["ec2:DescribeTransitGateways *"] = true
	h.policy.deny["vpc-lattice:PutResourcePolicy "+lattice.serviceARN] = true
	before := h.ramState()
	for _, op := range []string{"CreateResourceShare", "AssociateResourceShare"} {
		for _, denied := range []string{lattice.serviceARN, "arn:aws:ec2:us-east-1:000000000000:transit-gateway/tgw-00000000000000000"} {
			expect(t, change(op, "resourceArns", lattice.networkARN, denied), 403, "AccessDeniedException")
		}
	}
	if h.ramState() != before {
		t.Fatal("a denied call changed state")
	}
	// Another resource, a request without resources and a removal stay allowed.
	expect(t, change("CreateResourceShare", "resourceArns", lattice.networkARN), 200, "")
	expect(t, change("CreateResourceShare", "principals", ramOther), 200, "")
	expect(t, change("AssociateResourceShare", "resourceArns", lattice.networkARN), 200, "")
	expect(t, change("AssociateResourceShare", "principals", ramOther), 200, "")
	expect(t, change("DisassociateResourceShare", "resourceArns", lattice.serviceARN), 200, "")
}
