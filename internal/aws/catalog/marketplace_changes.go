package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// URL patterns of UpdateInformation. LogoUrl and AdditionalResources.Url are
// the patterns of the AWS-published SaaSProduct@1.0 change type shapes
// (aws-marketplace-catalog-api-shapes-for-python 79649f9), applied as Python's
// re.match does: LogoUrl is anchored only at the start. VideoUrls has no shape
// pattern; the API reference publishes one without its closing repetition,
// which is restored here.
var (
	mpcLogoURL     = regexp.MustCompile(`^https://(www\.)?[-a-zA-Z0-9@._]{1,256}\.[a-zA-Z0-9()]{2,63}\b([-a-zA-Z0-9@_+./]*)`)
	mpcVideoURL    = regexp.MustCompile(`^https://(www\.)?[-a-zA-Z0-9@._]{1,256}\.[a-zA-Z0-9()]{2,63}\b([-a-zA-Z0-9@_+./]*)`)
	mpcResourceURL = regexp.MustCompile(`^https?://(www\.)?[-a-zA-Z0-9@:%._+~#=]{1,256}\.[a-zA-Z0-9()]{2,63}\b([-a-zA-Z0-9()@:%_+.~#?&/=, ]*)$`)
	// A reference to another change of the same change set, $ChangeName.Path.
	mpcReference = regexp.MustCompile(`^\$[a-zA-Z]+\.`)
)

// mpcNonBlank applies the published shape pattern ^\S+[\S\s]* to
// ProductTitle, ShortDescription, LongDescription, Sku, SupportDescription and
// AdditionalResources.Text: the value is non-empty and does not start with
// whitespace.
func mpcNonBlank(field, text string) error {
	first, _ := utf8.DecodeRuneInString(text)
	if text == "" || unicode.IsSpace(first) {
		return invalid("%s must not be empty or start with whitespace.", field)
	}
	return nil
}

// mpcInformationText lists the UpdateInformation strings and their documented
// maximum lengths. Sku follows the API reference's validation table (100);
// the published DetailsDocument shape allows 5000.
var mpcInformationText = map[string]int{
	"ProductTitle": 72, "ShortDescription": 1000, "LongDescription": 5000, "Sku": 100,
	"LogoUrl": 2048, "SupportDescription": 2000,
}

// mpcRequired lists, in order, the fields an initial UpdateInformation must
// leave set and the documented asynchronous message for each.
var mpcRequired = []struct{ field, message string }{
	{"LogoUrl", "Provide LogoUrl."},
	{"ProductTitle", "Provide ProductTitle."},
	{"ShortDescription", "Provide ShortDescription."},
	{"LongDescription", "Provide LongDescription."},
	{"SupportDescription", "Provide SupportDescription."},
	{"SearchKeywords", "Provide at least one search keyword."},
	{"Highlights", "Provide at least one highlight."},
	{"Categories", "Provide between 1 and 3 product categories."},
}

// mpcText applies the documented general string rule: no control
// characters U+0000-U+0008 or U+000B-U+001F.
func mpcText(field string, value any, max int) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", invalid("%s must be a string.", field)
	}
	if !utf8.ValidString(text) {
		return "", invalid("%s must be valid UTF-8.", field)
	}
	if utf8.RuneCountInString(text) > max {
		return "", invalid("%s must be at most %d characters.", field, max)
	}
	for _, r := range text {
		if r <= 0x08 || r >= 0x0b && r <= 0x1f {
			return "", invalid("%s must not contain control characters.", field)
		}
	}
	return text, nil
}

func mpcTextList(field string, value any, min, max, itemMax int) ([]any, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, invalid("%s must be a list of strings.", field)
	}
	if len(list) < min || len(list) > max {
		return nil, invalid("%s must hold %d to %d items.", field, min, max)
	}
	for i, item := range list {
		if _, err := mpcText(fmt.Sprintf("%s[%d]", field, i), item, itemMax); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// mpcChangeDocument returns the change's details as a JSON object from either
// Details or DetailsDocument, never both.
func mpcChangeDocument(change map[string]any) (map[string]any, string, error) {
	details, hasDetails := change["Details"].(string)
	document, hasDocument := change["DetailsDocument"]
	switch {
	case hasDetails && hasDocument:
		return nil, "", invalid("Use either Details or DetailsDocument, not both.")
	case hasDocument:
		object, ok := document.(map[string]any)
		if !ok {
			return nil, "", invalid("DetailsDocument must be a JSON object.")
		}
		data, err := json.Marshal(object)
		if err != nil {
			return nil, "", err
		}
		return object, string(data), nil
	case hasDetails:
		decoder := json.NewDecoder(strings.NewReader(details))
		decoder.UseNumber()
		var object map[string]any
		if err := decoder.Decode(&object); err != nil || object == nil {
			return nil, "", invalid("Details must be a JSON object.")
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return nil, "", invalid("Details must hold exactly one JSON object.")
		}
		normalized, err := mpcNormalize(object)
		if err != nil {
			return nil, "", err
		}
		return normalized.(map[string]any), details, nil
	}
	return nil, "", invalid("Each change needs DetailsDocument or Details.")
}

// mpcNormalize converts json.Number values the way the document decoder does.
func mpcNormalize(value any) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			converted, err := mpcNormalize(item)
			if err != nil {
				return nil, err
			}
			v[key] = converted
		}
	case []any:
		for i, item := range v {
			converted, err := mpcNormalize(item)
			if err != nil {
				return nil, err
			}
			v[i] = converted
		}
	case json.Number:
		n, err := v.Float64()
		if err != nil || math.IsInf(n, 0) {
			return nil, invalid("Details holds a number out of range.")
		}
		return n, nil
	}
	return value, nil
}

// mpcValidateInformation applies the synchronous UpdateInformation rules.
func mpcValidateInformation(document map[string]any) error {
	for key, value := range document {
		switch key {
		case "ProductTitle", "ShortDescription", "LongDescription", "SupportDescription", "LogoUrl":
			text, err := mpcText(key, value, mpcInformationText[key])
			if err != nil {
				return err
			}
			if key == "LogoUrl" {
				if !mpcLogoURL.MatchString(text) {
					return invalid("LogoUrl does not match the published URL pattern.")
				}
			} else if err := mpcNonBlank(key, text); err != nil {
				return err
			}
		case "Sku":
			if value != nil {
				text, err := mpcText(key, value, mpcInformationText[key])
				if err != nil {
					return err
				}
				if err := mpcNonBlank(key, text); err != nil {
					return err
				}
			}
		case "VideoUrls":
			list, err := mpcTextList(key, value, 0, 1, 2048)
			if err != nil {
				return err
			}
			for _, item := range list {
				if !mpcVideoURL.MatchString(item.(string)) {
					return invalid("VideoUrls holds a URL that does not match the documented URL pattern.")
				}
			}
		case "Highlights":
			if _, err := mpcTextList(key, value, 1, 3, 500); err != nil {
				return err
			}
		case "Categories":
			if _, err := mpcTextList(key, value, 1, 3, 255); err != nil {
				return err
			}
		case "SearchKeywords":
			if _, err := mpcTextList(key, value, 1, 15, 50); err != nil {
				return err
			}
		case "AdditionalResources":
			list, ok := value.([]any)
			if !ok || len(list) > 3 {
				return invalid("AdditionalResources must be a list of at most 3 resources.")
			}
			for i, item := range list {
				resource, ok := item.(map[string]any)
				if !ok || len(resource) != 2 || resource["Text"] == nil || resource["Url"] == nil {
					return invalid("AdditionalResources[%d] must hold exactly Text and Url.", i)
				}
				field := fmt.Sprintf("AdditionalResources[%d].Text", i)
				text, err := mpcText(field, resource["Text"], 500)
				if err != nil {
					return err
				}
				if err := mpcNonBlank(field, text); err != nil {
					return err
				}
				link, err := mpcText(fmt.Sprintf("AdditionalResources[%d].Url", i), resource["Url"], 2048)
				if err != nil {
					return err
				}
				if !mpcResourceURL.MatchString(link) {
					return invalid("AdditionalResources[%d].Url does not match the published URL pattern.", i)
				}
			}
		case "AssociatedProducts":
			if value != nil {
				return invalid("AssociatedProducts applies only to ProfessionalServicesProduct@1.0; SaaS products accept only null.")
			}
		case "PromotionalMedia":
			if value != nil {
				return invalid("PromotionalMedia is not supported by the simulator because it copies media from Amazon S3; only null is accepted.")
			}
		case "TrustCenter":
			return invalid("TrustCenter is not supported by the simulator for SaaSProduct@1.0.")
		default:
			return invalid("UpdateInformation does not accept %s.", key)
		}
	}
	return nil
}

type mpcTarget struct {
	change   mpcChange
	revision int64 // 0 when the identifier names no revision
}

// mpcParseChanges validates every requested change before authorization.
func (q *request) mpcParseChanges() ([]mpcTarget, error) {
	list, _ := q.input["ChangeSet"].([]any)
	seen := map[string]bool{}
	targets := make([]mpcTarget, 0, len(list))
	for i, item := range list {
		raw := item.(map[string]any)
		at := fmt.Sprintf("ChangeSet[%d]", i)
		changeType, _ := raw["ChangeType"].(string)
		entity, _ := raw["Entity"].(map[string]any)
		entityType, _ := entity["Type"].(string)
		identifier, hasIdentifier := entity["Identifier"].(string)
		if entityType != mpcTypeVer {
			return nil, invalid("%s.Entity.Type %s is not supported by the simulator; only %s is.", at, entityType, mpcTypeVer)
		}
		document, details, err := mpcChangeDocument(raw)
		if err != nil {
			return nil, err
		}
		tags, err := mpcInputTags(raw["EntityTags"], at+".EntityTags")
		if err != nil {
			return nil, err
		}
		name, _ := raw["ChangeName"].(string)
		target := mpcTarget{change: mpcChange{ChangeType: changeType, Details: details, Document: document, ChangeName: name, EntityTags: tags}}
		switch changeType {
		case "CreateProduct":
			if hasIdentifier {
				return nil, invalid("%s: CreateProduct takes no Entity.Identifier.", at)
			}
			for key, value := range document {
				if key != "ProductTitle" {
					return nil, invalid("%s: CreateProduct accepts only ProductTitle.", at)
				}
				text, err := mpcText(key, value, 72)
				if err != nil {
					return nil, err
				}
				if err := mpcNonBlank(key, text); err != nil {
					return nil, err
				}
			}
			id, err := mpcRandom(13)
			if err != nil {
				return nil, err
			}
			target.change.EntityID = "prod-" + id
		case "UpdateInformation":
			if !hasIdentifier {
				return nil, invalid("%s: UpdateInformation needs Entity.Identifier.", at)
			}
			id, revision, found := strings.Cut(identifier, "@")
			if found {
				n, err := strconv.ParseInt(revision, 10, 64)
				if err != nil || n < 1 || strconv.FormatInt(n, 10) != revision {
					return nil, invalid("%s.Entity.Identifier must be an entity ID or ID@revision.", at)
				}
				target.revision = n
			}
			if !mpcProductID(id) {
				return nil, mpcNotFound("The entity " + id + " does not exist.")
			}
			if err := mpcValidateInformation(document); err != nil {
				return nil, err
			}
			target.change.EntityID, target.change.Identifier = id, identifier
		default:
			return nil, invalid("%s: change type %s is not supported by the simulator for %s.", at, changeType, mpcTypeVer)
		}
		if mpcHasReference(document) {
			return nil, invalid("%s: references to other changes are not supported by the simulator.", at)
		}
		key := changeType + "\x00" + target.change.EntityID
		if seen[key] {
			return nil, invalid("A change set cannot run %s against the same entity twice.", changeType)
		}
		seen[key] = true
		targets = append(targets, target)
	}
	return targets, nil
}

// mpcHasReference reports a string of the form $ChangeName.Path anywhere in a
// change document; other strings may start with $ (for example "$5 a month").
func mpcHasReference(value any) bool {
	switch v := value.(type) {
	case string:
		return mpcReference.MatchString(v)
	case map[string]any:
		for _, item := range v {
			if mpcHasReference(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if mpcHasReference(item) {
				return true
			}
		}
	}
	return false
}

// mpcFingerprint identifies a request for ClientRequestToken replays.
func mpcFingerprint(input map[string]any) string {
	copy := map[string]any{}
	for key, value := range input {
		if key != "ClientRequestToken" {
			copy[key] = value
		}
	}
	data, _ := json.Marshal(copy)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (q *request) mpcStartChangeSet() (map[string]any, error) {
	if intent, _ := q.input["Intent"].(string); intent == "VALIDATE" {
		return nil, invalid("Intent VALIDATE is documented only for adding versions to single-AMI products and is not supported by the simulator.")
	}
	targets, err := q.mpcParseChanges()
	if err != nil {
		return nil, err
	}
	setTags, err := mpcInputTags(q.input["ChangeSetTags"], "ChangeSetTags")
	if err != nil {
		return nil, err
	}
	id, err := mpcRandom(25)
	if err != nil {
		return nil, err
	}
	setARN := q.mpcChangeSetARN(id)
	// Authorize every action before anything is read or written.
	for _, target := range targets {
		arn := q.mpcEntityARN(target.change.EntityID)
		if err := q.mpcAuthorize("StartChangeSet", arn); err != nil {
			return nil, err
		}
		if target.change.ChangeType != "CreateProduct" {
			if err := q.mpcAuthorize("DescribeEntity", arn); err != nil {
				return nil, err
			}
		}
		if len(target.change.EntityTags) > 0 {
			if err := q.mpcAuthorize("TagResource", arn); err != nil {
				return nil, err
			}
		}
	}
	if len(setTags) > 0 {
		if err := q.mpcAuthorize("TagResource", setARN); err != nil {
			return nil, err
		}
	}
	// The authorization reference also lists these actions for StartChangeSet
	// without saying when they apply; the agreement actions have no resource.
	if err := q.mpcAuthorize("DescribeChangeSet", setARN); err != nil {
		return nil, err
	}
	for _, action := range []string{"DescribeAgreement", "GetAgreementTerms"} {
		if err := q.mpcAuthorize(action, "*"); err != nil {
			return nil, err
		}
	}
	name, _ := q.input["ChangeSetName"].(string)
	if name == "" {
		name = "Submitted by " + q.e.cfg.Account
	}
	token, hasToken := q.input["ClientRequestToken"].(string)
	fingerprint := mpcFingerprint(q.input)
	changes := make([]mpcChange, len(targets))
	for i, target := range targets {
		changes[i] = target.change
	}
	stored, err := json.Marshal(changes)
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.mpcSettle(tx); err != nil {
			return err
		}
		if hasToken {
			var existing, previous string
			err := tx.QueryRowContext(q.ctx, "SELECT id,fingerprint FROM aws_mpc_change_sets WHERE region=? AND token=?", q.region, token).Scan(&existing, &previous)
			if err == nil {
				if previous != fingerprint {
					return invalid("ClientRequestToken was already used with a different request.")
				}
				id, setARN = existing, q.mpcChangeSetARN(existing)
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var open, retained, entities int
		if err := tx.QueryRowContext(q.ctx, `SELECT
 (SELECT count(*) FROM aws_mpc_change_sets WHERE region=? AND status='PREPARING'),
 (SELECT count(*) FROM aws_mpc_change_sets WHERE region=?),
 (SELECT count(*) FROM aws_mpc_entities WHERE region=?)`, q.region, q.region, q.region).Scan(&open, &retained, &entities); err != nil {
			return err
		}
		if open >= mpcMaxOpen {
			return mpcQuota(fmt.Sprintf("The account already has %d open change sets, the documented maximum.", mpcMaxOpen))
		}
		if retained >= mpcMaxChangeSets {
			return mpcQuota(fmt.Sprintf("The simulator retains at most %d change sets per account.", mpcMaxChangeSets))
		}
		creates := 0
		for _, target := range targets {
			if target.change.ChangeType == "CreateProduct" {
				creates++
				continue
			}
			entity, err := q.mpcLoadEntity(tx, target.change.EntityID)
			if err != nil {
				return err
			}
			if target.revision != 0 && target.revision != entity.revision {
				return invalid("The revision %d of %s is not the latest revision; the latest is %s@%d.", target.revision, entity.id, entity.id, entity.revision)
			}
			var locked string
			err = tx.QueryRowContext(q.ctx, `SELECT c.id FROM aws_mpc_change_entities e JOIN aws_mpc_change_sets c ON c.id=e.change_set
 WHERE e.entity=? AND c.region=? AND c.status='PREPARING' LIMIT 1`, entity.id, q.region).Scan(&locked)
			if err == nil {
				return mpcInUse("The entity " + entity.id + " is locked by the open change set " + locked + ".")
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var pending int
		if creates > 0 {
			if err := tx.QueryRowContext(q.ctx, `SELECT count(*) FROM aws_mpc_change_entities e JOIN aws_mpc_change_sets c ON c.id=e.change_set
 WHERE c.region=? AND c.status='PREPARING' AND NOT EXISTS(SELECT 1 FROM aws_mpc_entities WHERE id=e.entity)`, q.region).Scan(&pending); err != nil {
				return err
			}
		}
		if entities+pending+creates > mpcMaxEntities {
			return mpcQuota(fmt.Sprintf("The simulator stores at most %d SaaS products per account.", mpcMaxEntities))
		}
		var storedToken any
		if hasToken {
			storedToken = token
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_mpc_change_sets(id,region,name,token,fingerprint,status,changes,start_ms,due_ms)
 VALUES(?,?,?,?,?,'PREPARING',?,?,?)`, id, q.region, name, storedToken, fingerprint, string(stored), now, now+mpcPrepareWindow.Milliseconds()); err != nil {
			return err
		}
		for _, target := range targets {
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_mpc_change_entities(change_set,entity) VALUES(?,?)", id, target.change.EntityID); err != nil {
				return err
			}
		}
		return q.mpcPutTags(tx, setARN, setTags)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ChangeSetId": id, "ChangeSetArn": setARN}, nil
}

// mpcApplyInformation merges an UpdateInformation document into the entity
// details and returns the documented asynchronous errors.
func mpcApplyInformation(details, document map[string]any) []mpcError {
	if len(document) == 0 {
		return []mpcError{{"MISSING_DATA", "No data provided to perform an update. Provide data for at least 1 field of the product."}}
	}
	description := details["Description"].(map[string]any)
	promotional, _ := details["PromotionalResources"].(map[string]any)
	if promotional == nil {
		promotional = map[string]any{}
		details["PromotionalResources"] = promotional
	}
	support, _ := details["SupportInformation"].(map[string]any)
	if support == nil {
		support = map[string]any{}
		details["SupportInformation"] = support
	}
	var errs []mpcError
	for key, value := range document {
		switch key {
		case "ProductTitle", "ShortDescription", "LongDescription", "Highlights", "Categories", "SearchKeywords":
			description[key] = value
		case "Sku":
			if value == nil {
				delete(description, key)
			} else {
				description[key] = value
			}
		case "LogoUrl":
			promotional[key] = value
		case "VideoUrls":
			videos := []any{}
			for _, item := range value.([]any) {
				videos = append(videos, map[string]any{"Url": item})
			}
			promotional["Videos"] = videos
		case "AdditionalResources":
			resources := []any{}
			for _, item := range value.([]any) {
				resource := item.(map[string]any)
				resources = append(resources, map[string]any{"Text": resource["Text"], "Url": resource["Url"]})
			}
			promotional[key] = resources
		case "SupportDescription":
			support["Description"] = value
		}
	}
	present := func(field string) bool {
		switch field {
		case "LogoUrl":
			text, _ := promotional[field].(string)
			return text != ""
		case "SupportDescription":
			text, _ := support["Description"].(string)
			return text != ""
		case "SearchKeywords", "Highlights", "Categories":
			list, _ := description[field].([]any)
			return len(list) > 0
		}
		text, _ := description[field].(string)
		return text != ""
	}
	for _, rule := range mpcRequired {
		if !present(rule.field) {
			errs = append(errs, mpcError{"INVALID_INPUT", rule.message})
		}
	}
	total := 0
	keywords, _ := description["SearchKeywords"].([]any)
	for _, keyword := range keywords {
		text, _ := keyword.(string)
		total += utf8.RuneCountInString(text)
	}
	if total > 250 {
		errs = append(errs, mpcError{"INVALID_INPUT", "Search keywords must be no more than 250 combined characters."})
	}
	return errs
}

// mpcApply settles one due change set inside the caller's transaction. The
// change set succeeds only if every change succeeds; otherwise nothing but
// its FAILED status and errors is written.
func (q *request) mpcApply(tx *sql.Tx, id string) error {
	c, err := q.mpcLoadChangeSet(tx, id)
	if err != nil {
		return err
	}
	type write struct {
		entity mpcEntity
		create bool
		tags   []mpcTag
	}
	var writes []write
	failed := false
	for i := range c.changes {
		change := &c.changes[i]
		switch change.ChangeType {
		case "CreateProduct":
			code, err := mpcRandom(25)
			if err != nil {
				return err
			}
			description := map[string]any{"ProductCode": code, "Visibility": "Draft"}
			if title, ok := change.Document["ProductTitle"]; ok {
				description["ProductTitle"] = title
			}
			details := map[string]any{"Description": description, "Dimensions": []any{}, "Versions": []any{}}
			writes = append(writes, write{entity: mpcEntity{id: change.EntityID, revision: 1, details: details}, create: true, tags: change.EntityTags})
		case "UpdateInformation":
			entity, err := q.mpcLoadEntity(tx, change.EntityID)
			if err != nil {
				return err
			}
			change.Errors = mpcApplyInformation(entity.details, change.Document)
			if len(change.Errors) > 0 {
				failed = true
				continue
			}
			entity.revision++
			writes = append(writes, write{entity: entity, tags: change.EntityTags})
		}
	}
	status := "SUCCEEDED"
	if failed {
		status = "FAILED"
		writes = nil
	}
	for _, w := range writes {
		details, err := json.Marshal(w.entity.details)
		if err != nil {
			return err
		}
		if w.create {
			_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_mpc_entities(id,region,type,revision,details,created_ms,modified_ms) VALUES(?,?,?,?,?,?,?)",
				w.entity.id, q.region, mpcType, w.entity.revision, string(details), c.due, c.due)
		} else {
			err = exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_mpc_entities SET revision=?,details=?,modified_ms=? WHERE id=? AND revision=?",
				w.entity.revision, string(details), c.due, w.entity.id, w.entity.revision-1))
		}
		if err != nil {
			return err
		}
		if err := q.mpcPutTags(tx, q.mpcEntityARN(w.entity.id), w.tags); err != nil {
			return err
		}
	}
	stored, err := json.Marshal(c.changes)
	if err != nil {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_mpc_change_sets SET status=?,end_ms=?,changes=? WHERE id=? AND status='PREPARING'", status, c.due, string(stored), id))
}

func (q *request) mpcCancelChangeSet() (map[string]any, error) {
	id, _ := q.input["ChangeSetId"].(string)
	arn := q.mpcChangeSetARN(id)
	if err := q.mpcAuthorize("CancelChangeSet", arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.mpcSettle(tx); err != nil {
			return err
		}
		c, err := q.mpcLoadChangeSet(tx, id)
		if err != nil {
			return err
		}
		if c.status != "PREPARING" {
			return mpcInUse("The change set " + id + " is " + c.status + "; only a PREPARING change set can be cancelled.")
		}
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_mpc_change_sets SET status='CANCELLED',end_ms=? WHERE id=? AND status='PREPARING'", q.now().UnixMilli(), id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ChangeSetId": id, "ChangeSetArn": arn}, nil
}

func (q *request) mpcChangeSetOutput(c mpcChangeSet) map[string]any {
	summaries := []any{}
	for _, change := range c.changes {
		entity := map[string]any{"Type": mpcTypeVer}
		switch {
		case change.Identifier != "":
			entity["Identifier"] = change.Identifier
		case c.status == "SUCCEEDED":
			entity["Identifier"] = change.EntityID + "@1"
		}
		errs := []any{}
		for _, e := range change.Errors {
			errs = append(errs, map[string]any{"ErrorCode": e.Code, "ErrorMessage": e.Message})
		}
		summary := map[string]any{"ChangeType": change.ChangeType, "Entity": entity, "Details": change.Details,
			"DetailsDocument": change.Document, "ErrorDetailList": errs}
		if change.ChangeName != "" {
			summary["ChangeName"] = change.ChangeName
		}
		summaries = append(summaries, summary)
	}
	out := map[string]any{"ChangeSetId": c.id, "ChangeSetArn": q.mpcChangeSetARN(c.id), "ChangeSetName": c.name,
		"Intent": "APPLY", "StartTime": mpcTime(c.start), "Status": c.status, "ChangeSet": summaries}
	if c.end.Valid {
		out["EndTime"] = mpcTime(c.end.Int64)
	}
	if c.status == "FAILED" {
		out["FailureCode"] = "CLIENT_ERROR"
		out["FailureDescription"] = mpcFailedMessage
	}
	return out
}

func (q *request) mpcDescribeChangeSet() (map[string]any, error) {
	id, _ := q.input["ChangeSetId"].(string)
	if err := q.mpcAuthorize("DescribeChangeSet", q.mpcChangeSetARN(id)); err != nil {
		return nil, err
	}
	if err := q.mpcSettled(); err != nil {
		return nil, err
	}
	c, err := q.mpcLoadChangeSet(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	return q.mpcChangeSetOutput(c), nil
}

// mpcEntityIDs lists the entities a change set names, created ones only
// once they exist.
func (c mpcChangeSet) entityIDs() []any {
	ids := []any{}
	seen := map[string]bool{}
	for _, change := range c.changes {
		if seen[change.EntityID] || change.ChangeType == "CreateProduct" && c.status != "SUCCEEDED" {
			continue
		}
		seen[change.EntityID] = true
		ids = append(ids, change.EntityID)
	}
	return ids
}

var mpcChangeSetFilters = map[string]bool{"ChangeSetName": true, "Status": true, "EntityId": true,
	"BeforeStartTime": true, "AfterStartTime": true, "BeforeEndTime": true, "AfterEndTime": true}

var mpcStatuses = map[string]bool{"PREPARING": true, "APPLYING": true, "SUCCEEDED": true, "CANCELLED": true, "FAILED": true}

func mpcFilterValues(input map[string]any) (map[string][]string, error) {
	filters := map[string][]string{}
	list, _ := input["FilterList"].([]any)
	for _, item := range list {
		filter := item.(map[string]any)
		name, _ := filter["Name"].(string)
		values, ok := filter["ValueList"].([]any)
		if name == "" || !ok {
			return nil, invalid("Each filter needs Name and ValueList.")
		}
		if _, dup := filters[name]; dup {
			return nil, invalid("The filter %s is given twice.", name)
		}
		for _, value := range values {
			filters[name] = append(filters[name], value.(string))
		}
	}
	return filters, nil
}

func mpcContains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

func (q *request) mpcListChangeSets() (map[string]any, error) {
	filters, err := mpcFilterValues(q.input)
	if err != nil {
		return nil, err
	}
	bounds := map[string]int64{}
	for name, values := range filters {
		if !mpcChangeSetFilters[name] {
			return nil, invalid("ListChangeSets does not support the filter %s.", name)
		}
		if strings.HasSuffix(name, "Time") {
			if len(values) != 1 {
				return nil, invalid("The filter %s takes exactly one time in the simulator.", name)
			}
			ms, ok := mpcParseTime(values[0])
			if !ok {
				return nil, invalid("The filter %s needs a time in the form 2018-02-27T13:45:22Z.", name)
			}
			bounds[name] = ms
		}
		if name == "Status" {
			for _, value := range values {
				if !mpcStatuses[value] {
					return nil, invalid("The Status filter value %s is not a change set status.", value)
				}
			}
		}
	}
	sortBy, descending := "StartTime", true
	if s, ok := q.input["Sort"].(map[string]any); ok {
		if by, ok := s["SortBy"].(string); ok {
			if by != "StartTime" && by != "EndTime" {
				return nil, invalid("ListChangeSets sorts only by StartTime or EndTime.")
			}
			sortBy = by
		}
		if order, _ := s["SortOrder"].(string); order == "ASCENDING" {
			descending = false
		}
	}
	limit := 20
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	if err := q.mpcAuthorize("ListChangeSets", "*"); err != nil {
		return nil, err
	}
	if err := q.mpcSettled(); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+mpcChangeSetColumns+" FROM aws_mpc_change_sets WHERE region=?", q.region)
	if err != nil {
		return nil, err
	}
	var sets []mpcChangeSet
	for rows.Next() {
		var c mpcChangeSet
		if err := c.scan(rows); err != nil {
			rows.Close()
			return nil, err
		}
		sets = append(sets, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var matched []mpcChangeSet
	for _, c := range sets {
		if values, ok := filters["ChangeSetName"]; ok && !mpcContains(values, c.name) {
			continue
		}
		if values, ok := filters["Status"]; ok && !mpcContains(values, c.status) {
			continue
		}
		if values, ok := filters["EntityId"]; ok {
			hit := false
			for _, entity := range c.entityIDs() {
				hit = hit || mpcContains(values, entity.(string))
			}
			if !hit {
				continue
			}
		}
		if t, ok := bounds["BeforeStartTime"]; ok && !(c.start < t) {
			continue
		}
		if t, ok := bounds["AfterStartTime"]; ok && !(c.start > t) {
			continue
		}
		if t, ok := bounds["BeforeEndTime"]; ok && !(c.end.Valid && c.end.Int64 < t) {
			continue
		}
		if t, ok := bounds["AfterEndTime"]; ok && !(c.end.Valid && c.end.Int64 > t) {
			continue
		}
		matched = append(matched, c)
	}
	cursor := func(c mpcChangeSet) mpcCursor {
		key := c.start
		if sortBy == "EndTime" {
			key = math.MaxInt64
			if c.end.Valid {
				key = c.end.Int64
			}
		}
		return mpcCursor{key: mpcSortKey(key), seq: c.seq}
	}
	page, next, err := mpcPage(q, matched, cursor, descending, limit, mpcScope(q.input, "FilterList", "Sort", "MaxResults"))
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, c := range page {
		summary := map[string]any{"ChangeSetId": c.id, "ChangeSetArn": q.mpcChangeSetARN(c.id), "ChangeSetName": c.name,
			"StartTime": mpcTime(c.start), "Status": c.status, "EntityIdList": c.entityIDs()}
		if c.end.Valid {
			summary["EndTime"] = mpcTime(c.end.Int64)
		}
		if c.status == "FAILED" {
			summary["FailureCode"] = "CLIENT_ERROR"
		}
		summaries = append(summaries, summary)
	}
	out := map[string]any{"ChangeSetSummaryList": summaries}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
