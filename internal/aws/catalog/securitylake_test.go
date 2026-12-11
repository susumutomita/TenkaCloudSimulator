package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	slRole     = "arn:aws:iam::000000000000:role/lake-meta"
	slRepRole  = "arn:aws:iam::000000000000:role/lake-replication"
	slCrawler  = "arn:aws:iam::000000000000:role/lake-crawler"
	slEast     = "us-east-1"
	slTokyo    = "ap-northeast-1"
	slLakeEast = "arn:aws:securitylake:us-east-1:000000000000:data-lake/default"
)

func slHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, securityLake)
	// A clock with milliseconds, so a revert to second precision is visible.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

// slIn sends one Security Lake request signed for a Region.
func slIn(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "securitylake", region)
	return h.do(req)
}

func (h *harness) sl(method, path string, input any) reply {
	h.t.Helper()
	return slIn(h, slEast, method, path, input)
}

func slLakeInput(regions ...string) map[string]any {
	var configs []any
	for _, region := range regions {
		configs = append(configs, map[string]any{"region": region})
	}
	return map[string]any{"configurations": configs, "metaStoreManagerRoleArn": slRole}
}

func (h *harness) slLake(regions ...string) {
	h.t.Helper()
	expect(h.t, h.sl("POST", "/v1/datalake", slLakeInput(regions...)), 200, "")
}

func (h *harness) slAwsSource(name, version string, regions ...string) reply {
	h.t.Helper()
	source := map[string]any{"sourceName": name, "regions": regions}
	if version != "" {
		source["sourceVersion"] = version
	}
	return h.sl("POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{source}})
}

func slCustomInput(name string) map[string]any {
	return map[string]any{"sourceName": name, "sourceVersion": "1.0", "eventClasses": []any{"NETWORK_ACTIVITY"},
		"configuration": map[string]any{"crawlerConfiguration": map[string]any{"roleArn": slCrawler},
			"providerIdentity": map[string]any{"principal": "111122223333", "externalId": "provider-ext"}}}
}

func slSubscriberInput(name string, sources ...any) map[string]any {
	if sources == nil {
		sources = []any{}
	}
	return map[string]any{"subscriberName": name, "sources": sources, "accessTypes": []any{"S3"},
		"subscriberIdentity": map[string]any{"principal": "444455556666", "externalId": "subscriber-ext"}}
}

func slAws(name string) map[string]any {
	return map[string]any{"awsLogSource": map[string]any{"sourceName": name}}
}

func slCustom(name string) map[string]any {
	return map[string]any{"customLogSource": map[string]any{"sourceName": name}}
}

func (h *harness) slSubscriber(name string, sources ...any) string {
	h.t.Helper()
	r := h.sl("POST", "/v1/subscribers", slSubscriberInput(name, sources...))
	expect(h.t, r, 200, "")
	return str(r.body["subscriber"].(map[string]any)["subscriberId"])
}

// slDump renders every Security Lake table, so a refused call can be shown
// to change nothing.
func slDump(t *testing.T, h *harness) string {
	t.Helper()
	var out strings.Builder
	for _, q := range []string{
		"SELECT region,document,tags,created,updated FROM aws_securitylake_lakes ORDER BY region",
		"SELECT region,source,account,version,seq FROM aws_securitylake_aws_sources ORDER BY seq",
		"SELECT region,name,version,document,seq,created FROM aws_securitylake_custom_sources ORDER BY seq",
		"SELECT id,region,document,tags,seq FROM aws_securitylake_subscribers ORDER BY seq",
		"SELECT kind,id,document,tags,generation FROM aws_catalog_resources WHERE service='securitylake' ORDER BY seq",
	} {
		rows, err := h.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
		out.WriteString("--\n")
	}
	return out.String()
}

func TestSecurityLakeWorkflowOverTheOfficialWire(t *testing.T) {
	h := slHarness(t)
	created := h.sl("POST", "/v1/datalake", map[string]any{
		"configurations": []any{map[string]any{"region": slEast,
			"lifecycleConfiguration":   map[string]any{"expiration": map[string]any{"days": 365}, "transitions": []any{map[string]any{"days": 30, "storageClass": "ONEZONE_IA"}}},
			"replicationConfiguration": map[string]any{"regions": []any{slTokyo}, "roleArn": slRepRole}}},
		"metaStoreManagerRoleArn": slRole, "tags": []any{map[string]any{"key": "team", "value": "blue"}},
	})
	expect(t, created, 200, "")
	lakes := created.body["dataLakes"].([]any)
	lake := lakes[0].(map[string]any)
	if len(lakes) != 1 || lake["dataLakeArn"] != slLakeEast || lake["region"] != slEast || lake["createStatus"] != "COMPLETED" ||
		!reflect.DeepEqual(lake["encryptionConfiguration"], map[string]any{"kmsKeyId": "S3_MANAGED_KEY"}) ||
		!reflect.DeepEqual(lake["replicationConfiguration"], map[string]any{"regions": []any{slTokyo}, "roleArn": slRepRole}) {
		t.Fatalf("CreateDataLake output %v", created.body)
	}
	for _, absent := range []string{"s3BucketArn", "updateStatus", "metaStoreManagerRoleArn"} {
		if _, ok := lake[absent]; ok {
			t.Fatalf("CreateDataLake fabricated %s: %v", absent, lake)
		}
	}
	// UpdateDataLake keeps members a configuration omits and records its request.
	updated := h.sl("PUT", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast, "encryptionConfiguration": map[string]any{"kmsKeyId": "alias/lake"}}}})
	expect(t, updated, 200, "")
	lake = updated.body["dataLakes"].([]any)[0].(map[string]any)
	status := lake["updateStatus"].(map[string]any)
	if lake["encryptionConfiguration"].(map[string]any)["kmsKeyId"] != "alias/lake" || lake["lifecycleConfiguration"] == nil || lake["replicationConfiguration"] == nil ||
		status["status"] != "COMPLETED" || len(str(status["requestId"])) != 36 {
		t.Fatalf("UpdateDataLake output %v", updated.body)
	}
	listed := h.sl("GET", "/v1/datalakes", nil)
	expect(t, listed, 200, "")
	if !reflect.DeepEqual(listed.body["dataLakes"], updated.body["dataLakes"]) {
		t.Fatalf("ListDataLakes %v, want %v", listed.body, updated.body)
	}

	// AWS log sources: the simulator account is enabled, other accounts fail.
	enabled := h.sl("POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{
		map[string]any{"sourceName": "CLOUD_TRAIL_MGMT", "sourceVersion": "2.0", "regions": []any{slEast}, "accounts": []any{"000000000000", "999999999999"}},
		map[string]any{"sourceName": "VPC_FLOW", "regions": []any{slEast}},
	}})
	expect(t, enabled, 200, "")
	if !reflect.DeepEqual(enabled.body["failed"], []any{"999999999999"}) {
		t.Fatalf("CreateAwsLogSource failed list %v", enabled.body)
	}
	expect(t, h.slAwsSource("CLOUD_TRAIL_MGMT", "2.0", slEast), 200, "")
	expect(t, h.slAwsSource("CLOUD_TRAIL_MGMT", "1.0", slEast), 409, "ConflictException")

	custom := h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("firewall-logs"))
	expect(t, custom, 200, "")
	if !reflect.DeepEqual(custom.body["source"], map[string]any{"sourceName": "firewall-logs", "sourceVersion": "1.0"}) {
		t.Fatalf("CreateCustomLogSource output %v", custom.body)
	}
	sources := h.sl("POST", "/v1/datalake/sources", map[string]any{})
	expect(t, sources, 200, "")
	collecting := []any{map[string]any{"status": "NOT_COLLECTING"}}
	want := []any{
		map[string]any{"account": "000000000000", "sourceName": "CLOUD_TRAIL_MGMT", "sourceStatuses": collecting},
		map[string]any{"account": "000000000000", "sourceName": "VPC_FLOW", "sourceStatuses": collecting},
		map[string]any{"account": "000000000000", "sourceName": "firewall-logs", "eventClasses": []any{"NETWORK_ACTIVITY"}, "sourceStatuses": collecting},
	}
	if sources.body["dataLakeArn"] != slLakeEast || !reflect.DeepEqual(sources.body["dataLakeSources"], want) {
		t.Fatalf("GetDataLakeSources %v", sources.body)
	}
	logSources := h.sl("POST", "/v1/datalake/logsources/list", map[string]any{})
	expect(t, logSources, 200, "")
	wantList := []any{map[string]any{"account": "000000000000", "region": slEast, "sources": []any{
		map[string]any{"awsLogSource": map[string]any{"sourceName": "CLOUD_TRAIL_MGMT", "sourceVersion": "2.0"}},
		map[string]any{"awsLogSource": map[string]any{"sourceName": "VPC_FLOW"}},
		map[string]any{"customLogSource": map[string]any{"sourceName": "firewall-logs", "sourceVersion": "1.0"}},
	}}}
	if !reflect.DeepEqual(logSources.body["sources"], wantList) {
		t.Fatalf("ListLogSources %v", logSources.body)
	}
	filtered := h.sl("POST", "/v1/datalake/logsources/list", map[string]any{"sources": []any{map[string]any{"awsLogSource": map[string]any{"sourceName": "VPC_FLOW"}}}})
	if got := filtered.body["sources"].([]any)[0].(map[string]any)["sources"]; !reflect.DeepEqual(got, []any{slAws("VPC_FLOW")}) {
		t.Fatalf("ListLogSources source filter %v", filtered.body)
	}

	// Subscribers.
	sub := h.sl("POST", "/v1/subscribers", map[string]any{"subscriberName": "siem", "subscriberDescription": "SIEM reader",
		"sources": []any{slAws("CLOUD_TRAIL_MGMT"), slCustom("firewall-logs")}, "accessTypes": []any{"S3"},
		"subscriberIdentity": map[string]any{"principal": "444455556666", "externalId": "siem-ext"},
		"tags":               []any{map[string]any{"key": "env", "value": "lab"}}})
	expect(t, sub, 200, "")
	got := sub.body["subscriber"].(map[string]any)
	id := str(got["subscriberId"])
	if len(id) != 36 || got["subscriberArn"] != "arn:aws:securitylake:us-east-1:000000000000:subscriber/"+id || got["subscriberName"] != "siem" ||
		!reflect.DeepEqual(got["sources"], []any{
			map[string]any{"awsLogSource": map[string]any{"sourceName": "CLOUD_TRAIL_MGMT", "sourceVersion": "2.0"}},
			map[string]any{"customLogSource": map[string]any{"sourceName": "firewall-logs", "sourceVersion": "1.0"}},
		}) || !reflect.DeepEqual(got["accessTypes"], []any{"S3"}) {
		t.Fatalf("CreateSubscriber output %v", got)
	}
	// SyntheticTimestamp_date_time is an ISO 8601 timestamp on the wire.
	if got["createdAt"] != "2026-11-06T12:00:00.123Z" || got["updatedAt"] != got["createdAt"] {
		t.Fatalf("subscriber timestamps %v %v", got["createdAt"], got["updatedAt"])
	}
	for _, absent := range []string{"roleArn", "s3BucketArn", "resourceShareArn", "resourceShareName", "subscriberEndpoint", "subscriberStatus"} {
		if _, ok := got[absent]; ok {
			t.Fatalf("CreateSubscriber fabricated %s: %v", absent, got)
		}
	}
	h.now = h.now.Add(time.Hour)
	upd := h.sl("PUT", "/v1/subscribers/"+id, map[string]any{"subscriberName": "siem-2", "sources": []any{slAws("VPC_FLOW")}})
	expect(t, upd, 200, "")
	fetched := h.sl("GET", "/v1/subscribers/"+id, nil)
	expect(t, fetched, 200, "")
	got = fetched.body["subscriber"].(map[string]any)
	if got["subscriberName"] != "siem-2" || got["subscriberDescription"] != "SIEM reader" || !reflect.DeepEqual(got["sources"], []any{slAws("VPC_FLOW")}) ||
		got["updatedAt"] != "2026-11-06T13:00:00.123Z" || got["createdAt"] != "2026-11-06T12:00:00.123Z" || !reflect.DeepEqual(upd.body, fetched.body) {
		t.Fatalf("UpdateSubscriber result %v / %v", upd.body, fetched.body)
	}
	list := h.sl("GET", "/v1/subscribers", nil)
	if subs := list.body["subscribers"].([]any); len(subs) != 1 || !reflect.DeepEqual(subs[0], got) {
		t.Fatalf("ListSubscribers %v", list.body)
	}

	// Tags on the data lake and the subscriber.
	tagPath := "/v1/tags/" + url.PathEscape(slLakeEast)
	expect(t, h.sl("POST", tagPath, map[string]any{"tags": []any{map[string]any{"key": "owner", "value": "sec"}}}), 200, "")
	tags := h.sl("GET", tagPath, nil)
	if !reflect.DeepEqual(tags.body["tags"], []any{map[string]any{"key": "owner", "value": "sec"}, map[string]any{"key": "team", "value": "blue"}}) {
		t.Fatalf("data lake tags %v", tags.body)
	}
	expect(t, h.sl("DELETE", tagPath+"?tagKeys=team", nil), 200, "")
	subTags := "/v1/tags/" + url.PathEscape(str(got["subscriberArn"]))
	if r := h.sl("GET", subTags, nil); !reflect.DeepEqual(r.body["tags"], []any{map[string]any{"key": "env", "value": "lab"}}) {
		t.Fatalf("subscriber tags %v", r.body)
	}

	// Removing sources leaves subscribers as they are; delete everything.
	expect(t, h.sl("DELETE", "/v1/datalake/logsources/custom/firewall-logs?sourceVersion=2.0", nil), 404, "ResourceNotFoundException")
	expect(t, h.sl("DELETE", "/v1/datalake/logsources/custom/firewall-logs", nil), 200, "")
	expect(t, h.sl("DELETE", "/v1/datalake/logsources/custom/firewall-logs", nil), 404, "ResourceNotFoundException")
	expect(t, h.sl("POST", "/v1/datalake/logsources/aws/delete", map[string]any{"sources": []any{map[string]any{"sourceName": "VPC_FLOW", "regions": []any{slEast}}}}), 200, "")
	if r := h.sl("GET", "/v1/subscribers/"+id, nil); !reflect.DeepEqual(r.body["subscriber"].(map[string]any)["sources"], []any{slAws("VPC_FLOW")}) {
		t.Fatalf("subscriber lost its source reference: %v", r.body)
	}
	expect(t, h.sl("POST", "/v1/datalake/delete", map[string]any{"regions": []any{slEast}}), 200, "")
	if r := h.sl("GET", "/v1/datalakes", nil); len(r.body["dataLakes"].([]any)) != 0 {
		t.Fatalf("deleted data lake listed: %v", r.body)
	}
	expect(t, h.sl("GET", "/v1/subscribers/"+id, nil), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/delete", map[string]any{"regions": []any{slEast}}), 404, "ResourceNotFoundException")
	expect(t, h.sl("DELETE", "/v1/subscribers/"+id, nil), 200, "")
	gone := h.sl("GET", "/v1/subscribers/"+id, nil)
	expect(t, gone, 404, "ResourceNotFoundException")
	if gone.body["resourceName"] != id {
		t.Fatalf("ResourceNotFoundException lacks resourceName: %v", gone.raw)
	}
	expect(t, h.sl("DELETE", "/v1/subscribers/"+id, nil), 404, "ResourceNotFoundException")
}

func TestSecurityLakeRefusalsChangeNothing(t *testing.T) {
	h := slHarness(t)
	// Without a data lake nothing can be enabled.
	expect(t, h.slAwsSource("ROUTE53", "", slEast), 404, "ResourceNotFoundException")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("app")), 404, "ResourceNotFoundException")
	expect(t, h.sl("POST", "/v1/subscribers", slSubscriberInput("s")), 404, "ResourceNotFoundException")
	expect(t, h.sl("POST", "/v1/datalake/sources", map[string]any{}), 404, "ResourceNotFoundException")
	h.slLake(slEast)
	expect(t, h.slAwsSource("ROUTE53", "", slEast), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("app")), 200, "")
	sub := h.slSubscriber("s", slAws("ROUTE53"))
	before := slDump(t, h)
	twentyOne := strings.Repeat("a", 21)
	for name, c := range map[string]struct {
		method, path string
		input        any
		status       int
		code         string
	}{
		"unserved region":       {"POST", "/v1/datalake", slLakeInput("eu-west-1"), 400, "BadRequestException"},
		"region twice":          {"POST", "/v1/datalake", slLakeInput(slEast, slEast), 400, "BadRequestException"},
		"pattern region":        {"POST", "/v1/datalake", slLakeInput("mars-1"), 400, "BadRequestException"},
		"update unserved":       {"PUT", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast}, map[string]any{"region": "eu-west-1"}}}, 400, "BadRequestException"},
		"expiration zero":       {"POST", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast, "lifecycleConfiguration": map[string]any{"expiration": map[string]any{"days": 0}}}}, "metaStoreManagerRoleArn": slRole}, 400, "BadRequestException"},
		"tag key twice":         {"POST", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast}}, "metaStoreManagerRoleArn": slRole, "tags": []any{map[string]any{"key": "a", "value": "1"}, map[string]any{"key": "a", "value": "2"}}}, 400, "BadRequestException"},
		"control character":     {"PUT", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast, "encryptionConfiguration": map[string]any{"kmsKeyId": "key\x00"}}}}, 400, "BadRequestException"},
		"delete missing region": {"POST", "/v1/datalake/delete", map[string]any{"regions": []any{slEast, slTokyo}}, 404, "ResourceNotFoundException"},
		"delete region twice":   {"POST", "/v1/datalake/delete", map[string]any{"regions": []any{slEast, slEast}}, 400, "BadRequestException"},
		"version unknown":       {"POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "VPC_FLOW", "sourceVersion": "3.0", "regions": []any{slEast}}}}, 400, "BadRequestException"},
		"waf version 1":         {"POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "WAF", "sourceVersion": "1.0", "regions": []any{slEast}}}}, 400, "BadRequestException"},
		"eks version 1":         {"POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "EKS_AUDIT", "sourceVersion": "1.0", "regions": []any{slEast}}}}, 400, "BadRequestException"},
		"source twice":          {"POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "S3_DATA", "regions": []any{slEast}}, map[string]any{"sourceName": "S3_DATA", "regions": []any{slEast}}}}, 400, "BadRequestException"},
		"atomic second region":  {"POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "S3_DATA", "regions": []any{slEast, slTokyo}}}}, 404, "ResourceNotFoundException"},
		"delete not enabled":    {"POST", "/v1/datalake/logsources/aws/delete", map[string]any{"sources": []any{map[string]any{"sourceName": "ROUTE53", "regions": []any{slEast}}, map[string]any{"sourceName": "WAF", "regions": []any{slEast}}}}, 404, "ResourceNotFoundException"},
		"delete other version":  {"POST", "/v1/datalake/logsources/aws/delete", map[string]any{"sources": []any{map[string]any{"sourceName": "ROUTE53", "sourceVersion": "2.0", "regions": []any{slEast}}}}, 404, "ResourceNotFoundException"},
		"custom name 21":        {"POST", "/v1/datalake/logsources/custom", slCustomInput(twentyOne), 400, "BadRequestException"},
		"custom name pattern":   {"POST", "/v1/datalake/logsources/custom", slCustomInput("bad name"), 400, "BadRequestException"},
		"custom twice":          {"POST", "/v1/datalake/logsources/custom", slCustomInput("app"), 409, "ConflictException"},
		"custom event class":    {"POST", "/v1/datalake/logsources/custom", func() map[string]any { in := slCustomInput("other"); in["eventClasses"] = []any{"lower"}; return in }(), 400, "BadRequestException"},
		"unknown source":        {"POST", "/v1/subscribers", slSubscriberInput("x", slAws("WAF")), 404, "ResourceNotFoundException"},
		"unknown custom":        {"POST", "/v1/subscribers", slSubscriberInput("x", slCustom("nope")), 404, "ResourceNotFoundException"},
		"source version":        {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"awsLogSource": map[string]any{"sourceName": "ROUTE53", "sourceVersion": "2.0"}}), 404, "ResourceNotFoundException"},
		"both kinds":            {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"awsLogSource": map[string]any{"sourceName": "ROUTE53"}, "customLogSource": map[string]any{"sourceName": "app"}}), 400, "BadRequestException"},
		"neither kind":          {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{}), 400, "BadRequestException"},
		"aws without name":      {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"awsLogSource": map[string]any{}}), 400, "BadRequestException"},
		"custom without name":   {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"customLogSource": map[string]any{"sourceVersion": "1.0"}}), 400, "BadRequestException"},
		"provider given":        {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"customLogSource": map[string]any{"sourceName": "app", "provider": map[string]any{"location": "s3://bucket-name/ext/app/"}}}), 400, "BadRequestException"},
		"attributes given":      {"POST", "/v1/subscribers", slSubscriberInput("x", map[string]any{"customLogSource": map[string]any{"sourceName": "app", "attributes": map[string]any{}}}), 400, "BadRequestException"},
		"repeated source":       {"POST", "/v1/subscribers", slSubscriberInput("x", slAws("ROUTE53"), slAws("ROUTE53")), 400, "BadRequestException"},
		"repeated access":       {"POST", "/v1/subscribers", func() map[string]any { in := slSubscriberInput("x"); in["accessTypes"] = []any{"S3", "S3"}; return in }(), 400, "BadRequestException"},
		"subscriber name nul":   {"POST", "/v1/subscribers", slSubscriberInput("a\x00b"), 400, "BadRequestException"},
		"update unknown source": {"PUT", "/v1/subscribers/" + sub, map[string]any{"subscriberName": "renamed", "sources": []any{slAws("WAF")}}, 404, "ResourceNotFoundException"},
		"update name pattern":   {"PUT", "/v1/subscribers/" + sub, map[string]any{"subscriberName": "has space"}, 400, "BadRequestException"},
		"update missing":        {"PUT", "/v1/subscribers/00000000-0000-4000-8000-000000000000", map[string]any{"subscriberName": "x"}, 404, "ResourceNotFoundException"},
		"tag other region":      {"POST", "/v1/tags/" + url.PathEscape("arn:aws:securitylake:ap-northeast-1:000000000000:data-lake/default"), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}, 404, "ResourceNotFoundException"},
		"tag other account":     {"POST", "/v1/tags/" + url.PathEscape("arn:aws:securitylake:us-east-1:111111111111:subscriber/"+sub), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}, 404, "ResourceNotFoundException"},
		"untag other region":    {"DELETE", "/v1/tags/" + url.PathEscape("arn:aws:securitylake:ap-northeast-1:000000000000:subscriber/"+sub) + "?tagKeys=k", nil, 404, "ResourceNotFoundException"},
		"tag value control":     {"POST", "/v1/tags/" + url.PathEscape(slLakeEast), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v\x01"}}}, 400, "BadRequestException"},
	} {
		r := h.sl(c.method, c.path, c.input)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s: %s", name, c.status, c.code, r.status, r.code(), r.raw)
		}
		if after := slDump(t, h); after != before {
			t.Fatalf("%s changed stored state:\n%s\nwant\n%s", name, after, before)
		}
	}
}

func TestSecurityLakeDocumentedLimits(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast, slTokyo)
	// 50 custom sources per account, counted across Regions.
	for i := range 50 {
		region := slEast
		if i%2 == 1 {
			region = slTokyo
		}
		expect(t, slIn(h, region, "POST", "/v1/datalake/logsources/custom", slCustomInput(fmt.Sprintf("src-%02d", i))), 200, "")
	}
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("one-more")), 400, "BadRequestException")
	expect(t, h.sl("DELETE", "/v1/datalake/logsources/custom/src-00", nil), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("one-more")), 200, "")
	// A custom source name of exactly 20 characters is accepted.
	expect(t, h.sl("DELETE", "/v1/datalake/logsources/custom/one-more", nil), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput(strings.Repeat("b", 20))), 200, "")

	// 10 sources per subscriber.
	var eleven []any
	for i := range 11 {
		eleven = append(eleven, slCustom(fmt.Sprintf("src-%02d", 2*i+2)))
	}
	expect(t, h.sl("POST", "/v1/subscribers", slSubscriberInput("wide", eleven...)), 400, "BadRequestException")
	h.slSubscriber("ten", eleven[:10]...)

	// 100 subscribers per Region, a simulator limit; another Region is separate.
	for i := range 99 {
		h.slSubscriber(fmt.Sprintf("s%d", i))
	}
	expect(t, h.sl("POST", "/v1/subscribers", slSubscriberInput("over")), 400, "BadRequestException")
	expect(t, slIn(h, slTokyo, "POST", "/v1/subscribers", slSubscriberInput("tokyo")), 200, "")

	// 50 tags per resource.
	var tags []any
	for i := range 50 {
		tags = append(tags, map[string]any{"key": fmt.Sprintf("k%02d", i), "value": ""})
	}
	tagPath := "/v1/tags/" + url.PathEscape(slLakeEast)
	expect(t, h.sl("POST", tagPath, map[string]any{"tags": tags}), 200, "")
	expect(t, h.sl("POST", tagPath, map[string]any{"tags": []any{map[string]any{"key": "extra", "value": "v"}}}), 400, "BadRequestException")
	expect(t, h.sl("POST", tagPath, map[string]any{"tags": []any{map[string]any{"key": "k00", "value": "replaced"}}}), 200, "")
}

// slAuthorizer denies exactly the listed action and resource pairs, with the
// decision given, and records every call.
type slAuthorizer struct {
	mu       sync.Mutex
	decision string
	deny     map[string]bool
	calls    []string
}

func (a *slAuthorizer) authorize(_ context.Context, _, action, resource string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, action+" "+resource)
	if a.deny[action+" "+resource] {
		return a.decision, nil
	}
	return "allowed", nil
}

func TestSecurityLakeAuthorizationFollowsTheServiceReference(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	expect(t, h.slAwsSource("ROUTE53", "", slEast), 200, "")
	sub := h.slSubscriber("reader", slAws("ROUTE53"))
	subARN := "arn:aws:securitylake:us-east-1:000000000000:subscriber/" + sub
	missing := "00000000-0000-4000-8000-000000000000"
	lakeTokyo := "arn:aws:securitylake:ap-northeast-1:000000000000:data-lake/default"
	tagged := func(in map[string]any) map[string]any {
		in["tags"] = []any{map[string]any{"key": "k", "value": "v"}}
		return in
	}
	cases := []struct {
		name, method, path string
		input              any
		checks             []string // every action and resource the call must check
	}{
		{"CreateDataLake", "POST", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast, "replicationConfiguration": map[string]any{"regions": []any{slTokyo}, "roleArn": slRepRole}}, map[string]any{"region": slTokyo}}, "metaStoreManagerRoleArn": slRole},
			[]string{"securitylake:CreateDataLake " + slLakeEast, "securitylake:CreateDataLake " + lakeTokyo, "iam:PassRole " + slRole, "iam:PassRole " + slRepRole}},
		{"CreateDataLake tagged", "POST", "/v1/datalake", tagged(slLakeInput(slEast)),
			[]string{"securitylake:CreateDataLake " + slLakeEast, "iam:PassRole " + slRole, "securitylake:TagResource " + slLakeEast}},
		{"UpdateDataLake", "PUT", "/v1/datalake", map[string]any{"configurations": []any{map[string]any{"region": slEast, "replicationConfiguration": map[string]any{"roleArn": slRepRole}}}, "metaStoreManagerRoleArn": slRole},
			[]string{"securitylake:UpdateDataLake " + slLakeEast, "iam:PassRole " + slRole, "iam:PassRole " + slRepRole}},
		{"DeleteDataLake", "POST", "/v1/datalake/delete", map[string]any{"regions": []any{slEast}}, []string{"securitylake:DeleteDataLake " + slLakeEast}},
		{"ListDataLakes", "GET", "/v1/datalakes", nil, []string{"securitylake:ListDataLakes *"}},
		{"CreateAwsLogSource", "POST", "/v1/datalake/logsources/aws", map[string]any{"sources": []any{map[string]any{"sourceName": "S3_DATA", "regions": []any{slEast}}}}, []string{"securitylake:CreateAwsLogSource " + slLakeEast}},
		{"DeleteAwsLogSource", "POST", "/v1/datalake/logsources/aws/delete", map[string]any{"sources": []any{map[string]any{"sourceName": "ROUTE53", "regions": []any{slEast}}}}, []string{"securitylake:DeleteAwsLogSource " + slLakeEast}},
		{"CreateCustomLogSource", "POST", "/v1/datalake/logsources/custom", slCustomInput("app"), []string{"securitylake:CreateCustomLogSource " + slLakeEast, "iam:PassRole " + slCrawler}},
		{"DeleteCustomLogSource", "DELETE", "/v1/datalake/logsources/custom/app", nil, []string{"securitylake:DeleteCustomLogSource " + slLakeEast}},
		{"GetDataLakeSources", "POST", "/v1/datalake/sources", map[string]any{}, []string{"securitylake:GetDataLakeSources " + slLakeEast}},
		{"ListLogSources", "POST", "/v1/datalake/logsources/list", map[string]any{}, []string{"securitylake:ListLogSources *"}},
		{"CreateSubscriber", "POST", "/v1/subscribers", slSubscriberInput("n", slAws("ROUTE53")), []string{"securitylake:CreateSubscriber *"}},
		{"GetSubscriber", "GET", "/v1/subscribers/" + sub, nil, []string{"securitylake:GetSubscriber " + subARN}},
		{"GetSubscriber missing", "GET", "/v1/subscribers/" + missing, nil, []string{"securitylake:GetSubscriber arn:aws:securitylake:us-east-1:000000000000:subscriber/" + missing}},
		{"UpdateSubscriber", "PUT", "/v1/subscribers/" + sub, map[string]any{"subscriberName": "renamed"}, []string{"securitylake:UpdateSubscriber " + subARN}},
		{"DeleteSubscriber", "DELETE", "/v1/subscribers/" + sub, nil, []string{"securitylake:DeleteSubscriber " + subARN}},
		{"ListSubscribers", "GET", "/v1/subscribers", nil, []string{"securitylake:ListSubscribers *"}},
		{"TagResource", "POST", "/v1/tags/" + url.PathEscape(subARN), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}, []string{"securitylake:TagResource " + subARN}},
		{"UntagResource", "DELETE", "/v1/tags/" + url.PathEscape(slLakeEast) + "?tagKeys=k", nil, []string{"securitylake:UntagResource " + slLakeEast}},
		{"ListTagsForResource", "GET", "/v1/tags/" + url.PathEscape(slLakeEast), nil, []string{"securitylake:ListTagsForResource " + slLakeEast}},
		{"ListTagsForResource other Region", "GET", "/v1/tags/" + url.PathEscape(lakeTokyo), nil, []string{"securitylake:ListTagsForResource " + lakeTokyo}},
	}
	for _, c := range cases {
		// Exactly these checks happen when everything is allowed.
		a := &slAuthorizer{decision: "explicit-deny", deny: map[string]bool{}}
		before := slDump(t, h)
		for _, check := range c.checks {
			for _, decision := range []string{"explicit-deny", "implicitDeny"} {
				a.decision, a.deny = decision, map[string]bool{check: true}
				h.engine.cfg.Authorize = a.authorize
				r := h.sl(c.method, c.path, c.input)
				expect(t, r, 403, "AccessDeniedException")
				if after := slDump(t, h); after != before {
					t.Fatalf("%s denied on %s (%s) changed state", c.name, check, decision)
				}
			}
		}
		a.deny, a.calls = map[string]bool{}, nil
		h.engine.cfg.Authorize = a.authorize
		r := h.sl(c.method, c.path, c.input)
		if r.status >= 500 || r.status == 403 {
			t.Fatalf("%s allowed: %d %s", c.name, r.status, r.raw)
		}
		got := append([]string{}, a.calls...)
		want := append([]string{}, c.checks...)
		sort.Strings(got)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s checked %v, want exactly %v", c.name, got, want)
		}
	}
	// A create without tags checks no TagResource; that case is listed above.
	// A denied caller learns nothing about whether a subscriber exists.
	a := &slAuthorizer{decision: "explicit-deny", deny: map[string]bool{"securitylake:GetSubscriber arn:aws:securitylake:us-east-1:000000000000:subscriber/" + missing: true}}
	h.engine.cfg.Authorize = a.authorize
	expect(t, h.sl("GET", "/v1/subscribers/"+missing, nil), 403, "AccessDeniedException")
}

func TestSecurityLakePagesFollowTheirTokens(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast, slTokyo)
	var ids []string
	for i := range 5 {
		ids = append(ids, h.slSubscriber(fmt.Sprintf("s%d", i)))
	}
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		path := "/v1/subscribers?maxResults=2"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.sl("GET", path, nil)
		expect(t, r, 200, "")
		for _, s := range r.body["subscribers"].([]any) {
			seen = append(seen, str(s.(map[string]any)["subscriberId"]))
		}
		token = str(r.body["nextToken"])
		if token == "" {
			if pages != 2 {
				t.Fatalf("five subscribers in pages of two took %d pages", pages+1)
			}
			break
		}
	}
	if !reflect.DeepEqual(seen, ids) {
		t.Fatalf("pages listed %v, want %v", seen, ids)
	}
	first := h.sl("GET", "/v1/subscribers?maxResults=2", nil)
	next := str(first.body["nextToken"])
	// A token of another operation, Region or filter set is refused.
	expect(t, h.sl("GET", "/v1/subscribers?nextToken=garbage", nil), 400, "BadRequestException")
	expect(t, slIn(h, slTokyo, "GET", "/v1/subscribers?nextToken="+url.QueryEscape(next), nil), 400, "BadRequestException")
	expect(t, h.sl("POST", "/v1/datalake/logsources/list", map[string]any{"nextToken": next}), 400, "BadRequestException")
	expect(t, h.sl("GET", "/v1/subscribers?maxResults=0", nil), 400, "BadRequestException")
	expect(t, h.sl("GET", "/v1/subscribers?maxResults=101", nil), 400, "BadRequestException")

	// GetDataLakeSources pages over AWS and custom sources in creation order.
	expect(t, h.slAwsSource("ROUTE53", "", slEast, slTokyo), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("app")), 200, "")
	expect(t, h.slAwsSource("VPC_FLOW", "", slEast), 200, "")
	page := h.sl("POST", "/v1/datalake/sources", map[string]any{"maxResults": 2})
	expect(t, page, 200, "")
	names := func(r reply) (out []string) {
		for _, s := range r.body["dataLakeSources"].([]any) {
			out = append(out, str(s.(map[string]any)["sourceName"]))
		}
		return out
	}
	if !reflect.DeepEqual(names(page), []string{"ROUTE53", "app"}) || page.body["nextToken"] == nil {
		t.Fatalf("first sources page %v", page.body)
	}
	rest := h.sl("POST", "/v1/datalake/sources", map[string]any{"maxResults": 2, "nextToken": page.body["nextToken"]})
	if !reflect.DeepEqual(names(rest), []string{"VPC_FLOW"}) || rest.body["nextToken"] != nil {
		t.Fatalf("second sources page %v", rest.body)
	}
	expect(t, h.sl("POST", "/v1/datalake/sources", map[string]any{"maxResults": 2, "accounts": []any{"000000000000"}, "nextToken": page.body["nextToken"]}), 400, "BadRequestException")
	if r := h.sl("POST", "/v1/datalake/sources", map[string]any{"accounts": []any{"111111111111"}}); len(r.body["dataLakeSources"].([]any)) != 0 {
		t.Fatalf("another account's sources %v", r.body)
	}

	// ListLogSources pages over Regions.
	both := map[string]any{"regions": []any{slEast, slTokyo}, "maxResults": 1}
	one := h.sl("POST", "/v1/datalake/logsources/list", both)
	expect(t, one, 200, "")
	if groups := one.body["sources"].([]any); len(groups) != 1 || groups[0].(map[string]any)["region"] != slEast || one.body["nextToken"] == nil {
		t.Fatalf("first ListLogSources page %v", one.body)
	}
	both["nextToken"] = one.body["nextToken"]
	two := h.sl("POST", "/v1/datalake/logsources/list", both)
	if groups := two.body["sources"].([]any); len(groups) != 1 || groups[0].(map[string]any)["region"] != slTokyo || two.body["nextToken"] != nil {
		t.Fatalf("second ListLogSources page %v", two.body)
	}
	if r := h.sl("POST", "/v1/datalake/logsources/list", map[string]any{"accounts": []any{"111111111111"}}); len(r.body["sources"].([]any)) != 0 {
		t.Fatalf("another account's log sources %v", r.body)
	}
}

func TestSecurityLakeRegionsAreIsolated(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	expect(t, h.slAwsSource("ROUTE53", "", slEast), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("app")), 200, "")
	sub := h.slSubscriber("east", slAws("ROUTE53"))
	tokyo := func(method, path string, input any) reply { return slIn(h, slTokyo, method, path, input) }
	if r := tokyo("GET", "/v1/datalakes", nil); len(r.body["dataLakes"].([]any)) != 0 {
		t.Fatalf("Tokyo lists us-east-1's data lake: %v", r.body)
	}
	if r := tokyo("GET", "/v1/datalakes?regions="+slEast, nil); len(r.body["dataLakes"].([]any)) != 1 {
		t.Fatalf("ListDataLakes for a named Region %v", r.body)
	}
	expect(t, tokyo("GET", "/v1/subscribers/"+sub, nil), 404, "ResourceNotFoundException")
	expect(t, tokyo("PUT", "/v1/subscribers/"+sub, map[string]any{"subscriberName": "x"}), 404, "ResourceNotFoundException")
	expect(t, tokyo("DELETE", "/v1/subscribers/"+sub, nil), 404, "ResourceNotFoundException")
	expect(t, tokyo("GET", "/v1/tags/"+url.PathEscape("arn:aws:securitylake:us-east-1:000000000000:subscriber/"+sub), nil), 404, "ResourceNotFoundException")
	expect(t, tokyo("DELETE", "/v1/datalake/logsources/custom/app", nil), 404, "ResourceNotFoundException")
	if r := tokyo("GET", "/v1/subscribers", nil); len(r.body["subscribers"].([]any)) != 0 {
		t.Fatalf("Tokyo lists us-east-1 subscribers %v", r.body)
	}
	if r := tokyo("POST", "/v1/datalake/logsources/list", map[string]any{}); len(r.body["sources"].([]any)) != 0 {
		t.Fatalf("Tokyo lists us-east-1 sources %v", r.body)
	}
	expect(t, tokyo("POST", "/v1/datalake/sources", map[string]any{}), 404, "ResourceNotFoundException")
	// A Tokyo data lake created from us-east-1 holds no us-east-1 source.
	h.slLake(slTokyo)
	expect(t, tokyo("POST", "/v1/subscribers", slSubscriberInput("t", slAws("ROUTE53"))), 404, "ResourceNotFoundException")
	expect(t, tokyo("POST", "/v1/subscribers", slSubscriberInput("t", slCustom("app"))), 404, "ResourceNotFoundException")
	expect(t, h.sl("GET", "/v1/subscribers/"+sub, nil), 200, "")
}

func TestSecurityLakeStateSurvivesRestartBesidePreviousRows(t *testing.T) {
	h := slHarness(t)
	// The previous release served only the exception subscription, stored as a
	// generic catalog row by the generic Create operation.
	expect(t, h.sl("POST", "/v1/datalake/exceptions/subscription", map[string]any{"notificationEndpoint": "ops@example.com", "subscriptionProtocol": "email", "exceptionTimeToLive": 7}), 200, "")
	var previous string
	if err := h.db.QueryRow("SELECT document||tags FROM aws_catalog_resources WHERE service='securitylake' AND arn=?", slLakeEast).Scan(&previous); err != nil {
		t.Fatal(err)
	}
	h.slLake(slEast)
	expect(t, h.slAwsSource("ROUTE53", "2.0", slEast), 200, "")
	expect(t, h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput("app")), 200, "")
	sub := h.slSubscriber("kept", slAws("ROUTE53"), slCustom("app"))
	expect(t, h.sl("POST", "/v1/tags/"+url.PathEscape(slLakeEast), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}), 200, "")
	before := slDump(t, h)
	engine, err := New(h.db, h.engine.cfg, []*Service{securityLake})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if after := slDump(t, h); after != before {
		t.Fatalf("restart changed state")
	}
	got := h.sl("GET", "/v1/subscribers/"+sub, nil)
	expect(t, got, 200, "")
	if len(got.body["subscriber"].(map[string]any)["sources"].([]any)) != 2 {
		t.Fatalf("subscriber after restart %v", got.body)
	}
	if r := h.sl("GET", "/v1/datalakes", nil); len(r.body["dataLakes"].([]any)) != 1 {
		t.Fatalf("data lake after restart %v", r.body)
	}
	// Tagging the data lake leaves the exception subscription row as it was.
	var row string
	if err := h.db.QueryRow("SELECT document||tags FROM aws_catalog_resources WHERE service='securitylake' AND arn=?", slLakeEast).Scan(&row); err != nil || row != previous {
		t.Fatalf("exception subscription row %q, want %q (%v)", row, previous, err)
	}
	sub2 := h.sl("GET", "/v1/datalake/exceptions/subscription", nil)
	if sub2.body["notificationEndpoint"] != "ops@example.com" || sub2.body["exceptionTimeToLive"] != json.Number("7") {
		t.Fatalf("exception subscription after restart %v", sub2.body)
	}
}

func TestSecurityLakeUnboundOperationsAnswer501(t *testing.T) {
	h := slHarness(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/subscribers/00000000-0000-4000-8000-000000000000/notification"},
		{"PUT", "/v1/subscribers/00000000-0000-4000-8000-000000000000/notification"},
		{"DELETE", "/v1/subscribers/00000000-0000-4000-8000-000000000000/notification"},
		{"POST", "/v1/datalake/exceptions"},
		{"POST", "/v1/datalake/organization/configuration"},
		{"GET", "/v1/datalake/organization/configuration"},
		{"POST", "/v1/datalake/organization/configuration/delete"},
		{"POST", "/v1/datalake/delegate"},
		{"DELETE", "/v1/datalake/delegate"},
	} {
		expect(t, h.sl(c.method, c.path, nil), 501, "UnknownOperationException")
	}
}

func TestSecurityLakeConcurrentWritesNeverFail(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	expect(t, h.slAwsSource("ROUTE53", "", slEast), 200, "")
	sub := h.slSubscriber("shared", slAws("ROUTE53"))
	var wg sync.WaitGroup
	results := make(chan reply, 64)
	for i := range 16 {
		wg.Add(4)
		go func() { defer wg.Done(); results <- h.sl("POST", "/v1/datalake", slLakeInput(slEast)) }()
		go func() {
			defer wg.Done()
			results <- h.sl("PUT", "/v1/subscribers/"+sub, map[string]any{"subscriberName": fmt.Sprintf("n%d", i)})
		}()
		go func() {
			defer wg.Done()
			results <- h.sl("POST", "/v1/datalake/logsources/custom", slCustomInput(fmt.Sprintf("c%d", i%4)))
		}()
		go func() {
			defer wg.Done()
			results <- h.sl("POST", "/v1/tags/"+url.PathEscape(slLakeEast), map[string]any{"tags": []any{map[string]any{"key": fmt.Sprintf("k%d", i), "value": "v"}}})
		}()
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.status >= 500 {
			t.Fatalf("concurrent write failed: %d %s", r.status, r.raw)
		}
	}
	var n int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_securitylake_custom_sources").Scan(&n)
	if n != 4 {
		t.Fatalf("custom sources %d, want 4", n)
	}
}

func TestSecurityLakeDamagedRowsFailWithoutChange(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	sub := h.slSubscriber("damaged")
	if _, err := h.db.Exec("UPDATE aws_securitylake_subscribers SET document='[' WHERE id=?", sub); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE aws_securitylake_lakes SET tags='null'"); err != nil {
		t.Fatal(err)
	}
	before := slDump(t, h)
	expect(t, h.sl("GET", "/v1/subscribers/"+sub, nil), 500, "")
	expect(t, h.sl("PUT", "/v1/subscribers/"+sub, map[string]any{"subscriberName": "x"}), 500, "")
	expect(t, h.sl("GET", "/v1/subscribers", nil), 500, "")
	expect(t, h.sl("GET", "/v1/datalakes", nil), 500, "")
	expect(t, h.sl("POST", "/v1/tags/"+url.PathEscape(slLakeEast), map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}), 500, "")
	expect(t, h.sl("PUT", "/v1/datalake", slLakeInput(slEast)), 500, "")
	if after := slDump(t, h); after != before {
		t.Fatalf("failed requests changed damaged state")
	}
}

func TestSecurityLakeOperationsAreAtomicUnderStorageFaults(t *testing.T) {
	call := func(e *Engine, ctx context.Context, method, path string, input any) (int, string) {
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
		sign(req, "securitylake", slEast)
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, req)
		return recorder.Code, recorder.Body.String()
	}
	type step struct{ method, path string }
	ops := map[string]func(sub string) (step, any){
		"CreateDataLake": func(string) (step, any) {
			return step{"POST", "/v1/datalake"}, map[string]any{"configurations": []any{map[string]any{"region": slEast}, map[string]any{"region": slTokyo}}, "metaStoreManagerRoleArn": slRole, "tags": []any{map[string]any{"key": "k", "value": "v"}}}
		},
		"UpdateDataLake": func(string) (step, any) { return step{"PUT", "/v1/datalake"}, slLakeInput(slEast) },
		"DeleteDataLake": func(string) (step, any) {
			return step{"POST", "/v1/datalake/delete"}, map[string]any{"regions": []any{slEast}}
		},
		"ListDataLakes": func(string) (step, any) { return step{"GET", "/v1/datalakes"}, nil },
		"CreateAwsLogSource": func(string) (step, any) {
			return step{"POST", "/v1/datalake/logsources/aws"}, map[string]any{"sources": []any{map[string]any{"sourceName": "WAF", "regions": []any{slEast}}}}
		},
		"DeleteAwsLogSource": func(string) (step, any) {
			return step{"POST", "/v1/datalake/logsources/aws/delete"}, map[string]any{"sources": []any{map[string]any{"sourceName": "ROUTE53", "regions": []any{slEast}}}}
		},
		"CreateCustomLogSource": func(string) (step, any) {
			return step{"POST", "/v1/datalake/logsources/custom"}, slCustomInput("other")
		},
		"DeleteCustomLogSource": func(string) (step, any) { return step{"DELETE", "/v1/datalake/logsources/custom/app"}, nil },
		"GetDataLakeSources":    func(string) (step, any) { return step{"POST", "/v1/datalake/sources"}, map[string]any{} },
		"ListLogSources":        func(string) (step, any) { return step{"POST", "/v1/datalake/logsources/list"}, map[string]any{} },
		"CreateSubscriber": func(string) (step, any) {
			return step{"POST", "/v1/subscribers"}, slSubscriberInput("new", slAws("ROUTE53"), slCustom("app"))
		},
		"GetSubscriber": func(sub string) (step, any) { return step{"GET", "/v1/subscribers/" + sub}, nil },
		"UpdateSubscriber": func(sub string) (step, any) {
			return step{"PUT", "/v1/subscribers/" + sub}, map[string]any{"sources": []any{slCustom("app")}}
		},
		"DeleteSubscriber": func(sub string) (step, any) { return step{"DELETE", "/v1/subscribers/" + sub}, nil },
		"ListSubscribers":  func(string) (step, any) { return step{"GET", "/v1/subscribers"}, nil },
		"TagResource": func(sub string) (step, any) {
			return step{"POST", "/v1/tags/" + url.PathEscape("arn:aws:securitylake:us-east-1:000000000000:subscriber/"+sub)}, map[string]any{"tags": []any{map[string]any{"key": "k", "value": "v"}}}
		},
		"ListTagsForResource": func(string) (step, any) { return step{"GET", "/v1/tags/" + url.PathEscape(slLakeEast)}, nil },
	}
	for name, op := range ops {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			e, err := New(db, Config{Regions: []string{slEast, slTokyo}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{securityLake})
			if err != nil {
				t.Fatal(err)
			}
			for _, prep := range []struct {
				step
				input any
			}{
				{step{"POST", "/v1/datalake"}, slLakeInput(slEast)},
				{step{"POST", "/v1/datalake/logsources/aws"}, map[string]any{"sources": []any{map[string]any{"sourceName": "ROUTE53", "regions": []any{slEast}}}}},
				{step{"POST", "/v1/datalake/logsources/custom"}, slCustomInput("app")},
			} {
				if code, body := call(e, context.Background(), prep.method, prep.path, prep.input); code != 200 {
					t.Fatal(code, body)
				}
			}
			code, body := call(e, context.Background(), "POST", "/v1/subscribers", slSubscriberInput("old", slAws("ROUTE53")))
			if code != 200 {
				t.Fatal(code, body)
			}
			var created struct {
				Subscriber struct {
					SubscriberID string `json:"subscriberId"`
				}
			}
			_ = json.Unmarshal([]byte(body), &created)
			s, input := op(created.Subscriber.SubscriberID)
			return func(ctx context.Context) error {
				if code, body := call(e, ctx, s.method, s.path, input); code != 200 {
					return fmt.Errorf("%s: %d %s", name, code, body)
				}
				return nil
			}
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}

func TestSecurityLakeTagsFollowTheUserGuide(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	sub := h.slSubscriber("reader")
	subPath := "/v1/tags/" + url.PathEscape("arn:aws:securitylake:us-east-1:000000000000:subscriber/"+sub)
	lakePath := "/v1/tags/" + url.PathEscape(slLakeEast)
	tag := func(key, value string) []any { return []any{map[string]any{"key": key, "value": value}} }
	withTags := func(in map[string]any, tags []any) map[string]any {
		in["tags"] = tags
		return in
	}
	// The aws: prefix is reserved in keys and values, and only letters,
	// numbers, spaces and _ . : / = + - @ are allowed.
	for _, tags := range [][]any{tag("aws:x", "v"), tag("AWS:x", "v"), tag("k", "aws:v"), tag("a*b", "v"), tag("k", "v#"), tag("k", "v!")} {
		before := slDump(t, h)
		expect(t, h.sl("PUT", "/v1/datalake", withTags(slLakeInput(slEast), tags)), 400, "BadRequestException")
		expect(t, h.sl("POST", "/v1/datalake", withTags(slLakeInput(slEast), tags)), 400, "BadRequestException")
		expect(t, h.sl("POST", "/v1/subscribers", withTags(slSubscriberInput("tagged"), tags)), 400, "BadRequestException")
		expect(t, h.sl("POST", lakePath, map[string]any{"tags": tags}), 400, "BadRequestException")
		expect(t, h.sl("POST", subPath, map[string]any{"tags": tags}), 400, "BadRequestException")
		if after := slDump(t, h); after != before {
			t.Fatalf("refused tags %v changed state", tags)
		}
	}
	expect(t, h.sl("POST", subPath, map[string]any{"tags": tag("Team Säkerhet_1.2:/=+-@", "a ws:ok 東京")}), 200, "")
	r := h.sl("GET", subPath, nil)
	expect(t, r, 200, "")
	if got := r.body["tags"]; !reflect.DeepEqual(got, tag("Team Säkerhet_1.2:/=+-@", "a ws:ok 東京")) {
		t.Fatalf("tags = %v", got)
	}
}

func TestSecurityLakeCreateSubscriberChecksTagResource(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	tagged := slSubscriberInput("tagged")
	tagged["tags"] = []any{map[string]any{"key": "k", "value": "v"}}
	var calls []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		calls = append(calls, action+" "+resource)
		if action == "securitylake:TagResource" {
			return "explicit-deny", nil
		}
		return "allowed", nil
	}
	before := slDump(t, h)
	expect(t, h.sl("POST", "/v1/subscribers", tagged), 403, "AccessDeniedException")
	if after := slDump(t, h); after != before {
		t.Fatal("a subscriber refused TagResource changed state")
	}
	if len(calls) != 2 || calls[0] != "securitylake:CreateSubscriber *" ||
		!strings.HasPrefix(calls[1], "securitylake:TagResource arn:aws:securitylake:us-east-1:000000000000:subscriber/") {
		t.Fatalf("checks = %v", calls)
	}
	// Without tags no TagResource check happens and the create succeeds.
	calls = nil
	expect(t, h.sl("POST", "/v1/subscribers", slSubscriberInput("plain")), 200, "")
	if !reflect.DeepEqual(calls, []string{"securitylake:CreateSubscriber *"}) {
		t.Fatalf("checks = %v", calls)
	}
}

func TestSecurityLakeRefusesUnservedRegionsAndTooManySources(t *testing.T) {
	h := slHarness(t)
	h.slLake(slEast)
	sub := h.slSubscriber("reader")
	before := slDump(t, h)
	expect(t, h.slAwsSource("ROUTE53", "", "ap-south-2"), 400, "BadRequestException")
	var sources []any
	for i := range slSubscriberSourceQuota + 1 {
		sources = append(sources, slCustom(fmt.Sprintf("app%d", i)))
	}
	expect(t, h.sl("PUT", "/v1/subscribers/"+sub, map[string]any{"sources": sources}), 400, "BadRequestException")
	if after := slDump(t, h); after != before {
		t.Fatal("a refused call changed state")
	}
}

// The internal failure paths below cannot be reached over the wire; they are
// exercised directly so a regression in them is still seen.
func TestSecurityLakeInternalFailures(t *testing.T) {
	h := slHarness(t)
	if err := slCheckText(map[string]any{"bad\x01key": "v"}); err == nil {
		t.Fatal("a control character in a map key was accepted")
	}
	var b *binding
	for _, candidate := range h.engine.bindings {
		if candidate.spec.Model == "securitylake" {
			b = candidate
		}
	}
	official := b.model.Operations["GetSubscriber"]
	ctx, cancel := context.WithCancel(context.Background())
	q := &request{e: h.engine, b: b, official: official, ctx: ctx}
	// The request ends while the write runs: nothing is committed.
	err := q.slTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO aws_securitylake_lakes(region,document,tags,created,updated) VALUES('x','{}','{}','','')"); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("slTx after cancel = %v", err)
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_securitylake_lakes").Scan(&count); err != nil || count != 0 {
		t.Fatalf("lakes = %d, %v", count, err)
	}
	// An ended request starts no transaction.
	if err := q.slTx(func(*sql.Tx) error { t.Fatal("change ran"); return nil }); err == nil {
		t.Fatal("slTx on an ended request succeeded")
	}
	q.ctx = context.Background()
	if _, err := q.slOutput(map[string]any{"subscriber": make(chan int)}); err == nil {
		t.Fatal("an unencodable output was accepted")
	}
}
