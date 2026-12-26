package catalog

import (
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

// Recycle Bin (rbin): the retention rules that decide whether a deleted EBS
// volume or snapshot is kept for a while. The resources in the bin stay in the
// EBS store (ebs_protection.go), where Amazon EC2 lists and restores them.

const rbinModel = "rbin"

// rbinKinds are the EBS kind of each resource type and its longest retention.
var rbinKinds = map[string]struct {
	kind string
	days int
}{"EBS_VOLUME": {"volume", 7}, "EBS_SNAPSHOT": {"snapshot", 365}}

var recycleBin = &Service{
	Model: rbinModel, Title: "Recycle Bin", IAMPrefix: "rbin", Issues: []int{275},
	Resources: []*Resource{
		{Kind: "rule", Shape: "GetRuleResponse", Summary: "RuleSummary", ID: "alnum:11", ARN: "arn:{partition}:rbin:{region}:{account}:rule/{id}", ARNMember: "RuleArn", IDMember: "Identifier",
			Limit: 250, Generate: map[string]any{"Status": "available"}, At: rbinUnlocked,
			InitDocument: func(document map[string]any) {
				if document["LockConfiguration"] != nil {
					document["LockState"] = "locked"
				}
			}},
	},
	Ops: []Op{
		{Name: "CreateRule", Kind: Create, Resource: "rule", Check: rbinCheck},
		{Name: "GetRule", Kind: Read, Resource: "rule", Lookup: "Identifier"},
		{Name: "ListRules", Kind: List, Resource: "rule", ListRequiresWildcard: true, Filters: map[string]string{"ResourceType": "ResourceType", "LockState": "LockState"},
			Accept: []string{"ResourceTags", "ExcludeResourceTags"}, Keep: rbinListed},
		{Name: "UpdateRule", Kind: Update, Resource: "rule", Edit: true, Lookup: "Identifier", Fields: []string{"RetentionPeriod", "Description", "ResourceTags", "ExcludeResourceTags"},
			Hide: []string{"ResourceType"}, Check: rbinSameType, Merged: rbinChange},
		{Name: "DeleteRule", Kind: Delete, Resource: "rule", Lookup: "Identifier", CheckDelete: func(_ querier, r row) error { return rbinOpen(r.Document) }},
		{Name: "LockRule", Kind: Update, Resource: "rule", Lookup: "Identifier", Fields: []string{"LockConfiguration"}, CheckUpdate: rbinLock, Set: map[string]any{"LockState": "locked"}},
		{Name: "UnlockRule", Kind: Update, Resource: "rule", Lookup: "Identifier", Record: rbinUnlock},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: rbinTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"A rule applies from the moment it is created: Status is always available, and the activation delay of the first rule is not simulated. When a request or a local service (Data Lifecycle Manager, Elastic Disaster Recovery, Application Migration Service) deletes an EBS volume or snapshot, the matching rule with the longest retention moves it to the Recycle Bin; without one it is deleted at once. A change or deletion of a rule applies to later deletions only.",
		"A rule with ResourceTags keeps resources that have at least one of these tags, key and value; a tag without ResourceTagValue means the empty value, a simulator choice. A rule without them keeps every resource of the Region that has none of the up to five ExcludeResourceTags. RetentionPeriod is 1 to 365 days for EBS_SNAPSHOT and 1 to 7 for EBS_VOLUME. EC2_IMAGE is refused, because the simulator has no AMI that is backed by EBS snapshots.",
		"Amazon EC2 lists and restores what is in the bin: ListSnapshotsInRecycleBin, RestoreSnapshotFromRecycleBin, ListVolumesInRecycleBin and RestoreVolumeFromRecycleBin. A resource in the bin is missing for every other operation except CreateTags and DeleteTags, cannot be deleted by hand, counts towards the simulator's limits of volumes, snapshots and block content, and gets no aws:recycle-bin:resource-in-bin tag. At the end of its retention it is gone for every request; its data leaves the database when a volume or snapshot is next created or deleted, or a block is written.",
		"LockRule needs a Region-level rule without exclusion tags and an UnlockDelay of 7 to 30 days. A locked rule cannot be changed or deleted, which answers ConflictException; after UnlockRule it is pending_unlock until the delay has passed on the simulator clock. LockRule in that time needs the same delay and locks the rule again. An unlocked rule has no LockConfiguration, a simulator choice.",
		"ListRules with ResourceTags or ExcludeResourceTags returns the rules that have all of these tags, a simulator choice. A Region holds 250 rules, the documented quota, and a rule 50 tags of its own; that a tag pair may be in at most five rules is not enforced. IAM checks the rule ARN, or * for ListRules; condition keys (rbin:Request/ResourceType, rbin:Attribute/ResourceType) are not evaluated. No EventBridge event is sent.",
	},
}

// rbinRule is what a request or a stored rule says.
type rbinRule struct {
	ResourceType      string
	RetentionPeriod   struct{ RetentionPeriodValue int }
	LockConfiguration *struct {
		UnlockDelay struct{ UnlockDelayValue int }
	}
	LockState                         string
	LockEndTime                       time.Time
	ResourceTags, ExcludeResourceTags []rbinTag
}

type rbinTag struct{ ResourceTagKey, ResourceTagValue string }

func rbinRead(document map[string]any) (rule rbinRule, err error) {
	raw, err := json.Marshal(document)
	if err != nil {
		return rule, err
	}
	return rule, json.Unmarshal(raw, &rule)
}

// rbinRules are the rules of a Region. Who deletes many resources reads them once:
// there are up to 250 of 64 KiB.
type rbinRules []rbinRule

func rbinRulesOf(db querier, region string) (rbinRules, error) {
	stored, err := list(db, rbinModel, region, "rule", "")
	if err != nil {
		return nil, err
	}
	rules := make(rbinRules, len(stored))
	for i, r := range stored {
		if rules[i], err = rbinRead(r.Document); err != nil {
			return nil, err
		}
	}
	return rules, nil
}

// days is how long Recycle Bin keeps a resource of an EBS kind that is deleted
// now, or 0 when no rule matches it.
func (rules rbinRules) days(kind string, tags map[string]string) (days int) {
	has := func(tag rbinTag) bool {
		value, set := tags[tag.ResourceTagKey]
		return set && value == tag.ResourceTagValue
	}
	for _, rule := range rules {
		matches := slices.ContainsFunc(rule.ResourceTags, has)
		if len(rule.ResourceTags) == 0 {
			matches = !slices.ContainsFunc(rule.ExcludeResourceTags, has)
		}
		if matches && rbinKinds[rule.ResourceType].kind == kind {
			days = max(days, rule.RetentionPeriod.RetentionPeriodValue)
		}
	}
	return days
}

func rbinState(message string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message}
}

// rbinCheck validates a whole rule: the request that creates it, or what an
// update or a lock would make of it.
func rbinCheck(document map[string]any) error {
	rule, err := rbinRead(document)
	if err != nil {
		return err
	}
	allowed, known := rbinKinds[rule.ResourceType]
	if !known {
		return invalid("ResourceType EC2_IMAGE is not supported: the simulator has no AMI that is backed by EBS snapshots.")
	}
	if days := rule.RetentionPeriod.RetentionPeriodValue; days < 1 || days > allowed.days {
		return invalid("RetentionPeriodValue is 1 to %d days for %s.", allowed.days, rule.ResourceType)
	}
	if len(rule.ResourceTags) > 0 && len(rule.ExcludeResourceTags) > 0 {
		return invalid("A rule has either ResourceTags or ExcludeResourceTags.")
	}
	if rule.LockConfiguration != nil && len(rule.ResourceTags)+len(rule.ExcludeResourceTags) > 0 {
		return invalid("Only a Region-level rule without exclusion tags can be locked.")
	}
	return rbinTags(document)
}

func rbinTags(in map[string]any) error {
	tags, _ := in["Tags"].([]any)
	for _, tag := range tags {
		if entry, _ := tag.(map[string]any); reservedKey(dataText(entry["Key"])) {
			return invalid("Tag keys starting with aws: are reserved.")
		}
	}
	return nil
}

// rbinOpen refuses a change of a rule that is locked or waits for its unlock.
func rbinOpen(document map[string]any) error {
	if state := document["LockState"]; state == "locked" || state == "pending_unlock" {
		return rbinState("The retention rule is " + dataText(state) + "; unlock it and wait for the unlock delay first.")
	}
	return nil
}

func rbinSameType(in map[string]any) error {
	if in["ResourceType"] != nil {
		return invalid("The resource type of a rule cannot change.")
	}
	return nil
}

func rbinChange(document, _ map[string]any) error {
	if err := rbinOpen(document); err != nil {
		return err
	}
	return rbinCheck(document)
}

func rbinLock(_ querier, previous, next row) error {
	before, err := rbinRead(previous.Document)
	if err != nil {
		return err
	}
	after, err := rbinRead(next.Document)
	if err != nil {
		return err
	}
	if before.LockState == "locked" {
		return rbinState("The retention rule is locked already.")
	}
	if before.LockState == "pending_unlock" && after.LockConfiguration.UnlockDelay != before.LockConfiguration.UnlockDelay {
		return rbinState("The unlock delay cannot change before it has passed.")
	}
	delete(next.Document, "LockEndTime")
	return rbinCheck(next.Document)
}

func rbinUnlock(q *request, _ *sql.Tx, r *row) error {
	rule, err := rbinRead(r.Document)
	if err != nil {
		return err
	}
	if rule.LockState != "locked" {
		return rbinState("The retention rule is not locked.")
	}
	r.Document["LockState"] = "pending_unlock"
	r.Document["LockEndTime"] = q.now().AddDate(0, 0, rule.LockConfiguration.UnlockDelay.UnlockDelayValue).Format(time.RFC3339Nano)
	return nil
}

// rbinUnlocked ends the unlock delay of a rule on the clock. The rule then has
// no lock configuration: the next lock brings its own.
func rbinUnlocked(document map[string]any, now time.Time) {
	end, err := time.Parse(time.RFC3339Nano, dataText(document["LockEndTime"]))
	if err == nil && !now.Before(end) {
		document["LockState"] = "unlocked"
		delete(document, "LockEndTime")
		delete(document, "LockConfiguration")
	}
}

func rbinListed(input, document map[string]any) bool {
	wanted, err := rbinRead(input)
	rule, broken := rbinRead(document)
	subset := func(wanted, tags []rbinTag) bool {
		return !slices.ContainsFunc(wanted, func(tag rbinTag) bool { return !slices.Contains(tags, tag) })
	}
	return err == nil && broken == nil && subset(wanted.ResourceTags, rule.ResourceTags) && subset(wanted.ExcludeResourceTags, rule.ExcludeResourceTags)
}

// rbinErrorMembers fills the Reason of the modeled exceptions.
func rbinErrorMembers(code string, f *fault) map[string]any {
	reason := map[string]string{"ValidationException": "INVALID_PARAMETER_VALUE", "ConflictException": "INVALID_RULE_STATE", "ResourceNotFoundException": "RULE_NOT_FOUND", "ServiceQuotaExceededException": "SERVICE_QUOTA_EXCEEDED"}[code]
	if f.kind == "token" {
		reason = "INVALID_PAGE_TOKEN"
	}
	if reason == "" {
		return nil
	}
	return map[string]any{"Reason": reason}
}
