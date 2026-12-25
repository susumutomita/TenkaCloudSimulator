package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const qsARNPrefix = "arn:aws:quicksight:us-east-1:000000000000:"

// Each operation checks exactly the actions the service authorization
// reference lists, and a denial of any of them changes nothing.
func TestQuickSightAuthorizationAllowDenyAndExplicitDeny(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		path     string
		body     func(s *qsTest) any
		action   string
		resource string
		status   int
	}{
		{"create data source", "POST", "/data-sources", func(*qsTest) any { return qsSourceBody("other", "manifest.json") }, "quicksight:CreateDataSource", "*", 401},
		{"describe data source", "GET", "/data-sources/orders", nil, "quicksight:DescribeDataSource", qsARNPrefix + "datasource/orders", 401},
		{"update data source", "PUT", "/data-sources/orders", func(*qsTest) any {
			b := qsSourceBody("orders", "manifest.json")
			delete(b, "DataSourceId")
			delete(b, "Type")
			return b
		}, "quicksight:UpdateDataSource", qsARNPrefix + "datasource/orders", 401},
		{"delete data source", "DELETE", "/data-sources/orders", nil, "quicksight:DeleteDataSource", qsARNPrefix + "datasource/orders", 401},
		{"list data sources", "GET", "/data-sources", nil, "quicksight:ListDataSources", "*", 401},
		{"create data set", "POST", "/data-sets", func(*qsTest) any { return qsSetBody("other", "orders", "region", "amount") }, "quicksight:CreateDataSet", qsARNPrefix + "datasource/orders", 401},
		{"create data set pass", "POST", "/data-sets", func(*qsTest) any { return qsSetBody("other", "orders", "region", "amount") }, "quicksight:PassDataSource", qsARNPrefix + "datasource/orders", 401},
		{"create data set s3", "POST", "/data-sets", func(*qsTest) any { return qsSetBody("other", "orders", "region", "amount") }, "s3:GetObject", "arn:aws:s3:::sales/b.csv", 0},
		{"update data set", "PUT", "/data-sets/sales", func(*qsTest) any { return qsUpdateSetBody("sales", "orders", "region", "amount") }, "quicksight:UpdateDataSet", qsARNPrefix + "dataset/sales", 401},
		{"update data set source", "PUT", "/data-sets/sales", func(*qsTest) any { return qsUpdateSetBody("sales", "orders", "region", "amount") }, "quicksight:UpdateDataSet", qsARNPrefix + "datasource/orders", 401},
		{"update data set pass", "PUT", "/data-sets/sales", func(*qsTest) any { return qsUpdateSetBody("sales", "orders", "region", "amount") }, "quicksight:PassDataSource", qsARNPrefix + "datasource/orders", 401},
		{"describe data set", "GET", "/data-sets/sales", nil, "quicksight:DescribeDataSet", qsARNPrefix + "dataset/sales", 401},
		{"list data sets", "GET", "/data-sets", nil, "quicksight:ListDataSets", "*", 401},
		{"delete data set", "DELETE", "/data-sets/sales", nil, "quicksight:DeleteDataSet", qsARNPrefix + "dataset/sales", 401},
		{"create ingestion", "PUT", "/data-sets/sales/ingestions/i2", func(*qsTest) any { return map[string]any{} }, "quicksight:CreateIngestion", qsARNPrefix + "dataset/sales/ingestion/i2", 401},
		{"describe ingestion", "GET", "/data-sets/sales/ingestions/i1", nil, "quicksight:DescribeIngestion", qsARNPrefix + "dataset/sales/ingestion/i1", 401},
		{"list ingestions", "GET", "/data-sets/sales/ingestions", nil, "quicksight:ListIngestions", "*", 401},
		{"create group", "POST", "/namespaces/default/groups", func(*qsTest) any { return map[string]any{"GroupName": "g2"} }, "quicksight:CreateGroup", qsARNPrefix + "group/default/g2", 401},
		{"describe group", "GET", "/namespaces/default/groups/team", nil, "quicksight:DescribeGroup", qsARNPrefix + "group/default/team", 401},
		{"list groups", "GET", "/namespaces/default/groups", nil, "quicksight:ListGroups", "*", 401},
		{"delete group", "DELETE", "/namespaces/default/groups/team", nil, "quicksight:DeleteGroup", qsARNPrefix + "group/default/team", 401},
		{"create analysis", "POST", "/analyses/a2", func(*qsTest) any {
			return map[string]any{"Name": "A", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:CreateAnalysis", qsARNPrefix + "analysis/a2", 0},
		{"create analysis pass", "POST", "/analyses/a2", func(*qsTest) any {
			return map[string]any{"Name": "A", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:PassDataSet", qsARNPrefix + "dataset/sales", 0},
		{"update analysis", "PUT", "/analyses/a1", func(*qsTest) any {
			return map[string]any{"Name": "A", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:UpdateAnalysis", qsARNPrefix + "analysis/a1", 0},
		{"describe analysis", "GET", "/analyses/a1", nil, "quicksight:DescribeAnalysis", qsARNPrefix + "analysis/a1", 401},
		{"describe analysis definition", "GET", "/analyses/a1/definition", nil, "quicksight:DescribeAnalysis", qsARNPrefix + "analysis/a1", 401},
		{"list analyses", "GET", "/analyses", nil, "quicksight:ListAnalyses", "*", 0},
		{"delete analysis", "DELETE", "/analyses/a1", nil, "quicksight:DeleteAnalysis", qsARNPrefix + "analysis/a1", 0},
		{"restore analysis", "POST", "/restore/analyses/a1", nil, "quicksight:RestoreAnalysis", qsARNPrefix + "analysis/a1", 0},
		{"create dashboard", "POST", "/dashboards/d2", func(*qsTest) any {
			return map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:CreateDashboard", qsARNPrefix + "dashboard/d2", 0},
		{"create dashboard pass", "POST", "/dashboards/d2", func(*qsTest) any {
			return map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:PassDataSet", qsARNPrefix + "dataset/sales", 0},
		{"update dashboard", "PUT", "/dashboards/d1", func(*qsTest) any {
			return map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:UpdateDashboard", qsARNPrefix + "dashboard/d1", 0},
		{"update dashboard pass", "PUT", "/dashboards/d1", func(*qsTest) any {
			return map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}
		}, "quicksight:PassDataSet", qsARNPrefix + "dataset/sales", 0},
		{"describe dashboard", "GET", "/dashboards/d1", nil, "quicksight:DescribeDashboard", qsARNPrefix + "dashboard/d1", 401},
		{"describe dashboard definition", "GET", "/dashboards/d1/definition", nil, "quicksight:DescribeDashboard", qsARNPrefix + "dashboard/d1", 401},
		{"list dashboards", "GET", "/dashboards", nil, "quicksight:ListDashboards", "*", 0},
		{"list dashboard versions", "GET", "/dashboards/d1/versions", nil, "quicksight:ListDashboardVersions", qsARNPrefix + "dashboard/d1", 0},
		{"publish version", "PUT", "/dashboards/d1/versions/1", nil, "quicksight:UpdateDashboardPublishedVersion", qsARNPrefix + "dashboard/d1", 0},
		{"delete dashboard", "DELETE", "/dashboards/d1", nil, "quicksight:DeleteDashboard", qsARNPrefix + "dashboard/d1", 0},
		{"describe permissions", "GET", "/dashboards/d1/permissions", nil, "quicksight:DescribeDashboardPermissions", qsARNPrefix + "dashboard/d1", 0},
		{"update permissions", "PUT", "/dashboards/d1/permissions", func(s *qsTest) any {
			return map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}
		}, "quicksight:UpdateDashboardPermissions", qsARNPrefix + "dashboard/d1", 0},
		{"search dashboards", "POST", "/search/dashboards", func(*qsTest) any {
			return map[string]any{"Filters": []any{map[string]any{"Operator": "StringLike", "Name": "DASHBOARD_NAME", "Value": "D"}}}
		}, "quicksight:SearchDashboards", "*", 0},
	}
	for _, c := range cases {
		for _, decision := range []string{"implicitDeny", "explicit-deny", "allowed"} {
			t.Run(c.name+"/"+decision, func(t *testing.T) {
				s := newQSTest(t)
				s.seed()
				s.group("team")
				expect(t, s.call("PUT", "/data-sets/sales/ingestions/i1", map[string]any{}), 200, "")
				def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
				expect(t, s.call("POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}), 200, "")
				expect(t, s.call("POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}), 200, "")
				if c.method == "POST" && c.path == "/restore/analyses/a1" {
					expect(t, s.call("DELETE", "/analyses/a1", nil), 200, "")
				}
				before := s.dump()
				s.policy.mu.Lock()
				s.policy.calls = nil
				s.policy.mu.Unlock()
				s.decide[c.action+" "+c.resource] = decision
				var body any
				if c.body != nil {
					body = c.body(s)
				}
				r := s.call(c.method, c.path, body)
				checked := false
				for _, call := range s.policy.calls {
					checked = checked || strings.HasSuffix(call, " "+c.action+" "+c.resource)
				}
				if !checked {
					t.Fatalf("%s on %s was not evaluated: %v", c.action, c.resource, s.policy.calls)
				}
				if decision == "allowed" {
					if r.status != 200 {
						t.Fatalf("allowed: %d %s", r.status, r.raw)
					}
					return
				}
				if c.action == "s3:GetObject" {
					// A denied read fails the ingestion, not the request.
					expect(t, r, 200, "")
					got := s.call("GET", "/data-sets/other/ingestions", nil).body["Ingestions"].([]any)[0].(map[string]any)
					if got["IngestionStatus"] != "FAILED" || got["ErrorInfo"].(map[string]any)["Type"] != "PERMISSION_DENIED" {
						t.Fatalf("denied read %v", got)
					}
					return
				}
				if r.code() != "AccessDeniedException" || r.status != 401 {
					t.Fatalf("denied: %d %s", r.status, r.raw)
				}
				if after := s.dump(); after != before {
					t.Fatalf("a denied call changed state:\n%s\n%s", before, after)
				}
			})
		}
	}
}

// AccessDeniedException is HTTP 401 where the operation models it.
func TestQuickSightAccessDeniedStatusFollowsTheModel(t *testing.T) {
	s := newQSTest(t)
	s.decide["quicksight:DescribeDataSource"] = "explicit-deny"
	expect(t, s.call("GET", "/data-sources/missing", nil), 401, "AccessDeniedException")
	// A denied caller learns nothing about whether the resource exists.
	s.seed()
	expect(t, s.call("GET", "/data-sources/orders", nil), 401, "AccessDeniedException")
}

func TestQuickSightRefusesUnsupportedInputWithoutSideEffects(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	s.group("team")
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "region")
	expect(t, s.call("POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}), 200, "")
	expect(t, s.call("POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}), 200, "")
	before := s.dump()
	source := func(mutate func(map[string]any)) map[string]any {
		b := qsSourceBody("x", "manifest.json")
		mutate(b)
		return b
	}
	set := func(mutate func(map[string]any)) map[string]any {
		b := qsSetBody("x", "orders", "region", "amount")
		mutate(b)
		return b
	}
	s3source := func(b map[string]any) map[string]any {
		return b["PhysicalTableMap"].(map[string]any)["orders"].(map[string]any)["S3Source"].(map[string]any)
	}
	cases := []struct {
		name, method, path string
		body               any
		status             int
		code               string
	}{
		{"athena source", "POST", "/data-sources", source(func(b map[string]any) { b["Type"] = "ATHENA" }), 400, "InvalidParameterValueException"},
		{"athena parameters", "POST", "/data-sources", source(func(b map[string]any) {
			b["DataSourceParameters"] = map[string]any{"AthenaParameters": map[string]any{"WorkGroup": "w"}}
		}), 400, "InvalidParameterValueException"},
		{"no parameters", "POST", "/data-sources", source(func(b map[string]any) { delete(b, "DataSourceParameters") }), 400, "InvalidParameterValueException"},
		{"role", "POST", "/data-sources", source(func(b map[string]any) {
			b["DataSourceParameters"].(map[string]any)["S3Parameters"].(map[string]any)["RoleArn"] = "arn:aws:iam::000000000000:role/quicksight"
		}), 400, "InvalidParameterValueException"},
		{"tags", "POST", "/data-sources", source(func(b map[string]any) { b["Tags"] = []any{map[string]any{"Key": "k", "Value": "v"}} }), 400, "InvalidParameterValueException"},
		{"source id slash", "POST", "/data-sources", source(func(b map[string]any) { b["DataSourceId"] = "a/b" }), 400, "InvalidParameterValueException"},
		{"source id nul", "POST", "/data-sources", source(func(b map[string]any) { b["DataSourceId"] = "a\x00" }), 400, "InvalidParameterValueException"},
		{"source name nul", "POST", "/data-sources", source(func(b map[string]any) { b["Name"] = "a\x00b" }), 400, "InvalidParameterValueException"},
		{"bad bucket", "POST", "/data-sources", source(func(b map[string]any) {
			b["DataSourceParameters"].(map[string]any)["S3Parameters"].(map[string]any)["ManifestFileLocation"].(map[string]any)["Bucket"] = "Bad_Bucket"
		}), 400, "InvalidParameterValueException"},
		{"key control", "POST", "/data-sources", source(func(b map[string]any) {
			b["DataSourceParameters"].(map[string]any)["S3Parameters"].(map[string]any)["ManifestFileLocation"].(map[string]any)["Key"] = "a\nb"
		}), 400, "InvalidParameterValueException"},
		{"duplicate source", "POST", "/data-sources", qsSourceBody("orders", "manifest.json"), 409, "ResourceExistsException"},
		{"direct query", "POST", "/data-sets", set(func(b map[string]any) { b["ImportMode"] = "DIRECT_QUERY" }), 400, "InvalidParameterValueException"},
		{"logical table", "POST", "/data-sets", set(func(b map[string]any) {
			b["LogicalTableMap"] = map[string]any{"l": map[string]any{"Alias": "a", "Source": map[string]any{"PhysicalTableId": "orders"}}}
		}), 400, "InvalidParameterValueException"},
		{"two tables", "POST", "/data-sets", set(func(b map[string]any) {
			b["PhysicalTableMap"].(map[string]any)["second"] = b["PhysicalTableMap"].(map[string]any)["orders"]
		}), 400, "InvalidParameterValueException"},
		{"relational table", "POST", "/data-sets", set(func(b map[string]any) {
			b["PhysicalTableMap"] = map[string]any{"t": map[string]any{"RelationalTable": map[string]any{"DataSourceArn": qsARNPrefix + "datasource/orders", "Name": "t", "InputColumns": []any{map[string]any{"Name": "c", "Type": "STRING"}}}}}
		}), 400, "InvalidParameterValueException"},
		{"integer column", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["InputColumns"] = []any{map[string]any{"Name": "n", "Type": "INTEGER"}}
		}), 400, "InvalidParameterValueException"},
		{"subtype", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["InputColumns"] = []any{map[string]any{"Name": "n", "Type": "STRING", "SubType": "FLOAT"}}
		}), 400, "InvalidParameterValueException"},
		{"no columns", "POST", "/data-sets", set(func(b map[string]any) { s3source(b)["InputColumns"] = []any{} }), 400, "InvalidParameterValueException"},
		{"duplicate column", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["InputColumns"] = []any{map[string]any{"Name": "n", "Type": "STRING"}, map[string]any{"Name": "n", "Type": "STRING"}}
		}), 400, "InvalidParameterValueException"},
		{"long column", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["InputColumns"] = []any{map[string]any{"Name": strings.Repeat("c", 128), "Type": "STRING"}}
		}), 400, "InvalidParameterValueException"},
		{"column control", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["InputColumns"] = []any{map[string]any{"Name": "c\x01", "Type": "STRING"}}
		}), 400, "InvalidParameterValueException"},
		{"xlsx", "POST", "/data-sets", set(func(b map[string]any) { s3source(b)["UploadSettings"] = map[string]any{"Format": "XLSX"} }), 400, "InvalidParameterValueException"},
		{"single quote", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["UploadSettings"] = map[string]any{"TextQualifier": "SINGLE_QUOTE"}
		}), 400, "InvalidParameterValueException"},
		{"quote delimiter", "POST", "/data-sets", set(func(b map[string]any) { s3source(b)["UploadSettings"] = map[string]any{"Delimiter": `"`} }), 400, "InvalidParameterValueException"},
		{"control delimiter", "POST", "/data-sets", set(func(b map[string]any) { s3source(b)["UploadSettings"] = map[string]any{"Delimiter": "\x01"} }), 400, "InvalidParameterValueException"},
		{"cell range", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["UploadSettings"] = map[string]any{"CustomCellAddressRange": "A1:B2"}
		}), 400, "InvalidParameterValueException"},
		{"long data set id", "POST", "/data-sets", set(func(b map[string]any) { b["DataSetId"] = strings.Repeat("d", 97) }), 400, "InvalidParameterValueException"},
		{"missing source", "POST", "/data-sets", qsSetBody("x", "missing", "c"), 404, "ResourceNotFoundException"},
		{"source of another region", "POST", "/data-sets", set(func(b map[string]any) {
			s3source(b)["DataSourceArn"] = "arn:aws:quicksight:ap-northeast-1:000000000000:datasource/orders"
		}), 404, "ResourceNotFoundException"},
		{"duplicate data set", "POST", "/data-sets", qsSetBody("sales", "orders", "c"), 409, "ResourceExistsException"},
		{"update missing set", "PUT", "/data-sets/x", qsUpdateSetBody("x", "orders", "c"), 404, "ResourceNotFoundException"},
		{"incremental refresh", "PUT", "/data-sets/sales/ingestions/i9", map[string]any{"IngestionType": "INCREMENTAL_REFRESH"}, 400, "InvalidParameterValueException"},
		{"ingestion of missing set", "PUT", "/data-sets/x/ingestions/i9", map[string]any{}, 404, "ResourceNotFoundException"},
		{"group outside default", "POST", "/namespaces/finance/groups", map[string]any{"GroupName": "g"}, 400, "InvalidParameterValueException"},
		{"group control", "POST", "/namespaces/default/groups", map[string]any{"GroupName": "g\u0085"}, 400, "InvalidParameterValueException"},
		{"duplicate group", "POST", "/namespaces/default/groups", map[string]any{"GroupName": "team"}, 409, "ResourceExistsException"},
		{"source entity", "POST", "/dashboards/d2", map[string]any{"Name": "D", "SourceEntity": map[string]any{"SourceTemplate": map[string]any{"Arn": qsARNPrefix + "template/t", "DataSetReferences": []any{map[string]any{"DataSetPlaceholder": "p", "DataSetArn": qsARNPrefix + "dataset/sales"}}}}}, 400, "InvalidParameterValueException"},
		{"no definition", "POST", "/dashboards/d2", map[string]any{"Name": "D"}, 400, "InvalidParameterValueException"},
		{"link sharing", "POST", "/dashboards/d2", map[string]any{"Name": "D", "Definition": def, "LinkEntities": []any{qsARNPrefix + "analysis/a1"}}, 400, "InvalidParameterValueException"},
		{"theme", "POST", "/analyses/a2", map[string]any{"Name": "A", "Definition": def, "ThemeArn": qsARNPrefix + "theme/t"}, 400, "InvalidParameterValueException"},
		{"analysis permissions", "POST", "/analyses/a2", map[string]any{"Name": "A", "Definition": def, "Permissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeAnalysis"}}}}, 400, "InvalidParameterValueException"},
		{"unknown column", "POST", "/dashboards/d2", map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "price")}, 400, "InvalidParameterValueException"},
		{"undeclared identifier", "POST", "/analyses/a2", map[string]any{"Name": "A", "Definition": map[string]any{
			"DataSetIdentifierDeclarations": []any{map[string]any{"Identifier": "s", "DataSetArn": qsARNPrefix + "dataset/sales"}},
			"CalculatedFields":              []any{map[string]any{"DataSetIdentifier": "t", "Name": "c", "Expression": "1"}}}}, 400, "InvalidParameterValueException"},
		{"missing data set", "POST", "/dashboards/d2", map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "nothing"}, "")}, 404, "ResourceNotFoundException"},
		{"duplicate identifier", "POST", "/dashboards/d2", map[string]any{"Name": "D", "Definition": map[string]any{"DataSetIdentifierDeclarations": []any{
			map[string]any{"Identifier": "s", "DataSetArn": qsARNPrefix + "dataset/sales"}, map[string]any{"Identifier": "s", "DataSetArn": qsARNPrefix + "dataset/sales"}}}}, 400, "InvalidParameterValueException"},
		{"id with slash", "POST", "/dashboards/a%2Fb", map[string]any{"Name": "D", "Definition": def}, 400, "InvalidParameterValueException"},
		{"dashboard name control", "POST", "/dashboards/d2", map[string]any{"Name": "D\x00", "Definition": def}, 400, "InvalidParameterValueException"},
		{"duplicate dashboard", "POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}, 409, "ResourceExistsException"},
		{"duplicate analysis", "POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}, 409, "ResourceExistsException"},
		{"user principal", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "user/default/ana", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 400, "InvalidParameterValueException"},
		{"namespace principal", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "namespace/default", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 400, "InvalidParameterValueException"},
		{"iam principal", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": "arn:aws:iam::000000000000:root", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 400, "InvalidParameterValueException"},
		{"missing group", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/nobody", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 404, "ResourceNotFoundException"},
		{"group of another region", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": "arn:aws:quicksight:ap-northeast-1:000000000000:group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 404, "ResourceNotFoundException"},
		{"bad action", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"s3:GetObject"}}}}, 400, "InvalidParameterValueException"},
		{"grant and revoke", "PUT", "/dashboards/d1/permissions", map[string]any{
			"GrantPermissions":  []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}},
			"RevokePermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 400, "InvalidParameterValueException"},
		{"link permissions", "PUT", "/dashboards/d1/permissions", map[string]any{"GrantLinkPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 400, "InvalidParameterValueException"},
		{"permissions of missing dashboard", "PUT", "/dashboards/zz/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}, 404, "ResourceNotFoundException"},
		{"user search", "POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringEquals", "Name": "QUICKSIGHT_USER", "Value": qsARNPrefix + "user/default/a"}}}, 400, "InvalidParameterValueException"},
		{"like on owner", "POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringLike", "Name": "QUICKSIGHT_OWNER", "Value": "x"}}}, 400, "InvalidParameterValueException"},
		{"filter without name", "POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringEquals", "Value": "x"}}}, 400, "InvalidParameterValueException"},
		{"two filters", "POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringLike", "Name": "DASHBOARD_NAME", "Value": "x"}, map[string]any{"Operator": "StringLike", "Name": "DASHBOARD_NAME", "Value": "y"}}}, 400, ""},
		{"version and alias", "GET", "/dashboards/d1?version-number=1&alias-name=$LATEST", nil, 400, "InvalidParameterValueException"},
		{"unknown alias", "GET", "/dashboards/d1?alias-name=prod", nil, 404, "ResourceNotFoundException"},
		{"missing version", "GET", "/dashboards/d1?version-number=9", nil, 404, "ResourceNotFoundException"},
		{"publish missing version", "PUT", "/dashboards/d1/versions/9", nil, 404, "ResourceNotFoundException"},
		{"window and force", "DELETE", "/analyses/a1?recovery-window-in-days=7&force-delete-without-recovery=true", nil, 400, "InvalidParameterValueException"},
		{"window too short", "DELETE", "/analyses/a1?recovery-window-in-days=6", nil, 400, "InvalidParameterValueException"},
		{"restore live analysis", "POST", "/restore/analyses/a1", nil, 400, "InvalidParameterValueException"},
		{"restore to folders", "POST", "/restore/analyses/a1?restore-to-folders=true", nil, 400, "InvalidParameterValueException"},
		{"bad token", "GET", "/dashboards?next-token=abc", nil, 400, "InvalidNextTokenException"},
		{"unbound operation", "POST", "/templates/t1", map[string]any{"Name": "t"}, 501, "UnknownOperationException"},
		{"unbound cancel ingestion", "DELETE", "/data-sets/sales/ingestions/x", nil, 501, "UnknownOperationException"},
	}
	for _, c := range cases {
		r := s.call(c.method, c.path, c.body)
		if r.status != c.status || c.code != "" && r.code() != c.code {
			t.Errorf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.raw)
		}
		if !strings.Contains(r.raw, "essage") {
			t.Errorf("%s: no message in %s", c.name, r.raw)
		}
	}
	if after := s.dump(); after != before {
		t.Fatalf("a refused call changed state:\n%s\n%s", before, after)
	}
	expect(t, s.rest("quicksight", "GET", "/accounts/111111111111/dashboards", nil), 400, "")
}

func TestQuickSightIngestionFailuresAreRecordedAndChangeNoRows(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	ingest := func(id string) map[string]any {
		t.Helper()
		expect(t, s.call("PUT", "/data-sets/sales/ingestions/"+id, map[string]any{}), 200, "")
		got := s.call("GET", "/data-sets/sales/ingestions/"+id, nil)
		expect(t, got, 200, "")
		return got.body["Ingestion"].(map[string]any)
	}
	failed := func(id, kind string) {
		t.Helper()
		got := ingest(id)
		info, _ := got["ErrorInfo"].(map[string]any)
		if got["IngestionStatus"] != "FAILED" || info["Type"] != kind || got["RowInfo"] != nil {
			t.Fatalf("%s: %v", id, got)
		}
	}
	rows := func() int64 {
		var n int64
		if err := s.db.QueryRow("SELECT total_rows FROM aws_qs_data_sets").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIPrefixes":["s3://sales/"]}]}`)
	failed("prefix", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}]}]`)
	failed("trailing", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"other":1}`)
	failed("unknown", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["https://sales.s3.amazonaws.com/a.csv"]}]}`)
	failed("https", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":[]}]}`)
	failed("empty", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"format":"JSON"}}`)
	failed("json", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"textqualifier":"'"}}`)
	failed("quote", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"containsHeader":"yes"}}`)
	failed("header", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"delimiter":"ab"}}`)
	failed("delimiter", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"encoding":"UTF-8"}}`)
	failed("setting", "S3_MANIFEST_ERROR")
	s.put("sales", "manifest.json", qsManifestText("s3://sales/missing.csv"))
	failed("missing", "S3_FILE_INACCESSIBLE")
	s.put("sales", "manifest.json", qsManifestText("s3://tokyo/a.csv"))
	s.put("tokyo", "a.csv", "region,amount\nx,1\n")
	failed("region", "S3_FILE_INACCESSIBLE")
	s.put("sales", "big.csv", strings.Repeat("x", qsMaxFile+1))
	s.put("sales", "manifest.json", qsManifestText("s3://sales/big.csv"))
	failed("big", "S3_FILE_INACCESSIBLE")
	many := []string{}
	for i := 0; i <= qsMaxFiles; i++ {
		many = append(many, "s3://sales/a.csv")
	}
	s.put("sales", "manifest.json", qsManifestText(many...))
	failed("many", "DATA_SET_SIZE_LIMIT_EXCEEDED")
	s.put("sales", "c.csv", "region,amount\n\"open,1\n")
	s.put("sales", "manifest.json", qsManifestText("s3://sales/c.csv"))
	failed("quoted", "CUSTOMER_ERROR")
	s.put("sales", "c.csv", "region,amount\nx\x00,1\n")
	failed("nul", "CUSTOMER_ERROR")
	s.put("sales", "c.csv", "region,amount\n\xff,1\n")
	failed("utf8", "CUSTOMER_ERROR")
	if rows() != 3 {
		t.Fatalf("a failed ingestion changed the row count to %d", rows())
	}
	// TSV, a byte order mark, StartFromRow and over-long fields.
	s.put("sales", "c.tsv", "\xef\xbb\xbfskip me\nregion\tamount\nx\t1\ny\t"+strings.Repeat("z", qsMaxField+1)+"\n")
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/c.tsv"]}],"globalUploadSettings":{"format":"TSV"}}`)
	expect(t, s.call("PUT", "/data-sets/sales", map[string]any{"Name": "sales", "ImportMode": "SPICE", "PhysicalTableMap": map[string]any{"orders": map[string]any{"S3Source": map[string]any{
		"DataSourceArn": qsARNPrefix + "datasource/orders", "UploadSettings": map[string]any{"StartFromRow": 2},
		"InputColumns": []any{map[string]any{"Name": "region", "Type": "STRING"}, map[string]any{"Name": "amount", "Type": "STRING"}}}}}}), 200, "")
	if rows() != 1 {
		t.Fatalf("TSV rows %d", rows())
	}
	got := s.call("GET", "/data-sets/sales/ingestions", nil).body["Ingestions"].([]any)
	last := got[len(got)-1].(map[string]any)
	if last["RequestType"] != "EDIT" || qsNum(last["RowInfo"].(map[string]any)["RowsDropped"]) != 1 {
		t.Fatalf("edit ingestion %v", last)
	}
	// No header: every row from the stored StartFromRow 2 on counts (the
	// first of a.csv's three rows is skipped).
	s.put("sales", "manifest.json", `{"fileLocations":[{"URIs":["s3://sales/a.csv"]}],"globalUploadSettings":{"containsHeader":false,"delimiter":","}}`)
	if r := ingest("noheader")["RowInfo"].(map[string]any); qsNum(r["RowsIngested"]) != 2 {
		t.Fatalf("no header %v", r)
	}
	// A deleted data source fails the next ingestion.
	expect(t, s.call("DELETE", "/data-sources/orders", nil), 200, "")
	failed("gone", "DATA_SOURCE_NOT_FOUND")
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/gone", map[string]any{}), 409, "ResourceExistsException")
	// A missing manifest.
	expect(t, s.call("POST", "/data-sources", qsSourceBody("orders", "nothing.json")), 200, "")
	failed("nomanifest", "S3_MANIFEST_ERROR")
	if err := s.engine.cfg.QuickSightObject; err == nil {
		t.Fatal("no reader")
	}
	s.engine.cfg.QuickSightObject = nil
	failed("noreader", "S3_MANIFEST_ERROR")
}

func TestQuickSightManualRefreshQuotaHoldsAcrossDays(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	for day := 0; day < 4; day++ {
		for i := 0; i < 32; i++ { // the documented quota, not the constant
			expect(t, s.call("PUT", fmt.Sprintf("/data-sets/sales/ingestions/d%d-%d", day, i), map[string]any{"IngestionType": "FULL_REFRESH"}), 200, "")
			s.now = s.now.Add(time.Minute)
		}
		expect(t, s.call("PUT", fmt.Sprintf("/data-sets/sales/ingestions/d%d-over", day), map[string]any{}), 409, "LimitExceededException")
		s.now = s.now.Add(24 * time.Hour)
	}
	var kept int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_qs_ingestions").Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != qsKeptIngestions {
		t.Fatalf("kept %d ingestions", kept)
	}
}

func TestQuickSightListsPageWithBoundTokens(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("p%d", i)
		expect(t, s.call("POST", "/data-sources", qsSourceBody(id, "manifest.json")), 200, "")
		expect(t, s.call("POST", "/data-sets", qsSetBody(id, "orders", "region", "amount")), 200, "")
		expect(t, s.call("POST", "/dashboards/"+id, map[string]any{"Name": "D" + id, "Definition": def}), 200, "")
		expect(t, s.call("POST", "/analyses/"+id, map[string]any{"Name": "A" + id, "Definition": def}), 200, "")
		s.group(id)
		expect(t, s.call("PUT", "/dashboards/p0", map[string]any{"Name": "D", "Definition": def}), 200, "")
		expect(t, s.call("PUT", "/data-sets/sales/ingestions/"+id, map[string]any{}), 200, "")
	}
	for _, c := range []struct{ path, member string }{
		{"/data-sources", "DataSources"}, {"/data-sets", "DataSetSummaries"}, {"/dashboards", "DashboardSummaryList"}, {"/analyses", "AnalysisSummaryList"},
		{"/namespaces/default/groups", "GroupList"}, {"/dashboards/p0/versions", "DashboardVersionSummaryList"}, {"/data-sets/sales/ingestions", "Ingestions"},
	} {
		seen := map[string]bool{}
		token := ""
		pages := 0
		for {
			path := c.path + "?max-results=2"
			if token != "" {
				path += "&next-token=" + token
			}
			r := s.call("GET", path, nil)
			expect(t, r, 200, "")
			items := r.body[c.member].([]any)
			if len(items) > 2 {
				t.Fatalf("%s page of %d", c.path, len(items))
			}
			for _, item := range items {
				key := fmt.Sprint(item)
				if seen[key] {
					t.Fatalf("%s repeated %s", c.path, key)
				}
				seen[key] = true
			}
			pages++
			next, _ := r.body["NextToken"].(string)
			if next == "" {
				break
			}
			token = next
		}
		if len(seen) < 5 || pages < 3 {
			t.Fatalf("%s listed %d items in %d pages", c.path, len(seen), pages)
		}
		// A token is bound to its list.
		other := "/data-sources"
		if c.path == other {
			other = "/data-sets"
		}
		expect(t, s.call("GET", other+"?next-token="+token, nil), 400, "InvalidNextTokenException")
	}
	search := map[string]any{"Filters": []any{map[string]any{"Operator": "StringLike", "Name": "DASHBOARD_NAME", "Value": "D"}}, "MaxResults": 2}
	count := 0
	for {
		r := s.call("POST", "/search/dashboards", search)
		expect(t, r, 200, "")
		count += len(r.body["DashboardSummaryList"].([]any))
		next, _ := r.body["NextToken"].(string)
		if next == "" {
			break
		}
		search["NextToken"] = next
	}
	if count != 5 {
		t.Fatalf("search found %d", count)
	}
}

func TestQuickSightRegionsAreIsolated(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	s.group("team")
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	expect(t, s.call("POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}), 200, "")
	for _, path := range []string{"/data-sources/orders", "/data-sets/sales", "/dashboards/d1", "/namespaces/default/groups/team"} {
		expect(t, s.region("ap-northeast-1", "GET", path, nil), 404, "ResourceNotFoundException")
	}
	for _, path := range []string{"/data-sources", "/data-sets", "/dashboards", "/analyses", "/namespaces/default/groups"} {
		r := s.region("ap-northeast-1", "GET", path, nil)
		expect(t, r, 200, "")
		for key, value := range r.body {
			if list, ok := value.([]any); ok && len(list) != 0 {
				t.Fatalf("%s %s leaks %v", path, key, list)
			}
		}
	}
	// A Tokyo dashboard cannot declare a us-east-1 dataset.
	expect(t, s.region("ap-northeast-1", "POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def}), 404, "ResourceNotFoundException")
	// The same identifiers are free in the other Region.
	expect(t, s.region("ap-northeast-1", "POST", "/namespaces/default/groups", map[string]any{"GroupName": "team"}), 200, "")
	expect(t, s.region("ap-northeast-1", "PUT", "/dashboards/d1/permissions", map[string]any{}), 404, "ResourceNotFoundException")
}

func TestQuickSightLimitsAreCountedInTheTransaction(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	for i := 1; i < qsMaxSources; i++ {
		expect(t, s.call("POST", "/data-sources", qsSourceBody(fmt.Sprintf("s%d", i), "manifest.json")), 200, "")
	}
	expect(t, s.call("POST", "/data-sources", qsSourceBody("over", "manifest.json")), 409, "LimitExceededException")
	for i := 1; i < qsMaxSets; i++ {
		expect(t, s.call("POST", "/data-sets", qsSetBody(fmt.Sprintf("s%d", i), "orders", "region")), 200, "")
	}
	expect(t, s.call("POST", "/data-sets", qsSetBody("over", "orders", "region")), 409, "LimitExceededException")
	small := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	for i := 0; i < qsMaxAnalyses; i++ {
		expect(t, s.call("POST", fmt.Sprintf("/analyses/a%d", i), map[string]any{"Name": "A", "Definition": small}), 200, "")
		expect(t, s.call("POST", fmt.Sprintf("/dashboards/b%d", i), map[string]any{"Name": "B", "Definition": small}), 200, "")
	}
	expect(t, s.call("POST", "/analyses/over", map[string]any{"Name": "A", "Definition": small}), 409, "LimitExceededException")
	expect(t, s.call("POST", "/dashboards/over", map[string]any{"Name": "B", "Definition": small}), 409, "LimitExceededException")
	for i := 0; i < qsMaxDashboards; i++ {
		expect(t, s.call("DELETE", fmt.Sprintf("/dashboards/b%d", i), nil), 200, "")
	}
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	for i := 1; i < qsMaxVersions; i++ {
		if i == 1 {
			expect(t, s.call("POST", "/dashboards/d", map[string]any{"Name": "D", "Definition": def}), 200, "")
		}
		expect(t, s.call("PUT", "/dashboards/d", map[string]any{"Name": "D", "Definition": def}), 200, "")
	}
	expect(t, s.call("PUT", "/dashboards/d", map[string]any{"Name": "D", "Definition": def}), 409, "LimitExceededException")
	expect(t, s.call("DELETE", "/dashboards/d?version-number=5", nil), 200, "")
	r := s.call("PUT", "/dashboards/d", map[string]any{"Name": "D", "Definition": def})
	expect(t, r, 200, "")
	if !strings.HasSuffix(r.body["VersionArn"].(string), "/version/101") {
		t.Fatalf("version numbers are reused: %s", r.raw)
	}
	grants := []any{}
	for i := 0; i < qsMaxPrincipals; i++ {
		grants = append(grants, map[string]any{"Principal": s.group(fmt.Sprintf("g%d", i)), "Actions": []any{"quicksight:DescribeDashboard"}})
	}
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": grants}), 200, "")
	extra := []any{map[string]any{"Principal": s.group("extra"), "Actions": []any{"quicksight:DescribeDashboard"}}}
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": extra}), 409, "LimitExceededException")
	actions := []any{}
	for i := 0; i <= qsMaxActions; i++ {
		actions = append(actions, fmt.Sprintf("quicksight:Action%c", 'A'+i))
	}
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": []any{
		map[string]any{"Principal": qsARNPrefix + "group/default/g0", "Actions": actions[:10]}}}), 200, "")
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": []any{
		map[string]any{"Principal": qsARNPrefix + "group/default/g0", "Actions": actions[10:]}}}), 400, "InvalidParameterValueException")
}

func TestQuickSightAnalysisRecoveryWindowIsEvaluatedOnRead(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "amount")
	expect(t, s.call("POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}), 200, "")
	expect(t, s.call("PUT", "/analyses/a1", map[string]any{"Name": "B", "Definition": def}), 200, "")
	if got := s.call("GET", "/analyses/a1", nil).body["Analysis"].(map[string]any); got["Status"] != "UPDATE_SUCCESSFUL" || got["Name"] != "B" {
		t.Fatalf("updated %v", got)
	}
	deleted := s.call("DELETE", "/analyses/a1?recovery-window-in-days=7", nil)
	expect(t, deleted, 200, "")
	if fmt.Sprint(deleted.body["DeletionTime"]) != mustEpoch(s.now.Add(7*24*time.Hour)) {
		t.Fatalf("deletion time %s", deleted.raw)
	}
	if got := s.call("GET", "/analyses/a1", nil).body["Analysis"].(map[string]any); got["Status"] != "DELETED" {
		t.Fatalf("deleted %v", got)
	}
	expect(t, s.call("PUT", "/analyses/a1", map[string]any{"Name": "C", "Definition": def}), 409, "ConflictException")
	expect(t, s.call("DELETE", "/analyses/a1", nil), 409, "ConflictException")
	expect(t, s.call("POST", "/restore/analyses/a1", nil), 200, "")
	if got := s.call("GET", "/analyses/a1/definition", nil); got.body["ResourceStatus"] != "UPDATE_SUCCESSFUL" {
		t.Fatalf("restored %s", got.raw)
	}
	// The default window is 30 days and ends on the engine clock.
	expect(t, s.call("DELETE", "/analyses/a1", nil), 200, "")
	s.now = s.now.Add(30*24*time.Hour - time.Millisecond)
	expect(t, s.call("GET", "/analyses/a1", nil), 200, "")
	s.now = s.now.Add(time.Millisecond)
	expect(t, s.call("GET", "/analyses/a1", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("POST", "/restore/analyses/a1", nil), 404, "ResourceNotFoundException")
	if list := s.call("GET", "/analyses", nil).body["AnalysisSummaryList"].([]any); len(list) != 0 {
		t.Fatalf("expired analysis listed %v", list)
	}
	// The identifier is free again, and the expired row is purged.
	expect(t, s.call("POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}), 200, "")
	s.now = s.now.Add(400 * 24 * time.Hour)
	expect(t, s.call("DELETE", "/analyses/a1?force-delete-without-recovery=true", nil), 200, "")
	expect(t, s.call("GET", "/analyses/a1", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("POST", "/restore/analyses/a1", nil), 404, "ResourceNotFoundException")
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_qs_analyses").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows %d %v", n, err)
	}
}

func mustEpoch(t time.Time) string {
	return fmt.Sprintf("%d.%03d", t.Unix(), t.Nanosecond()/1e6)
}

func TestQuickSightStateSurvivesRestart(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	team := s.group("team")
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "amount")
	expect(t, s.call("POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": def,
		"DashboardPublishOptions": map[string]any{"AdHocFilteringOption": map[string]any{"AvailabilityStatus": "DISABLED"}},
		"Permissions":             []any{map[string]any{"Principal": team, "Actions": []any{"quicksight:DescribeDashboard"}}}}), 200, "")
	expect(t, s.call("POST", "/analyses/a1", map[string]any{"Name": "A", "Definition": def}), 200, "")
	expect(t, s.call("POST", "/folders/f1", map[string]any{"Name": "F"}), 200, "")
	before := s.dump()
	s.restart()
	if after := s.dump(); after != before {
		t.Fatal("restart changed state")
	}
	expect(t, s.call("GET", "/folders/f1", nil), 200, "")
	got := s.call("GET", "/dashboards/d1/definition", nil)
	if !strings.Contains(got.raw, `"AdHocFilteringOption":{"AvailabilityStatus":"DISABLED"}`) {
		t.Fatalf("publish options %s", got.raw)
	}
	if perms := s.call("GET", "/dashboards/d1/permissions", nil).body["Permissions"].([]any); len(perms) != 1 {
		t.Fatalf("permissions %v", perms)
	}
	expect(t, s.call("GET", "/analyses/a1", nil), 200, "")
	if r := s.call("GET", "/data-sets/sales/ingestions", nil); len(r.body["Ingestions"].([]any)) != 1 {
		t.Fatalf("ingestions %s", r.raw)
	}
}

// A database written before this release has the folders and namespaces of
// the generic catalog table and none of the Quick Sight tables. Start-up adds
// the tables and the old rows still load.
func TestQuickSightLoadsRowsOfThePreviousRelease(t *testing.T) {
	s := newQSTest(t)
	expect(t, s.call("POST", "/folders/f1", map[string]any{"Name": "F"}), 200, "")
	expect(t, s.call("POST", "", map[string]any{"Namespace": "finance", "IdentityStore": "QUICKSIGHT"}), 200, "")
	for _, table := range []string{"aws_qs_dashboard_grants", "aws_qs_dashboard_versions", "aws_qs_dashboards", "aws_qs_analyses", "aws_qs_groups", "aws_qs_refreshes", "aws_qs_ingestions", "aws_qs_data_sets", "aws_qs_data_sources"} {
		if _, err := s.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	s.restart()
	expect(t, s.call("GET", "/folders/f1", nil), 200, "")
	expect(t, s.call("GET", "/namespaces/finance", nil), 200, "")
	s.seed()
	expect(t, s.call("GET", "/data-sets/sales", nil), 200, "")
}

func TestQuickSightConcurrentWritesNeverFail(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	expect(t, s.call("POST", "/dashboards/d", map[string]any{"Name": "D", "Definition": def}), 200, "")
	team := s.group("team")
	var wg sync.WaitGroup
	statuses := make(chan reply, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for _, r := range []reply{
				s.call("PUT", "/dashboards/d", map[string]any{"Name": "D", "Definition": def}),
				s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": team, "Actions": []any{fmt.Sprintf("quicksight:A%c", 'a'+i%10)}}}}),
				s.call("PUT", fmt.Sprintf("/data-sets/sales/ingestions/c%d", i), map[string]any{}),
				s.call("PUT", "/data-sets/sales", qsUpdateSetBody("sales", "orders", "region", "amount")),
			} {
				statuses <- r
			}
		}(i)
	}
	wg.Wait()
	close(statuses)
	for r := range statuses {
		status := r.status
		if status != 200 && status != 409 {
			t.Fatalf("a concurrent write answered %d %s", status, r.raw)
		}
	}
	versions := s.call("GET", "/dashboards/d/versions", nil).body["DashboardVersionSummaryList"].([]any)
	if len(versions) != 17 {
		t.Fatalf("versions %d", len(versions))
	}
}

// A row that changes between the read of the files and the write is never
// overwritten with data read from its previous state.
func TestQuickSightChangesDuringAReadAreDetected(t *testing.T) {
	s := newQSTest(t)
	s.faults = nil // The hook changes the state.
	s.seed()
	once := func(f func()) func(action, resource string) {
		done := false
		return func(action, _ string) {
			if action == "s3:GetObject" && !done {
				done = true
				f()
			}
		}
	}
	exec := func(statement string) {
		if _, err := s.db.Exec(statement); err != nil {
			t.Error(err)
		}
	}
	// The data source changes: the ingestion is superseded.
	s.hook = once(func() { exec("UPDATE aws_qs_data_sources SET gen=gen+1") })
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/i1", map[string]any{}), 200, "")
	if got := s.call("GET", "/data-sets/sales/ingestions/i1", nil).body["Ingestion"].(map[string]any); got["ErrorInfo"].(map[string]any)["Type"] != "INGESTION_SUPERSEDED" {
		t.Fatalf("superseded %v", got)
	}
	// The dataset is edited: the ingestion is superseded.
	s.hook = once(func() { exec("UPDATE aws_qs_data_sets SET gen=gen+1") })
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/i2", map[string]any{}), 200, "")
	if got := s.call("GET", "/data-sets/sales/ingestions/i2", nil).body["Ingestion"].(map[string]any); got["IngestionStatus"] != "FAILED" {
		t.Fatalf("superseded %v", got)
	}
	// The dataset is replaced by another one with the same identifier.
	s.hook = once(func() { exec("UPDATE aws_qs_data_sets SET seq=seq+1000") })
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/i3", map[string]any{}), 404, "ResourceNotFoundException")
	// A dataset write whose data source changes while it is authorized
	// records a superseded ingestion.
	s.hook = once(func() { exec("UPDATE aws_qs_data_sources SET gen=gen+1") })
	edited := s.call("PUT", "/data-sets/sales", qsUpdateSetBody("sales", "orders", "region", "amount"))
	expect(t, edited, 200, "")
	if got := s.call("GET", "/data-sets/sales/ingestions/"+edited.body["IngestionId"].(string), nil).body["Ingestion"].(map[string]any); got["ErrorInfo"].(map[string]any)["Type"] != "INGESTION_SUPERSEDED" {
		t.Fatalf("superseded edit %v", got)
	}
	before := s.dump()
	s.hook = once(func() { exec("DELETE FROM aws_qs_data_sources") })
	expect(t, s.call("POST", "/data-sets", qsSetBody("other", "orders", "region")), 404, "ResourceNotFoundException")
	s.hook = nil
	if strings.Count(s.dump(), "aws_qs_data_sets") != strings.Count(before, "aws_qs_data_sets") {
		t.Fatal("a refused dataset write stored a dataset")
	}
}

func TestQuickSightSmallerContracts(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	// Groups keep their description; deleting a missing group is refused.
	created := s.call("POST", "/namespaces/default/groups", map[string]any{"GroupName": "team", "Description": "Sales team"})
	expect(t, created, 200, "")
	if got := s.call("GET", "/namespaces/default/groups/team", nil).body["Group"].(map[string]any); got["Description"] != "Sales team" || got["Arn"] != qsARNPrefix+"group/default/team" {
		t.Fatalf("group %v", got)
	}
	expect(t, s.call("POST", "/namespaces/default/groups", map[string]any{"GroupName": "x", "Description": "a\x00"}), 400, "InvalidParameterValueException")
	expect(t, s.call("DELETE", "/namespaces/default/groups/nobody", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("GET", "/namespaces/default/groups/nobody", nil), 404, "ResourceNotFoundException")
	// Data sources.
	update := qsSourceBody("orders", "manifest.json")
	delete(update, "DataSourceId")
	delete(update, "Type")
	update["Name"] = "renamed"
	expect(t, s.call("PUT", "/data-sources/orders", update), 200, "")
	if got := s.call("GET", "/data-sources/orders", nil).body["DataSource"].(map[string]any); got["Status"] != "UPDATE_SUCCESSFUL" || got["Name"] != "renamed" {
		t.Fatalf("updated source %v", got)
	}
	expect(t, s.call("PUT", "/data-sources/nothing", update), 404, "ResourceNotFoundException")
	expect(t, s.call("DELETE", "/data-sources/nothing", nil), 404, "ResourceNotFoundException")
	// Data sets.
	named := qsSetBody("x", "orders", "region")
	named["Name"] = "bad\x00"
	expect(t, s.call("POST", "/data-sets", named), 400, "InvalidParameterValueException")
	expect(t, s.call("DELETE", "/data-sets/nothing", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("GET", "/data-sets/nothing/ingestions", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("GET", "/data-sets/nothing/ingestions/i", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("GET", "/data-sets/sales/ingestions/nothing", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/a.b", map[string]any{}), 400, "InvalidParameterValueException")
	// Dataset upload settings override the manifest.
	s.put("sales", "semi.txt", "region;amount\nx;1\ny;2\n")
	s.put("sales", "semi.json", qsManifestText("s3://sales/semi.txt"))
	expect(t, s.call("POST", "/data-sources", qsSourceBody("semi", "semi.json")), 200, "")
	semi := qsSetBody("semi", "semi", "region", "amount")
	semi["PhysicalTableMap"].(map[string]any)["orders"].(map[string]any)["S3Source"].(map[string]any)["UploadSettings"] = map[string]any{"Format": "CSV", "Delimiter": ";", "ContainsHeader": false}
	expect(t, s.call("POST", "/data-sets", semi), 200, "")
	if got := s.call("GET", "/data-sets/semi/ingestions", nil).body["Ingestions"].([]any)[0].(map[string]any)["RowInfo"].(map[string]any); qsNum(got["RowsIngested"]) != 3 {
		t.Fatalf("semicolon rows %v", got)
	}
	// The total read per ingestion is bounded.
	big := strings.Repeat("a,b\n", qsMaxFile/4)
	uris := []string{}
	for i := 0; i < 5; i++ {
		s.put("sales", fmt.Sprintf("big%d.csv", i), big)
		uris = append(uris, fmt.Sprintf("s3://sales/big%d.csv", i))
	}
	s.put("sales", "big.json", qsManifestText(uris...))
	expect(t, s.call("POST", "/data-sources", qsSourceBody("big", "big.json")), 200, "")
	expect(t, s.call("POST", "/data-sets", qsSetBody("big", "big", "a", "b")), 200, "")
	if got := s.call("GET", "/data-sets/big/ingestions", nil).body["Ingestions"].([]any)[0].(map[string]any)["ErrorInfo"].(map[string]any); got["Type"] != "DATA_SET_SIZE_LIMIT_EXCEEDED" {
		t.Fatalf("total size %v", got)
	}
	// Definitions: calculated fields add columns; identifiers and columns are checked everywhere.
	calc := map[string]any{"DataSetIdentifierDeclarations": []any{map[string]any{"Identifier": "s", "DataSetArn": qsARNPrefix + "dataset/sales"}},
		"CalculatedFields": []any{map[string]any{"DataSetIdentifier": "s", "Name": "doubled", "Expression": "amount"}},
		"FilterGroups": []any{map[string]any{"FilterGroupId": "g", "CrossDataset": "SINGLE_DATASET", "ScopeConfiguration": map[string]any{"AllSheets": map[string]any{}}, "Filters": []any{map[string]any{"CategoryFilter": map[string]any{
			"FilterId": "f", "Column": map[string]any{"DataSetIdentifier": "s", "ColumnName": "doubled"},
			"Configuration": map[string]any{"FilterListConfiguration": map[string]any{"MatchOperator": "CONTAINS"}}}}}}}}
	expect(t, s.call("POST", "/analyses/calc", map[string]any{"Name": "C", "Definition": calc}), 200, "")
	calc["FilterGroups"].([]any)[0].(map[string]any)["Filters"].([]any)[0].(map[string]any)["CategoryFilter"].(map[string]any)["Column"] = map[string]any{"DataSetIdentifier": "t", "ColumnName": "doubled"}
	expect(t, s.call("PUT", "/analyses/calc", map[string]any{"Name": "C", "Definition": calc}), 400, "InvalidParameterValueException")
	sheets := []any{}
	for i := 0; i < 21; i++ {
		sheets = append(sheets, map[string]any{"SheetId": fmt.Sprintf("s%d", i)})
	}
	expect(t, s.call("POST", "/analyses/many", map[string]any{"Name": "M", "Definition": map[string]any{
		"DataSetIdentifierDeclarations": []any{map[string]any{"Identifier": "s", "DataSetArn": qsARNPrefix + "dataset/sales"}}, "Sheets": sheets}}), 400, "")
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	expect(t, s.call("POST", "/analyses/a.b", map[string]any{"Name": "A", "Definition": def}), 400, "InvalidParameterValueException")
	expect(t, s.call("POST", "/dashboards/a.b", map[string]any{"Name": "D", "Definition": def}), 400, "InvalidParameterValueException")
	expect(t, s.call("POST", "/analyses/n", map[string]any{"Name": "A\x00", "Definition": def}), 400, "InvalidParameterValueException")
	expect(t, s.call("POST", "/dashboards/n", map[string]any{"Name": "D", "Definition": def, "VersionDescription": "v\x00"}), 400, "InvalidParameterValueException")
	expect(t, s.call("POST", "/dashboards/n", map[string]any{"Name": "D", "Definition": def,
		"Permissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"bad"}}}}), 400, "InvalidParameterValueException")
	expect(t, s.call("POST", "/dashboards/n", map[string]any{"Name": "D", "Definition": def,
		"Permissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/nobody", "Actions": []any{"quicksight:DescribeDashboard"}}}}), 404, "ResourceNotFoundException")
	// Dashboards.
	expect(t, s.call("POST", "/dashboards/d", map[string]any{"Name": "D", "Definition": def, "VersionDescription": "one"}), 200, "")
	versions := s.call("GET", "/dashboards/d/versions", nil).body["DashboardVersionSummaryList"].([]any)
	if versions[0].(map[string]any)["Description"] != "one" {
		t.Fatalf("versions %v", versions)
	}
	expect(t, s.call("GET", "/dashboards/zz/versions", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("GET", "/dashboards/zz/permissions", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("DELETE", "/dashboards/d?version-number=7", nil), 404, "ResourceNotFoundException")
	expect(t, s.call("PUT", "/dashboards/zz", map[string]any{"Name": "D", "Definition": def}), 404, "ResourceNotFoundException")
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"RevokePermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"bad"}}}}), 400, "InvalidParameterValueException")
	// A group that only views is never a sole owner.
	expect(t, s.call("PUT", "/dashboards/d/permissions", map[string]any{"GrantPermissions": []any{map[string]any{"Principal": qsARNPrefix + "group/default/team", "Actions": []any{"quicksight:DescribeDashboard"}}}}), 200, "")
	r := s.call("POST", "/search/dashboards", map[string]any{"Filters": []any{map[string]any{"Operator": "StringEquals", "Name": "DIRECT_QUICKSIGHT_SOLE_OWNER", "Value": qsARNPrefix + "group/default/team"}}})
	expect(t, r, 200, "")
	if len(r.body["DashboardSummaryList"].([]any)) != 0 {
		t.Fatalf("viewer is sole owner: %s", r.raw)
	}
}

// Damaged stored documents answer HTTP 500 and are left as they were.
func TestQuickSightDamagedRowsAreReported(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	team := s.group("team")
	def := qsDefinitionBody(map[string]string{"s": "sales"}, "")
	expect(t, s.call("POST", "/dashboards/d", map[string]any{"Name": "D", "Definition": def, "Permissions": []any{map[string]any{"Principal": team, "Actions": []any{"quicksight:DescribeDashboard"}}}}), 200, "")
	expect(t, s.call("POST", "/analyses/a", map[string]any{"Name": "A", "Definition": def}), 200, "")
	for _, c := range []struct{ statement, method, path string }{
		{"UPDATE aws_qs_data_sets SET columns='[]'", "GET", "/data-sets/sales"},
		{"UPDATE aws_qs_data_sets SET columns='[\"c\"]', physical='{\"t\":{\"S3Source\":\"x\"}}'", "GET", "/data-sets/sales"},
		{"UPDATE aws_qs_dashboard_versions SET sheets='[]', publish_options='{\"AdHocFilteringOption\":7}'", "GET", "/dashboards/d/definition"},
		{"UPDATE aws_qs_analyses SET definition='{'", "GET", "/analyses/a"},
		{"UPDATE aws_qs_dashboard_versions SET sheets='x'", "GET", "/dashboards/d"},
		{"UPDATE aws_qs_dashboard_grants SET actions='[]'", "GET", "/dashboards/d/permissions"},
		{"UPDATE aws_qs_analyses SET definition='{\"Sheets\":\"x\"}'", "GET", "/analyses/a/definition"},
	} {
		inject(t, s.db, c.statement)
		before := s.dump()
		expect(t, s.call(c.method, c.path, nil), 500, "")
		if s.dump() != before {
			t.Fatalf("%s changed state", c.path)
		}
	}
}

// A caller denied s3:GetObject learns neither the manifest's contents nor
// whether the objects it names exist: the answer is PERMISSION_DENIED in each
// case and names no object.
func TestQuickSightDeniedReadsDiscloseNothing(t *testing.T) {
	for _, c := range []struct {
		name, deny string
		setup      func(s *qsTest)
	}{
		{"manifest denied and present", "arn:aws:s3:::sales/manifest.json", func(*qsTest) {}},
		{"manifest denied and missing", "arn:aws:s3:::sales/manifest.json", func(s *qsTest) {
			if _, err := s.db.Exec("DELETE FROM objects WHERE key='manifest.json'"); err != nil {
				t.Fatal(err)
			}
		}},
		{"file denied and present", "arn:aws:s3:::sales/a.csv", func(*qsTest) {}},
		{"file denied and missing", "arn:aws:s3:::secret/payroll-2026.csv", func(s *qsTest) {
			s.put("sales", "manifest.json", qsManifestText("s3://sales/a.csv", "s3://secret/payroll-2026.csv"))
		}},
		{"everything denied and missing", "", func(s *qsTest) {
			s.put("sales", "manifest.json", qsManifestText("s3://secret/payroll-2026.csv"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newQSTest(t)
			s.seed()
			c.setup(s)
			if c.deny == "" {
				s.decide["s3:GetObject"] = "explicit-deny"
			} else {
				s.decide["s3:GetObject "+c.deny] = "explicit-deny"
			}
			expect(t, s.call("PUT", "/data-sets/sales/ingestions/i1", map[string]any{}), 200, "")
			got := s.call("GET", "/data-sets/sales/ingestions/i1", nil)
			info := got.body["Ingestion"].(map[string]any)["ErrorInfo"].(map[string]any)
			if info["Type"] != "PERMISSION_DENIED" {
				t.Fatalf("denied read answered %s", got.raw)
			}
			for _, leak := range []string{"payroll", "secret", "a.csv", "missing", "s3://"} {
				if strings.Contains(info["Message"].(string), leak) {
					t.Fatalf("message discloses %q: %s", leak, info["Message"])
				}
			}
		})
	}
}

// A manifest replaced after its files were authorized is not used.
func TestQuickSightManifestChangedAfterAuthorizationIsSuperseded(t *testing.T) {
	s := newQSTest(t)
	s.faults = nil // The hook changes the state.
	s.seed()
	done := false
	s.hook = func(action, resource string) {
		if action == "s3:GetObject" && resource == "arn:aws:s3:::sales/b.csv" && !done {
			done = true
			s.put("sales", "manifest.json", qsManifestText("s3://sales/a.csv"))
		}
	}
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/i1", map[string]any{}), 200, "")
	got := s.call("GET", "/data-sets/sales/ingestions/i1", nil).body["Ingestion"].(map[string]any)
	if got["ErrorInfo"].(map[string]any)["Type"] != "INGESTION_SUPERSEDED" {
		t.Fatalf("changed manifest %v", got)
	}
}

// A request cancelled by its client while it is being authorized or read
// stores nothing: no dataset, ingestion or dashboard version is left behind.
func TestQuickSightCancelledRequestsStoreNothing(t *testing.T) {
	for _, c := range []struct {
		name, method, path, action string
		body                       any
	}{
		{"create data set", "POST", "/data-sets", "s3:GetObject", qsSetBody("other", "orders", "region", "amount")},
		{"refresh", "PUT", "/data-sets/sales/ingestions/i1", "s3:GetObject", map[string]any{}},
		{"update dashboard", "PUT", "/dashboards/d1", "quicksight:PassDataSet", map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newQSTest(t)
			s.faults = nil // The hook changes the state.
			s.seed()
			expect(t, s.call("POST", "/dashboards/d1", map[string]any{"Name": "D", "Definition": qsDefinitionBody(map[string]string{"s": "sales"}, "")}), 200, "")
			before := s.dump()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s.hook = func(action, _ string) {
				if action == c.action {
					cancel()
				}
			}
			data, _ := json.Marshal(c.body)
			req := httptest.NewRequest(c.method, qsBase+c.path, bytes.NewReader(data)).WithContext(ctx)
			sign(req, "quicksight", "us-east-1")
			r := s.do(req)
			s.hook = nil
			if r.status == 200 {
				t.Fatalf("a cancelled request succeeded: %s", r.raw)
			}
			if after := s.dump(); after != before {
				t.Fatalf("a cancelled request changed state:\n%s\n%s", before, after)
			}
			// The same request succeeds once it is not cancelled.
			expect(t, s.call(c.method, c.path, c.body), 200, "")
		})
	}
}

// StartFromRow stored with a dataset still applies to a later refresh.
func TestQuickSightStoredUploadSettingsApplyToRefreshes(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	body := qsUpdateSetBody("sales", "orders", "region", "amount")
	body["PhysicalTableMap"].(map[string]any)["orders"].(map[string]any)["S3Source"].(map[string]any)["UploadSettings"] = map[string]any{"StartFromRow": 2}
	edited := s.call("PUT", "/data-sets/sales", body)
	expect(t, edited, 200, "")
	rows := func(id string) int64 {
		t.Helper()
		got := s.call("GET", "/data-sets/sales/ingestions/"+id, nil).body["Ingestion"].(map[string]any)
		return qsNum(got["RowInfo"].(map[string]any)["RowsIngested"])
	}
	first := rows(edited.body["IngestionId"].(string))
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/r1", map[string]any{}), 200, "")
	s.restart()
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/r2", map[string]any{}), 200, "")
	if first != 1 || rows("r1") != first || rows("r2") != first {
		t.Fatalf("StartFromRow 2 counted %d, then %d and %d", first, rows("r1"), rows("r2"))
	}
}

// A data source deleted and created again under the same ARN while an
// ingestion is authorized is not taken for the one that was read.
func TestQuickSightRecreatedDataSourceSupersedesTheIngestion(t *testing.T) {
	s := newQSTest(t)
	s.faults = nil // The hook changes the state.
	s.seed()
	done := false
	s.hook = func(action, resource string) {
		if action == "s3:GetObject" && resource == "arn:aws:s3:::sales/b.csv" && !done {
			done = true
			if _, err := s.db.Exec("DELETE FROM aws_qs_data_sources"); err != nil {
				t.Error(err)
			}
			s.put("sales", "other.json", qsManifestText("s3://sales/a.csv"))
			if r := s.call("POST", "/data-sources", qsSourceBody("orders", "other.json")); r.status != 200 {
				t.Error(r.raw)
			}
		}
	}
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/i1", map[string]any{}), 200, "")
	s.hook = nil
	got := s.call("GET", "/data-sets/sales/ingestions/i1", nil).body["Ingestion"].(map[string]any)
	if got["ErrorInfo"].(map[string]any)["Type"] != "INGESTION_SUPERSEDED" {
		t.Fatalf("a recreated source was taken for the old one: %v", got)
	}
}

// Dataset edits that push manual refreshes out of the kept history do not
// give back quota.
func TestQuickSightHistoryPruningDoesNotFreeRefreshQuota(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	for i := 0; i < 32; i++ {
		expect(t, s.call("PUT", fmt.Sprintf("/data-sets/sales/ingestions/m%d", i), map[string]any{}), 200, "")
	}
	for i := 0; i < qsKeptIngestions; i++ {
		expect(t, s.call("PUT", "/data-sets/sales", qsUpdateSetBody("sales", "orders", "region", "amount")), 200, "")
	}
	var kept int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_qs_ingestions WHERE request_type='FULL_REFRESH'").Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("history still holds %d manual refreshes (%v)", kept, err)
	}
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/over", map[string]any{}), 409, "LimitExceededException")
	s.now = s.now.Add(24 * time.Hour)
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/later", map[string]any{}), 200, "")
	var refreshes int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_qs_refreshes").Scan(&refreshes); err != nil || refreshes != 1 {
		t.Fatalf("refresh records %d (%v): expired ones are not removed", refreshes, err)
	}
}

// FULL_REFRESH ingestions stored by the previous release, before refresh
// records existed, still count against the quota.
func TestQuickSightRefreshesOfThePreviousReleaseCount(t *testing.T) {
	s := newQSTest(t)
	s.seed()
	for i := 0; i < 32; i++ {
		expect(t, s.call("PUT", fmt.Sprintf("/data-sets/sales/ingestions/m%d", i), map[string]any{}), 200, "")
	}
	if _, err := s.db.Exec("DROP TABLE aws_qs_refreshes"); err != nil {
		t.Fatal(err)
	}
	s.restart()
	expect(t, s.call("PUT", "/data-sets/sales/ingestions/over", map[string]any{}), 409, "LimitExceededException")
}
