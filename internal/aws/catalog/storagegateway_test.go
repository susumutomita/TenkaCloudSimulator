package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func sgwHarness(t *testing.T) *harness {
	h := newHarness(t, storageGateway)
	// Non-zero milliseconds so a stored timestamp that lost them is noticed.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) sgwIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	b := h.binding(sgwModel)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) sgw(op string, input map[string]any) reply {
	h.t.Helper()
	return h.sgwIn("us-east-1", op, input)
}

func (h *harness) sgwKey(region string) string {
	h.t.Helper()
	key, err := h.engine.IssueStorageGatewayActivationKey(context.Background(), region)
	if err != nil {
		h.t.Fatal(err)
	}
	return key
}

func (h *harness) sgwActivateIn(region, gatewayType string, extra map[string]any) string {
	h.t.Helper()
	input := map[string]any{"ActivationKey": h.sgwKey(region), "GatewayName": "gw-" + strings.ToLower(gatewayType), "GatewayTimezone": "GMT+9:00",
		"GatewayRegion": region, "GatewayType": gatewayType}
	for k, v := range extra {
		input[k] = v
	}
	r := h.sgwIn(region, "ActivateGateway", input)
	expect(h.t, r, 200, "")
	return str(r.body["GatewayARN"])
}

func (h *harness) sgwActivate(gatewayType string) string {
	h.t.Helper()
	return h.sgwActivateIn("us-east-1", gatewayType, nil)
}

// sgwReady activates a gateway and allocates its first disk as cache.
func (h *harness) sgwReady(gatewayType string) string {
	h.t.Helper()
	arn := h.sgwActivate(gatewayType)
	expect(h.t, h.sgw("AddCache", map[string]any{"GatewayARN": arn, "DiskIds": []any{sgwDiskLayout[0]["DiskId"]}}), 200, "")
	return arn
}

func sgwErrorCode(r reply) string {
	detail, _ := r.body["error"].(map[string]any)
	return str(detail["errorCode"])
}

func expectSGW(t *testing.T, r reply, errorCode string) {
	t.Helper()
	expect(t, r, 400, "InvalidGatewayRequestException")
	if got := sgwErrorCode(r); got != errorCode {
		t.Fatalf("errorCode %q, want %q: %s", got, errorCode, r.raw)
	}
}

func sgwRows(t *testing.T, h *harness) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT kind||' '||arn||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='storagegateway' ORDER BY seq",
		"SELECT activation_key||' '||region||' '||issued_ms FROM aws_storagegateway_activation_keys ORDER BY activation_key",
		"SELECT region||' '||barcode FROM aws_storagegateway_barcodes ORDER BY barcode",
		"SELECT region||' '||operation||' '||token||' '||result FROM aws_storagegateway_tokens ORDER BY token",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, line)
		}
		rows.Close()
	}
	return out.String()
}

func TestStorageGatewayActivationLifecycleAndWireShapes(t *testing.T) {
	h := sgwHarness(t)
	key := h.sgwKey("us-east-1")
	if !regexp.MustCompile(`^[A-Z0-9]{5}(-[A-Z0-9]{5}){4}$`).MatchString(key) {
		t.Fatalf("activation key %q", key)
	}
	r := h.sgw("ActivateGateway", map[string]any{"ActivationKey": key, "GatewayName": "edge one", "GatewayTimezone": "GMT-4:00", "GatewayRegion": "us-east-1",
		"GatewayType": "VTL", "TapeDriveType": "IBM-ULT3580-TD5", "MediumChangerType": "AWS-Gateway-VTL", "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	expect(t, r, 200, "")
	arn := str(r.body["GatewayARN"])
	if !regexp.MustCompile(`^arn:aws:storagegateway:us-east-1:000000000000:gateway/sgw-[0-9A-F]{8}$`).MatchString(arn) || len(r.body) != 1 {
		t.Fatalf("activate %s", r.raw)
	}
	// The key is single use.
	again := h.sgw("ActivateGateway", map[string]any{"ActivationKey": key, "GatewayName": "edge two", "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1"})
	expectSGW(t, again, "ActivationKeyNotFound")

	info := h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": arn})
	expect(t, info, 200, "")
	b := info.body
	if b["GatewayARN"] != arn || b["GatewayId"] != arn[len(arn)-12:] || b["GatewayName"] != "edge one" || b["GatewayTimezone"] != "GMT-4:00" ||
		b["GatewayState"] != "RUNNING" || b["GatewayType"] != "VTL" || b["HostEnvironment"] != "OTHER" || b["EndpointType"] != "STANDARD" {
		t.Fatalf("describe %s", info.raw)
	}
	for _, internal := range []string{"Disks", "TapeDriveType", "ActivatedDate", "GatewayOperationalState"} {
		if _, leaked := b[internal]; leaked {
			t.Fatalf("describe leaks %s: %s", internal, info.raw)
		}
	}
	if fmt.Sprint(b["GatewayNetworkInterfaces"]) != "[map[Ipv4Address:127.0.0.1]]" || fmt.Sprint(b["Tags"]) != "[map[Key:team Value:a]]" {
		t.Fatalf("describe %s", info.raw)
	}

	list := h.sgw("ListGateways", nil)
	expect(t, list, 200, "")
	gateways := list.body["Gateways"].([]any)
	if len(gateways) != 1 || fmt.Sprint(gateways[0]) != fmt.Sprintf("map[GatewayARN:%s GatewayId:%s GatewayName:edge one GatewayOperationalState:ACTIVE GatewayType:VTL HostEnvironment:OTHER]", arn, arn[len(arn)-12:]) {
		t.Fatalf("list %s", list.raw)
	}

	disks := h.sgw("ListLocalDisks", map[string]any{"GatewayARN": arn})
	expect(t, disks, 200, "")
	items := disks.body["Disks"].([]any)
	first := items[0].(map[string]any)
	if len(items) != 2 || disks.body["GatewayARN"] != arn || first["DiskId"] != "pci-0000:03:00.0-scsi-0:0:1:0" || first["DiskStatus"] != "present" ||
		fmt.Sprint(first["DiskSizeInBytes"]) != "161061273600" || first["DiskAllocationType"] != nil {
		t.Fatalf("disks %s", disks.raw)
	}
	expect(t, h.sgw("AddCache", map[string]any{"GatewayARN": arn, "DiskIds": []any{first["DiskId"]}}), 200, "")
	expectSGW(t, h.sgw("AddCache", map[string]any{"GatewayARN": arn, "DiskIds": []any{first["DiskId"]}}), "DiskAlreadyAllocated")
	expectSGW(t, h.sgw("AddCache", map[string]any{"GatewayARN": arn, "DiskIds": []any{"pci-0000:03:00.0-scsi-0:0:9:0"}}), "DiskDoesNotExist")
	disks = h.sgw("ListLocalDisks", map[string]any{"GatewayARN": arn})
	if disks.body["Disks"].([]any)[0].(map[string]any)["DiskAllocationType"] != "CACHE_STORAGE" || disks.body["Disks"].([]any)[1].(map[string]any)["DiskAllocationType"] != nil {
		t.Fatalf("disks after cache %s", disks.raw)
	}

	expect(t, h.sgw("ShutdownGateway", map[string]any{"GatewayARN": arn}), 200, "")
	if r := h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": arn}); r.body["GatewayState"] != "SHUTDOWN" {
		t.Fatalf("after shutdown %s", r.raw)
	}
	for _, op := range []string{"ListLocalDisks", "DeleteGateway", "ShutdownGateway", "DescribeTapes"} {
		expectSGW(t, h.sgw(op, map[string]any{"GatewayARN": arn}), "GatewayNotConnected")
	}
	expect(t, h.sgw("ListGateways", nil), 200, "")
	expect(t, h.sgw("StartGateway", map[string]any{"GatewayARN": arn}), 200, "")
	expect(t, h.sgw("StartGateway", map[string]any{"GatewayARN": arn}), 200, "")
	if r := h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": arn}); r.body["GatewayState"] != "RUNNING" {
		t.Fatalf("after start %s", r.raw)
	}
	deleted := h.sgw("DeleteGateway", map[string]any{"GatewayARN": arn})
	expect(t, deleted, 200, "")
	if deleted.body["GatewayARN"] != arn {
		t.Fatalf("delete %s", deleted.raw)
	}
	expectSGW(t, h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": arn}), "GatewayNotFound")
	if rows := sgwRows(t, h); rows != "" {
		t.Fatalf("rows left %s", rows)
	}
}

func TestStorageGatewayActivationRefusalsChangeNothing(t *testing.T) {
	h := sgwHarness(t)
	key := h.sgwKey("us-east-1")
	base := func(extra map[string]any) map[string]any {
		input := map[string]any{"ActivationKey": key, "GatewayName": "gw", "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1"}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	before := sgwRows(t, h)
	for _, c := range []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"region", map[string]any{"GatewayRegion": "ap-northeast-1"}, "RegionInvalid"},
		{"timezone", map[string]any{"GatewayTimezone": "UTC"}, "InvalidParameters"},
		{"timezone hour", map[string]any{"GatewayTimezone": "GMT+15:00"}, "InvalidParameters"},
		{"timezone minutes", map[string]any{"GatewayTimezone": "GMT+1:60"}, "InvalidParameters"},
		{"fsx", map[string]any{"GatewayType": "FILE_FSX_SMB"}, "NotSupported"},
		{"type", map[string]any{"GatewayType": "VTL_SNOW"}, "InvalidParameters"},
		{"drive", map[string]any{"TapeDriveType": "IBM-ULT3580-TD6"}, "InvalidParameters"},
		{"changer", map[string]any{"MediumChangerType": "STK-L701"}, "InvalidParameters"},
		{"control", map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "a\x00b"}}}, "InvalidParameters"},
		{"aws tag", map[string]any{"Tags": []any{map[string]any{"Key": "AWS:k", "Value": "v"}}}, "InvalidParameters"},
		{"repeated tag", map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}}}, "InvalidParameters"},
		{"unknown key", map[string]any{"ActivationKey": "AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"}, "ActivationKeyNotFound"},
	} {
		t.Run(c.name, func(t *testing.T) { expectSGW(t, h.sgw("ActivateGateway", base(c.extra)), c.code) })
	}
	expect(t, h.sgw("ActivateGateway", base(map[string]any{"GatewayName": "a/b"})), 400, "InvalidGatewayRequestException")
	tags := []any{}
	for i := 0; i < 51; i++ {
		tags = append(tags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	expectSGW(t, h.sgw("ActivateGateway", base(map[string]any{"Tags": tags})), "InvalidParameters")
	// A key of another Region is refused at that Region's endpoint.
	other := h.sgwKey("ap-northeast-1")
	expectSGW(t, h.sgw("ActivateGateway", base(map[string]any{"ActivationKey": other})), "ActivationKeyInvalid")
	h.policy.deny["storagegateway:ActivateGateway"] = true
	expect(t, h.sgw("ActivateGateway", base(nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "storagegateway:ActivateGateway")
	h.policy.deny["storagegateway:AddTagsToResource"] = true
	expect(t, h.sgw("ActivateGateway", base(map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})), 403, "AccessDeniedException")
	if after := sgwRows(t, h); after == before || !strings.Contains(after, key) {
		t.Fatalf("refusals consumed the key: %s", after)
	}
	// An untagged activation needs no tagging permission.
	expect(t, h.sgw("ActivateGateway", base(nil)), 200, "")
}

func TestStorageGatewayActivationKeyExpiresAfterThirtyMinutes(t *testing.T) {
	h := sgwHarness(t)
	early := h.sgwKey("us-east-1")
	h.now = h.now.Add(29*time.Minute + 59*time.Second)
	late := h.sgwKey("us-east-1")
	input := func(key string) map[string]any {
		return map[string]any{"ActivationKey": key, "GatewayName": "gw", "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1"}
	}
	expect(t, h.sgw("ActivateGateway", input(early)), 200, "")
	h.now = h.now.Add(30 * time.Minute)
	expectSGW(t, h.sgw("ActivateGateway", input(late)), "ActivationKeyExpired")
	// Issuing a key removes the expired ones.
	h.sgwKey("us-east-1")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_storagegateway_activation_keys").Scan(&n); err != nil || n != 1 {
		t.Fatalf("keys %d %v", n, err)
	}
	if _, err := h.engine.IssueStorageGatewayActivationKey(context.Background(), "eu-west-9"); err == nil {
		t.Fatal("a key for an unknown Region was issued")
	}
}

func TestStorageGatewayPendingKeysAndGatewaysAreBounded(t *testing.T) {
	h := sgwHarness(t)
	for i := 0; i < sgwPendingKeys; i++ {
		h.sgwKey("us-east-1")
	}
	if _, err := h.engine.IssueStorageGatewayActivationKey(context.Background(), "us-east-1"); err == nil {
		t.Fatal("101st pending key issued")
	}
	// Another Region has its own allowance.
	h.sgwKey("ap-northeast-1")
	if _, err := h.db.Exec("DELETE FROM aws_storagegateway_activation_keys"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sgwGatewaysPerReg; i++ {
		h.sgwActivate("CACHED")
	}
	key := h.sgwKey("us-east-1")
	r := h.sgw("ActivateGateway", map[string]any{"ActivationKey": key, "GatewayName": "gw", "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1"})
	expect(t, r, 400, "InvalidGatewayRequestException")
	if !strings.Contains(r.raw, "at most 20 gateways") {
		t.Fatalf("limit %s", r.raw)
	}
	h.sgwActivateIn("ap-northeast-1", "CACHED", nil)
}

func TestStorageGatewayListGatewaysPagesInARNOrder(t *testing.T) {
	h := sgwHarness(t)
	var arns []string
	for i := 0; i < 5; i++ {
		arns = append(arns, h.sgwActivate("CACHED"))
	}
	h.sgwActivateIn("ap-northeast-1", "VTL", nil)
	var seen []string
	marker := ""
	for pages := 0; ; pages++ {
		input := map[string]any{"Limit": 2}
		if marker != "" {
			input["Marker"] = marker
		}
		r := h.sgw("ListGateways", input)
		expect(t, r, 200, "")
		for _, item := range r.body["Gateways"].([]any) {
			seen = append(seen, str(item.(map[string]any)["GatewayARN"]))
		}
		marker = str(r.body["Marker"])
		if marker == "" {
			if pages != 2 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
	}
	sorted := append([]string(nil), arns...)
	sortStrings(sorted)
	if strings.Join(seen, ",") != strings.Join(sorted, ",") {
		t.Fatalf("seen %v want %v", seen, sorted)
	}
	expectSGW(t, h.sgw("ListGateways", map[string]any{"Marker": "nonsense"}), "InvalidParameters")
	first := h.sgw("ListGateways", map[string]any{"Limit": 1})
	expectSGW(t, h.sgw("ListTapes", map[string]any{"Marker": first.body["Marker"]}), "InvalidParameters")
	expectSGW(t, h.sgwIn("ap-northeast-1", "ListGateways", map[string]any{"Marker": first.body["Marker"]}), "InvalidParameters")
}

func sortStrings(items []string) {
	for i := range items {
		for j := i + 1; j < len(items); j++ {
			if items[j] < items[i] {
				items[i], items[j] = items[j], items[i]
			}
		}
	}
}

func TestStorageGatewayRegionsAreIsolatedAndStateSurvivesRestart(t *testing.T) {
	h := sgwHarness(t)
	arn := h.sgwReady("VTL")
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": arn, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "TAPE0001"}), 200, "")
	for _, op := range []string{"DescribeGatewayInformation", "ListLocalDisks", "DeleteGateway"} {
		expectSGW(t, h.sgwIn("ap-northeast-1", op, map[string]any{"GatewayARN": arn}), "GatewayNotFound")
	}
	if r := h.sgwIn("ap-northeast-1", "ListTapes", nil); len(r.body["TapeInfos"].([]any)) != 0 {
		t.Fatalf("tapes leak %s", r.raw)
	}
	expect(t, h.sgwIn("ap-northeast-1", "ListTagsForResource", map[string]any{"ResourceARN": arn}), 400, "InvalidGatewayRequestException")
	before := sgwRows(t, h)
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{storageGateway})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if after := sgwRows(t, h); after != before {
		t.Fatalf("restart changed rows:\n%s\n%s", before, after)
	}
	r := h.sgw("DescribeTapes", map[string]any{"GatewayARN": arn})
	if len(r.body["Tapes"].([]any)) != 1 {
		t.Fatalf("after restart %s", r.raw)
	}
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": arn, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "TAPE0002"}), 200, "")
}

func TestStorageGatewayUnboundOperationsAnswer501(t *testing.T) {
	h := sgwHarness(t)
	for _, op := range []string{"CreateSMBFileShare", "CreateStorediSCSIVolume", "AddUploadBuffer", "RetrieveTapeArchive", "UpdateNFSFileShare", "DisableGateway", "RefreshCache", "UpdateGatewayInformation"} {
		expect(t, h.sgw(op, map[string]any{}), 501, "UnknownOperationException")
	}
	expect(t, h.sgw("NoSuchOperation", map[string]any{}), 400, "")
}

func TestStorageGatewayTapePoolsStoredByThePreviousVersionStillWork(t *testing.T) {
	h := sgwHarness(t)
	// A row exactly as the previous release's generic CreateTapePool wrote it.
	arn := "arn:aws:storagegateway:us-east-1:000000000000:tapepool/pool-0a1b2c3d"
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('storagegateway','us-east-1','tapePool','','pool-0a1b2c3d','legacy','`+arn+`','{"PoolARN":"`+arn+`","PoolName":"legacy","PoolStatus":"ACTIVE","RetentionLockTimeInDays":0,"RetentionLockType":"NONE","StorageClass":"GLACIER"}','{"team":"a"}',7,1)`)
	listed := h.sgw("ListTapePools", nil)
	if !strings.Contains(listed.raw, arn) {
		t.Fatalf("legacy pool %s", listed.raw)
	}
	gw := h.sgwReady("VTL")
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "OLDPOOL1", "PoolId": "pool-0a1b2c3d"}), 200, "")
	expect(t, h.sgw("DeleteTapePool", map[string]any{"PoolARN": arn}), 400, "InvalidGatewayRequestException")
	expect(t, h.sgw("DeleteTape", map[string]any{"GatewayARN": gw, "TapeARN": "arn:aws:storagegateway:us-east-1:000000000000:tape/OLDPOOL1"}), 200, "")
	expect(t, h.sgw("RemoveTagsFromResource", map[string]any{"ResourceARN": arn, "TagKeys": []any{"team"}}), 200, "")
	expect(t, h.sgw("DeleteTapePool", map[string]any{"PoolARN": arn}), 200, "")
}

func TestStorageGatewayGenericTagsReachGatewaysTapesVolumesAndShares(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	expect(t, h.sgw("AddTagsToResource", map[string]any{"ResourceARN": gw, "Tags": []any{map[string]any{"Key": "stage", "Value": "dev"}}}), 200, "")
	if r := h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": gw}); fmt.Sprint(r.body["Tags"]) != "[map[Key:stage Value:dev]]" {
		t.Fatalf("tags %s", r.raw)
	}
	before := sgwRows(t, h)
	for _, bad := range []any{
		[]any{map[string]any{"Key": "aws:stage", "Value": "x"}},
		[]any{map[string]any{"Key": "k", "Value": "line\nbreak"}},
		[]any{map[string]any{"Key": "k", "Value": "1"}, map[string]any{"Key": "k", "Value": "2"}},
	} {
		expectSGW(t, h.sgw("AddTagsToResource", map[string]any{"ResourceARN": gw, "Tags": bad}), "InvalidParameters")
	}
	if after := sgwRows(t, h); after != before {
		t.Fatalf("refused tagging changed state")
	}
	// A key stored before the check existed can still be removed.
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET tags='{"aws:old":"v","stage":"dev"}' WHERE arn=?`, gw); err != nil {
		t.Fatal(err)
	}
	expect(t, h.sgw("RemoveTagsFromResource", map[string]any{"ResourceARN": gw, "TagKeys": []any{"stage", "aws:old"}}), 200, "")
	if r := h.sgw("ListTagsForResource", map[string]any{"ResourceARN": gw}); fmt.Sprint(r.body["Tags"]) != "[]" {
		t.Fatalf("tags %s", r.raw)
	}
}
