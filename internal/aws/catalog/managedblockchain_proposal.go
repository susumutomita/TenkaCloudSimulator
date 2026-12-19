package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Amazon Managed Blockchain proposals, votes, invitations and additional
// members for Hyperledger Fabric. A proposal snapshots how many members the
// network had when it was created; each of those members can vote once. The
// network's ApprovalThresholdPolicy decides the outcome when a vote is cast,
// and expiry is evaluated on read against the engine clock. An approved
// proposal carries out its actions in the same transaction as the deciding
// vote. See docs/aws-managed-blockchain.md.

const mbProposalSchema = `
CREATE TABLE IF NOT EXISTS aws_mb_proposals(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 proposer_id TEXT NOT NULL, proposer_name TEXT NOT NULL, description TEXT,
 actions TEXT NOT NULL, voters INTEGER NOT NULL CHECK(voters>=1),
 status TEXT NOT NULL CHECK(status IN ('IN_PROGRESS','APPROVED','REJECTED','ACTION_FAILED')),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_mb_proposals_network ON aws_mb_proposals(region,network_id);
CREATE TABLE IF NOT EXISTS aws_mb_votes(
 region TEXT NOT NULL, proposal_id TEXT NOT NULL, member_id TEXT NOT NULL, member_name TEXT NOT NULL,
 vote TEXT NOT NULL CHECK(vote IN ('YES','NO')), seq INTEGER NOT NULL UNIQUE,
 PRIMARY KEY(region,proposal_id,member_id),
 FOREIGN KEY(region,proposal_id) REFERENCES aws_mb_proposals(region,id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_mb_invitations(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, proposal_id TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE,
 status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_mb_invitations_network ON aws_mb_invitations(region,network_id);`

const (
	// Documented on the Managed Blockchain pricing page: maximum members per network.
	mbStarterMembers, mbStandardMembers = 5, 14
	// Simulator choices: the model gives no default page size and no cap on
	// the actions of one proposal.
	mbProposalPage, mbVotePage, mbInvitationPage = 20, 20, 20
	mbMaxProposalActions                         = 20
)

var mbAccountID = regexp.MustCompile(`^[0-9]{12}$`)

func (q *request) mbProposalARN(id string) string {
	return "arn:aws:managedblockchain:" + q.region + "::proposals/" + id
}
func (q *request) mbInvitationARN(id string) string {
	return "arn:aws:managedblockchain:" + q.region + ":" + q.e.cfg.Account + ":invitations/" + id
}

func mbIllegal(format string, args ...any) error {
	return mbFault("validation", "IllegalActionException", format, args...)
}

// mbText refuses control characters in a stored text member: SQLite length()
// stops at U+0000 and the value could not be shown as stored.
func mbText(member, value string) error {
	for _, c := range value {
		if c < 0x20 || c == 0x7f {
			return invalid("%s cannot contain control characters.", member)
		}
	}
	return nil
}

// mbPolicy is the network's ApprovalThresholdPolicy. ok is false when the
// stored policy lacks a member: networks stored before the policy was
// evaluated may have one, and no default is documented.
type mbPolicy struct {
	Threshold, Hours int64
	Comparator       string
	ok               bool
}

func mbPolicyOf(text string) mbPolicy {
	var doc struct {
		ApprovalThresholdPolicy *struct {
			ThresholdPercentage     *json.Number
			ProposalDurationInHours *json.Number
			ThresholdComparator     *string
		}
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil || doc.ApprovalThresholdPolicy == nil {
		return mbPolicy{}
	}
	a := doc.ApprovalThresholdPolicy
	if a.ThresholdPercentage == nil || a.ProposalDurationInHours == nil || a.ThresholdComparator == nil {
		return mbPolicy{}
	}
	t, err1 := a.ThresholdPercentage.Int64()
	h, err2 := a.ProposalDurationInHours.Int64()
	c := *a.ThresholdComparator
	if err1 != nil || err2 != nil || t < 0 || t > 100 || h < 1 || h > 168 || c != "GREATER_THAN" && c != "GREATER_THAN_OR_EQUAL_TO" {
		return mbPolicy{}
	}
	return mbPolicy{Threshold: t, Hours: h, Comparator: c, ok: true}
}

// passes reports whether yes votes out of voters meet the threshold.
func (p mbPolicy) passes(yes, voters int64) bool {
	if p.Comparator == "GREATER_THAN" {
		return yes*100 > p.Threshold*voters
	}
	return yes*100 >= p.Threshold*voters
}

// decide is the outcome after a vote: approved when the YES votes meet the
// threshold, rejected when even every outstanding vote as YES could not.
func (p mbPolicy) decide(yes, no, voters int64) string {
	switch {
	case p.passes(yes, voters):
		return "APPROVED"
	case !p.passes(voters-no, voters):
		return "REJECTED"
	}
	return "IN_PROGRESS"
}

// mbValidatePolicy is applied by CreateNetwork: the policy is evaluated, and
// the model documents no default for any of its members.
func mbValidatePolicy(voting any) error {
	if !mbPolicyOf(mbEncode(voting)).ok {
		return invalid("VotingPolicy.ApprovalThresholdPolicy needs ThresholdPercentage, ProposalDurationInHours and ThresholdComparator; no default is documented.")
	}
	return nil
}

// ----- proposals -----

type mbProposal struct {
	ID, NetworkID, ProposerID, ProposerName, Actions, Status, Tags, Voting string
	Description                                                            sql.NullString
	Voters, Seq, Created, Expires                                          int64
}

const mbProposalColumns = "p.id,p.network_id,p.proposer_id,p.proposer_name,p.description,p.actions,p.voters,p.status,p.tags,p.created_ms,p.expires_ms,p.seq,n.voting"

func mbScanProposal(s scanner) (mbProposal, error) {
	var p mbProposal
	err := s.Scan(&p.ID, &p.NetworkID, &p.ProposerID, &p.ProposerName, &p.Description, &p.Actions, &p.Voters, &p.Status, &p.Tags, &p.Created, &p.Expires, &p.Seq, &p.Voting)
	return p, err
}

// status evaluates expiry at the engine clock: an undecided proposal past its
// expiration date is EXPIRED.
func (q *request) mbProposalStatus(p mbProposal) string {
	if p.Status == "IN_PROGRESS" && q.now().UnixMilli() >= p.Expires {
		return "EXPIRED"
	}
	return p.Status
}

func (q *request) mbProposalOf(db querier, network, id string) (mbProposal, error) {
	p, err := mbScanProposal(db.QueryRow("SELECT "+mbProposalColumns+" FROM aws_mb_proposals p JOIN aws_mb_networks n ON n.region=p.region AND n.id=p.network_id WHERE p.region=? AND p.id=? AND p.network_id=?", q.region, id, network))
	if errors.Is(err, sql.ErrNoRows) {
		return p, mbNotFound("proposal", id)
	}
	return p, err
}

func (q *request) mbProposalSummary(p mbProposal) map[string]any {
	out := map[string]any{"ProposalId": p.ID, "ProposedByMemberId": p.ProposerID, "ProposedByMemberName": p.ProposerName,
		"Status": q.mbProposalStatus(p), "CreationDate": mbTime(p.Created), "ExpirationDate": mbTime(p.Expires), "Arn": q.mbProposalARN(p.ID)}
	if p.Description.Valid {
		out["Description"] = p.Description.String
	}
	return out
}

// mbActions validates ProposalActions: exactly one kind of action, 12-digit
// account IDs or members of the network, no repeats, and the simulator's cap.
func (q *request) mbActions(tx querier, network string) (map[string]any, error) {
	actions, _ := q.input["Actions"].(map[string]any)
	invitations, _ := actions["Invitations"].([]any)
	removals, _ := actions["Removals"].([]any)
	switch {
	case len(invitations) > 0 && len(removals) > 0:
		return nil, invalid("A proposal holds either Invitations or Removals actions, not both.")
	case len(invitations)+len(removals) == 0:
		return nil, invalid("A proposal needs at least one Invitations or Removals action.")
	case len(invitations)+len(removals) > mbMaxProposalActions:
		return nil, invalid("A proposal holds at most %d actions in this simulator.", mbMaxProposalActions)
	}
	seen := map[string]bool{}
	out := map[string]any{}
	if len(invitations) > 0 {
		list := []any{}
		for _, item := range invitations {
			principal, _ := item.(map[string]any)["Principal"].(string)
			if !mbAccountID.MatchString(principal) {
				return nil, invalid("Principal must be a 12-digit AWS account ID.")
			}
			if seen[principal] {
				return nil, invalid("The account %s is invited more than once.", principal)
			}
			seen[principal] = true
			list = append(list, map[string]any{"Principal": principal})
		}
		out["Invitations"] = list
		return out, nil
	}
	list := []any{}
	for _, item := range removals {
		member, _ := item.(map[string]any)["MemberId"].(string)
		if seen[member] {
			return nil, invalid("The member %s is removed more than once.", member)
		}
		seen[member] = true
		if _, err := q.mbMemberOf(tx, network, member); err != nil {
			return nil, err
		}
		list = append(list, map[string]any{"MemberId": member})
	}
	out["Removals"] = list
	return out, nil
}

func (q *request) mbCreateProposal() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	proposer, _ := q.input["MemberId"].(string)
	var description any
	if d, ok := q.input["Description"].(string); ok {
		if err := mbText("Description", d); err != nil {
			return nil, err
		}
		description = d
	}
	tags, err := q.mbTags("Tags")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.mbNetworkARN(network)); err != nil {
		return nil, err
	}
	id, err := mbNewID("p-")
	if err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(mbService+":TagResource", q.mbProposalARN(id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if ids, replay, err := q.mbReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			if _, err := q.mbProposalOf(tx, network, ids); err != nil {
				return &fault{kind: "conflict", message: "The proposal created with this client request token no longer exists."}
			}
			out = map[string]any{"ProposalId": ids}
			return nil
		}
		net, err := q.mbNetwork(tx, network)
		if err != nil {
			return err
		}
		policy := mbPolicyOf(net.Voting)
		if !policy.ok {
			return invalid("The network's VotingPolicy lacks a member of ApprovalThresholdPolicy, so proposals cannot be evaluated.")
		}
		member, err := q.mbMemberOf(tx, network, proposer)
		if err != nil {
			return err
		}
		actions, err := q.mbActions(tx, network)
		if err != nil {
			return err
		}
		var voters int64
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_members WHERE region=? AND network_id=?", q.region, network).Scan(&voters); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		expires := now + policy.Hours*int64(time.Hour/time.Millisecond)
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_proposals VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", q.region, id, network, seq, member.ID, member.Name, description,
			mbEncode(actions), voters, "IN_PROGRESS", mbEncode(tags), now, expires)); err != nil {
			return err
		}
		if err := q.mbRemember(tx, id); err != nil {
			return err
		}
		out = map[string]any{"ProposalId": id}
		return nil
	})
	return out, err
}

func (q *request) mbGetProposal() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["ProposalId"].(string)
	if err := q.authorize(q.mbProposalARN(id)); err != nil {
		return nil, err
	}
	// One statement reads the proposal and its vote counts, so a concurrent
	// deletion answers not found rather than a partial document.
	var p mbProposal
	var yes, no int64
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT "+mbProposalColumns+
		",(SELECT count(*) FROM aws_mb_votes v WHERE v.region=p.region AND v.proposal_id=p.id AND v.vote='YES')"+
		",(SELECT count(*) FROM aws_mb_votes v WHERE v.region=p.region AND v.proposal_id=p.id AND v.vote='NO')"+
		" FROM aws_mb_proposals p JOIN aws_mb_networks n ON n.region=p.region AND n.id=p.network_id WHERE p.region=? AND p.id=? AND p.network_id=?",
		q.region, id, network).Scan(&p.ID, &p.NetworkID, &p.ProposerID, &p.ProposerName, &p.Description, &p.Actions, &p.Voters, &p.Status, &p.Tags,
		&p.Created, &p.Expires, &p.Seq, &p.Voting, &yes, &no)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mbNotFound("proposal", id)
	}
	if err != nil {
		return nil, err
	}
	doc := q.mbProposalSummary(p)
	doc["NetworkId"] = p.NetworkID
	var actions map[string]any
	_ = json.Unmarshal([]byte(p.Actions), &actions)
	doc["Actions"] = actions
	doc["YesVoteCount"], doc["NoVoteCount"] = yes, no
	doc["OutstandingVoteCount"] = max(p.Voters-yes-no, 0)
	doc["Tags"] = mbTagsOf(p.Tags)
	return map[string]any{"Proposal": doc}, nil
}

func (q *request) mbListProposals() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	if err := q.authorize(q.mbNetworkARN(network)); err != nil {
		return nil, err
	}
	if _, err := q.mbNetwork(q.e.store.db, network); err != nil {
		return nil, err
	}
	query := "SELECT " + mbProposalColumns + " FROM aws_mb_proposals p JOIN aws_mb_networks n ON n.region=p.region AND n.id=p.network_id WHERE p.region=? AND p.network_id=? AND p.seq>? ORDER BY p.seq LIMIT ?"
	items, token, err := q.mbPage(mbEncode([]string{network}), mbProposalPage, query, []any{q.region, network},
		func(rows *sql.Rows) (any, int64, error) {
			p, err := mbScanProposal(rows)
			return q.mbProposalSummary(p), p.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Proposals": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) mbListProposalVotes() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["ProposalId"].(string)
	if err := q.authorize(q.mbProposalARN(id)); err != nil {
		return nil, err
	}
	// ListProposalVotes models no ResourceNotFoundException.
	if _, err := q.mbProposalOf(q.e.store.db, network, id); err != nil {
		return nil, invalid("The proposal %s does not exist in network %s.", id, network)
	}
	query := "SELECT member_id, member_name, vote, seq FROM aws_mb_votes WHERE region=? AND proposal_id=? AND seq>? ORDER BY seq LIMIT ?"
	items, token, err := q.mbPage(mbEncode([]string{network, id}), mbVotePage, query, []any{q.region, id},
		func(rows *sql.Rows) (any, int64, error) {
			var member, name, vote string
			var seq int64
			err := rows.Scan(&member, &name, &vote, &seq)
			return map[string]any{"MemberId": member, "MemberName": name, "Vote": vote}, seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ProposalVotes": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) mbVoteOnProposal() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	id, _ := q.input["ProposalId"].(string)
	voter, _ := q.input["VoterMemberId"].(string)
	vote, _ := q.input["Vote"].(string)
	if err := q.authorize(q.mbProposalARN(id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		p, err := q.mbProposalOf(tx, network, id)
		if err != nil {
			return err
		}
		if status := q.mbProposalStatus(p); status != "IN_PROGRESS" {
			return mbIllegal("The proposal %s is %s and no longer open for voting.", id, status)
		}
		member, err := q.mbMemberOf(tx, network, voter)
		if err != nil {
			return err
		}
		if member.Seq > p.Seq {
			return mbIllegal("The member %s joined the network after the proposal was created and cannot vote on it.", voter)
		}
		var cast int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_votes WHERE region=? AND proposal_id=? AND member_id=?", q.region, id, voter).Scan(&cast); err != nil {
			return err
		}
		if cast > 0 {
			return mbIllegal("The member %s already voted on proposal %s; a vote cannot be changed.", voter, id)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_votes VALUES(?,?,?,?,?,?)", q.region, id, voter, member.Name, vote, seq)); err != nil {
			return err
		}
		var yes, no int64
		if err := tx.QueryRow("SELECT count(*) FILTER (WHERE vote='YES'), count(*) FILTER (WHERE vote='NO') FROM aws_mb_votes WHERE region=? AND proposal_id=?", q.region, id).Scan(&yes, &no); err != nil {
			return err
		}
		policy := mbPolicyOf(p.Voting)
		status := policy.decide(yes, no, p.Voters)
		if status == "APPROVED" {
			if status, err = q.mbCarryOut(tx, p, policy); err != nil {
				return err
			}
		}
		if status == "IN_PROGRESS" {
			return nil
		}
		return exactlyOne(tx.Exec("UPDATE aws_mb_proposals SET status=? WHERE region=? AND id=? AND status='IN_PROGRESS'", status, q.region, id))
	})
	return map[string]any{}, err
}

// mbCarryOut performs the actions of an approved proposal. An invitation to
// this account becomes a PENDING invitation; no other account exists in this
// process, so an invitation to another account is recorded in the proposal
// only. A removal of a member that no longer exists, or of the network's last
// member (only that member can delete the network by deleting itself), fails
// that action and the proposal reads ACTION_FAILED; other actions still run.
func (q *request) mbCarryOut(tx *sql.Tx, p mbProposal, policy mbPolicy) (string, error) {
	var actions struct {
		Invitations []struct{ Principal string }
		Removals    []struct{ MemberId string }
	}
	if err := json.Unmarshal([]byte(p.Actions), &actions); err != nil {
		return "", err
	}
	now := q.now().UnixMilli()
	for _, invite := range actions.Invitations {
		if invite.Principal != q.e.cfg.Account {
			continue
		}
		id, err := mbNewID("in-")
		if err != nil {
			return "", err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return "", err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_invitations VALUES(?,?,?,?,?,?,?,?,?)", q.region, id, p.NetworkID, p.ID, seq, "PENDING", "{}",
			now, now+policy.Hours*int64(time.Hour/time.Millisecond))); err != nil {
			return "", err
		}
	}
	status := "APPROVED"
	for _, removal := range actions.Removals {
		var members int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_members WHERE region=? AND network_id=?", q.region, p.NetworkID).Scan(&members); err != nil {
			return "", err
		}
		result, err := tx.Exec("DELETE FROM aws_mb_members WHERE region=? AND id=? AND network_id=? AND ?>1", q.region, removal.MemberId, p.NetworkID, members)
		if err != nil {
			return "", err
		}
		if removed, err := result.RowsAffected(); err != nil {
			return "", err
		} else if removed == 0 {
			status = "ACTION_FAILED"
		}
	}
	return status, nil
}

// ----- invitations -----

type mbInvitation struct {
	ID, NetworkID, Status, Tags string
	Seq, Created, Expires       int64
	Network                     mbNetwork
}

const mbInvitationColumns = "i.id,i.network_id,i.status,i.tags,i.created_ms,i.expires_ms,i.seq," +
	"n.id,n.name,n.description,n.framework_version,n.edition,n.voting,n.tags,n.created_ms,n.seq"

func mbScanInvitation(s scanner) (mbInvitation, error) {
	var i mbInvitation
	n := &i.Network
	err := s.Scan(&i.ID, &i.NetworkID, &i.Status, &i.Tags, &i.Created, &i.Expires, &i.Seq,
		&n.ID, &n.Name, &n.Description, &n.Version, &n.Edition, &n.Voting, &n.Tags, &n.Created, &n.Seq)
	return i, err
}

func (q *request) mbInvitationStatus(i mbInvitation) string {
	if i.Status == "PENDING" && q.now().UnixMilli() >= i.Expires {
		return "EXPIRED"
	}
	return i.Status
}

func (q *request) mbInvitationOf(db querier, id string) (mbInvitation, error) {
	i, err := mbScanInvitation(db.QueryRow("SELECT "+mbInvitationColumns+" FROM aws_mb_invitations i JOIN aws_mb_networks n ON n.region=i.region AND n.id=i.network_id WHERE i.region=? AND i.id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return i, mbNotFound("invitation", id)
	}
	return i, err
}

func (q *request) mbListInvitations() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	query := "SELECT " + mbInvitationColumns + " FROM aws_mb_invitations i JOIN aws_mb_networks n ON n.region=i.region AND n.id=i.network_id WHERE i.region=? AND i.seq>? ORDER BY i.seq LIMIT ?"
	items, token, err := q.mbPage("", mbInvitationPage, query, []any{q.region},
		func(rows *sql.Rows) (any, int64, error) {
			i, err := mbScanInvitation(rows)
			return map[string]any{"InvitationId": i.ID, "CreationDate": mbTime(i.Created), "ExpirationDate": mbTime(i.Expires),
				"Status": q.mbInvitationStatus(i), "NetworkSummary": q.mbNetworkSummary(i.Network), "Arn": q.mbInvitationARN(i.ID)}, i.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Invitations": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) mbRejectInvitation() (map[string]any, error) {
	id, _ := q.input["InvitationId"].(string)
	if err := q.authorize(q.mbInvitationARN(id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		i, err := q.mbInvitationOf(tx, id)
		if err != nil {
			return err
		}
		if status := q.mbInvitationStatus(i); status != "PENDING" {
			return mbIllegal("The invitation %s is %s and cannot be rejected.", id, status)
		}
		return exactlyOne(tx.Exec("UPDATE aws_mb_invitations SET status='REJECTED' WHERE region=? AND id=? AND status='PENDING'", q.region, id))
	})
	return map[string]any{}, err
}

// ----- additional members -----

func (q *request) mbCreateMember() (map[string]any, error) {
	network, _ := q.input["NetworkId"].(string)
	invitation, _ := q.input["InvitationId"].(string)
	member, _ := q.input["MemberConfiguration"].(map[string]any)
	username, _ := lookupPath(member, "FrameworkConfiguration.Fabric.AdminUsername").(string)
	if username == "" {
		return nil, invalid("MemberConfiguration.FrameworkConfiguration.Fabric is required for a Hyperledger Fabric network.")
	}
	if err := mbValidateMember(member); err != nil {
		return nil, err
	}
	if key, _ := member["KmsKeyArn"].(string); key != "" {
		return nil, invalid("Customer managed KMS keys are not supported: no data is encrypted at rest. Omit KmsKeyArn.")
	}
	var description, logs any
	if d, ok := member["Description"].(string); ok {
		if err := mbText("Description", d); err != nil {
			return nil, err
		}
		description = d
	}
	if l, ok := member["LogPublishingConfiguration"]; ok {
		logs = mbEncode(l)
	}
	tags := map[string]string{}
	if raw, ok := member["Tags"].(map[string]any); ok {
		for k, v := range raw {
			tags[k], _ = v.(string)
		}
	}
	if err := q.authorize(q.mbNetworkARN(network)); err != nil {
		return nil, err
	}
	id, err := mbNewID("m-")
	if err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(mbService+":TagResource", q.mbMemberARN(id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if ids, replay, err := q.mbReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			if _, err := q.mbMemberOf(tx, network, ids); err != nil {
				return &fault{kind: "conflict", message: "The member created with this client request token no longer exists."}
			}
			out = map[string]any{"MemberId": ids}
			return nil
		}
		net, err := q.mbNetwork(tx, network)
		if err != nil {
			return err
		}
		i, err := q.mbInvitationOf(tx, invitation)
		if err != nil {
			return err
		}
		if i.NetworkID != network {
			return mbNotFound("invitation", invitation)
		}
		if status := q.mbInvitationStatus(i); status != "PENDING" {
			return invalid("The invitation %s is %s; a member can only be created with a PENDING invitation.", invitation, status)
		}
		limit := mbStarterMembers
		if net.Edition == "STANDARD" {
			limit = mbStandardMembers
		}
		var members int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_members WHERE region=? AND network_id=?", q.region, network).Scan(&members); err != nil {
			return err
		}
		if members >= limit {
			return mbFault("limit", "ResourceLimitExceededException", "A %s network can have at most %d members.", net.Edition, limit)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_members VALUES(?,?,?,?,?,?,?,?,?,?)", q.region, id, network, seq, member["Name"], description, username, logs, mbEncode(tags), q.now().UnixMilli())); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_mb_invitations SET status='ACCEPTED' WHERE region=? AND id=? AND status='PENDING'", q.region, invitation)); err != nil {
			return err
		}
		if err := q.mbRemember(tx, id); err != nil {
			return err
		}
		out = map[string]any{"MemberId": id}
		return nil
	})
	return out, err
}
