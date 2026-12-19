package server

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
)

func reAuth(service, region string) string {
	return "AWS4-HMAC-SHA256 Credential=TCSIM/20261213/" + region + "/" + service + "/aws4_request, SignedHeaders=host, Signature=0"
}

func reCall(t *testing.T, s *httptest.Server, region, op, body string, want int) map[string]any {
	t.Helper()
	raw := status(t, s, "POST", "/"+op, body, want, map[string]string{"Authorization": reAuth("resource-explorer-2", region), "Content-Type": "application/json"})
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(string(raw))
		}
	}
	return out
}

func reJSON(t *testing.T, s *httptest.Server, service, region, version, target, body string) map[string]any {
	t.Helper()
	raw := status(t, s, "POST", "/", body, 200, map[string]string{"Authorization": reAuth(service, region), "Content-Type": "application/x-amz-json-" + version, "X-Amz-Target": target})
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(string(raw))
		}
	}
	return out
}

func reQuery(t *testing.T, s *httptest.Server, service, region string, form url.Values) {
	t.Helper()
	status(t, s, "POST", "/", form.Encode(), 200, map[string]string{"Authorization": reAuth(service, region), "Content-Type": "application/x-www-form-urlencoded"})
}

// reSearchAll follows NextToken and returns every ARN with its Region, type
// and tags, in the order the pages report them.
func reSearchAll(t *testing.T, s *httptest.Server, region, query string, page int) ([]map[string]any, int) {
	t.Helper()
	var out []map[string]any
	token, pages := "", 0
	for {
		input := map[string]any{"QueryString": query, "MaxResults": page}
		if token != "" {
			input["NextToken"] = token
		}
		body, _ := json.Marshal(input)
		result := reCall(t, s, region, "Search", string(body), 200)
		pages++
		for _, item := range result["Resources"].([]any) {
			out = append(out, item.(map[string]any))
		}
		next, _ := result["NextToken"].(string)
		if next == "" {
			return out, pages
		}
		token = next
	}
}

func reARNs(items []map[string]any) []string {
	var arns []string
	for _, item := range items {
		arns = append(arns, item["Arn"].(string))
	}
	return arns
}

// Resource Explorer reports the resources of the native stores (S3, DynamoDB,
// IAM, EC2, SQS, KMS, CloudWatch Logs, Systems Manager) of the same process,
// from the state at request time, with the Region rules of the index.
func TestResourceExplorerSearchReportsNativeStoreInventory(t *testing.T) {
	s := instance(t)
	for _, region := range []string{"us-east-1", "us-west-2"} {
		reCall(t, s, region, "CreateIndex", `{}`, 200)
		view := reCall(t, s, region, "CreateView", `{"ViewName":"all","IncludedProperties":[{"Name":"tags"}]}`, 200)["View"].(map[string]any)
		reCall(t, s, region, "AssociateDefaultView", `{"ViewArn":"`+view["ViewArn"].(string)+`"}`, 200)
	}
	// S3: one bucket in each Region, one tagged.
	status(t, s, "PUT", "/inventory-east", "", 200, nil)
	tagging := `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>env</Key><Value>prod</Value></Tag></TagSet></Tagging>`
	status(t, s, "PUT", "/inventory-east?tagging", tagging, 200, tagChecksum(tagging))
	status(t, s, "PUT", "/inventory-west", `<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>us-west-2</LocationConstraint></CreateBucketConfiguration>`, 200,
		map[string]string{"Authorization": reAuth("s3", "us-west-2")})
	reJSON(t, s, "dynamodb", "us-east-1", "1.0", "DynamoDB_20120810.CreateTable", `{"TableName":"orders","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST"}`)
	reJSON(t, s, "sqs", "us-west-2", "1.0", "AmazonSQS.CreateQueue", `{"QueueName":"jobs"}`)
	key := reJSON(t, s, "kms", "us-east-1", "1.1", "TrentService.CreateKey", `{}`)["KeyMetadata"].(map[string]any)["Arn"].(string)
	reJSON(t, s, "logs", "us-east-1", "1.1", "Logs_20140328.CreateLogGroup", `{"logGroupName":"/app/web"}`)
	reJSON(t, s, "ssm", "us-east-1", "1.1", "AmazonSSM.PutParameter", `{"Name":"/app/db/host","Value":"local","Type":"String"}`)
	reQuery(t, s, "iam", "us-east-1", url.Values{"Action": {"CreateRole"}, "Version": {"2010-05-08"}, "RoleName": {"inventory-role"},
		"AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`}})

	want := map[string][3]string{
		"arn:aws:s3:::inventory-east":                          {"s3:bucket", "us-east-1", "env=prod"},
		"arn:aws:s3:::inventory-west":                          {"s3:bucket", "us-west-2", ""},
		"arn:aws:dynamodb:us-east-1:000000000000:table/orders": {"dynamodb:table", "us-east-1", ""},
		"arn:aws:sqs:us-west-2:000000000000:jobs":              {"sqs:queue", "us-west-2", ""},
		key: {"kms:key", "us-east-1", ""},
		"arn:aws:logs:us-east-1:000000000000:log-group:/app/web":   {"logs:log-group", "us-east-1", ""},
		"arn:aws:ssm:us-east-1:000000000000:parameter/app/db/host": {"ssm:parameter", "us-east-1", ""},
		"arn:aws:iam::000000000000:role/inventory-role":            {"iam:role", "global", ""},
	}
	native := func(region string) map[string][3]string {
		items, _ := reSearchAll(t, s, region, "-service:resource-explorer-2", 100)
		got := map[string][3]string{}
		for _, item := range items {
			tags := ""
			if properties, ok := item["Properties"].([]any); ok {
				for _, tag := range properties[0].(map[string]any)["Data"].([]any) {
					tags += tag.(map[string]any)["Key"].(string) + "=" + tag.(map[string]any)["Value"].(string)
				}
			}
			if item["OwningAccountId"] != "000000000000" {
				t.Fatalf("owning account: %v", item)
			}
			got[item["Arn"].(string)] = [3]string{item["ResourceType"].(string), item["Region"].(string), tags}
		}
		return got
	}
	// A local index reports its own Region and global resources only.
	east := native("us-east-1")
	for arn, w := range want {
		if w[1] == "us-west-2" {
			if _, ok := east[arn]; ok {
				t.Fatalf("a local us-east-1 index reported %s of us-west-2", arn)
			}
		} else if east[arn] != w {
			t.Fatalf("%s: want %v got %v (all %v)", arn, w, east[arn], east)
		}
	}
	if len(east) != 6 {
		t.Fatalf("local index reported %d native resources: %v", len(east), east)
	}
	// An aggregator reports every Region that has an index.
	reCall(t, s, "us-east-1", "UpdateIndexType", `{"Arn":"`+reCall(t, s, "us-east-1", "GetIndex", "", 200)["Arn"].(string)+`","Type":"AGGREGATOR"}`, 200)
	if all := native("us-east-1"); len(all) != len(want) {
		t.Fatalf("aggregator: want %d got %v", len(want), all)
	} else {
		for arn, w := range want {
			if all[arn] != w {
				t.Fatalf("%s: want %v got %v", arn, w, all[arn])
			}
		}
	}
	// Query filters apply to native resources.
	if items, _ := reSearchAll(t, s, "us-east-1", "tag:env=prod", 100); len(items) != 1 || items[0]["Arn"] != "arn:aws:s3:::inventory-east" {
		t.Fatalf("tag filter: %v", items)
	}
	if items, _ := reSearchAll(t, s, "us-east-1", "resourcetype:s3:bucket region:us-west-2", 100); len(items) != 1 || items[0]["Arn"] != "arn:aws:s3:::inventory-west" {
		t.Fatalf("type and Region filter: %v", items)
	}
	if items, _ := reSearchAll(t, s, "us-east-1", "region:global", 100); len(items) != 1 || items[0]["Arn"] != "arn:aws:iam::000000000000:role/inventory-role" {
		t.Fatalf("global filter: %v", items)
	}
	// Pages of one item cross from the catalog rows (indexes and views) to
	// the native resources without a repeat or a gap.
	all, _ := reSearchAll(t, s, "us-east-1", "", 100)
	paged, pages := reSearchAll(t, s, "us-east-1", "", 1)
	if pages != len(all) || strings.Join(reARNs(paged), " ") != strings.Join(reARNs(all), " ") {
		t.Fatalf("pages %d: %v\nwant %v", pages, reARNs(paged), reARNs(all))
	}
	nativeOrder := reARNs(all)[4:]
	if !sort.StringsAreSorted(nativeOrder) || strings.HasPrefix(nativeOrder[0], "arn:aws:resource-explorer-2:") {
		t.Fatalf("catalog rows come first, then native resources in ARN order: %v", reARNs(all))
	}
	// A deleted native resource disappears at once.
	status(t, s, "DELETE", "/inventory-east", "", 204, nil)
	if items, _ := reSearchAll(t, s, "us-east-1", "id:arn:aws:s3:::inventory-east", 100); len(items) != 0 {
		t.Fatalf("deleted bucket still reported: %v", items)
	}
	// The native types are listed as supported.
	types := map[string]bool{}
	token := ""
	for {
		body := `{}`
		if token != "" {
			body = `{"NextToken":"` + token + `"}`
		}
		out := reCall(t, s, "us-east-1", "ListSupportedResourceTypes", body, 200)
		for _, item := range out["ResourceTypes"].([]any) {
			types[item.(map[string]any)["ResourceType"].(string)] = true
		}
		if token, _ = out["NextToken"].(string); token == "" {
			break
		}
	}
	for _, id := range []string{"s3:bucket", "dynamodb:table", "iam:role", "ec2:vpc", "lambda:function", "wafv2:webacl", "elasticloadbalancing:loadbalancer/app"} {
		if !types[id] {
			t.Fatalf("ListSupportedResourceTypes misses %s", id)
		}
	}
	// A native-phase token is bound to its query.
	first := reCall(t, s, "us-east-1", "Search", `{"QueryString":"service:sqs,s3","MaxResults":1}`, 200)
	reCall(t, s, "us-east-1", "Search", `{"QueryString":"service:sqs","MaxResults":1,"NextToken":"`+first["NextToken"].(string)+`"}`, 400)
}
