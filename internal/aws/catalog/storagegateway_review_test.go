package catalog

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func sgwShareInput(gw, token, bucket string) map[string]any {
	return map[string]any{"GatewayARN": gw, "ClientToken": token, "Role": "arn:aws:iam::000000000000:role/r", "LocationARN": "arn:aws:s3:::" + bucket}
}

func TestStorageGatewayShareQuotasAndListsStayInTheirRegion(t *testing.T) {
	h := sgwHarness(t)
	east := h.sgwActivate("FILE_S3")
	tokyo := h.sgwActivateIn("ap-northeast-1", "FILE_S3", nil)
	expect(t, h.sgw("CreateNFSFileShare", sgwShareInput(east, "east-1", "shared-bucket")), 200, "")
	// The same bucket in another Region: the quota is one share per bucket in each Region.
	expect(t, h.sgwIn("ap-northeast-1", "CreateNFSFileShare", sgwShareInput(tokyo, "tokyo-1", "shared-bucket")), 200, "")
	expectSGW(t, h.sgw("CreateNFSFileShare", sgwShareInput(east, "east-2", "shared-bucket")), "InvalidParameters")
	// ListFileShares without GatewayARN lists only this Region's shares.
	for region, gw := range map[string]string{"us-east-1": east, "ap-northeast-1": tokyo} {
		r := h.sgwIn(region, "ListFileShares", nil)
		expect(t, r, 200, "")
		items := r.body["FileShareInfoList"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["GatewayARN"] != gw {
			t.Fatalf("%s lists %s", region, r.raw)
		}
	}
	vtl := h.sgwActivate("VTL")
	expectSGW(t, h.sgw("ListFileShares", map[string]any{"GatewayARN": vtl}), "NotSupported")
	expectSGW(t, h.sgw("ListFileShares", map[string]any{"Marker": "bogus"}), "InvalidParameters")
}

func TestStorageGatewayFiftySharesPerGateway(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("FILE_S3")
	for i := 0; i < sgwSharesPerGateway; i++ {
		expect(t, h.sgw("CreateNFSFileShare", sgwShareInput(gw, fmt.Sprintf("token-%02d", i), fmt.Sprintf("bucket-%02d", i))), 200, "")
	}
	r := h.sgw("CreateNFSFileShare", sgwShareInput(gw, "token-50", "bucket-50"))
	expect(t, r, 400, "InvalidGatewayRequestException")
	if !strings.Contains(r.raw, "at most 50 file shares") {
		t.Fatalf("limit %s", r.raw)
	}
	// Another gateway has its own allowance.
	other := h.sgwActivate("FILE_S3")
	expect(t, h.sgw("CreateNFSFileShare", sgwShareInput(other, "token-other", "bucket-50")), 200, "")
}

func TestStorageGatewayKMSEncryptedShareWithoutEncryptionTypeUsesSseKms(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("FILE_S3")
	in := sgwShareInput(gw, "kms-1", "kms-bucket")
	in["KMSEncrypted"] = true
	expectSGW(t, h.sgw("CreateNFSFileShare", in), "InvalidParameters")
	in["KMSKey"] = "alias/share"
	created := h.sgw("CreateNFSFileShare", in)
	expect(t, created, 200, "")
	d := h.sgw("DescribeNFSFileShares", map[string]any{"FileShareARNList": []any{created.body["FileShareARN"]}}).body["NFSFileShareInfoList"].([]any)[0].(map[string]any)
	if d["EncryptionType"] != "SseKms" || d["KMSEncrypted"] != true || d["KMSKey"] != "alias/share" {
		t.Fatalf("share %v", d)
	}
}

func TestStorageGatewayVolumeMarkersKeysShutdownAndDenial(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("CACHED")
	var arns []string
	for i := 0; i < 3; i++ {
		in := map[string]any{"GatewayARN": gw, "VolumeSizeInBytes": gib, "TargetName": fmt.Sprintf("t%d", i), "NetworkInterfaceId": "127.0.0.1", "ClientToken": fmt.Sprintf("vol-%d", i)}
		if i == 0 {
			in["KMSEncrypted"], in["KMSKey"] = true, "alias/vol"
		}
		r := h.sgw("CreateCachediSCSIVolume", in)
		expect(t, r, 200, "")
		arns = append(arns, str(r.body["VolumeARN"]))
	}
	var key any
	for _, v := range h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{arns[0]}}).body["CachediSCSIVolumes"].([]any) {
		key = v.(map[string]any)["KMSKey"]
	}
	if key != "alias/vol" {
		t.Fatalf("KMSKey %v", key)
	}
	seen := 0
	marker := ""
	for pages := 0; pages < 5; pages++ {
		in := map[string]any{"GatewayARN": gw, "Limit": 2}
		if marker != "" {
			in["Marker"] = marker
		}
		r := h.sgw("ListVolumes", in)
		expect(t, r, 200, "")
		seen += len(r.body["VolumeInfos"].([]any))
		if marker = str(r.body["Marker"]); marker == "" {
			break
		}
	}
	if seen != 3 {
		t.Fatalf("paged %d volumes", seen)
	}
	expectSGW(t, h.sgw("ListVolumes", map[string]any{"Marker": "bogus"}), "InvalidParameters")
	expectSGW(t, h.sgw("ListTapes", map[string]any{"Marker": "bogus"}), "InvalidParameters")
	// A denied new-volume ARN refuses the create and stores nothing.
	before := sgwRows(t, h)
	original := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "storagegateway:CreateCachediSCSIVolume" && strings.HasPrefix(resource, gw+"/volume/") {
			return "explicit-deny", nil
		}
		return original(ctx, principal, action, resource)
	}
	expect(t, h.sgw("CreateCachediSCSIVolume", map[string]any{"GatewayARN": gw, "VolumeSizeInBytes": gib, "TargetName": "denied", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "vol-denied"}), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = original
	if after := sgwRows(t, h); after != before {
		t.Fatal("a denied volume create changed state")
	}
	// DeleteVolume of a volume on a shut-down gateway is GatewayNotConnected and keeps it.
	expect(t, h.sgw("ShutdownGateway", map[string]any{"GatewayARN": gw}), 200, "")
	expectSGW(t, h.sgw("DeleteVolume", map[string]any{"VolumeARN": arns[1]}), "GatewayNotConnected")
	expect(t, h.sgw("StartGateway", map[string]any{"GatewayARN": gw}), 200, "")
	if r := h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{arns[1]}}); len(r.body["CachediSCSIVolumes"].([]any)) != 1 {
		t.Fatalf("volume deleted while shut down: %s", r.raw)
	}
}

func TestStorageGatewayAddCacheRefusesStoredGateways(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("STORED")
	before := sgwRows(t, h)
	expectSGW(t, h.sgw("AddCache", map[string]any{"GatewayARN": gw, "DiskIds": []any{sgwDiskLayout[0]["DiskId"]}}), "NotSupported")
	if after := sgwRows(t, h); after != before {
		t.Fatal("AddCache on a STORED gateway changed state")
	}
}

func TestStorageGatewayBarcodeRecordIsBoundedPerRegion(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sgwBarcodesPerReg; i++ {
		if _, err := tx.Exec("INSERT INTO aws_storagegateway_barcodes(region,barcode) VALUES('us-east-1',?)", fmt.Sprintf("USED%06d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "FULL01"})
	expect(t, r, 400, "InvalidGatewayRequestException")
	if !strings.Contains(r.raw, "at most 10000 barcodes") {
		t.Fatalf("bound %s", r.raw)
	}
	// The other Region is not affected.
	tokyo := h.sgwActivateIn("ap-northeast-1", "VTL", nil)
	expect(t, h.sgwIn("ap-northeast-1", "AddCache", map[string]any{"GatewayARN": tokyo, "DiskIds": []any{sgwDiskLayout[0]["DiskId"]}}), 200, "")
	expect(t, h.sgwIn("ap-northeast-1", "CreateTapeWithBarcode", map[string]any{"GatewayARN": tokyo, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "FULL01"}), 200, "")
}

func TestAFileShareOperationEndsWithItsTime(t *testing.T) {
	late := &portClient{ctx: context.Background(), until: time.Now().Add(-time.Second)}
	op := &sgwTx{nfsTx: &nfsTx{nfsSession: &nfsSession{client: late}}}
	if _, err := op.find(""); err != nfsTryLater || op.allow("s3:GetObject", "") != nfsTryLater {
		t.Fatal("an operation goes on after its time", err)
	}
}

func TestAFullMemoryLeavesTheHeadOfACall(t *testing.T) {
	large := bytes.Repeat([]byte("x"), 5000)
	in := io.MultiReader(strings.NewReader("\x00\x00\x13\x88"), bytes.NewReader(large), strings.NewReader("\x80\x00\x13\x88"), bytes.NewReader(large), strings.NewReader("\x80\x00\x00\x05small"))
	full := func(int64) bool { return false }
	if record, whole, err := rpcCall(in, full); len(record) != rpcHead || whole || err != nil {
		t.Fatal(len(record), whole, err)
	}
	if record, whole, err := rpcCall(in, full); string(record) != "small" || !whole || err != nil {
		t.Fatal(string(record), whole, err)
	}
}

func TestACallWithARepeatedIDIsNoResend(t *testing.T) {
	var replies nfsReplies
	one, two := t.Context(), context.WithoutCancel(t.Context())
	replies.add(nfsReplied{call: "7 REMOVE dir/a", by: one, at: time.Now()})
	_, same := replies.find(one, "7 REMOVE dir/a", "dir/a")
	_, resent := replies.find(two, "7 REMOVE dir/a", "dir/a")
	replies.add(nfsReplied{call: "8 CREATE dir/a", by: two, at: time.Now()})
	_, later := replies.find(two, "7 REMOVE dir/a", "dir/a")
	if same || !resent || later {
		t.Fatal(same, resent, later)
	}
}

func TestSavedDataLeavesTheMemoryOfAnIdleWriter(t *testing.T) {
	ports := &LocalPorts{}
	open := &nfsOpen{pending: map[int64]nfsPending{}}
	writer := &nfsSession{client: &portClient{e: &Engine{cfg: Config{Ports: ports}}}, open: open}
	file := nfsPending{data: make([]byte, 1<<20), by: writer}
	writer.pending = file.cost()
	open.pending[1] = file
	if !writer.keep(1<<20) || ports.held < 2<<20-portFreeHeld {
		t.Fatal("the file and the call do not count", ports.held)
	}
	open.forget(1) // as another connection does with COMMIT, while the writer sends a call
	if ports.held != 1<<20-portFreeHeld {
		t.Fatal("only the call has to count", ports.held)
	}
}
