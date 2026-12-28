package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// elbTagLimit is the documented number of tags of one resource.
const elbTagLimit = 50

// elbFormTags reads the tags of a create request.
func elbFormTags(f *elbForm) (map[string]string, error) {
	n, err := f.count("Tags", elbTagLimit)
	if err != nil || n == 0 {
		return nil, err
	}
	tags := make(map[string]string, n)
	for i := 1; i <= n; i++ {
		p := "Tags.member." + strconv.Itoa(i) + "."
		key, _ := f.get(p + "Key")
		value, _ := f.get(p + "Value")
		if key == "" || utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(value) > 256 || !validText(key) || value != "" && !validText(value) || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, elbInvalid("A tag needs a Key of 1 to 128 characters that does not begin with aws: and a Value of at most 256 characters.")
		}
		if _, duplicate := tags[key]; duplicate {
			return nil, elbErr("DuplicateTagKeys", "A tag key was specified more than once.")
		}
		tags[key] = value
	}
	return tags, nil
}

// elbAuthorizeCreate decides a create call, whose tags need their own action.
func elbAuthorizeCreate(authorize func(string, string) error, action, arn string, tags map[string]string) error {
	err := authorize("elasticloadbalancing:"+action, arn)
	if err == nil && len(tags) > 0 {
		err = authorize("elasticloadbalancing:AddTags", arn)
	}
	return err
}

// elbTagged reads the tags of one load balancer, target group or listener, and
// saves them again when change is given.
func elbTagged(ctx context.Context, tx *sql.Tx, region, arn string, change func(map[string]string)) (map[string]string, error) {
	table, missing := "aws_elb_load_balancers", elbErr("LoadBalancerNotFound", "One or more load balancers not found.")
	switch {
	case elbARN(elbTGARNPattern, region, arn, "") == nil:
		table, missing = "aws_elb_target_groups", elbErr("TargetGroupNotFound", "One or more target groups not found.")
	case elbARN(elbLsARNPattern, region, arn, "") == nil:
		table, missing = "aws_elb_listeners", elbErr("ListenerNotFound", "One or more listeners not found.")
	default:
		if err := elbARN(elbAnyARNPattern, region, arn, "load balancer, target group or listener"); err != nil {
			return nil, err
		}
	}
	var data string
	err := tx.QueryRowContext(ctx, "SELECT document FROM "+table+" WHERE arn=? AND region=?", arn, region).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing
	} else if err != nil {
		return nil, err
	}
	// Every kind of document has the member Tags; the others stay as they are.
	document := map[string]json.RawMessage{}
	tags := map[string]string{}
	if err = json.Unmarshal([]byte(data), &document); err == nil && document["Tags"] != nil {
		err = json.Unmarshal(document["Tags"], &tags)
	}
	if err != nil || change == nil {
		return tags, err
	}
	if change(tags); len(tags) > elbTagLimit {
		return nil, elbErr("TooManyTags", "A resource can have at most 50 tags.")
	}
	if document["Tags"], err = json.Marshal(tags); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET document=? WHERE arn=?", string(raw), arn)
	return tags, err
}

// tags runs one tag operation on all named resources, or on none.
func (s *ELBStore) tags(ctx context.Context, region string, arns []string, change func(map[string]string)) ([]map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result := make([]map[string]string, len(arns))
	for i, arn := range arns {
		if result[i], err = elbTagged(ctx, tx, region, arn, change); err != nil {
			return nil, err
		}
	}
	return result, tx.Commit()
}

type elbTagWire struct{ Key, Value string }
type elbTagsWire struct {
	ResourceArn string
	Tags        []elbTagWire `xml:"Tags>member"`
}

func elbTagARNs(f *elbForm) ([]string, error) {
	arns, err := f.strings("ResourceArns", 20)
	if err == nil && len(arns) == 0 {
		err = elbInvalid("ResourceArns must name 1 to 20 resources.")
	}
	return arns, err
}

func elbDescribeTags(s *ELBStore, r *http.Request, f *elbForm, region string, authorize func(string, string) error) (any, error) {
	arns, err := elbTagARNs(f)
	if err != nil {
		return nil, err
	}
	if err = authorize("elasticloadbalancing:DescribeTags", "*"); err != nil {
		return nil, err
	}
	all, err := s.tags(r.Context(), region, arns, nil)
	if err != nil {
		return nil, err
	}
	out := make([]elbTagsWire, len(arns))
	for i, tags := range all {
		out[i].ResourceArn = arns[i]
		for _, key := range slices.Sorted(maps.Keys(tags)) {
			out[i].Tags = append(out[i].Tags, elbTagWire{key, tags[key]})
		}
	}
	return struct {
		TagDescriptions []elbTagsWire `xml:"TagDescriptions>member"`
	}{out}, nil
}

func elbAddTags(s *ELBStore, r *http.Request, f *elbForm, region string, authorize func(string, string) error) (any, error) {
	added, err := elbFormTags(f)
	if err == nil && len(added) == 0 {
		err = elbInvalid("Tags must contain at least one tag.")
	}
	if err != nil {
		return nil, err
	}
	return nil, elbChangeTags(s, r, f, region, "AddTags", authorize, func(tags map[string]string) { maps.Copy(tags, added) })
}

func elbRemoveTags(s *ELBStore, r *http.Request, f *elbForm, region string, authorize func(string, string) error) (any, error) {
	keys, err := f.strings("TagKeys", elbTagLimit)
	if err == nil && len(keys) == 0 {
		err = elbInvalid("TagKeys must contain at least one key.")
	}
	if err != nil {
		return nil, err
	}
	return nil, elbChangeTags(s, r, f, region, "RemoveTags", authorize, func(tags map[string]string) {
		for _, key := range keys {
			delete(tags, key)
		}
	})
}

func elbChangeTags(s *ELBStore, r *http.Request, f *elbForm, region, action string, authorize func(string, string) error, change func(map[string]string)) error {
	arns, err := elbTagARNs(f)
	if err == nil {
		err = elbFinishFirst(f)
	}
	for _, arn := range arns {
		if err == nil {
			err = authorize("elasticloadbalancing:"+action, arn)
		}
	}
	if err != nil {
		return err
	}
	_, err = s.tags(r.Context(), region, arns, change)
	return err
}
