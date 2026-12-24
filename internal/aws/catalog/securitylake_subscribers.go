package catalog

import (
	"database/sql"
	"errors"
	"strings"
)

// slSubscriber is one stored subscriber of a Region.
type slSubscriber struct {
	id, region string
	document   map[string]any
	tags       map[string]string
	seq        int64
}

const slSubscriberColumns = "id,region,document,tags,seq"

func slScanSubscriber(s scanner) (*slSubscriber, error) {
	var sub slSubscriber
	var document, tags string
	if err := s.Scan(&sub.id, &sub.region, &document, &tags, &sub.seq); err != nil {
		return nil, err
	}
	var err error
	if sub.document, err = slDecode(document); err != nil {
		return nil, err
	}
	if sub.tags, err = slTags(tags); err != nil {
		return nil, err
	}
	return &sub, nil
}

// slReadSubscriber finds a subscriber by its ID in one Region only.
func (q *request) slReadSubscriber(db querier, region, id string) (*slSubscriber, error) {
	sub, err := slScanSubscriber(db.QueryRow("SELECT "+slSubscriberColumns+" FROM aws_securitylake_subscribers WHERE id=? AND region=?", id, region))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, slNotFound("No subscriber "+id+" exists in this Region.", id)
	}
	return sub, err
}

func (q *request) slSubscriberView(sub *slSubscriber) map[string]any {
	view := map[string]any{}
	for key, value := range sub.document {
		view[key] = value
	}
	view["subscriberId"], view["subscriberArn"] = sub.id, q.slSubscriberARN(sub.region, sub.id)
	return view
}

// slSourceShape checks one LogSourceResource of a subscriber request: exactly
// one of awsLogSource and customLogSource, naming a source. The provider and
// attributes members describe the provider role and Glue resources, which the
// simulator never creates, so they are refused rather than ignored.
func slSourceShape(item any) (string, map[string]any, error) {
	resource := slObject(item)
	aws, custom := slObject(resource["awsLogSource"]), slObject(resource["customLogSource"])
	if (aws == nil) == (custom == nil) {
		return "", nil, slBad("Each source names exactly one of awsLogSource and customLogSource.")
	}
	if aws != nil {
		if slString(aws["sourceName"]) == "" {
			return "", nil, slBad("An awsLogSource needs a sourceName.")
		}
		return "awsLogSource", aws, nil
	}
	if _, ok := custom["provider"]; ok {
		return "", nil, slBad("The simulator creates no provider role or location, so customLogSource.provider cannot be given.")
	}
	if _, ok := custom["attributes"]; ok {
		return "", nil, slBad("The simulator creates no Glue crawler, database or table, so customLogSource.attributes cannot be given.")
	}
	if slString(custom["sourceName"]) == "" {
		return "", nil, slBad("A customLogSource needs a sourceName.")
	}
	return "customLogSource", custom, nil
}

// slCheckSources validates the sources member of a subscriber request without
// reading state: at most 10, each well formed, none twice.
func slCheckSources(items []any) error {
	if len(items) > slSubscriberSourceQuota {
		return slBad("A subscriber consumes at most %d sources.", slSubscriberSourceQuota)
	}
	seen := map[string]bool{}
	for _, item := range items {
		kind, source, err := slSourceShape(item)
		if err != nil {
			return err
		}
		key := kind + "\x00" + slString(source["sourceName"])
		if seen[key] {
			return slBad("The source %s is named more than once.", slString(source["sourceName"]))
		}
		seen[key] = true
	}
	return nil
}

// slResolveSources maps a subscriber's sources onto the sources stored in its
// Region for the simulator account, inside the write transaction. A version
// that is given must be the stored one.
func (q *request) slResolveSources(tx querier, region string, items []any) ([]any, error) {
	out := []any{}
	for _, item := range items {
		kind, source, _ := slSourceShape(item)
		name := slString(source["sourceName"])
		var version string
		var err error
		if kind == "awsLogSource" {
			err = tx.QueryRow("SELECT version FROM aws_securitylake_aws_sources WHERE region=? AND source=? AND account=?", region, name, q.e.cfg.Account).Scan(&version)
		} else {
			err = tx.QueryRow("SELECT version FROM aws_securitylake_custom_sources WHERE region=? AND name=?", region, name).Scan(&version)
		}
		want, given := source["sourceVersion"]
		if errors.Is(err, sql.ErrNoRows) || err == nil && given && want != version {
			return nil, slNotFound("The source "+name+" is not enabled in this Region with that version.", name)
		}
		if err != nil {
			return nil, err
		}
		resource := map[string]any{"sourceName": name}
		if version != "" {
			resource["sourceVersion"] = version
		}
		out = append(out, map[string]any{kind: resource})
	}
	return out, nil
}

func slCheckAccessTypes(items []any) error {
	seen := map[string]bool{}
	for _, item := range items {
		if seen[slString(item)] {
			return slBad("The access type %s is named more than once.", slString(item))
		}
		seen[slString(item)] = true
	}
	return nil
}

func (q *request) slWriteSubscriber(tx *sql.Tx, sub *slSubscriber, insert bool) error {
	document, err := slJSON(sub.document)
	if err != nil {
		return err
	}
	tags, err := slJSON(sub.tags)
	if err != nil {
		return err
	}
	if insert {
		_, err = tx.Exec("INSERT INTO aws_securitylake_subscribers("+slSubscriberColumns+") VALUES(?,?,?,?,?)", sub.id, sub.region, document, tags, sub.seq)
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_securitylake_subscribers SET document=?, tags=? WHERE id=? AND region=?", document, tags, sub.id, sub.region))
}

// slCreateSubscriber implements CreateSubscriber in the request's Region.
func (q *request) slCreateSubscriber() (map[string]any, error) {
	sources := slList(q.input["sources"])
	if err := slCheckSources(sources); err != nil {
		return nil, err
	}
	if err := slCheckAccessTypes(slList(q.input["accessTypes"])); err != nil {
		return nil, err
	}
	tags, err := slTagMap(q.input["tags"])
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("securitylake:TagResource", q.slSubscriberARN(q.region, id)); err != nil {
			return nil, err
		}
	}
	if err := q.slCheckS3Access(q.input["accessTypes"], q.input["subscriberIdentity"]); err != nil {
		return nil, err
	}
	if slAsksS3(q.input["accessTypes"]) {
		if err := q.slAuthorizeGrant(q.slRoleARN(id), "iam:CreateRole", "iam:PutRolePolicy"); err != nil {
			return nil, err
		}
	}
	stamp := q.slStamp()
	sub := &slSubscriber{id: id, region: q.region, tags: tags, document: map[string]any{
		"subscriberName": q.input["subscriberName"], "subscriberIdentity": stored(q.input["subscriberIdentity"]),
		"createdAt": stamp, "updatedAt": stamp,
	}}
	for _, key := range []string{"subscriberDescription", "accessTypes"} {
		if value, ok := q.input[key]; ok {
			sub.document[key] = stored(value)
		}
	}
	err = q.slTx(func(tx *sql.Tx) error {
		if err := q.slNeedLake(tx, q.region); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_securitylake_subscribers WHERE region=?", q.region).Scan(&n); err != nil {
			return err
		}
		if n >= slSubscriberLimit {
			return slBad("A Region holds at most %d subscribers in the simulator.", slSubscriberLimit)
		}
		resolved, err := q.slResolveSources(tx, q.region, sources)
		if err != nil {
			return err
		}
		sub.document["sources"] = resolved
		if err := q.slGrant(tx, sub, "", true); err != nil {
			return err
		}
		if sub.seq, err = nextSeq(tx); err != nil {
			return err
		}
		return q.slWriteSubscriber(tx, sub, true)
	})
	if err != nil {
		return nil, err
	}
	return q.slOutput(map[string]any{"subscriber": q.slSubscriberView(sub)})
}

func (q *request) slGetSubscriber() (map[string]any, error) {
	id := slString(q.input["subscriberId"])
	if err := q.authorize(q.slSubscriberARN(q.region, id)); err != nil {
		return nil, err
	}
	sub, err := q.slReadSubscriber(q.e.store.db, q.region, id)
	if err != nil {
		return nil, err
	}
	return q.slOutput(map[string]any{"subscriber": q.slSubscriberView(sub)})
}

// slUpdateSubscriber implements UpdateSubscriber: each member given replaces
// the stored one, sources as a whole list.
func (q *request) slUpdateSubscriber() (map[string]any, error) {
	id := slString(q.input["subscriberId"])
	sources, replaceSources := q.input["sources"]
	if replaceSources {
		if err := slCheckSources(slList(sources)); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(q.slSubscriberARN(q.region, id)); err != nil {
		return nil, err
	}
	sub, err := q.slReadSubscriber(q.e.store.db, q.region, id)
	if err != nil {
		return nil, err
	}
	if err := q.slCheckS3Access(sub.document["accessTypes"], q.input["subscriberIdentity"]); err != nil {
		return nil, err
	}
	// The role itself decides, not the stored roleArn: it can be deleted in IAM.
	roleMissing := false
	if slAsksS3(sub.document["accessTypes"]) {
		if roleMissing, err = q.slRoleMissing(sub); err != nil {
			return nil, err
		}
		actions := []string{"iam:PutRolePolicy"}
		if roleMissing {
			actions = append(actions, "iam:CreateRole")
		}
		if err := q.slAuthorizeGrant(q.slRoleARN(id), actions...); err != nil {
			return nil, err
		}
	}
	err = q.slTx(func(tx *sql.Tx) error {
		var err error
		if sub, err = q.slReadSubscriber(tx, q.region, id); err != nil {
			return err
		}
		for _, key := range []string{"subscriberName", "subscriberDescription", "subscriberIdentity"} {
			if value, ok := q.input[key]; ok {
				sub.document[key] = stored(value)
			}
		}
		if replaceSources {
			resolved, err := q.slResolveSources(tx, q.region, slList(sources))
			if err != nil {
				return err
			}
			sub.document["sources"] = resolved
		}
		err = q.slGrant(tx, sub, "", roleMissing)
		if errors.Is(err, errSLRoleGone) {
			return slConflict("The role of the subscriber was deleted during the request. Send it again.", id)
		}
		if err != nil {
			return err
		}
		sub.document["updatedAt"] = q.slStamp()
		return q.slWriteSubscriber(tx, sub, false)
	})
	if err != nil {
		return nil, err
	}
	return q.slOutput(map[string]any{"subscriber": q.slSubscriberView(sub)})
}

func (q *request) slDeleteSubscriber() (map[string]any, error) {
	id := slString(q.input["subscriberId"])
	if err := q.authorize(q.slSubscriberARN(q.region, id)); err != nil {
		return nil, err
	}
	sub, err := q.slReadSubscriber(q.e.store.db, q.region, id)
	if err != nil {
		return nil, err
	}
	role, queue := sub.document["roleArn"] != nil, sub.document["subscriberEndpoint"] != nil
	if role {
		if err := q.slAuthorizeGrant(q.slRoleARN(id), "iam:DeleteRolePolicy"); err != nil {
			return nil, err
		}
	}
	if queue {
		if err := q.slAuthorizeGrant(q.slQueueARN(q.region, id), "sqs:DeleteQueue"); err != nil {
			return nil, err
		}
	}
	err = q.slTx(func(tx *sql.Tx) error {
		sub, err := q.slReadSubscriber(tx, q.region, id)
		if err != nil {
			return err
		}
		if !role && sub.document["roleArn"] != nil || !queue && sub.document["subscriberEndpoint"] != nil {
			return slConflict("The subscriber was given a role or a queue during the request. Send it again.", id)
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_securitylake_subscribers WHERE id=? AND region=?", id, q.region)); err != nil {
			return err
		}
		return q.slRevoke(tx, sub)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) slListSubscribers() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+slSubscriberColumns+" FROM aws_securitylake_subscribers WHERE region=? ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []any
	var positions []int64
	for rows.Next() {
		sub, err := slScanSubscriber(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, q.slSubscriberView(sub))
		positions = append(positions, sub.seq)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, next, err := q.slPage(items, positions, "")
	if err != nil {
		return nil, err
	}
	out := map[string]any{"subscribers": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.slOutput(out)
}

// slTarget resolves a tagging ARN to the data lake or a subscriber of the
// request's Region. It authorizes the ARN as given before reading anything.
func (q *request) slTarget() (region, id string, err error) {
	arn := slString(q.input["resourceArn"])
	if err := q.authorize(arn); err != nil {
		return "", "", err
	}
	missing := slNotFound("The resource "+arn+" does not exist.", arn)
	if arn == q.slLakeARN(q.region) {
		return q.region, "", nil
	}
	id, ok := strings.CutPrefix(arn, q.slSubscriberARN(q.region, ""))
	if !ok || id == "" {
		return "", "", missing
	}
	return q.region, id, nil
}

// slLoadTags reads the tags of a tagging target inside a transaction.
func (q *request) slLoadTags(tx querier, region, id string) (map[string]string, error) {
	if id == "" {
		l, err := slReadLake(tx, region)
		if err != nil {
			return nil, err
		}
		if l == nil {
			return nil, slNotFound("Security Lake is not enabled in "+region+".", q.slLakeARN(region))
		}
		return l.tags, nil
	}
	sub, err := q.slReadSubscriber(tx, region, id)
	if err != nil {
		return nil, err
	}
	return sub.tags, nil
}

// slTagWrite implements TagResource and UntagResource.
func (q *request) slTagWrite() (map[string]any, error) {
	region, id, err := q.slTarget()
	if err != nil {
		return nil, err
	}
	added, err := slTagMap(q.input["tags"])
	if err != nil {
		return nil, err
	}
	err = q.slTx(func(tx *sql.Tx) error {
		tags, err := q.slLoadTags(tx, region, id)
		if err != nil {
			return err
		}
		for key, value := range added {
			tags[key] = value
		}
		for _, key := range slList(q.input["tagKeys"]) {
			delete(tags, slString(key))
		}
		if len(tags) > maxTagsPerResource {
			return slBad("A resource holds at most %d tags.", maxTagsPerResource)
		}
		text, err := slJSON(tags)
		if err != nil {
			return err
		}
		if id == "" {
			return exactlyOne(tx.Exec("UPDATE aws_securitylake_lakes SET tags=? WHERE region=?", text, region))
		}
		return exactlyOne(tx.Exec("UPDATE aws_securitylake_subscribers SET tags=? WHERE id=? AND region=?", text, id, region))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) slListTags() (map[string]any, error) {
	region, id, err := q.slTarget()
	if err != nil {
		return nil, err
	}
	tags, err := q.slLoadTags(q.e.store.db, region, id)
	if err != nil {
		return nil, err
	}
	return q.slOutput(map[string]any{"tags": slTagList(tags)})
}
