package aws

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func lifecycleFixture(t *testing.T) (s3ClassWire, *S3Store) {
	t.Helper()
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store, err := NewS3Store(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	return s3ClassWire{t, &Gateway{Store: db, S3: store}}, store
}

func lifecycleDocument(rules string) (string, http.Header) {
	body := `<LifecycleConfiguration xmlns="` + ns + `">` + rules + `</LifecycleConfiguration>`
	sum := md5.Sum([]byte(body))
	return body, http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}}
}

const expireLogs = `<Rule><ID>logs</ID><Filter><Prefix>logs/</Prefix></Filter><Status>Enabled</Status><Expiration><Days>7</Days></Expiration></Rule>`

func TestLifecycleRulesOfABucket(t *testing.T) {
	c, _ := lifecycleFixture(t)
	c.ok("PUT", "/lifecycle-bucket", "", nil)
	c.refused("GET", "/lifecycle-bucket?lifecycle", "", nil, 404, "NoSuchLifecycleConfiguration")
	c.refused("GET", "/absent-bucket?lifecycle", "", nil, 404, "NoSuchBucket")
	c.refused("POST", "/lifecycle-bucket?lifecycle", "", nil, 405, "MethodNotAllowed")
	rule := func(inner string) string { return "<Rule>" + inner + "</Rule>" }
	const on, week = "<Status>Enabled</Status>", "<Expiration><Days>7</Days></Expiration>"
	for name, test := range map[string]struct{ rules, code string }{
		"no rule":                    {"", "MalformedXML"},
		"no status":                  {rule("<Filter/>" + week), "MalformedXML"},
		"no filter":                  {rule(on + week), "MalformedXML"},
		"both prefixes":              {rule("<Prefix>a</Prefix><Filter><Prefix>a</Prefix></Filter>" + on + week), "MalformedXML"},
		"no action":                  {rule("<Filter/>" + on), "InvalidRequest"},
		"zero days":                  {rule("<Filter/>" + on + "<Expiration><Days>0</Days></Expiration>"), "InvalidArgument"},
		"text for days":              {rule("<Filter/>" + on + "<Expiration><Days>week</Days></Expiration>"), "MalformedXML"},
		"a date":                     {rule("<Filter/>" + on + "<Expiration><Date>2030-01-01T00:00:00Z</Date></Expiration>"), "NotImplemented"},
		"a tag filter":               {rule("<Filter><Tag><Key>a</Key><Value>b</Value></Tag></Filter>" + on + week), "NotImplemented"},
		"a transition":               {rule("<Filter/>" + on + week + "<Transition><Days>1</Days><StorageClass>GLACIER</StorageClass></Transition>"), "NotImplemented"},
		"the same ID twice":          {expireLogs + expireLogs, "InvalidArgument"},
		"a long ID":                  {rule("<ID>" + strings.Repeat("a", 256) + "</ID><Filter/>" + on + week), "InvalidArgument"},
		"a long prefix":              {rule("<Prefix>" + strings.Repeat("a", 1025) + "</Prefix>" + on + week), "InvalidRequest"},
		"an element beside the rule": {expireLogs + "<Other/>", "MalformedXML"},
	} {
		t.Run(name, func(t *testing.T) {
			body, sum := lifecycleDocument(test.rules)
			status := 400
			if test.code == "NotImplemented" {
				status = 501
			}
			s3ClassWire{t, c.g}.refused("PUT", "/lifecycle-bucket?lifecycle", body, sum, status, test.code)
		})
	}
	body, sum := lifecycleDocument(expireLogs)
	c.refused("PUT", "/lifecycle-bucket?lifecycle", body, nil, 400, "InvalidRequest")
	c.refused("PUT", "/absent-bucket?lifecycle", body, sum, 404, "NoSuchBucket")
	c.refused("GET", "/lifecycle-bucket?lifecycle", "", nil, 404, "NoSuchLifecycleConfiguration")

	read := func() (conf s3LifecycleConfiguration) {
		t.Helper()
		if err := xml.Unmarshal(c.ok("GET", "/lifecycle-bucket?lifecycle", "", nil).Body.Bytes(), &conf); err != nil {
			t.Fatal(err)
		}
		return conf
	}
	c.ok("PUT", "/lifecycle-bucket?lifecycle", body, sum)
	if got := read(); len(got.Rules) != 1 || got.Rules[0].ID != "logs" || got.Rules[0].prefix() != "logs/" || got.Rules[0].Status != "Enabled" || got.Rules[0].Expiration.Days != 7 {
		t.Fatalf("saved rule: %+v", got)
	}
	// A new configuration takes the place of every rule, and a rule gets an ID.
	body, sum = lifecycleDocument(rule("<Prefix>old/</Prefix><Status>Disabled</Status>" + week))
	c.ok("PUT", "/lifecycle-bucket?lifecycle", body, sum)
	if got := read(); len(got.Rules) != 1 || got.Rules[0].ID == "" || got.Rules[0].Prefix == nil || got.Rules[0].Filter != nil || got.Rules[0].Status != "Disabled" {
		t.Fatalf("replaced rule: %+v", got)
	}
	c.ok("DELETE", "/lifecycle-bucket?lifecycle", "", nil)
	c.ok("HEAD", "/lifecycle-bucket", "", nil)
	c.refused("GET", "/lifecycle-bucket?lifecycle", "", nil, 404, "NoSuchLifecycleConfiguration")
}

func TestObjectsExpireByTheRulesOfTheirBucket(t *testing.T) {
	c, store := lifecycleFixture(t)
	written := time.Date(2030, 5, 1, 13, 30, 0, 0, time.UTC)
	keys := func(bucket string) (found []string) {
		t.Helper()
		var list struct {
			Keys []string `xml:"Contents>Key"`
		}
		if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"?list-type=2", "", nil).Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		return list.Keys
	}
	age := func() {
		t.Helper()
		for _, table := range []string{"objects", "aws_s3_versions"} {
			if _, err := store.db.Exec("UPDATE "+table+" SET modified=?", written.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
		}
	}
	expire := func(now time.Time) {
		t.Helper()
		if err := store.ExpireObjects(context.Background(), now); err != nil {
			t.Fatal(err)
		}
	}
	for _, bucket := range []string{"plain-bucket", "versioned-bucket", "other-bucket"} {
		c.ok("PUT", "/"+bucket, "", nil)
		for _, key := range []string{"logs/a", "logs/b", "Logs/c", "notes"} {
			if bucket == "versioned-bucket" && key == "logs/a" {
				c.ok("PUT", "/"+bucket+"?versioning", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", nil)
			}
			c.ok("PUT", "/"+bucket+"/"+key, "text", nil)
		}
	}
	age()
	// The rule for notes is disabled, and one bucket has no rules.
	body, sum := lifecycleDocument(expireLogs + `<Rule><ID>notes</ID><Filter><Prefix>notes</Prefix></Filter><Status>Disabled</Status><Expiration><Days>1</Days></Expiration></Rule>`)
	c.ok("PUT", "/plain-bucket?lifecycle", body, sum)
	c.ok("PUT", "/versioned-bucket?lifecycle", body, sum)

	all, rest := []string{"Logs/c", "logs/a", "logs/b", "notes"}, []string{"Logs/c", "notes"}
	expire(time.Date(2030, 5, 8, 23, 59, 59, 0, time.UTC)) // The seven days are over, the day is not.
	if got := keys("plain-bucket"); !slices.Equal(got, all) {
		t.Fatalf("expired too early: %v", got)
	}
	for range 2 { // A delete marker does not expire again.
		expire(time.Date(2030, 5, 9, 0, 0, 1, 0, time.UTC))
	}
	for bucket, want := range map[string][]string{"plain-bucket": rest, "versioned-bucket": rest, "other-bucket": all} {
		if got := keys(bucket); !slices.Equal(got, want) {
			t.Fatalf("%s keeps %v, want %v", bucket, got, want)
		}
	}
	for bucket, want := range map[string][2]int{"plain-bucket": {2, 0}, "versioned-bucket": {4, 2}} {
		versions, err := store.Versions(bucket)
		markers := 0
		for _, version := range versions {
			if version.Marker {
				markers++
			}
		}
		if err != nil || len(versions)-markers != want[0] || markers != want[1] {
			t.Fatalf("%s has %d versions and %d markers, want %v: %v", bucket, len(versions)-markers, markers, want, err)
		}
	}

	// A configuration that cannot be read stops only its own bucket.
	c.ok("PUT", "/plain-bucket/logs/again", "text", nil)
	age()
	if _, err := store.db.Exec("UPDATE aws_s3_config SET lifecycle='{' WHERE bucket='plain-bucket'"); err != nil {
		t.Fatal(err)
	}
	body, sum = lifecycleDocument(`<Rule><Filter/><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule>`)
	c.ok("PUT", "/versioned-bucket?lifecycle", body, sum)
	if err := store.ExpireObjects(context.Background(), written.AddDate(0, 0, 2)); err == nil {
		t.Fatal("a configuration that cannot be read was passed over")
	}
	if got := keys("versioned-bucket"); len(got) != 0 {
		t.Fatalf("an empty filter left %v", got)
	}
}

func TestAStackDeclaresTheLifecycleAndEncryptionOfABucket(t *testing.T) {
	c, store := lifecycleFixture(t)
	stacks, err := NewStackStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	const template = `
Metadata: {author: {contact: !Sub "${Not.Evaluated}"}}
Resources:
  Logs:
    Type: AWS::S3::Bucket
    Properties:
      BucketEncryption:
        ServerSideEncryptionConfiguration: [{ServerSideEncryptionByDefault: {SSEAlgorithm: AES256}}]
      LifecycleConfiguration:
        Rules:
          - {Id: week, Status: Enabled, ExpirationInDays: 7}
          - {Status: Disabled, Prefix: tmp/, ExpirationInDays: "1"}
Outputs: {Name: {Value: !Ref Logs}}
`
	record, err := compileStack("us-east-1", "logs", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"s3:PutEncryptionConfiguration", "s3:PutLifecycleConfiguration"} {
		denied := errors.New("denied")
		if err := stackResourcePermissions(record, false, func(asked, resource string) error {
			if asked == action && resource == "arn:aws:s3:::"+record.Outputs["Name"] {
				return denied
			}
			return nil
		}); !errors.Is(err, denied) {
			t.Fatalf("%s was not asked for: %v", action, err)
		}
	}
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	var got s3LifecycleConfiguration
	if err = xml.Unmarshal(c.ok("GET", "/"+record.Outputs["Name"]+"?lifecycle", "", nil).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Rules) != 2 || got.Rules[0].ID != "week" || got.Rules[0].prefix() != "" || got.Rules[0].Expiration.Days != 7 || got.Rules[1].ID == "" || got.Rules[1].Status != "Disabled" || got.Rules[1].prefix() != "tmp/" || got.Rules[1].Expiration.Days != 1 {
		t.Fatalf("rules of the stack: %+v", got.Rules)
	}

	for old, replacements := range map[string][]string{
		"SSEAlgorithm: AES256":                                     {"SSEAlgorithm: aws:kms", "SSEAlgorithm: AES256, KMSMasterKeyID: key"},
		"[{ServerSideEncryptionByDefault: ":                        {"[{BucketKeyEnabled: true, ServerSideEncryptionByDefault: "},
		"Id: week, Status: Enabled, ":                              {"Id: week, ", "Id: week, Status: Enabled, TagFilters: [], ", "Id: [week], Status: Enabled, "},
		"Status: Enabled, ExpirationInDays: 7":                     {"Status: Enabled", "Status: Enabled, ExpirationInDays: 1.5", "Status: Enabled, ExpirationInDays: 0"},
		"        Rules:\n":                                         {"        Other: 1\n        Rules:\n"},
		"Metadata: {author: {contact: !Sub \"${Not.Evaluated}\"}}": {"Metadata: text"},
	} {
		for _, replacement := range replacements {
			if strings.Count(template, old) != 1 {
				t.Fatalf("the template does not hold %q once", old)
			}
			if _, err := compileStack("us-east-1", "logs", strings.Replace(template, old, replacement, 1), nil, ""); err == nil {
				t.Errorf("a stack accepted %q", replacement)
			}
		}
	}
}

// The column was added later, so an older database gets it when it is opened.
func TestAnOlderBucketConfigurationGetsLifecycleRules(t *testing.T) {
	_, store := lifecycleFixture(t)
	if _, err := store.db.Exec("ALTER TABLE aws_s3_config DROP COLUMN lifecycle"); err != nil {
		t.Fatal(err)
	}
	again, err := NewS3Store(store.db)
	if err != nil {
		t.Fatal(err)
	}
	if err = again.ExpireObjects(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
}
