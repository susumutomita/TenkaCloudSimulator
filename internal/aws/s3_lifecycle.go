package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// s3Unsupported catches an element that a lifecycle rule cannot have here.
type s3Unsupported struct {
	XMLName xml.Name
}

// s3LifecycleRule removes the current version of the objects under a prefix a
// number of days after they were written. A rule names its prefix in a Filter,
// where none means every object, or in the older element Prefix.
type s3LifecycleRule struct {
	ID         string             `xml:"ID"`
	Filter     *s3LifecycleFilter `xml:"Filter" json:",omitempty"`
	Prefix     *string            `xml:"Prefix" json:",omitempty"`
	Status     string             `xml:"Status"`
	Expiration *s3Expiration      `xml:"Expiration"`
	Other      []s3Unsupported    `xml:",any" json:"-"`
}

type s3LifecycleFilter struct {
	Prefix *string         `xml:"Prefix" json:",omitempty"`
	Other  []s3Unsupported `xml:",any" json:"-"`
}

type s3Expiration struct {
	Days  int             `xml:"Days"`
	Other []s3Unsupported `xml:",any" json:"-"`
}

type s3LifecycleConfiguration struct {
	XMLName xml.Name          `xml:"LifecycleConfiguration"`
	XMLNS   string            `xml:"xmlns,attr"`
	Rules   []s3LifecycleRule `xml:"Rule"`
	Other   []s3Unsupported   `xml:",any"`
}

func (r s3LifecycleRule) prefix() string {
	switch {
	case r.Prefix != nil:
		return *r.Prefix
	case r.Filter != nil && r.Filter.Prefix != nil:
		return *r.Filter.Prefix
	}
	return ""
}

// s3ParseLifecycle reads the body of PutBucketLifecycleConfiguration.
func s3ParseLifecycle(body []byte) ([]s3LifecycleRule, error) {
	malformed := core.Fail("MalformedXML", "Expected a LifecycleConfiguration with 1 to 1000 rules.")
	var out s3LifecycleConfiguration
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&out); err != nil {
		return nil, malformed
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if text, ok := token.(xml.CharData); err != nil || !ok || len(bytes.TrimSpace(text)) != 0 {
			return nil, malformed
		}
	}
	if len(out.Other) != 0 {
		return nil, malformed
	}
	return out.Rules, s3CheckLifecycle(out.Rules)
}

// s3CheckLifecycle refuses rules that this store cannot carry out, and names
// the rules without an ID.
func s3CheckLifecycle(rules []s3LifecycleRule) error {
	if len(rules) == 0 || len(rules) > 1000 {
		return core.Fail("MalformedXML", "Expected a LifecycleConfiguration with 1 to 1000 rules.")
	}
	ids := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		if r.Status != "Enabled" && r.Status != "Disabled" || (r.Filter == nil) == (r.Prefix == nil) {
			return core.Fail("MalformedXML", "A lifecycle rule needs the Status Enabled or Disabled and either Filter or Prefix.")
		}
		unsupported := r.Other
		if r.Filter != nil {
			unsupported = append(unsupported, r.Filter.Other...)
		}
		if r.Expiration != nil {
			unsupported = append(unsupported, r.Expiration.Other...)
		}
		if len(unsupported) != 0 {
			return core.Fail("NotImplemented", "A lifecycle rule supports a prefix and an Expiration in Days, not "+unsupported[0].XMLName.Local+".")
		}
		if r.Expiration == nil {
			return core.Fail("InvalidRequest", "At least one action needs to be specified in a rule.")
		}
		if r.Expiration.Days < 1 || r.Expiration.Days > 1<<31-1 {
			return core.Fail("InvalidArgument", "'Days' for Expiration action must be a positive integer.")
		}
		if len(r.prefix()) > 1024 {
			return core.Fail("InvalidRequest", "The maximum size of a prefix is 1024.")
		}
		if len(r.ID) > 255 {
			return core.Fail("InvalidArgument", "ID length should not exceed allowed limit of 255.")
		}
		if r.ID == "" {
			id, err := s3NewID()
			if err != nil {
				return err
			}
			r.ID = id
		}
		if ids[r.ID] {
			return core.Fail("InvalidArgument", "Rule ID must be unique. Found same ID for more than one rule.")
		}
		ids[r.ID] = true
	}
	return nil
}

func s3WriteLifecycle(tx s3Query, bucket string, rules []s3LifecycleRule) error {
	document, err := json.Marshal(rules)
	if err == nil {
		_, err = tx.Exec("INSERT INTO aws_s3_config(bucket,status,lifecycle) VALUES(?,'',?) ON CONFLICT(bucket) DO UPDATE SET lifecycle=excluded.lifecycle", bucket, string(document))
	}
	return err
}

func (g *Gateway) bucketLifecycle(w http.ResponseWriter, r *http.Request, bucket string) {
	if g.S3 == nil {
		fail(w, r, "InternalError", "S3 lifecycle state is unavailable.")
		return
	}
	var rules []s3LifecycleRule
	switch r.Method {
	case "GET", "DELETE":
	case "PUT":
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			fail(w, r, "MalformedXML", "Lifecycle configuration exceeds 64 KiB.")
			return
		}
		if err = checksums(r, body); err != nil {
			fail(w, r, "BadDigest", err.Error())
			return
		}
		if !s3HasChecksum(r) {
			fail(w, r, "InvalidRequest", "Provide a supported checksum for the lifecycle configuration.")
			return
		}
		if rules, err = s3ParseLifecycle(body); err != nil {
			fromError(w, r, err)
			return
		}
	default:
		fail(w, r, "MethodNotAllowed", "Use GET, PUT or DELETE for the lifecycle configuration.")
		return
	}
	tx, err := beginS3Request(r.Context(), g.S3.db)
	if err != nil {
		fromError(w, r, err)
		return
	}
	defer tx.Rollback()
	if _, err = s3State(tx, bucket); err != nil {
		fromError(w, r, err)
		return
	}
	switch r.Method {
	case "GET":
		var document sql.NullString
		err = tx.QueryRow("SELECT lifecycle FROM aws_s3_config WHERE bucket=?", bucket).Scan(&document)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !document.Valid {
			err = core.Fail("NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist")
		} else if err == nil {
			err = json.Unmarshal([]byte(document.String), &rules)
		}
	case "PUT":
		err = s3WriteLifecycle(tx, bucket, rules)
	case "DELETE":
		_, err = tx.Exec("UPDATE aws_s3_config SET lifecycle=NULL WHERE bucket=?", bucket)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		fromError(w, r, err)
		return
	}
	switch r.Method {
	case "GET":
		writeXML(w, 200, s3LifecycleConfiguration{XMLNS: ns, Rules: rules})
	case "DELETE":
		w.WriteHeader(204)
	}
}

// ExpireObjects removes the objects whose lifecycle rule has run out. An object
// expires at the first midnight UTC after its days are over. It is deleted like
// by DeleteObject without a version: in a bucket with versioning a delete marker
// becomes the current version. A bucket that fails does not stop the others.
func (s *S3Store) ExpireObjects(ctx context.Context, now time.Time) error {
	rows, err := s.db.QueryContext(ctx, "SELECT bucket FROM aws_s3_config WHERE lifecycle IS NOT NULL ORDER BY bucket")
	if err != nil {
		return err
	}
	var buckets []string
	for rows.Next() {
		var bucket string
		if err = rows.Scan(&bucket); err != nil {
			break
		}
		buckets = append(buckets, bucket)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failed error
	for _, bucket := range buckets {
		for {
			n, err := s.expireBucket(ctx, bucket, now.UTC().Truncate(24*time.Hour), 500)
			if failed = errors.Join(failed, err); err != nil || n == 0 {
				break
			}
		}
	}
	return failed
}

// expireBucket removes up to limit objects in one transaction, by the rules that
// the bucket has at that moment.
func (s *S3Store) expireBucket(ctx context.Context, bucket string, midnight time.Time, limit int) (int, error) {
	tx, err := beginS3Request(ctx, s.db)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var state string
	var document sql.NullString
	err = tx.QueryRow("SELECT status,lifecycle FROM aws_s3_config WHERE bucket=?", bucket).Scan(&state, &document)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !document.Valid {
		return 0, nil
	}
	var rules []s3LifecycleRule
	if err == nil {
		err = json.Unmarshal([]byte(document.String), &rules)
	}
	if err != nil {
		return 0, err
	}
	removed, saved := 0, &s3Rows{}
	for _, rule := range rules {
		if rule.Status != "Enabled" {
			continue
		}
		// The saved time is RFC 3339 in UTC; its first 19 bytes sort by second.
		before := midnight.AddDate(0, 0, -rule.Expiration.Days).Format("2006-01-02T15:04:05")
		rows, err := tx.QueryContext(ctx, "SELECT key FROM objects WHERE bucket=? AND substr(key,1,length(?))=? AND substr(modified,1,19)<? ORDER BY key LIMIT ?", bucket, rule.prefix(), rule.prefix(), before, limit-removed)
		if err != nil {
			return 0, err
		}
		var keys []string
		for rows.Next() {
			var key string
			if err = rows.Scan(&key); err != nil {
				break
			}
			keys = append(keys, key)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return 0, err
		}
		for _, key := range keys {
			if _, err = s3DeleteTx(tx, bucket, state, key, "", saved); err != nil {
				return 0, err
			}
		}
		removed += len(keys)
	}
	return removed, tx.Commit()
}

// LifecycleLoop applies the lifecycle rules now and every tick until ctx ends. A
// failure removes nothing and is tried again.
func (s *S3Store) LifecycleLoop(ctx context.Context, tick time.Duration) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		if err := s.ExpireObjects(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("S3 lifecycle rules could not be applied", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// stackS3Lifecycle reads the property LifecycleConfiguration of a stack bucket.
func stackS3Lifecycle(raw any) ([]s3LifecycleRule, error) {
	invalid := func(message string) ([]s3LifecycleRule, error) {
		return nil, errors.New("LifecycleConfiguration: " + message)
	}
	conf := object(raw)
	list, ok := conf["Rules"].([]any)
	if !ok || len(conf) != 1 {
		return invalid("only a list of Rules is supported.")
	}
	rules := []s3LifecycleRule{}
	for _, item := range list {
		fields := object(item)
		if fields == nil {
			return invalid("a rule must be an object.")
		}
		rule := s3LifecycleRule{ID: stringValue(fields["Id"]), Status: stringValue(fields["Status"])}
		prefix := stringValue(fields["Prefix"])
		rule.Filter = &s3LifecycleFilter{Prefix: &prefix}
		for key, value := range fields {
			switch key {
			case "Id", "Status", "Prefix":
				if _, text := value.(string); !text {
					return invalid(key + " must be a string.")
				}
			case "ExpirationInDays":
				text, _ := stackScalarText(value)
				days, err := strconv.Atoi(text)
				if err != nil {
					return invalid("ExpirationInDays must be a whole number.")
				}
				rule.Expiration = &s3Expiration{Days: days}
			default:
				return invalid("a rule supports Id, Status, Prefix and ExpirationInDays, not " + key + ".")
			}
		}
		rules = append(rules, rule)
	}
	if err := s3CheckLifecycle(rules); err != nil {
		return invalid(err.Error())
	}
	return rules, nil
}
