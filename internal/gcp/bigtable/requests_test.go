package bigtable

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type step struct {
	request, body string
	code          int
	part          string
}

// steps sends the requests in their order. Bytes are written as {text}.
func steps(t *testing.T, all []step) {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	engine, err := New(store.Database(), Config{Project: "local-project", Owner: "owner", Zones: []string{"us-central1-a", "us-east1-b"},
		Subject: func(context.Context) (string, bool) { return "owner", true }, Now: func() time.Time { return time.UnixMilli(1_800_000_000_000) }})
	if err != nil {
		t.Fatal(err)
	}
	bytesOf := regexp.MustCompile(`\{([^{}":]+)\}`)
	encoded := func(text string) string {
		return bytesOf.ReplaceAllStringFunc(text, func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s[1 : len(s)-1])) })
	}
	for _, s := range all {
		method, path, _ := strings.Cut(s.request, " ")
		api := "/bigtableadmin/v2/"
		if data, found := strings.CutPrefix(path, "data:"); found {
			api, path = "/bigtable/v2/", "projects/local-project/instances/orders-1/tables/events:"+data
		}
		r := httptest.NewRequest(method, api+strings.Replace(path, "~", "projects/local-project", 1), strings.NewReader(encoded(s.body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != s.code || !strings.Contains(w.Body.String(), encoded(s.part)) {
			t.Errorf("%s %s: %d %s, want %d with %s", s.request, s.body, w.Code, w.Body, s.code, encoded(s.part))
		}
	}
}

const createOrders = `{"instanceId":"orders-1","instance":{"displayName":"Orders"},"clusters":{"orders-c1":{"location":"projects/local-project/locations/us-central1-a","serveNodes":1}}}`

// Instances, clusters, app profiles and tables refuse what Bigtable refuses.
func TestAdminRequestsAreChecked(t *testing.T) {
	const orders = "~/instances/orders-1"
	cluster := func(rest string) string {
		return `{"location":"projects/local-project/locations/us-east1-b",` + rest + `}`
	}
	scaling := func(low, high, cpu, storage string) string {
		return cluster(`"clusterConfig":{"clusterAutoscalingConfig":{"autoscalingLimits":{"minServeNodes":` + low + `,"maxServeNodes":` + high +
			`},"autoscalingTargets":{"cpuUtilizationPercent":` + cpu + `,"storageUtilizationGibPerNode":` + storage + `}}}`)
	}
	steps(t, []step{
		{"POST ~/instances", strings.Replace(createOrders, "orders-1", "x", 1), 400, "instanceId must have 6 to 33"},
		{"POST ~/instances", strings.Replace(createOrders, `"displayName":"Orders"`, "", 1), 400, "instance.displayName is required."},
		{"POST ~/instances", strings.Replace(createOrders, `"displayName":"Orders"`, `"displayName":"Orders","state":"READY"`, 1), 400, "output only"},
		{"POST ~/instances", strings.Replace(createOrders, `"displayName":"Orders"`, `"displayName":"Orders","labels":{"Bad":"x"}`, 1), 400, "Label"},
		{"POST ~/instances", strings.Replace(createOrders, `"displayName":"Orders"`, `"displayName":"Orders","type":"HUGE"`, 1), 400, "type must be"},
		{"POST ~/instances", `{"instanceId":"orders-1","instance":{"displayName":"Orders"}}`, 400, "clusters must hold at least one cluster."},
		{"POST ~/instances", createOrders, 200, `"done":true`},
		{"POST ~/instances", createOrders, 409, "ALREADY_EXISTS"},
		{"GET ~/instances", "", 200, `"displayName":"Orders"`},
		{"PATCH " + orders + "?updateMask=displayName,labels", `{"displayName":"Shop","labels":{"team":"red"}}`, 200, `"labels":{"team":"red"}`},
		{"PATCH " + orders + "?updateMask=state", `{}`, 400, "updateMask must name fields"},
		{"GET " + orders, "", 200, `"displayName":"Shop"`},
		{"GET ~/instances/other-1", "", 404, "NOT_FOUND"},
		{"GET " + orders + "?why=1", "", 400, `not supported by this method`},

		{"POST " + orders + "/clusters?clusterId=c", cluster(`"serveNodes":1`), 400, "A cluster ID must have 6 to 40"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", `{"location":"projects/local-project/locations/mars","serveNodes":1}`, 400, "cluster.location must be"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", `{"location":"projects/local-project/locations/us-central1-a","serveNodes":1}`, 400, "A zone can hold one cluster of an instance"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", cluster(`"serveNodes":1,"state":"READY"`), 400, "output only"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", cluster(`"serveNodes":3,"nodeScalingFactor":"NODE_SCALING_FACTOR_2X"`), 400, "must be even"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", scaling("1", "11", "60", "0"), 400, "ten times"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", scaling("1", "2", "90", "0"), 400, "cpuUtilizationPercent must be from 10 to 80."},
		{"POST " + orders + "/clusters?clusterId=orders-c2", scaling("1", "2", "60", "9000"), 400, "from 2560 to 5120"},
		{"POST " + orders + "/clusters?clusterId=orders-c2", strings.Replace(scaling("1", "2", "60", "9000"), `{"location"`, `{"defaultStorageType":"HDD","location"`, 1), 200, `"storageUtilizationGibPerNode":9000`},
		{"PATCH " + orders + "/clusters/orders-c2?updateMask=clusterConfig.clusterAutoscalingConfig", `{}`, 400, "Set serveNodes"},
		{"PATCH " + orders + "/clusters/orders-c2?updateMask=serveNodes,clusterConfig", `{"serveNodes":2}`, 200, `"serveNodes":2`},
		{"GET " + orders + "/clusters", "", 200, `"name":"projects/local-project/instances/orders-1/clusters/orders-c2"`},

		{"POST " + orders + "/appProfiles?appProfileId=.", `{"singleClusterRouting":{"clusterId":"orders-c2"}}`, 400, "appProfileId must have"},
		{"POST " + orders + "/appProfiles?appProfileId=batch", `{}`, 400, "either singleClusterRouting or multiClusterRoutingUseAny"},
		{"POST " + orders + "/appProfiles?appProfileId=batch", `{"singleClusterRouting":{"clusterId":"none-1"}}`, 404, "NOT_FOUND"},
		{"POST " + orders + "/appProfiles?appProfileId=batch", `{"singleClusterRouting":{"clusterId":"orders-c2"},"standardIsolation":{"priority":"PRIORITY_LOW"}}`, 200, `"priority":"PRIORITY_LOW"`},
		{"POST " + orders + "/appProfiles?appProfileId=any", `{"multiClusterRoutingUseAny":{}}`, 200, `"multiClusterRoutingUseAny":{}`},
		{"GET " + orders + "/appProfiles?pageSize=1", "", 200, `"nextPageToken"`},
		{"GET " + orders + "/appProfiles?pageSize=x", "", 400, "Invalid pageSize."},
		{"GET " + orders + "/appProfiles?pageToken=x", "", 400, "Invalid page token"},
		{"DELETE " + orders + "/clusters/orders-c2", "", 400, "routes to the cluster"},
		{"DELETE " + orders + "/appProfiles/batch?ignoreWarnings=true", "", 200, "{}"},
		{"DELETE " + orders + "/clusters/orders-c2", "", 200, "{}"},
		{"DELETE " + orders + "/clusters/orders-c1", "", 400, "The last cluster of an instance cannot be deleted."},

		{"POST " + orders + "/tables", `{"tableId":"no table"}`, 400, "tableId must have"},
		{"POST " + orders + "/tables", `{"tableId":"events","table":{"columnFamilies":{"no family":{}}}}`, 400, "A column family ID must have"},
		{"POST " + orders + "/tables", `{"tableId":"events","table":{"columnFamilies":{"f":{"gcRule":{"intersection":{"rules":[{"maxNumVersions":1},{"maxAge":"3600s"}]}}}}}}`, 200, `"intersection"`},
		{"POST " + orders + "/tables", `{"tableId":"events"}`, 409, "ALREADY_EXISTS"},
		{"POST " + orders + "/tables/events:modifyColumnFamilies", `{"modifications":[]}`, 400, "modifications must hold 1 to"},
		{"POST " + orders + "/tables/events:modifyColumnFamilies", `{"modifications":[{"id":"g","drop":false}]}`, 400, "drop must be true"},
		{"POST " + orders + "/tables/events:modifyColumnFamilies", `{"modifications":[{"id":"f","create":{}}]}`, 409, "Column family f already exists."},
		{"POST " + orders + "/tables/events:modifyColumnFamilies", `{"modifications":[{"id":"none","update":{}}]}`, 404, "NOT_FOUND"},
		{"POST " + orders + "/tables/events:modifyColumnFamilies", `{"modifications":[{"id":"g","create":{}},{"id":"g","update":{"gcRule":{"maxNumVersions":3}}},{"id":"f","drop":true}]}`, 200, `"columnFamilies":{"g":{"gcRule":{"maxNumVersions":3}}}`},
		{"POST " + orders + "/tables/events:dropRowRange", `{"rowKeyPrefix":""}`, 400, "Set either rowKeyPrefix"},
		{"POST " + orders + "/tables/events:dropRowRange", `{"deleteAllDataFromTable":true}`, 200, "{}"},
		{"GET " + orders + "/tables?view=NAME_ONLY", "", 200, `"name":"projects/local-project/instances/orders-1/tables/events"`},
		{"GET operations/projects/local-project/operations?pageSize=2", "", 200, `"nextPageToken"`},
		{"DELETE " + orders + "/tables/events", "", 200, "{}"},
		{"DELETE " + orders + "/appProfiles/default?ignoreWarnings=true", "", 400, "The default app profile cannot be deleted."},
	})
}

// Every kind of filter and mutation acts on two rows of three columns.
func TestFiltersAndMutations(t *testing.T) {
	cell := func(family, column, stamp, value string) string {
		return `{"setCell":{"familyName":"` + family + `","columnQualifier":"{` + column + `}","timestampMicros":"` + stamp + `","value":"{` + value + `}"}}`
	}
	read := func(filter, first string) step { // first is the first cell of the reply
		return step{"POST data:readRows", `{"filter":` + filter + `}`, 200, first}
	}
	found := func(row, family, column, stamp, value string) string {
		return `"rowKey":"{` + row + `}","familyName":"` + family + `","qualifier":"{` + column + `}","timestampMicros":"` + stamp + `","value":"{` + value + `}"`
	}
	refused := func(filter, message string) step {
		return step{"POST data:readRows", `{"filter":` + filter + `}`, 400, message}
	}
	chain := func(filters ...string) string { return `{"chain":{"filters":[` + strings.Join(filters, ",") + `]}}` }
	const nothing = "[]"
	steps(t, []step{
		{"POST ~/instances", createOrders, 200, ""},
		{"POST ~/instances/orders-1/tables", `{"tableId":"events","table":{"columnFamilies":{"f":{},"g":{}}}}`, 200, ""},
		{"POST data:mutateRows", `{"entries":[{"rowKey":"{a}","mutations":[` + cell("f", "p", "1000", "one") + `,` + cell("f", "p", "2000", "two") + `,` + cell("f", "q", "1000", "red") + `,` + cell("g", "p", "3000", "blue") + `]},
			{"rowKey":"{b}","mutations":[` + cell("g", "z", "5000", "last") + `]}]}`, 200, `"code":0`},

		read(`{"passAllFilter":true}`, found("a", "f", "p", "2000", "two")),
		read(`{"blockAllFilter":true}`, nothing),
		read(`{"stripValueTransformer":true}`, `"qualifier":"{p}","timestampMicros":"2000"}`),
		read(`{"rowKeyRegexFilter":"{b.*}"}`, found("b", "g", "z", "5000", "last")),
		read(`{"familyNameRegexFilter":"g"}`, found("a", "g", "p", "3000", "blue")),
		read(`{"columnQualifierRegexFilter":"{[q-z]}"}`, found("a", "f", "q", "1000", "red")),
		read(`{"columnRangeFilter":{"familyName":"f","startQualifierOpen":"{p}"}}`, found("a", "f", "q", "1000", "red")),
		read(`{"valueRangeFilter":{"startValueClosed":"{red}","endValueOpen":"{s}"}}`, found("a", "f", "q", "1000", "red")),
		read(`{"timestampRangeFilter":{"startTimestampMicros":"3000","endTimestampMicros":"4000"}}`, found("a", "g", "p", "3000", "blue")),
		read(`{"cellsPerRowOffsetFilter":3}`, found("a", "g", "p", "3000", "blue")),
		read(chain(`{"cellsPerRowLimitFilter":1}`, `{"valueRegexFilter":"{last}"}`), found("b", "g", "z", "5000", "last")),
		read(`{"interleave":{"filters":[{"columnQualifierRegexFilter":"{q}"},{"valueRegexFilter":"{red|blue}"}]}}`, found("a", "f", "q", "1000", "red")),
		read(`{"condition":{"predicateFilter":{"valueRegexFilter":"{blue}"},"trueFilter":{"familyNameRegexFilter":"g"},"falseFilter":{"blockAllFilter":true}}}`, found("a", "g", "p", "3000", "blue")),
		read(`{"condition":{"predicateFilter":{"valueRegexFilter":"{blue}"}}}`, nothing),
		{"POST data:readRows", `{"rows":{"rowKeys":["{a}"],"rowRanges":[{"startKeyClosed":"{a}","endKeyClosed":"{a}"},{"startKeyOpen":"{a}","endKeyOpen":"{c}"}]},"filter":{"familyNameRegexFilter":"g"}}`, 200, found("a", "g", "p", "3000", "blue")},

		refused(`{"passAllFilter":false}`, "must be true"),
		refused(`{"passAllFilter":true,"blockAllFilter":true}`, "A filter must have one kind."),
		refused(`{"chain":{"filters":[{"passAllFilter":true}]}}`, "at least two filters"),
		refused(`{"chain":{"filters":[null,{"passAllFilter":true}]}}`, "must not hold null"),
		refused(`{"condition":{"trueFilter":{"passAllFilter":true}}}`, "condition.predicateFilter is required."),
		refused(`{"cellsPerRowLimitFilter":-1}`, "must not be negative"),
		refused(`{"valueRegexFilter":"{(}"}`, "INVALID_ARGUMENT"),
		refused(`{"timestampRangeFilter":{"startTimestampMicros":"3000","endTimestampMicros":"2000"}}`, "must not be negative or end before it starts"),
		refused(`{"valueRangeFilter":{"startValueClosed":"{b}","endValueOpen":"{a}"}}`, "A value range must not end before it starts."),
		refused(`{"valueRangeFilter":{"startValueClosed":"{b}","startValueOpen":"{a}"}}`, "at most one start and one end"),
		{"POST data:readRows", `{"rowsLimit":"-1"}`, 400, "rowsLimit must not be negative."},
		{"POST data:readRows", `{"rows":{"rowRanges":[null]}}`, 400, "rowRanges must not hold null."},
		{"POST data:readRows", `{"rows":{"rowKeys":[""]}}`, 400, "A row key must have 1 to 4096 bytes."},

		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[]}`, 400, "A request must have 1 to"},
		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[{}]}`, 400, "Each mutation must have one of"},
		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[` + cell("f", "p", "1", "x") + `]}`, 400, "a multiple of 1000"},
		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[` + cell("none", "p", "1000", "x") + `]}`, 404, "NOT_FOUND"},
		{"POST data:mutateRows", `{"entries":[]}`, 400, "entries must hold 1 to"},
		{"POST data:mutateRows", `{"entries":[{"rowKey":"{a}"}]}`, 400, "Every entry must have a mutation."},
		{"POST data:readModifyWriteRow", `{"rowKey":"{a}","rules":[]}`, 400, "rules must hold 1 to"},
		{"POST data:readModifyWriteRow", `{"rowKey":"{a}","rules":[{"familyName":"f","columnQualifier":"{p}"}]}`, 400, "either appendValue or incrementAmount"},
		{"POST data:readModifyWriteRow", `{"rowKey":"{a}","rules":[{"familyName":"f","columnQualifier":"{p}","appendValue":"{!}"}]}`, 200, `"value":"{two!}"`},
		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[{"deleteFromColumn":{"familyName":"f","columnQualifier":"{p}","timeRange":{"startTimestampMicros":"1000"}}},{"deleteFromFamily":{"familyName":"g"}}]}`, 200, "{}"},
		read(`{"cellsPerColumnLimitFilter":1}`, found("a", "f", "q", "1000", "red")),
		{"POST data:mutateRow", `{"rowKey":"{a}","mutations":[{"deleteFromRow":{}}]}`, 200, "{}"},
		read(`{"cellsPerColumnLimitFilter":1}`, found("b", "g", "z", "5000", "last")),
		{"POST data:nothing", `{}`, 501, "UNIMPLEMENTED"},
	})
}
