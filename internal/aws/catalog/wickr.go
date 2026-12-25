package catalog

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// AWS Wickr (wickr): the directory and the settings of the AWS Wickr Admin API.
// A network, its security groups, its users and its bots are records. There is
// no Wickr client here, so nobody joins a network, sends a message, makes a
// call or gets an invitation: a user and a bot stay pending. The operations
// that talk to an identity provider, a key access server or a data retention
// bot answer UnknownOperationException with HTTP 501.
// docs/aws-wickr.md lists the rules and where they come from.
const wickrModel = "wickr"

const (
	// Bounds of the simulator.
	wickrNetworkLimit = 20
	wickrGroupLimit   = 50
	wickrUserLimit    = 1000
	wickrBotLimit     = 100
	wickrTextLimit    = 1024
	wickrItemLimit    = 100
	// The API reference: "Maximum 50 users per batch request", "Valid range is
	// 1-100. Default is 10" and, for CreateNetwork, "for eight hours".
	wickrBatchLimit    = 50
	wickrPageLimit     = 100
	wickrPageDefault   = 10
	wickrTokenLifetime = 8 * 3600
	// The administration guide: the premium free trial is for up to 30 users.
	wickrTrialUsers = 30
	// "1 for pending invitation, 2 for active". Nothing here makes it 2.
	wickrPending = 1
)

// wickrRegions are the endpoints of "AWS Wickr endpoints and quotas", but for
// AWS GovCloud, where other rules apply.
var wickrRegions = map[string]bool{"us-east-1": true, "ap-southeast-1": true, "ap-southeast-2": true, "ap-northeast-1": true, "ca-central-1": true,
	"eu-central-1": true, "eu-west-2": true, "eu-north-1": true, "eu-central-2": true}

// wickrChildren are the kinds that a network holds.
var wickrChildren = []string{"securityGroup", "user", "bot"}

const wickrNetworkARN = "arn:{partition}:wickr:{region}:{account}:network/"

var wickr = &Service{
	Model: wickrModel, Title: "AWS Wickr", IAMPrefix: "wickr", Issues: []int{99}, Preflight: (*request).wickrBounded,
	// Only the network is a resource of IAM and has tags. The ARNs of the
	// others are identities of the store and leave in no answer.
	Resources: []*Resource{
		{Kind: "network", Shape: "Network", ARN: wickrNetworkARN + "{id}", ID: "digits:8", Limit: wickrNetworkLimit, ARNMember: "networkArn", IDMember: "networkId", NameMember: "networkName"},
		{Kind: "securityGroup", Shape: "SecurityGroup", Parent: "network", ARN: wickrNetworkARN + "{parent}/securityGroup/{id}", ID: "alnum:8", Limit: wickrGroupLimit, IDMember: "id", NameMember: "name"},
		{Kind: "user", Shape: "User", Parent: "network", ARN: wickrNetworkARN + "{parent}/user/{id}", ID: "digits:10", Limit: wickrUserLimit, IDMember: "userId", NameMember: "username"},
		{Kind: "bot", Shape: "Bot", Parent: "network", ARN: wickrNetworkARN + "{parent}/bot/{id}", ID: "digits:10", Limit: wickrBotLimit, IDMember: "botId", NameMember: "username"},
	},
	Ops: []Op{
		{Name: "CreateNetwork", Kind: Create, Resource: "network", Described: true, Check: wickrCheckNetwork, Handle: (*request).wickrCreateNetwork},
		{Name: "GetNetwork", Kind: Read, Resource: "network", Lookup: "networkId", Described: true, Handle: wickrReads(wickrGetNetwork)},
		{Name: "ListNetworks", Kind: List, Resource: "network", Described: true, Check: wickrListed(false, "networkId", "networkName"), Handle: (*request).wickrListNetworks},
		// The service authorization reference gives UpdateNetwork no action. It
		// lists UpdateNetworkDetails, which is the name of no operation.
		{Name: "UpdateNetwork", Kind: Update, Resource: "network", Lookup: "networkId", Action: "UpdateNetworkDetails", Fields: []string{"networkName"}, Described: true,
			Check: wickrCheckNetwork, Handle: wickrOnceIn(wickrUpdateNetwork, wickrSays("The network was updated."))},
		{Name: "DeleteNetwork", Kind: Delete, Resource: "network", Lookup: "networkId", Described: true, Handle: wickrOnceIn(wickrDeleteNetwork, wickrSays("The network was deleted."))},
		{Name: "GetNetworkSettings", Kind: Read, Resource: "network", Lookup: "networkId", Handle: wickrReads(wickrGetSettings)},
		{Name: "UpdateNetworkSettings", Kind: Update, Resource: "network", Lookup: "networkId", Check: wickrCheckSettings, Handle: wickrWrites(wickrUpdateSettings)},

		{Name: "CreateSecurityGroup", Kind: Create, Resource: "securityGroup", Parent: "networkId", Described: true, Check: wickrCheckGroup, Handle: wickrOnceIn(wickrCreateGroup, wickrNewGroup)},
		{Name: "GetSecurityGroup", Kind: Read, Resource: "securityGroup", Parent: "networkId", Lookup: "groupId", Described: true, Handle: wickrReads(wickrGetGroup)},
		{Name: "ListSecurityGroups", Kind: List, Resource: "securityGroup", Parent: "networkId", Described: true, Check: wickrListed(false, "id", "name"), Handle: wickrReads(wickrListGroups)},
		{Name: "ListSecurityGroupUsers", Kind: Native, Check: wickrListed(true, "username", "firstName", "lastName"), Handle: wickrReads(wickrListGroupUsers)},
		{Name: "UpdateSecurityGroup", Kind: Update, Resource: "securityGroup", Parent: "networkId", Lookup: "groupId", Fields: []string{"name", "securityGroupSettings"}, Described: true,
			Check: wickrCheckGroup, Handle: wickrWrites(wickrUpdateGroup)},
		{Name: "DeleteSecurityGroup", Kind: Delete, Resource: "securityGroup", Parent: "networkId", Lookup: "groupId", Described: true, Handle: wickrWrites(wickrDeleteGroup)},

		{Name: "BatchCreateUser", Kind: Native, Check: wickrCheckNewUsers, Handle: wickrOnceIn(wickrCreateUsers, wickrNewUsers)},
		{Name: "BatchDeleteUser", Kind: Native, Check: wickrBatch("userIds"), Handle: wickrOnceIn(wickrEachUser(deleteRow), wickrUserResults)},
		{Name: "BatchToggleUserSuspendStatus", Kind: Native, Check: wickrBatch("userIds"), Handle: wickrOnceIn(wickrSuspendUsers, wickrUserResults)},
		{Name: "BatchLookupUserUname", Kind: Native, Check: wickrBatch("unames"), Handle: wickrReads(wickrLookupUnames)},
		{Name: "GetUser", Kind: Read, Resource: "user", Parent: "networkId", Lookup: "userId", Described: true, Handle: wickrReads(wickrGetUser)},
		{Name: "GetUsersCount", Kind: Native, Handle: wickrReads(wickrCountUsers)},
		{Name: "ListUsers", Kind: List, Resource: "user", Parent: "networkId", Described: true, Check: wickrListed(true, "username", "firstName", "lastName", "status", "groupId"), Handle: wickrReads(wickrListUsers)},
		{Name: "UpdateUser", Kind: Native, Check: wickrCheckUser, Handle: wickrWrites(wickrUpdateUser)},
		{Name: "ListDevicesForUser", Kind: Native, Check: wickrListed(true, "lastlogin", "type", "suspend", "created"), Handle: wickrReads(wickrListDevices)},

		{Name: "CreateBot", Kind: Create, Resource: "bot", Parent: "networkId", Described: true, Check: wickrCheckBot, Handle: wickrWrites(wickrCreateBot)},
		{Name: "GetBot", Kind: Read, Resource: "bot", Parent: "networkId", Lookup: "botId", Described: true, Handle: wickrReads(wickrGetBot)},
		{Name: "GetBotsCount", Kind: Native, Handle: wickrReads(wickrCountBots)},
		{Name: "ListBots", Kind: List, Resource: "bot", Parent: "networkId", Described: true, Check: wickrListed(true, "username", "firstName", "displayName", "status", "groupId"), Handle: wickrReads(wickrListBots)},
		{Name: "UpdateBot", Kind: Update, Resource: "bot", Parent: "networkId", Lookup: "botId", Fields: []string{"displayName", "groupId", "challenge", "suspend"}, Reads: map[string]string{"suspend": "suspended"}, Described: true,
			Check: wickrCheckBot, Handle: wickrWrites(wickrUpdateBot)},
		{Name: "DeleteBot", Kind: Delete, Resource: "bot", Parent: "networkId", Lookup: "botId", Described: true, Handle: wickrWrites(wickrDeleteBot)},

		{Name: "ListGuestUsers", Kind: Native, Check: wickrListed(false, "username", "billingPeriod"), Handle: wickrReads(wickrNobody("guestlist"))},
		{Name: "GetGuestUserHistoryCount", Kind: Native, Handle: wickrReads(wickrNobody("history"))},
		{Name: "ListBlockedGuestUsers", Kind: Native, Check: wickrListed(false, "username", "admin", "modified"), Handle: wickrReads(wickrNobody("blocklist"))},
		{Name: "UpdateGuestUser", Kind: Native, Handle: wickrReads(wickrNoGuest)},

		{Name: "TagResource", Kind: Tag, Lookup: "arn", Check: wickrCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "arn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "arn"},
	},
	Bounds: []string{
		"Networks, security groups, users, bots and their settings are records. No Wickr client can connect: there are no messages, calls, files, devices or invitations, no e-mail is sent, and no setting has an effect. A new user or bot has status 1 (pending) and stays so. Therefore activeMembers and the active and rejected counts are 0, ListDevicesForUser, ListGuestUsers, GetGuestUserHistoryCount and ListBlockedGuestUsers are empty, UpdateGuestUser finds no guest, startTime and endTime of GetUser have nothing to select, and lastActivity, lastLogin and pubkey are left out.",
		"The operations for OpenID Connect, OpenTDF, data retention bots, new invitations and device resets are not served.",
		"Refused: enablePremiumFreeTrial true (there is no billing), encryptionKeyArn (nothing is encrypted with a customer key), inviteCode, inviteCodeTtl and codeValidation (the API reference restricts them to preview networks), and dataRetention and enableTrustedDataFormat true (the bot and the key access server they need do not exist).",
		"A network starts with one default security group, which cannot be deleted. Members of a deleted group move to the default group. DeleteNetwork deletes everything in the network.",
		"UpdateSecurityGroup replaces each supplied member of securityGroupSettings and keeps the others. The rules of the API reference are checked on the result: enableRestrictedGlobalFederation needs globalFederation, canVideoCall needs canStart11Call, forceOpenAccess needs enableOpenAccessOption, locationAllowMaps needs locationEnabled, maxAutoDownloadSize is 512000 or 7340032 and needs enableFileDownload (turning that off removes a stored size), shredder.intensity is 0, 20, 60 or 100, and maxNonSsoSessionMinutes is 0 or 60 to 525600. A password has a minimum length of 8 to 256. The API reference gives federationMode two different meanings, so the simulator takes 0 to 2 and refuses enableGuestFederation only without any federation. A setting that nobody has set is left out.",
		"A user name is unique among the users and bots of a network, whatever its letter case, and has no spaces. The name of a bot ends in bot. The password of a bot is not kept. uname is a SHA-256 hash of the name in lower case; AWS does not say how it makes it.",
		"A user is in exactly one security group. In BatchCreateUser, a user with another number of groups, an unknown group or a name that is taken is a failed item; its userId is that of the user or bot that has the name, or else empty. A bad value refuses the whole request. The other batch operations report each unknown item in failed. remaining of GetUsersCount counts up to the 30 users of the premium free trial.",
		"A client token is compared for 8 hours in CreateNetwork, UpdateNetwork, DeleteNetwork, CreateSecurityGroup and the batch operations that write. The same request then gets the first answer again, another one ValidationError. The API reference gives this time for CreateNetwork only.",
		"Lists return 10 items by default and at most 100, in descending order. Without sortFields they are in order of creation (ListNetworks: networkId). A filter matches the whole value, whatever its letter case.",
		"GetNetworkSettings gives a structure as JSON text with type object. A setting that nobody has set is left out, but dataRetention and enableTrustedDataFormat are always false.",
		"A Region holds 20 networks, a network 50 security groups, 1000 users and 100 bots. A text has at most 1024 characters and a list 100 items. More answers ValidationError.",
		"IAM checks the action of the operation on the network, and wickr:TagResource for a new network with tags. The service authorization reference gives no action for UpdateNetwork; the simulator checks wickr:UpdateNetworkDetails, which the reference lists and which is the name of no operation. IAM condition keys (aws:RequestTag, aws:TagKeys, aws:ResourceTag) are not evaluated: a policy with a condition allows nothing, and a Deny with one always applies.",
		"The service is served in the Regions where AWS has an endpoint for it.",
	},
}

// wickrInvalid is ValidationError with the member that it is about.
func wickrInvalid(field, format string, args ...any) error {
	reason := fmt.Sprintf(format, args...)
	return &fault{kind: "validation", message: field + ": " + reason, fields: map[string]any{"reasons": []any{map[string]any{"field": field, "reason": reason}}}}
}

func wickrMissing(kind, id string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", kind, id)}
}

// wickrBounded keeps the texts, lists and numbers of a request in the bounds of
// the simulator. The official shapes have no limits for most of them.
func (q *request) wickrBounded() error {
	for _, member := range slices.Sorted(maps.Keys(q.input)) {
		// The token of a page holds the texts that the page is sorted by.
		if member == "nextToken" || member == "arn" {
			continue
		}
		if err := wickrBounded(member, q.input[member]); err != nil {
			return err
		}
	}
	return nil
}

func wickrBounded(path string, value any) error {
	switch v := value.(type) {
	case string:
		if utf8.RuneCountInString(v) > wickrTextLimit && path != "settings.consentPopup.content" {
			return wickrInvalid(path, "The simulator takes at most %d characters.", wickrTextLimit)
		}
	case int64:
		if v < 0 {
			return wickrInvalid(path, "The value must not be negative.")
		}
	case []any:
		if len(v) > wickrItemLimit {
			return wickrInvalid(path, "The simulator takes at most %d items.", wickrItemLimit)
		}
		for i, item := range v {
			if err := wickrBounded(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, name := range slices.Sorted(maps.Keys(v)) {
			if err := wickrBounded(path+"."+name, v[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *request) wickrARN(network string) string {
	return q.formatARN(q.b.spec.resource("network"), network, "", nil)
}

// wickrAnswer passes a result through the official output shape.
func (q *request) wickrAnswer(out map[string]any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, out, 0)
	answer, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("invalid AWS Wickr output")
	}
	return answer, nil
}

// wickrStep is an operation on one network, inside its transaction.
type wickrStep func(q *request, tx *sql.Tx, network row) (map[string]any, error)

// wickrReads and wickrWrites make the handler of an operation. They authorize
// it on its network before they read whether the network exists.
func wickrReads(step wickrStep) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.authorize(q.wickrARN(dataText(q.input["networkId"]))); err != nil {
			return nil, err
		}
		return q.wickrRead(func(tx *sql.Tx) (map[string]any, error) {
			network, err := q.wickrNetwork(tx)
			if err != nil {
				return nil, err
			}
			return step(q, tx, network)
		})
	}
}

func (q *request) wickrRead(step func(*sql.Tx) (map[string]any, error)) (map[string]any, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return q.wickrAnswer(step(tx))
}

func wickrWrites(step wickrStep) func(*request) (map[string]any, error) {
	return func(q *request) (out map[string]any, err error) {
		if err := q.authorize(q.wickrARN(dataText(q.input["networkId"]))); err != nil {
			return nil, err
		}
		err = q.commit(func(tx *sql.Tx) error {
			network, err := q.wickrNetwork(tx)
			if err != nil {
				return err
			}
			if out, err = step(q, tx, network); err != nil {
				return err
			}
			return withinBudget(tx)
		})
		return q.wickrAnswer(out, err)
	}
}

func (q *request) wickrNetwork(tx *sql.Tx) (row, error) {
	return q.wickrFind(tx, "network", "", "networkId")
}

// wickrFind reads the record of a kind that a member of the request names.
func (q *request) wickrFind(tx *sql.Tx, kind, network, member string) (row, error) {
	id := dataText(q.input[member])
	r, err := findBy(tx, wickrModel, q.region, kind, network, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return r, wickrMissing(kind, id)
	}
	return r, err
}

// wickrInsert stores a new record of a network that has room for it.
func (q *request) wickrInsert(tx *sql.Tx, network *row, r row) error {
	res := q.b.spec.resource(r.Kind)
	r.Service, r.Region, r.ARN = wickrModel, q.region, q.formatARN(res, r.ID, "", network)
	if network != nil {
		r.Parent = network.ID
	}
	if r.Tags == nil {
		r.Tags = map[string]string{}
	}
	held, err := countKind(tx, wickrModel, q.region, r.Kind, r.Parent)
	if err != nil {
		return err
	}
	if held >= res.Limit {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator holds at most %d records of the kind %s here.", res.Limit, r.Kind)}
	}
	if r.Seq, err = nextSeq(tx); err != nil {
		return err
	}
	return insertUnchecked(tx, r)
}

// ----- client tokens -----

// wickrDone is what a request did with one of its items: the ID of the record,
// or why nothing was done.
type wickrDone struct {
	ID     string `json:"id"`
	Field  string `json:"field,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// wickrOnce makes a change once for a client token. The kept outcome has no
// names: a request with the same token is the same request, so that the answer
// is made of the request and of the outcome.
func (q *request) wickrOnce(change func(*sql.Tx) ([]wickrDone, error)) (done []wickrDone, at time.Time, err error) {
	token, digest, now := dataText(q.input["clientToken"]), fingerprint(q.input, "clientToken"), q.now()
	err = q.commit(func(tx *sql.Tx) error {
		at = now
		if token == "" {
			if done, err = change(tx); err != nil {
				return err
			}
			return withinBudget(tx)
		}
		var previous, outcome string
		var created int64
		err := tx.QueryRow("SELECT fingerprint, arn, created FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
			wickrModel, q.region, q.op.Name, token, now.Unix()-wickrTokenLifetime).Scan(&previous, &outcome, &created)
		if err == nil {
			if previous != digest {
				return wickrInvalid("clientToken", "The client token was already used with different parameters.")
			}
			at = time.Unix(created, 0)
			return json.Unmarshal([]byte(outcome), &done)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if done, err = change(tx); err != nil {
			return err
		}
		if err := q.purgeTokens(tx, wickrModel); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&held); err != nil {
			return err
		}
		if held >= maxIdempotencyRows {
			return &fault{kind: "limit", code: "RateLimitError", message: "The simulator client-token budget is exhausted."}
		}
		// The column arn holds what the first request did.
		kept, err := json.Marshal(done)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", wickrModel, q.region, q.op.Name, token, digest, string(kept), now.Unix())); err != nil {
			return err
		}
		return withinBudget(tx)
	})
	return done, at, err
}

// wickrOnceIn is wickrWrites for an operation with a client token. A repeated
// DeleteNetwork is answered although its network is gone.
func wickrOnceIn(change func(*request, *sql.Tx, row) ([]wickrDone, error), answer func(q *request, done []wickrDone, at time.Time) map[string]any) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.authorize(q.wickrARN(dataText(q.input["networkId"]))); err != nil {
			return nil, err
		}
		done, at, err := q.wickrOnce(func(tx *sql.Tx) ([]wickrDone, error) {
			network, err := q.wickrNetwork(tx)
			if err != nil {
				return nil, err
			}
			return change(q, tx, network)
		})
		if err != nil {
			return nil, err
		}
		return q.wickrAnswer(answer(q, done, at), nil)
	}
}

func wickrSays(message string) func(*request, []wickrDone, time.Time) map[string]any {
	return func(*request, []wickrDone, time.Time) map[string]any { return map[string]any{"message": message} }
}

// ----- lists -----

// wickrListed checks the page size and the sort fields of a list. Several
// fields are joined by a plus sign where the API reference says so.
func wickrListed(several bool, fields ...string) func(map[string]any) error {
	return func(input map[string]any) error {
		if size, ok := input["maxResults"].(int64); ok && (size < 1 || size > wickrPageLimit) {
			return wickrInvalid("maxResults", "The valid range is 1 to %d.", wickrPageLimit)
		}
		if status, ok := input["status"].(int64); ok && status != 1 && status != 2 {
			return wickrInvalid("status", "The status is 1 (pending) or 2 (active).")
		}
		chosen, ok := input["sortFields"].(string)
		if !ok {
			return nil
		}
		names := []string{chosen}
		if several {
			names = strings.Split(chosen, "+")
		}
		for _, name := range names {
			if !slices.Contains(fields, name) {
				return wickrInvalid("sortFields", "%q is not one of %s.", name, strings.Join(fields, ", "))
			}
		}
		return nil
	}
}

// wickrCursor is the place of a record in a sorted list.
type wickrCursor struct {
	Keys []string `json:"k"`
	Seq  int64    `json:"s"`
}

// wickrPage answers with the page of the records that the request asks for. The
// token of the next page holds the place of the last record, not its number, so
// that a record which is deleted meanwhile moves no other out of the list.
func (q *request) wickrPage(member string, records []row, field func(r row, name string) string, view func(row) map[string]any) (map[string]any, error) {
	names := []string{}
	if chosen := dataText(q.input["sortFields"]); chosen != "" {
		names = strings.Split(chosen, "+")
	}
	place := func(r row) wickrCursor {
		at := wickrCursor{Keys: make([]string, len(names)), Seq: r.Seq}
		for i, name := range names {
			at.Keys[i] = field(r, name)
		}
		return at
	}
	compare := func(a, b wickrCursor) int {
		order := cmp.Or(slices.Compare(a.Keys, b.Keys), cmp.Compare(a.Seq, b.Seq))
		if q.input["sortDirection"] == "ASC" {
			return order
		}
		return -order
	}
	digest := pageDigest(q.op.Name, q.region, fingerprint(q.input, "nextToken", "maxResults"))
	if token, sent := q.input["nextToken"].(string); sent {
		var after wickrCursor
		text, bound := strings.CutPrefix(token, digest)
		raw, err := base64.RawURLEncoding.DecodeString(text)
		if !bound || err != nil || json.Unmarshal(raw, &after) != nil || len(after.Keys) != len(names) {
			return nil, wickrInvalid("nextToken", "The token is not from a list with the same parameters.")
		}
		records = slices.DeleteFunc(records, func(r row) bool { return compare(place(r), after) <= 0 })
	}
	slices.SortFunc(records, func(a, b row) int { return compare(place(a), place(b)) })
	size := wickrPageDefault
	if n, ok := q.input["maxResults"].(int64); ok {
		size = int(n)
	}
	out, items := map[string]any{}, []any{}
	for i, r := range records {
		if i == size {
			raw, err := json.Marshal(place(records[i-1]))
			if err != nil {
				return nil, err
			}
			out["nextToken"] = digest + base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		items = append(items, view(r))
	}
	out[member] = items
	return out, nil
}

// wickrMatches reports whether a filter that the request may have selects a value.
func (q *request) wickrMatches(member, value string) bool {
	wanted, sent := q.input[member].(string)
	return !sent || strings.EqualFold(wanted, value)
}

// ----- networks -----

// wickrCheckNetwork checks a new network or the new name of one.
func wickrCheckNetwork(input map[string]any) error {
	if name := utf8.RuneCountInString(dataText(input["networkName"])); name < 1 || name > 20 {
		return wickrInvalid("networkName", "The name must be between 1 and 20 characters.")
	}
	if input["enablePremiumFreeTrial"] == true {
		return wickrInvalid("enablePremiumFreeTrial", "The simulator has no billing and no free trial.")
	}
	if _, sent := input["encryptionKeyArn"]; sent {
		return wickrInvalid("encryptionKeyArn", "The simulator does not encrypt a network with a customer managed key.")
	}
	return wickrCheckTags(input)
}

func wickrCheckTags(input map[string]any) error {
	if reservedTags(input["tags"]) != nil {
		return wickrInvalid("tags", "Tag keys starting with aws: are reserved.")
	}
	return nil
}

func (q *request) wickrCreateNetwork() (map[string]any, error) {
	network := row{Kind: "network", ID: newID("digits:8", ""), Tags: map[string]string{}}
	tags, _ := q.input["tags"].(map[string]any)
	if err := q.authorize(q.wickrARN(network.ID)); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("wickr:TagResource", q.wickrARN(network.ID)); err != nil {
			return nil, err
		}
	}
	for key, value := range tags {
		network.Tags[key] = dataText(value)
	}
	network.Name = dataText(q.input["networkName"])
	network.Document = map[string]any{"networkName": network.Name, "accessLevel": q.input["accessLevel"]}
	done, _, err := q.wickrOnce(func(tx *sql.Tx) ([]wickrDone, error) {
		if err := q.wickrInsert(tx, nil, network); err != nil {
			return nil, err
		}
		group := q.wickrGroupRow("Default", nil)
		group.Document["isDefault"] = true
		return []wickrDone{{ID: network.ID}}, q.wickrInsert(tx, &network, group)
	})
	if err != nil {
		return nil, err
	}
	return q.wickrAnswer(map[string]any{"networkId": done[0].ID, "networkName": network.Name}, nil)
}

func (q *request) wickrNetworkView(r row) map[string]any {
	view := maps.Clone(r.Document)
	view["networkId"], view["networkArn"], view["awsAccountId"] = r.ID, r.ARN, q.e.cfg.Account
	view["migrationState"] = 0 // The migration of single sign-on is not started.
	view["tags"] = q.renderTags("NetworkTags", r.Tags)
	return view
}

func wickrGetNetwork(q *request, _ *sql.Tx, network row) (map[string]any, error) {
	return q.wickrNetworkView(network), nil
}

func (q *request) wickrListNetworks() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if q.input["sortFields"] == nil {
		q.input["sortFields"] = "networkId"
	}
	return q.wickrRead(func(tx *sql.Tx) (map[string]any, error) {
		networks, err := listRegion(tx, wickrModel, q.region, "network")
		if err != nil {
			return nil, err
		}
		return q.wickrPage("networks", networks, func(r row, name string) string {
			if name == "networkName" {
				return r.Name
			}
			return r.ID
		}, q.wickrNetworkView)
	})
}

func wickrUpdateNetwork(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
	network.Name = dataText(q.input["networkName"])
	network.Document["networkName"] = network.Name
	return nil, wickrUpdate(tx, network)
}

// wickrUpdate stores a changed record and its name.
func wickrUpdate(tx *sql.Tx, r row) error {
	if err := updateUnchecked(tx, r); err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_catalog_resources SET name=? WHERE service=? AND arn=?", r.Name, r.Service, r.ARN))
}

func wickrDeleteNetwork(q *request, tx *sql.Tx, network row) ([]wickrDone, error) {
	if err := deleteChildren(tx, wickrModel, q.region, network.ID, wickrChildren); err != nil {
		return nil, err
	}
	return nil, deleteRow(tx, network)
}

// wickrBadName reports a user name that is empty or has a space or a control
// character.
func wickrBadName(name string) bool {
	return name == "" || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}
