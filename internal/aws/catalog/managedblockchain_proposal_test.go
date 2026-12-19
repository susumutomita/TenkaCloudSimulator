package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const mbAccount = "000000000000"

func mbSpan(from, to any) time.Duration {
	a, _ := time.Parse(time.RFC3339Nano, str(from))
	b, _ := time.Parse(time.RFC3339Nano, str(to))
	return b.Sub(a)
}

// mbPolicyNetwork creates a network with the given approval threshold.
func (h mbHarness) mbPolicyNetwork(name, edition string, threshold int, comparator string) (network, member string) {
	h.t.Helper()
	in := mbNetworkInput(name, edition)
	in["VotingPolicy"] = map[string]any{"ApprovalThresholdPolicy": map[string]any{"ThresholdPercentage": threshold, "ProposalDurationInHours": 24, "ThresholdComparator": comparator}}
	r := h.call("POST", "/networks", in)
	expect(h.t, r, 200, "")
	return str(r.body["NetworkId"]), str(r.body["MemberId"])
}

var mbTokens atomic.Int64

func mbToken() string { return fmt.Sprintf("tok-%d", mbTokens.Add(1)) }

func (h mbHarness) propose(network, member string, actions map[string]any) reply {
	return h.call("POST", "/networks/"+network+"/proposals", map[string]any{"ClientRequestToken": mbToken(), "MemberId": member, "Actions": actions})
}

func mbInvite(accounts ...string) map[string]any {
	list := []any{}
	for _, a := range accounts {
		list = append(list, map[string]any{"Principal": a})
	}
	return map[string]any{"Invitations": list}
}

func mbRemove(members ...string) map[string]any {
	list := []any{}
	for _, m := range members {
		list = append(list, map[string]any{"MemberId": m})
	}
	return map[string]any{"Removals": list}
}

func (h mbHarness) vote(network, proposal, member, value string) reply {
	return h.call("POST", "/networks/"+network+"/proposals/"+proposal+"/votes", map[string]any{"VoterMemberId": member, "Vote": value})
}

func (h mbHarness) proposal(network, id string) map[string]any {
	h.t.Helper()
	r := h.call("GET", "/networks/"+network+"/proposals/"+id, nil)
	expect(h.t, r, 200, "")
	return r.body["Proposal"].(map[string]any)
}

func (h mbHarness) invitations() []any {
	h.t.Helper()
	r := h.call("GET", "/invitations", nil)
	expect(h.t, r, 200, "")
	return r.body["Invitations"].([]any)
}

func mbMemberInput(invitation, name string) map[string]any {
	return map[string]any{"ClientRequestToken": mbToken(), "InvitationId": invitation, "MemberConfiguration": map[string]any{"Name": name,
		"FrameworkConfiguration": map[string]any{"Fabric": map[string]any{"AdminUsername": "admin", "AdminPassword": mbSecret}}}}
}

// join invites this account through an approved proposal and creates a
// member with the invitation. voters vote YES until the proposal is decided.
func (h mbHarness) join(network, name string, voters ...string) string {
	h.t.Helper()
	p := h.propose(network, voters[0], mbInvite(mbAccount))
	expect(h.t, p, 200, "")
	id := str(p.body["ProposalId"])
	for _, v := range voters {
		if h.proposal(network, id)["Status"] != "IN_PROGRESS" {
			break
		}
		expect(h.t, h.vote(network, id, v, "YES"), 200, "")
	}
	if status := h.proposal(network, id)["Status"]; status != "APPROVED" {
		h.t.Fatalf("invitation proposal %s", status)
	}
	var invitation string
	for _, item := range h.invitations() {
		i := item.(map[string]any)
		if i["Status"] == "PENDING" && i["NetworkSummary"].(map[string]any)["Id"] == network {
			invitation = str(i["InvitationId"])
		}
	}
	r := h.call("POST", "/networks/"+network+"/members", mbMemberInput(invitation, name))
	expect(h.t, r, 200, "")
	return str(r.body["MemberId"])
}

func TestManagedBlockchainInvitationProposalAddsAMemberOverTheWire(t *testing.T) {
	h := newMB(t)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	n, m := h.network("net", "STARTER")
	p := h.call("POST", "/networks/"+n+"/proposals", map[string]any{"ClientRequestToken": "p1", "MemberId": m, "Description": "add org2",
		"Actions": mbInvite(mbAccount), "Tags": map[string]any{"k": "v"}})
	expect(t, p, 200, "")
	id := str(p.body["ProposalId"])
	if !strings.HasPrefix(id, "p-") || len(id) != 28 {
		t.Fatalf("proposal id %s", id)
	}
	doc := h.proposal(n, id)
	if doc["Status"] != "IN_PROGRESS" || doc["ProposedByMemberId"] != m || doc["ProposedByMemberName"] != "org1" || doc["NetworkId"] != n ||
		doc["Arn"] != "arn:aws:managedblockchain:us-east-1::proposals/"+id || doc["Description"] != "add org2" ||
		fmt.Sprint(doc["YesVoteCount"]) != "0" || fmt.Sprint(doc["NoVoteCount"]) != "0" || fmt.Sprint(doc["OutstandingVoteCount"]) != "1" ||
		doc["Tags"].(map[string]any)["k"] != "v" || mbEncode(doc["Actions"]) != mbEncode(mbInvite(mbAccount)) {
		t.Fatalf("proposal %v", doc)
	}
	// The model's Timestamp shape is iso8601 with millisecond precision.
	created, err1 := time.Parse(time.RFC3339Nano, str(doc["CreationDate"]))
	expires, err2 := time.Parse(time.RFC3339Nano, str(doc["ExpirationDate"]))
	if err1 != nil || err2 != nil || !created.Equal(h.now) || expires.Sub(created) != 24*time.Hour {
		t.Fatalf("timestamps %v %v", doc["CreationDate"], doc["ExpirationDate"])
	}
	// The proposer must vote too: no YES vote is assumed.
	if l := h.invitations(); len(l) != 0 {
		t.Fatalf("invitation before approval %v", l)
	}
	expect(t, h.vote(n, id, m, "YES"), 200, "")
	doc = h.proposal(n, id)
	if doc["Status"] != "APPROVED" || fmt.Sprint(doc["YesVoteCount"]) != "1" || fmt.Sprint(doc["OutstandingVoteCount"]) != "0" {
		t.Fatalf("after vote %v", doc)
	}
	votes := h.call("GET", "/networks/"+n+"/proposals/"+id+"/votes", nil)
	expect(t, votes, 200, "")
	if l := votes.body["ProposalVotes"].([]any); len(l) != 1 || l[0].(map[string]any)["MemberId"] != m || l[0].(map[string]any)["MemberName"] != "org1" || l[0].(map[string]any)["Vote"] != "YES" {
		t.Fatalf("votes %v", l)
	}
	list := h.call("GET", "/networks/"+n+"/proposals", nil).body["Proposals"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["Status"] != "APPROVED" || list[0].(map[string]any)["ProposalId"] != id {
		t.Fatalf("proposals %v", list)
	}
	invitations := h.invitations()
	if len(invitations) != 1 {
		t.Fatalf("invitations %v", invitations)
	}
	inv := invitations[0].(map[string]any)
	invID := str(inv["InvitationId"])
	if inv["Status"] != "PENDING" || inv["Arn"] != "arn:aws:managedblockchain:us-east-1:"+mbAccount+":invitations/"+invID ||
		inv["NetworkSummary"].(map[string]any)["Id"] != n || inv["NetworkSummary"].(map[string]any)["Framework"] != "HYPERLEDGER_FABRIC" ||
		mbSpan(inv["CreationDate"], inv["ExpirationDate"]) != 24*time.Hour {
		t.Fatalf("invitation %v", inv)
	}
	// CreateMember with the invitation adds a second member.
	created2 := h.call("POST", "/networks/"+n+"/members", mbMemberInput(invID, "org2"))
	expect(t, created2, 200, "")
	m2 := str(created2.body["MemberId"])
	members := h.call("GET", "/networks/"+n+"/members", nil).body["Members"].([]any)
	if len(members) != 2 || members[1].(map[string]any)["Id"] != m2 || members[1].(map[string]any)["Name"] != "org2" {
		t.Fatalf("members %v", members)
	}
	if h.invitations()[0].(map[string]any)["Status"] != "ACCEPTED" {
		t.Fatal("invitation not accepted")
	}
	// An accepted invitation cannot be used again.
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(invID, "org3")), 400, "InvalidRequestException")
	expect(t, h.call("DELETE", "/invitations/"+invID, nil), 400, "IllegalActionException")
	// The new member can create nodes and vote on later proposals.
	expect(t, h.node(n, m2, "bc.t3.small"), 200, "")
	// Deleting one of two members keeps the network.
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m2, nil), 200, "")
	expect(t, h.call("GET", "/networks/"+n, nil), 200, "")
	if h.count("aws_mb_members") != 1 || h.count("aws_mb_nodes") != 0 {
		t.Fatal("DeleteMember of a non-last member")
	}
	// Deleting the last member removes the network with its proposals, votes and invitations.
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m, nil), 200, "")
	for _, table := range []string{"aws_mb_networks", "aws_mb_proposals", "aws_mb_votes", "aws_mb_invitations"} {
		if h.count(table) != 0 {
			t.Fatalf("%s kept rows", table)
		}
	}
}

func TestManagedBlockchainVotingPolicyDecidesProposals(t *testing.T) {
	// The documented example: 50 percent, GREATER_THAN, 10 members needs 6 YES.
	gt := mbPolicy{Threshold: 50, Comparator: "GREATER_THAN", ok: true}
	ge := mbPolicy{Threshold: 50, Comparator: "GREATER_THAN_OR_EQUAL_TO", ok: true}
	for _, c := range []struct {
		p              mbPolicy
		yes, no, total int64
		want           string
	}{
		{gt, 6, 0, 10, "APPROVED"}, {gt, 5, 0, 10, "IN_PROGRESS"}, {gt, 5, 5, 10, "REJECTED"}, {gt, 3, 3, 6, "REJECTED"},
		{gt, 0, 5, 10, "REJECTED"}, {gt, 0, 4, 10, "IN_PROGRESS"}, {ge, 5, 0, 10, "APPROVED"}, {ge, 4, 6, 10, "REJECTED"},
		{ge, 0, 5, 10, "IN_PROGRESS"}, {ge, 1, 1, 2, "APPROVED"},
	} {
		if got := c.p.decide(c.yes, c.no, c.total); got != c.want {
			t.Fatalf("%v %d/%d of %d: %s, want %s", c.p, c.yes, c.no, c.total, got, c.want)
		}
	}

	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STANDARD", 50, "GREATER_THAN")
	b := h.join(n, "org2", a)
	c := h.join(n, "org3", a, b)
	// Three voters: one YES is not more than half, two are.
	p := str(h.propose(n, a, mbInvite("111111111111")).body["ProposalId"])
	expect(t, h.vote(n, p, a, "YES"), 200, "")
	if doc := h.proposal(n, p); doc["Status"] != "IN_PROGRESS" || fmt.Sprint(doc["OutstandingVoteCount"]) != "2" {
		t.Fatalf("one of three %v", doc)
	}
	expect(t, h.vote(n, p, c, "YES"), 200, "")
	if h.proposal(n, p)["Status"] != "APPROVED" {
		t.Fatal("two of three did not approve")
	}
	// The remaining member can no longer vote.
	expect(t, h.vote(n, p, b, "NO"), 400, "IllegalActionException")
	// Another account's invitation is recorded in the proposal only.
	if l := h.invitations(); len(l) != 2 {
		t.Fatalf("invitations %v", l)
	}
	// Two NO votes out of three reject: one YES can no longer pass.
	r := str(h.propose(n, b, mbInvite("222222222222")).body["ProposalId"])
	expect(t, h.vote(n, r, a, "NO"), 200, "")
	expect(t, h.vote(n, r, b, "NO"), 200, "")
	if doc := h.proposal(n, r); doc["Status"] != "REJECTED" || fmt.Sprint(doc["NoVoteCount"]) != "2" {
		t.Fatalf("rejected %v", doc)
	}
	// A vote cannot be changed.
	q := str(h.propose(n, b, mbInvite("333333333333")).body["ProposalId"])
	expect(t, h.vote(n, q, a, "NO"), 200, "")
	expect(t, h.vote(n, q, a, "YES"), 400, "IllegalActionException")
	expect(t, h.vote(n, q, "m-NOTAMEMBER", "YES"), 404, "ResourceNotFoundException")
	expect(t, h.vote(n, "p-MISSING", a, "YES"), 404, "ResourceNotFoundException")
	// Three votes admitted org2 and org3, five were cast here.
	if h.count("aws_mb_votes") != 8 {
		t.Fatalf("refused votes were stored: %d", h.count("aws_mb_votes"))
	}
	// GREATER_THAN_OR_EQUAL_TO: one of two members is enough.
	n2, x := h.mbPolicyNetwork("ge", "STARTER", 50, "GREATER_THAN_OR_EQUAL_TO")
	y := h.join(n2, "org2", x)
	g := str(h.propose(n2, y, mbInvite("444444444444")).body["ProposalId"])
	expect(t, h.vote(n2, g, y, "YES"), 200, "")
	if h.proposal(n2, g)["Status"] != "APPROVED" {
		t.Fatal("GREATER_THAN_OR_EQUAL_TO tie did not approve")
	}
	// GREATER_THAN with two members: one NO rejects at once.
	n3, u := h.mbPolicyNetwork("gt", "STARTER", 50, "GREATER_THAN")
	v := h.join(n3, "org2", u)
	k := str(h.propose(n3, v, mbInvite("555555555555")).body["ProposalId"])
	expect(t, h.vote(n3, k, u, "YES"), 200, "")
	if h.proposal(n3, k)["Status"] != "IN_PROGRESS" {
		t.Fatal("one of two approved under GREATER_THAN")
	}
	k2 := str(h.propose(n3, v, mbInvite("666666666666")).body["ProposalId"])
	expect(t, h.vote(n3, k2, u, "NO"), 200, "")
	if h.proposal(n3, k2)["Status"] != "REJECTED" {
		t.Fatal("one NO of two did not reject under GREATER_THAN")
	}
}

func TestManagedBlockchainVotersAreTheMembersAtProposalCreation(t *testing.T) {
	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STARTER", 50, "GREATER_THAN")
	p := str(h.propose(n, a, mbInvite("111111111111")).body["ProposalId"])
	b := h.join(n, "org2", a)
	// b joined after p was created: it cannot vote and does not count.
	expect(t, h.vote(n, p, b, "YES"), 400, "IllegalActionException")
	if doc := h.proposal(n, p); fmt.Sprint(doc["OutstandingVoteCount"]) != "1" {
		t.Fatalf("voters %v", doc)
	}
	expect(t, h.vote(n, p, a, "YES"), 200, "")
	if h.proposal(n, p)["Status"] != "APPROVED" {
		t.Fatal("the only voter's YES did not approve")
	}
}

func TestManagedBlockchainProposalsAndInvitationsExpireOnRead(t *testing.T) {
	h := newMB(t)
	start := time.Date(2026, 11, 6, 12, 0, 0, 457_000_000, time.UTC)
	h.now = start
	n, a := h.mbPolicyNetwork("net", "STARTER", 50, "GREATER_THAN")
	b := h.join(n, "org2", a)
	p := str(h.propose(n, a, mbInvite(mbAccount)).body["ProposalId"])
	h.now = start.Add(24*time.Hour - time.Millisecond)
	if h.proposal(n, p)["Status"] != "IN_PROGRESS" {
		t.Fatal("expired early")
	}
	h.now = start.Add(24 * time.Hour)
	if h.proposal(n, p)["Status"] != "EXPIRED" {
		t.Fatal("not expired at its expiration date")
	}
	expect(t, h.vote(n, p, b, "YES"), 400, "IllegalActionException")
	h.now = start.Add(72 * time.Hour)
	if h.call("GET", "/networks/"+n+"/proposals", nil).body["Proposals"].([]any)[1].(map[string]any)["Status"] != "EXPIRED" {
		t.Fatal("list does not show EXPIRED")
	}
	// An invitation expires ProposalDurationInHours after approval.
	h.now = start.Add(100 * time.Hour)
	q := str(h.propose(n, a, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, q, a, "YES"), 200, "")
	expect(t, h.vote(n, q, b, "YES"), 200, "")
	var inv string
	for _, item := range h.invitations() {
		if item.(map[string]any)["Status"] == "PENDING" {
			inv = str(item.(map[string]any)["InvitationId"])
		}
	}
	if inv == "" {
		t.Fatal("no pending invitation")
	}
	h.now = start.Add(124 * time.Hour)
	for _, item := range h.invitations() {
		if item.(map[string]any)["InvitationId"] == inv && item.(map[string]any)["Status"] != "EXPIRED" {
			t.Fatalf("invitation %v", item)
		}
	}
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, "late")), 400, "InvalidRequestException")
	expect(t, h.call("DELETE", "/invitations/"+inv, nil), 400, "IllegalActionException")
	if h.count("aws_mb_members") != 2 {
		t.Fatal("an expired invitation created a member")
	}
	// Two periods later a fresh invitation still works.
	h.now = start.Add(400 * time.Hour)
	h.join(n, "org3", a, b)
}

func TestManagedBlockchainRejectedInvitationCannotBeUsed(t *testing.T) {
	h := newMB(t)
	n, a := h.network("net", "STARTER")
	p := str(h.propose(n, a, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, p, a, "YES"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	expect(t, h.call("DELETE", "/invitations/"+inv, nil), 200, "")
	if h.invitations()[0].(map[string]any)["Status"] != "REJECTED" {
		t.Fatal("not rejected")
	}
	expect(t, h.call("DELETE", "/invitations/"+inv, nil), 400, "IllegalActionException")
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, "org2")), 400, "InvalidRequestException")
	missing := h.call("DELETE", "/invitations/in-MISSING", nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput("in-MISSING", "org2")), 404, "ResourceNotFoundException")
	// An invitation of one network does not admit a member to another.
	n2, a2 := h.network("other", "STARTER")
	p2 := str(h.propose(n2, a2, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n2, p2, a2, "YES"), 200, "")
	var inv2 string
	for _, item := range h.invitations() {
		if item.(map[string]any)["Status"] == "PENDING" {
			inv2 = str(item.(map[string]any)["InvitationId"])
		}
	}
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv2, "org2")), 404, "ResourceNotFoundException")
	if h.count("aws_mb_members") != 2 {
		t.Fatal("a refused CreateMember stored a member")
	}
}

func TestManagedBlockchainRemovalProposals(t *testing.T) {
	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STANDARD", 50, "GREATER_THAN")
	b := h.join(n, "org2", a)
	c := h.join(n, "org3", a, b)
	expect(t, h.node(n, c, "bc.t3.small"), 200, "")
	p := str(h.propose(n, a, mbRemove(c)).body["ProposalId"])
	expect(t, h.vote(n, p, a, "YES"), 200, "")
	expect(t, h.vote(n, p, b, "YES"), 200, "")
	if h.proposal(n, p)["Status"] != "APPROVED" {
		t.Fatal("removal not approved")
	}
	expect(t, h.call("GET", "/networks/"+n+"/members/"+c, nil), 404, "ResourceNotFoundException")
	if h.count("aws_mb_nodes") != 0 {
		t.Fatal("the removed member's nodes remain")
	}
	// A removal of a member deleted in the meantime fails that action.
	d := h.join(n, "org4", a, b)
	q := str(h.propose(n, a, mbRemove(d)).body["ProposalId"])
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+d, nil), 200, "")
	expect(t, h.vote(n, q, a, "YES"), 200, "")
	expect(t, h.vote(n, q, b, "YES"), 200, "")
	if h.proposal(n, q)["Status"] != "ACTION_FAILED" {
		t.Fatal("a failed removal did not mark ACTION_FAILED")
	}
	// Removing both members removes the first one and keeps the last one:
	// only the last member can delete the network by deleting itself.
	r := str(h.propose(n, a, mbRemove(a, b)).body["ProposalId"])
	expect(t, h.vote(n, r, a, "YES"), 200, "")
	expect(t, h.vote(n, r, b, "YES"), 200, "")
	if h.proposal(n, r)["Status"] != "ACTION_FAILED" {
		t.Fatal("removing the last member did not fail")
	}
	members := h.call("GET", "/networks/"+n+"/members", nil).body["Members"].([]any)
	if len(members) != 1 || members[0].(map[string]any)["Id"] != b {
		t.Fatalf("members %v", members)
	}
	// Removal targets must be members of the network.
	expect(t, h.propose(n, b, mbRemove("m-MISSING")), 404, "ResourceNotFoundException")
}

func TestManagedBlockchainProposalRefusalsChangeNothing(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	many := []string{}
	for i := range mbMaxProposalActions + 1 {
		many = append(many, fmt.Sprintf("%012d", i))
	}
	for name, c := range map[string]struct {
		network string
		input   map[string]any
		status  int
		code    string
	}{
		"both":       {n, map[string]any{"MemberId": m, "Actions": map[string]any{"Invitations": mbInvite("111111111111")["Invitations"], "Removals": mbRemove(m)["Removals"]}}, 400, "InvalidRequestException"},
		"none":       {n, map[string]any{"MemberId": m, "Actions": map[string]any{}}, 400, "InvalidRequestException"},
		"empty":      {n, map[string]any{"MemberId": m, "Actions": map[string]any{"Invitations": []any{}}}, 400, "InvalidRequestException"},
		"short":      {n, map[string]any{"MemberId": m, "Actions": mbInvite("12345678901")}, 400, "InvalidRequestException"},
		"letters":    {n, map[string]any{"MemberId": m, "Actions": mbInvite("12345678901a")}, 400, "InvalidRequestException"},
		"repeat":     {n, map[string]any{"MemberId": m, "Actions": mbInvite("111111111111", "111111111111")}, 400, "InvalidRequestException"},
		"removetwic": {n, map[string]any{"MemberId": m, "Actions": mbRemove(m, m)}, 400, "InvalidRequestException"},
		"toomany":    {n, map[string]any{"MemberId": m, "Actions": mbInvite(many...)}, 400, "InvalidRequestException"},
		"control":    {n, map[string]any{"MemberId": m, "Description": "a\x00b", "Actions": mbInvite("111111111111")}, 400, "InvalidRequestException"},
		"tags":       {n, map[string]any{"MemberId": m, "Actions": mbInvite("111111111111"), "Tags": mbManyTags(51)}, 400, ""},
		"proposer":   {n, map[string]any{"MemberId": "m-MISSING", "Actions": mbInvite("111111111111")}, 404, "ResourceNotFoundException"},
		"network":    {"n-MISSING", map[string]any{"MemberId": m, "Actions": mbInvite("111111111111")}, 404, "ResourceNotFoundException"},
	} {
		c.input["ClientRequestToken"] = "refused-" + name
		if r := h.call("POST", "/networks/"+c.network+"/proposals", c.input); r.status != c.status || c.code != "" && r.code() != c.code {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// The maximum is accepted.
	expect(t, h.propose(n, m, mbInvite(many[:mbMaxProposalActions]...)), 200, "")
	if h.count("aws_mb_proposals") != 1 || h.count("aws_catalog_idempotency") != 2 {
		t.Fatalf("refused proposals stored state: %d", h.count("aws_mb_proposals"))
	}
	// A network needs a complete ApprovalThresholdPolicy: none is defaulted.
	for _, policy := range []map[string]any{{}, {"ApprovalThresholdPolicy": map[string]any{"ThresholdPercentage": 50, "ProposalDurationInHours": 24}},
		{"ApprovalThresholdPolicy": map[string]any{"ThresholdPercentage": 50, "ThresholdComparator": "GREATER_THAN"}},
		{"ApprovalThresholdPolicy": map[string]any{"ProposalDurationInHours": 24, "ThresholdComparator": "GREATER_THAN"}}} {
		in := mbNetworkInput("partial", "STARTER")
		in["VotingPolicy"] = policy
		expect(t, h.call("POST", "/networks", in), 400, "InvalidRequestException")
	}
	if h.count("aws_mb_networks") != 1 {
		t.Fatal("a network with an incomplete policy was stored")
	}
	// ListProposalVotes models no ResourceNotFoundException.
	expect(t, h.call("GET", "/networks/"+n+"/proposals/p-MISSING/votes", nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks/n-MISSING/proposals", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals/p-MISSING", nil), 404, "ResourceNotFoundException")
	// CreateMember validates the member before anything else.
	p := str(h.propose(n, m, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, p, m, "YES"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	for name, mutate := range map[string]func(map[string]any){
		"name": func(c map[string]any) { c["Name"] = "org--2" },
		"password": func(c map[string]any) {
			c["FrameworkConfiguration"].(map[string]any)["Fabric"].(map[string]any)["AdminPassword"] = mbPassword("a", 8, "A")
		},
		"kms":     func(c map[string]any) { c["KmsKeyArn"] = "arn:aws:kms:us-east-1:000000000000:key/k" },
		"fabric":  func(c map[string]any) { c["FrameworkConfiguration"] = map[string]any{} },
		"control": func(c map[string]any) { c["Description"] = "x\x01" },
	} {
		in := mbMemberInput(inv, "org2")
		mutate(in["MemberConfiguration"].(map[string]any))
		expect(t, h.call("POST", "/networks/"+n+"/members", in), 400, "InvalidRequestException")
		_ = name
	}
	if h.count("aws_mb_members") != 1 || h.invitations()[0].(map[string]any)["Status"] != "PENDING" {
		t.Fatal("a refused CreateMember changed state")
	}
}

func mbManyTags(count int) map[string]any {
	tags := map[string]any{}
	for i := range count {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	return tags
}

func TestManagedBlockchainMemberLimitPerEdition(t *testing.T) {
	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STARTER", 0, "GREATER_THAN_OR_EQUAL_TO")
	for i := 2; i <= mbStarterMembers; i++ {
		h.join(n, fmt.Sprintf("org%d", i), a)
	}
	p := str(h.propose(n, a, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, p, a, "YES"), 200, "")
	var inv string
	for _, item := range h.invitations() {
		if item.(map[string]any)["Status"] == "PENDING" {
			inv = str(item.(map[string]any)["InvitationId"])
		}
	}
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, "org6")), 429, "ResourceLimitExceededException")
	if h.count("aws_mb_members") != mbStarterMembers {
		t.Fatal("member limit overshoot")
	}
	// Standard networks admit up to 14 members.
	s, b := h.mbPolicyNetwork("std", "STANDARD", 0, "GREATER_THAN_OR_EQUAL_TO")
	for i := 2; i <= mbStandardMembers; i++ {
		h.join(s, fmt.Sprintf("org%d", i), b)
	}
	p = str(h.propose(s, b, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(s, p, b, "YES"), 200, "")
	for _, item := range h.invitations() {
		if item.(map[string]any)["Status"] == "PENDING" {
			inv = str(item.(map[string]any)["InvitationId"])
		}
	}
	expect(t, h.call("POST", "/networks/"+s+"/members", mbMemberInput(inv, "org15")), 429, "ResourceLimitExceededException")
}

func TestManagedBlockchainProposalAuthorization(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	netARN := "arn:aws:managedblockchain:us-east-1::networks/" + n
	p := str(h.propose(n, m, mbInvite(mbAccount)).body["ProposalId"])
	propARN := "arn:aws:managedblockchain:us-east-1::proposals/" + p
	snapshot := func() string {
		return fmt.Sprint(h.count("aws_mb_proposals"), h.count("aws_mb_votes"), h.count("aws_mb_invitations"), h.count("aws_mb_members"), h.count("aws_catalog_idempotency"))
	}
	before := snapshot()
	for action, arn := range map[string]string{"CreateProposal": netARN, "ListProposals": netARN, "GetProposal": propARN, "VoteOnProposal": propARN, "ListProposalVotes": propARN} {
		h.policy.deny["managedblockchain:"+action+" "+arn] = true
	}
	expect(t, h.propose(n, m, mbInvite(mbAccount)), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals", nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals/"+p, nil), 403, "AccessDeniedException")
	expect(t, h.vote(n, p, m, "YES"), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals/"+p+"/votes", nil), 403, "AccessDeniedException")
	// Authorization precedes the lookup: a denied call on a missing resource answers 403.
	h.policy.deny["managedblockchain:GetProposal"] = true
	expect(t, h.call("GET", "/networks/"+n+"/proposals/p-MISSING", nil), 403, "AccessDeniedException")
	if snapshot() != before {
		t.Fatal("a denied call changed state")
	}
	h.policy.deny = map[string]bool{}
	expect(t, h.vote(n, p, m, "YES"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	invARN := "arn:aws:managedblockchain:us-east-1:" + mbAccount + ":invitations/" + inv
	h.policy.deny["managedblockchain:ListInvitations"] = true
	h.policy.deny["managedblockchain:RejectInvitation "+invARN] = true
	h.policy.deny["managedblockchain:CreateMember "+netARN] = true
	expect(t, h.call("GET", "/invitations", nil), 403, "AccessDeniedException")
	expect(t, h.call("DELETE", "/invitations/"+inv, nil), 403, "AccessDeniedException")
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, "org2")), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	if h.invitations()[0].(map[string]any)["Status"] != "PENDING" || h.count("aws_mb_members") != 1 {
		t.Fatal("a denied invitation call changed state")
	}
	// Each call is checked on exactly the resource the reference lists.
	h.policy.calls = nil
	expect(t, h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, "org2")), 200, "")
	expect(t, h.call("GET", "/networks/"+n+"/proposals/"+p+"/votes", nil), 200, "")
	if got := strings.Join(h.policy.calls, ","); got != "simulator-admin managedblockchain:CreateMember "+netARN+",simulator-admin managedblockchain:ListProposalVotes "+propARN {
		t.Fatalf("authorized %s", got)
	}
}

// Tagged CreateProposal and CreateMember also need TagResource on the new
// resource under a real IAM policy, as the service authorization reference
// lists; a refusal stores nothing and an untagged create needs no tag right.
func TestManagedBlockchainTaggedProposalsAndMembersNeedTagResource(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	p := str(h.propose(n, m, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, p, m, "YES"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	h.mbPolicy("managedblockchain:TagResource")
	rows := func() int {
		return h.count("aws_mb_proposals") + h.count("aws_mb_members") + h.count("aws_catalog_idempotency")
	}
	before := rows()
	tagged := map[string]any{"ClientRequestToken": "tp", "MemberId": m, "Actions": mbInvite(mbAccount), "Tags": map[string]any{"k": "v"}}
	expect(t, h.call("POST", "/networks/"+n+"/proposals", tagged), 403, "AccessDeniedException")
	member := mbMemberInput(inv, "org2")
	member["MemberConfiguration"].(map[string]any)["Tags"] = map[string]any{"k": "v"}
	expect(t, h.call("POST", "/networks/"+n+"/members", member), 403, "AccessDeniedException")
	if rows() != before {
		t.Fatal("a refused tagged create stored state")
	}
	expect(t, h.propose(n, m, mbInvite(mbAccount)), 200, "")
	h.mbPolicy("managedblockchain:CreateProposal")
	expect(t, h.propose(n, m, mbInvite(mbAccount)), 403, "AccessDeniedException")
	h.mbPolicy("")
	expect(t, h.call("POST", "/networks/"+n+"/proposals", tagged), 200, "")
	expect(t, h.call("POST", "/networks/"+n+"/members", member), 200, "")
	// Proposals and invitations are taggable by ARN.
	propARN := "arn:aws:managedblockchain:us-east-1::proposals/" + p
	invARN := "arn:aws:managedblockchain:us-east-1:" + mbAccount + ":invitations/" + inv
	for _, arn := range []string{propARN, invARN} {
		expect(t, h.call("POST", mbTagPath(arn), map[string]any{"Tags": map[string]any{"team": "a"}}), 200, "")
		if got := h.call("GET", mbTagPath(arn), nil).body["Tags"].(map[string]any)["team"]; got != "a" {
			t.Fatalf("%s tags %v", arn, got)
		}
		expect(t, h.call("DELETE", mbTagPath(arn)+"?tagKeys=team", nil), 200, "")
		// Another Region's ARN is not found here.
		expect(t, h.call("POST", mbTagPath(strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)), map[string]any{"Tags": map[string]any{"x": "y"}}), 404, "ResourceNotFoundException")
	}
	if tags := h.proposal(n, p)["Tags"].(map[string]any); len(tags) != 0 {
		t.Fatalf("untag left %v", tags)
	}
}

func TestManagedBlockchainProposalPaginationTokens(t *testing.T) {
	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STARTER", 0, "GREATER_THAN_OR_EQUAL_TO")
	b := h.join(n, "org2", a)
	c := h.join(n, "org3", a)
	// Two proposals so far; add a third with three voters, all voting.
	p := str(h.propose(n, a, mbInvite("111111111111")).body["ProposalId"])
	h.mbSetPolicy(n, 100, "GREATER_THAN_OR_EQUAL_TO")
	q := str(h.propose(n, a, mbInvite("222222222222")).body["ProposalId"])
	for _, v := range []string{a, b, c} {
		expect(t, h.vote(n, q, v, "YES"), 200, "")
	}
	seen := map[string]bool{}
	token := ""
	for page := 0; ; page++ {
		path := "/networks/" + n + "/proposals?maxResults=1"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := h.call("GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["Proposals"].([]any) {
			seen[str(item.(map[string]any)["ProposalId"])] = true
		}
		token = str(r.body["NextToken"])
		if token == "" {
			break
		}
		if page > 5 {
			t.Fatal("paging does not end")
		}
	}
	if len(seen) != 4 || !seen[p] || !seen[q] {
		t.Fatalf("proposals %v", seen)
	}
	votes := map[string]bool{}
	token = ""
	for {
		path := "/networks/" + n + "/proposals/" + q + "/votes?maxResults=2"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := h.call("GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["ProposalVotes"].([]any) {
			votes[str(item.(map[string]any)["MemberId"])] = true
		}
		if token = str(r.body["NextToken"]); token == "" {
			break
		}
	}
	if len(votes) != 3 {
		t.Fatalf("votes %v", votes)
	}
	first := h.call("GET", "/invitations?maxResults=1", nil)
	expect(t, first, 200, "")
	tok := str(first.body["NextToken"])
	second := h.call("GET", "/invitations?maxResults=1&nextToken="+tok, nil)
	expect(t, second, 200, "")
	if len(second.body["Invitations"].([]any)) != 1 || str(second.body["NextToken"]) != "" {
		t.Fatalf("second invitation page %v", second.body)
	}
	// A token is bound to its operation, scope and Region.
	expect(t, h.call("GET", "/networks/"+n+"/proposals?nextToken="+tok, nil), 400, "InvalidRequestException")
	expect(t, h.call("GET", "/networks/"+n+"/proposals/"+p+"/votes?nextToken="+tok, nil), 400, "InvalidRequestException")
	expect(t, h.in("ap-northeast-1", "GET", "/invitations?nextToken="+tok, nil), 400, "InvalidRequestException")
}

func (h mbHarness) countWhere(table, where string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table + " WHERE " + where).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// mbSetPolicy rewrites a stored policy, as only a test can.
func (h mbHarness) mbSetPolicy(network string, threshold int, comparator string) {
	h.t.Helper()
	inject(h.t, h.db, fmt.Sprintf(`UPDATE aws_mb_networks SET voting='{"ApprovalThresholdPolicy":{"ThresholdPercentage":%d,"ProposalDurationInHours":24,"ThresholdComparator":"%s"}}' WHERE id='%s'`, threshold, comparator, network))
}

func TestManagedBlockchainProposalsPersistAndStayInTheirRegion(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	p := str(h.propose(n, m, mbInvite(mbAccount)).body["ProposalId"])
	q := str(h.propose(n, m, mbInvite(mbAccount)).body["ProposalId"])
	expect(t, h.vote(n, p, m, "YES"), 200, "")
	reopened, err := New(h.db, h.engine.cfg, []*Service{managedBlockchain})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if h.proposal(n, p)["Status"] != "APPROVED" || h.proposal(n, q)["Status"] != "IN_PROGRESS" || len(h.invitations()) != 1 {
		t.Fatal("state lost across a restart")
	}
	expect(t, h.vote(n, q, m, "NO"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	other := "ap-northeast-1"
	expect(t, h.in(other, "GET", "/networks/"+n+"/proposals/"+p, nil), 404, "ResourceNotFoundException")
	expect(t, h.in(other, "GET", "/networks/"+n+"/proposals", nil), 404, "ResourceNotFoundException")
	expect(t, h.in(other, "POST", "/networks/"+n+"/proposals/"+p+"/votes", map[string]any{"VoterMemberId": m, "Vote": "YES"}), 404, "ResourceNotFoundException")
	expect(t, h.in(other, "DELETE", "/invitations/"+inv, nil), 404, "ResourceNotFoundException")
	expect(t, h.in(other, "POST", "/networks/"+n+"/members", mbMemberInput(inv, "org2")), 404, "ResourceNotFoundException")
	if l := h.in(other, "GET", "/invitations", nil).body["Invitations"].([]any); len(l) != 0 {
		t.Fatalf("peer Region lists %v", l)
	}
	if h.invitations()[0].(map[string]any)["Status"] != "PENDING" || h.count("aws_mb_members") != 1 {
		t.Fatal("a peer Region changed state")
	}
}

// Rows written by the previous release (networks whose VotingPolicy was
// stored but never evaluated, possibly incomplete) still load, list, update
// and delete; a proposal on an incomplete policy is refused.
func TestManagedBlockchainRowsOfThePreviousReleaseStillWork(t *testing.T) {
	h := newMB(t)
	for i, voting := range []string{"null", "{}", `{"ApprovalThresholdPolicy":{"ThresholdPercentage":50}}`} {
		id := fmt.Sprintf("n-OLD%d", i)
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_mb_networks VALUES('us-east-1','%s',%d,'old%d',NULL,'2.2','STARTER','%s','{}',1700000000000)`, id, 100+i, i, voting))
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_mb_members VALUES('us-east-1','m-OLD%d','%s',%d,'org1',NULL,'admin',NULL,'{}',1700000000000)`, i, id, 200+i))
	}
	// The previous release drew these sequence numbers from the shared counter.
	inject(t, h.db, "UPDATE aws_catalog_sequence SET next=1000 WHERE id=1")
	reopened, err := New(h.db, h.engine.cfg, []*Service{managedBlockchain})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if l := h.call("GET", "/networks", nil).body["Networks"].([]any); len(l) != 3 {
		t.Fatalf("networks %v", l)
	}
	for i := range 3 {
		n, m := fmt.Sprintf("n-OLD%d", i), fmt.Sprintf("m-OLD%d", i)
		expect(t, h.call("GET", "/networks/"+n, nil), 200, "")
		expect(t, h.propose(n, m, mbInvite(mbAccount)), 400, "InvalidRequestException")
		expect(t, h.call("GET", "/networks/"+n+"/proposals", nil), 200, "")
		expect(t, h.call("PATCH", "/networks/"+n+"/members/"+m, map[string]any{"LogPublishingConfiguration": map[string]any{}}), 200, "")
		expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m, nil), 200, "")
		expect(t, h.call("GET", "/networks/"+n, nil), 404, "ResourceNotFoundException")
	}
	if h.count("aws_mb_proposals") != 0 {
		t.Fatal("a refused proposal was stored")
	}
	// A complete policy stored by the previous release is evaluated.
	inject(t, h.db, `INSERT INTO aws_mb_networks VALUES('us-east-1','n-OLDOK',300,'ok',NULL,'2.2','STARTER','{"ApprovalThresholdPolicy":{"ThresholdPercentage":50,"ProposalDurationInHours":24,"ThresholdComparator":"GREATER_THAN"}}','{}',1700000000000)`)
	inject(t, h.db, `INSERT INTO aws_mb_members VALUES('us-east-1','m-OLDOK','n-OLDOK',301,'org1',NULL,'admin',NULL,'{}',1700000000000)`)
	p := h.propose("n-OLDOK", "m-OLDOK", mbInvite(mbAccount))
	expect(t, p, 200, "")
	expect(t, h.vote("n-OLDOK", str(p.body["ProposalId"]), "m-OLDOK", "YES"), 200, "")
	if h.proposal("n-OLDOK", str(p.body["ProposalId"]))["Status"] != "APPROVED" {
		t.Fatal("an old network's policy was not evaluated")
	}
}

func TestManagedBlockchainConcurrentVotesAndMembersStayConsistent(t *testing.T) {
	h := newMB(t)
	n, a := h.mbPolicyNetwork("net", "STANDARD", 100, "GREATER_THAN_OR_EQUAL_TO")
	h.mbSetPolicy(n, 0, "GREATER_THAN_OR_EQUAL_TO")
	members := []string{a}
	for i := 2; i <= 8; i++ {
		members = append(members, h.join(n, fmt.Sprintf("org%d", i), a))
	}
	h.mbSetPolicy(n, 100, "GREATER_THAN_OR_EQUAL_TO")
	p := str(h.propose(n, a, mbInvite(mbAccount)).body["ProposalId"])
	var wg sync.WaitGroup
	statuses := make(chan int, 3*len(members))
	for _, m := range members {
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				statuses <- h.vote(n, p, m, "YES").status
			}()
		}
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		switch s {
		case 200:
			ok++
		case 400:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if ok != len(members) || h.proposal(n, p)["Status"] != "APPROVED" || h.countWhere("aws_mb_votes", "proposal_id='"+p+"'") != len(members) {
		t.Fatalf("%d votes accepted, status %v", ok, h.proposal(n, p)["Status"])
	}
	var inv string
	for _, item := range h.invitations() {
		if item.(map[string]any)["Status"] == "PENDING" {
			inv = str(item.(map[string]any)["InvitationId"])
		}
	}
	created := make(chan int, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			created <- h.call("POST", "/networks/"+n+"/members", mbMemberInput(inv, fmt.Sprintf("race%d", i))).status
		}()
	}
	wg.Wait()
	close(created)
	ok = 0
	for s := range created {
		if s == 200 {
			ok++
		} else if s != 400 {
			t.Fatalf("CreateMember status %d", s)
		}
	}
	if ok != 1 || h.count("aws_mb_members") != len(members)+1 {
		t.Fatalf("one invitation created %d members", ok)
	}
}

func TestManagedBlockchainProposalWritesStayConsistentUnderStorageFaults(t *testing.T) {
	for _, name := range []string{"CreateProposal", "VoteOnProposal", "RemovalVote", "CreateMember", "RejectInvitation", "DeleteMember"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1"}, Account: mbAccount, DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{managedBlockchain})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
			}
			must := func(out map[string]any, err error) map[string]any {
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			in := mbNetworkInput("net", "STARTER")
			in["VotingPolicy"] = map[string]any{"ApprovalThresholdPolicy": map[string]any{"ThresholdPercentage": 0, "ProposalDurationInHours": 24, "ThresholdComparator": "GREATER_THAN_OR_EQUAL_TO"}}
			created := must(call("CreateNetwork", in))
			network, member := str(created["NetworkId"]), str(created["MemberId"])
			invite := func(token string) string {
				p := str(must(call("CreateProposal", map[string]any{"NetworkId": network, "MemberId": member, "ClientRequestToken": token, "Actions": mbInvite(mbAccount)}))["ProposalId"])
				must(call("VoteOnProposal", map[string]any{"NetworkId": network, "ProposalId": p, "VoterMemberId": member, "Vote": "YES"}))
				var id string
				if err := db.QueryRow("SELECT id FROM aws_mb_invitations WHERE proposal_id=?", p).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			first := invite("i1")
			second := must(call("CreateMember", map[string]any{"NetworkId": network, "InvitationId": first, "ClientRequestToken": "m1", "MemberConfiguration": mbMemberInput("", "org2")["MemberConfiguration"]}))["MemberId"]
			pending := invite("i2")
			open := str(must(call("CreateProposal", map[string]any{"NetworkId": network, "MemberId": member, "ClientRequestToken": "p3", "Actions": mbInvite(mbAccount)}))["ProposalId"])
			removal := str(must(call("CreateProposal", map[string]any{"NetworkId": network, "MemberId": member, "ClientRequestToken": "p4", "Actions": mbRemove(str(second))}))["ProposalId"])
			inputs := map[string]map[string]any{
				"CreateProposal":   {"NetworkId": network, "MemberId": member, "ClientRequestToken": "p5", "Actions": mbInvite(mbAccount), "Tags": map[string]any{"k": "v"}},
				"VoteOnProposal":   {"NetworkId": network, "ProposalId": open, "VoterMemberId": member, "Vote": "YES"},
				"RemovalVote":      {"NetworkId": network, "ProposalId": removal, "VoterMemberId": member, "Vote": "YES"},
				"CreateMember":     {"NetworkId": network, "InvitationId": pending, "ClientRequestToken": "m2", "MemberConfiguration": mbMemberInput("", "org3")["MemberConfiguration"]},
				"RejectInvitation": {"InvitationId": pending},
				"DeleteMember":     {"NetworkId": network, "MemberId": str(second)},
			}
			op := name
			if name == "RemovalVote" {
				op = "VoteOnProposal"
			}
			return func(context.Context) error { _, err := call(op, inputs[name]); return err }
		}
		t.Run(name+" is atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(name+" can be retried", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
}

// A ResourceNotFoundException carries its modeled members on the wire.
func TestManagedBlockchainProposalErrorsCarryModeledMembers(t *testing.T) {
	h := newMB(t)
	n, _ := h.network("net", "STARTER")
	r := h.call("GET", "/networks/"+n+"/proposals/p-MISSING", nil)
	expect(t, r, 404, "ResourceNotFoundException")
	var body map[string]any
	if err := json.Unmarshal([]byte(r.raw), &body); err != nil || body["Message"] == nil {
		t.Fatalf("body %s", r.raw)
	}
	v := h.call("POST", "/networks/"+n+"/proposals/p-MISSING/votes", map[string]any{"VoterMemberId": "m-x", "Vote": "MAYBE"})
	expect(t, v, 400, "InvalidRequestException")
}

// The served reference sends X-Simulator-Service on every Managed Blockchain
// path: without it an unsigned Scalar request to /invitations or /networks is
// routed to another service.
func TestManagedBlockchainReferenceNamesTheServiceForUnsignedRequests(t *testing.T) {
	h := newMB(t)
	paths := h.engine.OpenAPI()["managedblockchain"]["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatal("no paths")
	}
	for path, entry := range paths {
		for method, operation := range entry.(map[string]any) {
			header := operation.(map[string]any)["parameters"].([]any)[0].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || header["schema"].(map[string]any)["default"] != "managedblockchain" {
				t.Fatalf("%s %s: %v", method, path, header)
			}
		}
	}
}

func TestManagedBlockchainProposalAndMemberTokensReplay(t *testing.T) {
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	in := map[string]any{"ClientRequestToken": "same", "MemberId": m, "Actions": mbInvite(mbAccount)}
	first := h.call("POST", "/networks/"+n+"/proposals", in)
	expect(t, first, 200, "")
	again := h.call("POST", "/networks/"+n+"/proposals", in)
	expect(t, again, 200, "")
	if again.body["ProposalId"] != first.body["ProposalId"] || h.count("aws_mb_proposals") != 1 {
		t.Fatal("a replayed CreateProposal created another proposal")
	}
	in2 := map[string]any{"ClientRequestToken": "same", "MemberId": m, "Actions": mbInvite("111111111111")}
	expect(t, h.call("POST", "/networks/"+n+"/proposals", in2), 400, "InvalidRequestException")
	expect(t, h.vote(n, str(first.body["ProposalId"]), m, "YES"), 200, "")
	inv := str(h.invitations()[0].(map[string]any)["InvitationId"])
	member := mbMemberInput(inv, "org2")
	logs := map[string]any{"Fabric": map[string]any{"CaLogs": map[string]any{"Cloudwatch": map[string]any{"Enabled": true}}}}
	member["MemberConfiguration"].(map[string]any)["Description"] = "second"
	member["MemberConfiguration"].(map[string]any)["LogPublishingConfiguration"] = logs
	created := h.call("POST", "/networks/"+n+"/members", member)
	expect(t, created, 200, "")
	m2 := str(created.body["MemberId"])
	replayed := h.call("POST", "/networks/"+n+"/members", member)
	expect(t, replayed, 200, "")
	if replayed.body["MemberId"] != m2 || h.count("aws_mb_members") != 2 {
		t.Fatal("a replayed CreateMember created another member")
	}
	got := h.call("GET", "/networks/"+n+"/members/"+m2, nil).body["Member"].(map[string]any)
	if got["Description"] != "second" || mbEncode(got["LogPublishingConfiguration"]) != mbEncode(logs) {
		t.Fatalf("member %v", got)
	}
	// A replay of a create whose result is gone is a conflict, not a new resource.
	expect(t, h.call("DELETE", "/networks/"+n+"/members/"+m2, nil), 200, "")
	expect(t, h.call("POST", "/networks/"+n+"/members", member), 409, "ResourceAlreadyExistsException")
	inject(t, h.db, "DELETE FROM aws_mb_proposals")
	// CreateProposal models no ResourceAlreadyExistsException.
	expect(t, h.call("POST", "/networks/"+n+"/proposals", in), 400, "InvalidRequestException")
	if h.count("aws_mb_proposals") != 0 || h.count("aws_mb_members") != 1 {
		t.Fatal("a replay recreated a deleted resource")
	}
}

// A stored policy outside the model's ranges is not evaluated.
func TestManagedBlockchainOutOfRangeStoredPoliciesAreNotEvaluated(t *testing.T) {
	for _, voting := range []string{
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":101,"ProposalDurationInHours":24,"ThresholdComparator":"GREATER_THAN"}}`,
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":50,"ProposalDurationInHours":169,"ThresholdComparator":"GREATER_THAN"}}`,
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":50,"ProposalDurationInHours":0,"ThresholdComparator":"GREATER_THAN"}}`,
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":-1,"ProposalDurationInHours":24,"ThresholdComparator":"GREATER_THAN"}}`,
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":50,"ProposalDurationInHours":24,"ThresholdComparator":"LESS_THAN"}}`,
		`{"ApprovalThresholdPolicy":{"ThresholdPercentage":50.5,"ProposalDurationInHours":24,"ThresholdComparator":"GREATER_THAN"}}`,
	} {
		if mbPolicyOf(voting).ok {
			t.Fatalf("accepted %s", voting)
		}
	}
	if !mbPolicyOf(`{"ApprovalThresholdPolicy":{"ThresholdPercentage":100,"ProposalDurationInHours":168,"ThresholdComparator":"GREATER_THAN_OR_EQUAL_TO"}}`).ok {
		t.Fatal("refused the range maximum")
	}
	h := newMB(t)
	n, m := h.network("net", "STARTER")
	inject(t, h.db, `UPDATE aws_mb_networks SET voting='{"ApprovalThresholdPolicy":{"ThresholdPercentage":101,"ProposalDurationInHours":24,"ThresholdComparator":"GREATER_THAN"}}'`)
	expect(t, h.propose(n, m, mbInvite(mbAccount)), 400, "InvalidRequestException")
}
