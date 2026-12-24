package catalog

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestStorageGatewayTapesLifecycleAndLimits(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("VTL")
	tape := func(extra map[string]any) map[string]any {
		input := map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "ABCDE1"}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	expectSGW(t, h.sgw("CreateTapeWithBarcode", tape(nil)), "NoDisksAvailable")
	expect(t, h.sgw("AddCache", map[string]any{"GatewayARN": gw, "DiskIds": []any{sgwDiskLayout[1]["DiskId"]}}), 200, "")
	for _, c := range []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"not aligned", map[string]any{"TapeSizeInBytes": sgwTapeMin + 1}, "DiskSizeNotGigAligned"},
		{"too small", map[string]any{"TapeSizeInBytes": sgwTapeMin - gib}, "InvalidParameters"},
		{"too large", map[string]any{"TapeSizeInBytes": sgwTapeMax + gib}, "InvalidParameters"},
		{"key without encryption", map[string]any{"KMSKey": "alias/tapes"}, "InvalidParameters"},
		{"encryption without key", map[string]any{"KMSEncrypted": true}, "InvalidParameters"},
		{"unknown pool", map[string]any{"PoolId": "pool-12345678"}, "InvalidParameters"},
	} {
		t.Run(c.name, func(t *testing.T) { expectSGW(t, h.sgw("CreateTapeWithBarcode", tape(c.extra)), c.code) })
	}
	expect(t, h.sgw("CreateTapeWithBarcode", tape(map[string]any{"TapeBarcode": "abcde"})), 400, "InvalidGatewayRequestException")
	pool := h.sgw("CreateTapePool", map[string]any{"PoolName": "deep", "StorageClass": "DEEP_ARCHIVE"})
	expect(t, pool, 200, "")
	poolID := str(pool.body["PoolARN"])[strings.LastIndex(str(pool.body["PoolARN"]), "/")+1:]
	created := h.sgw("CreateTapeWithBarcode", tape(map[string]any{"TapeSizeInBytes": sgwTapeMax, "KMSEncrypted": true, "KMSKey": "alias/tapes", "PoolId": poolID, "Worm": true,
		"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}))
	expect(t, created, 200, "")
	arn := str(created.body["TapeARN"])
	if arn != "arn:aws:storagegateway:us-east-1:000000000000:tape/ABCDE1" {
		t.Fatalf("created %s", created.raw)
	}
	expectSGW(t, h.sgw("CreateTapeWithBarcode", tape(nil)), "InvalidParameters")
	described := h.sgw("DescribeTapes", map[string]any{"GatewayARN": gw})
	expect(t, described, 200, "")
	d := described.body["Tapes"].([]any)[0].(map[string]any)
	if d["TapeARN"] != arn || d["TapeBarcode"] != "ABCDE1" || d["TapeStatus"] != "AVAILABLE" || fmt.Sprint(d["TapeSizeInBytes"]) != fmt.Sprint(sgwTapeMax) ||
		fmt.Sprint(d["TapeUsedInBytes"]) != "0" || d["KMSKey"] != "alias/tapes" || d["PoolId"] != poolID || d["Worm"] != true || d["GatewayARN"] != nil {
		t.Fatalf("describe %s", described.raw)
	}
	// Timestamps are epoch seconds with milliseconds on the wire.
	if fmt.Sprint(d["TapeCreatedDate"]) != "1793966400.123" || fmt.Sprint(d["PoolEntryDate"]) != "1793966400.123" {
		t.Fatalf("timestamps %s", described.raw)
	}
	listed := h.sgw("ListTapes", nil)
	info := listed.body["TapeInfos"].([]any)[0].(map[string]any)
	if info["GatewayARN"] != gw || info["TapeStatus"] != "AVAILABLE" || info["KMSKey"] != nil || info["PoolId"] != poolID {
		t.Fatalf("list %s", listed.raw)
	}
	tags := h.sgw("ListTagsForResource", map[string]any{"ResourceARN": arn})
	if fmt.Sprint(tags.body["Tags"]) != "[map[Key:k Value:v]]" {
		t.Fatalf("tags %s", tags.raw)
	}
	// A pool holding a tape is not deleted.
	expect(t, h.sgw("DeleteTapePool", map[string]any{"PoolARN": pool.body["PoolARN"]}), 400, "InvalidGatewayRequestException")

	other := h.sgwReady("VTL")
	expectSGW(t, h.sgw("DeleteTape", map[string]any{"GatewayARN": other, "TapeARN": arn}), "TapeCartridgeNotFound")
	deleted := h.sgw("DeleteTape", map[string]any{"GatewayARN": gw, "TapeARN": arn})
	expect(t, deleted, 200, "")
	if deleted.body["TapeARN"] != arn {
		t.Fatalf("delete %s", deleted.raw)
	}
	expectSGW(t, h.sgw("DeleteTape", map[string]any{"GatewayARN": gw, "TapeARN": arn}), "TapeCartridgeNotFound")
	// Barcodes are never reused, also after the tape is deleted.
	expectSGW(t, h.sgw("CreateTapeWithBarcode", tape(nil)), "InvalidParameters")
	expect(t, h.sgw("DeleteTapePool", map[string]any{"PoolARN": pool.body["PoolARN"]}), 200, "")

	batch := h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "token-1", "NumTapesToCreate": 3, "TapeBarcodePrefix": "AB"})
	expect(t, batch, 200, "")
	arns := batch.body["TapeARNs"].([]any)
	pattern := regexp.MustCompile(`^arn:aws:storagegateway:us-east-1:000000000000:tape/AB[0-9A-F]{8}$`)
	if len(arns) != 3 || !pattern.MatchString(str(arns[0])) {
		t.Fatalf("batch %s", batch.raw)
	}
	replay := h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "token-1", "NumTapesToCreate": 3, "TapeBarcodePrefix": "AB"})
	if fmt.Sprint(replay.body["TapeARNs"]) != fmt.Sprint(arns) {
		t.Fatalf("replay %s", replay.raw)
	}
	expectSGW(t, h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "token-1", "NumTapesToCreate": 2, "TapeBarcodePrefix": "AB"}), "InvalidParameters")
	// The token is forgotten after 24 hours and then creates new tapes.
	h.now = h.now.Add(sgwTokenLifetime)
	fresh := h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "token-1", "NumTapesToCreate": 3, "TapeBarcodePrefix": "AB"})
	if fmt.Sprint(fresh.body["TapeARNs"]) == fmt.Sprint(arns) {
		t.Fatalf("expired token replayed %s", fresh.raw)
	}
	if n := len(h.sgw("ListTapes", nil).body["TapeInfos"].([]any)); n != 6 {
		t.Fatalf("tapes %d", n)
	}
	cached := h.sgwReady("CACHED")
	expectSGW(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": cached, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "ZZZZZ"}), "NotSupported")
	expectSGW(t, h.sgw("DescribeTapes", map[string]any{"GatewayARN": cached}), "NotSupported")
}

func TestStorageGatewayTapeCountAndCapacityLimits(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	// Store 1,499 tapes directly, then fill the 1,500th through the API.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < sgwTapesPerGateway-1; i++ {
		barcode := fmt.Sprintf("FILL%04d", i)
		arn := "arn:aws:storagegateway:us-east-1:000000000000:tape/" + barcode
		if err := insertRow(tx, row{Service: sgwModel, Region: "us-east-1", Kind: "tape", Parent: gw, ID: barcode, Name: barcode, ARN: arn,
			Document: map[string]any{"TapeARN": arn, "TapeSizeInBytes": sgwTapeMin}, Tags: map[string]string{}, Seq: int64(100000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expectSGW(t, h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "token-2", "NumTapesToCreate": 2, "TapeBarcodePrefix": "L"}), "MaximumTapeCartridgeCountExceeded")
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "LAST1"}), 200, "")
	expectSGW(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "LAST2"}), "MaximumTapeCartridgeCountExceeded")
	// DescribeTapes and ListTapes page by 100 with a marker.
	seen := map[string]bool{}
	marker := ""
	for {
		input := map[string]any{"GatewayARN": gw}
		if marker != "" {
			input["Marker"] = marker
		}
		r := h.sgw("DescribeTapes", input)
		expect(t, r, 200, "")
		page := r.body["Tapes"].([]any)
		if len(page) > sgwDefaultPage {
			t.Fatalf("page of %d", len(page))
		}
		for _, item := range page {
			seen[str(item.(map[string]any)["TapeARN"])] = true
		}
		if marker = str(r.body["Marker"]); marker == "" {
			break
		}
	}
	if len(seen) != sgwTapesPerGateway {
		t.Fatalf("paged %d tapes", len(seen))
	}
	// The byte limit: 1 PiB on one gateway, with a second gateway.
	big := h.sgwReady("VTL")
	tx, _ = h.db.Begin()
	for i := 0; i < 68; i++ {
		barcode := fmt.Sprintf("BIG%04d", i)
		arn := "arn:aws:storagegateway:us-east-1:000000000000:tape/" + barcode
		if err := insertRow(tx, row{Service: sgwModel, Region: "us-east-1", Kind: "tape", Parent: big, ID: barcode, Name: barcode, ARN: arn,
			Document: map[string]any{"TapeARN": arn, "TapeSizeInBytes": sgwTapeMax}, Tags: map[string]string{}, Seq: int64(200000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	// 68 * 15 TiB = 1020 TiB; 4 TiB more is allowed, 5 TiB is not.
	expectSGW(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": big, "TapeSizeInBytes": 5 * tib, "TapeBarcode": "OVER1"}), "MaximumTapeCartridgeCountExceeded")
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": big, "TapeSizeInBytes": 4 * tib, "TapeBarcode": "FITS1"}), 200, "")
}

func TestStorageGatewayCachedVolumesLifecycle(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("CACHED")
	volume := func(extra map[string]any) map[string]any {
		input := map[string]any{"GatewayARN": gw, "VolumeSizeInBytes": 10 * gib, "TargetName": "data", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "vol-token"}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(nil)), "NoDisksAvailable")
	expect(t, h.sgw("AddCache", map[string]any{"GatewayARN": gw, "DiskIds": []any{sgwDiskLayout[0]["DiskId"], sgwDiskLayout[1]["DiskId"]}}), 200, "")
	for _, c := range []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"interface", map[string]any{"NetworkInterfaceId": "10.0.0.1"}, "InvalidParameters"},
		{"too large", map[string]any{"VolumeSizeInBytes": sgwVolumeMax + 1}, "InvalidParameters"},
		{"empty", map[string]any{"VolumeSizeInBytes": 0}, "InvalidParameters"},
		{"snapshot", map[string]any{"SnapshotId": "snap-1122aabb"}, "NotSupported"},
		{"source", map[string]any{"SourceVolumeARN": gw + "/volume/vol-11223344"}, "NotSupported"},
		{"key", map[string]any{"KMSKey": "alias/v"}, "InvalidParameters"},
	} {
		t.Run(c.name, func(t *testing.T) { expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(c.extra)), c.code) })
	}
	created := h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}))
	expect(t, created, 200, "")
	arn := str(created.body["VolumeARN"])
	if !regexp.MustCompile(`^`+regexp.QuoteMeta(gw)+`/volume/vol-[0-9A-F]{8}$`).MatchString(arn) || created.body["TargetARN"] != gw+"/target/iqn.1997-05.com.amazon:data" {
		t.Fatalf("created %s", created.raw)
	}
	if replay := h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})); replay.body["VolumeARN"] != arn {
		t.Fatalf("replay %s", replay.raw)
	}
	expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"VolumeSizeInBytes": 20 * gib})), "InvalidParameters")
	expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"ClientToken": "other-token"})), "TargetAlreadyExists")
	described := h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{arn, arn}})
	expect(t, described, 200, "")
	items := described.body["CachediSCSIVolumes"].([]any)
	v := items[0].(map[string]any)
	attrs := v["VolumeiSCSIAttributes"].(map[string]any)
	if len(items) != 1 || v["VolumeARN"] != arn || v["VolumeType"] != "CACHED iSCSI" || v["VolumeStatus"] != "AVAILABLE" || v["VolumeAttachmentStatus"] != "ATTACHED" ||
		fmt.Sprint(v["VolumeSizeInBytes"]) != fmt.Sprint(10*gib) || v["TargetName"] != "data" || fmt.Sprint(v["CreatedDate"]) != "1793966400.123" ||
		attrs["TargetARN"] != created.body["TargetARN"] || fmt.Sprint(attrs["NetworkInterfacePort"]) != "3260" || attrs["ChapEnabled"] != false {
		t.Fatalf("describe %s", described.raw)
	}
	other := h.sgwReady("CACHED")
	expectSGW(t, h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{arn, other + "/volume/vol-00000000"}}), "InvalidParameters")
	listed := h.sgw("ListVolumes", map[string]any{"GatewayARN": gw})
	vi := listed.body["VolumeInfos"].([]any)[0].(map[string]any)
	if listed.body["GatewayARN"] != gw || vi["VolumeARN"] != arn || vi["GatewayId"] != gw[len(gw)-12:] || vi["VolumeType"] != "CACHED iSCSI" {
		t.Fatalf("list %s", listed.raw)
	}
	if all := h.sgw("ListVolumes", nil); len(all.body["VolumeInfos"].([]any)) != 1 || all.body["GatewayARN"] != nil {
		t.Fatalf("list all %s", all.raw)
	}
	for i := 1; i < sgwVolumesPerGW; i++ {
		expect(t, h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"TargetName": fmt.Sprintf("t%d", i), "ClientToken": fmt.Sprintf("token-%d", i)})), 200, "")
	}
	expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"TargetName": "t99", "ClientToken": "token-99"})), "MaximumVolumeCountExceeded")
	expect(t, h.sgw("CreateCachediSCSIVolume", map[string]any{"GatewayARN": other, "VolumeSizeInBytes": sgwVolumeMax, "TargetName": "big", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "big-token"}), 200, "")
	expect(t, h.sgw("DeleteVolume", map[string]any{"VolumeARN": arn}), 200, "")
	expectSGW(t, h.sgw("DeleteVolume", map[string]any{"VolumeARN": arn}), "VolumeNotFound")
	if r := h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{arn}}); len(r.body["CachediSCSIVolumes"].([]any)) != 0 {
		t.Fatalf("deleted volume described %s", r.raw)
	}
	vtl := h.sgwReady("VTL")
	expectSGW(t, h.sgw("CreateCachediSCSIVolume", volume(map[string]any{"GatewayARN": vtl, "ClientToken": "vtl-token"})), "NotSupported")
	expectSGW(t, h.sgw("ListVolumes", map[string]any{"GatewayARN": vtl}), "NotSupported")
	// Deleting the gateway removes its volumes; ListVolumes no longer lists them.
	expect(t, h.sgw("DeleteGateway", map[string]any{"GatewayARN": gw}), 200, "")
	if all := h.sgw("ListVolumes", nil); len(all.body["VolumeInfos"].([]any)) != 1 || strings.Contains(all.raw, gw) {
		t.Fatalf("volumes outlived the gateway %s", all.raw)
	}
}

func TestStorageGatewayNFSFileSharesLifecycle(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwActivate("FILE_S3")
	role := "arn:aws:iam::000000000000:role/gateway"
	share := func(extra map[string]any) map[string]any {
		input := map[string]any{"GatewayARN": gw, "ClientToken": "share-token", "Role": role, "LocationARN": "arn:aws:s3:::media-bucket"}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	for _, c := range []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"access point", map[string]any{"LocationARN": "arn:aws:s3:us-east-1:000000000000:accesspoint/ap"}, "NotSupported"},
		{"bad bucket", map[string]any{"LocationARN": "arn:aws:s3:::Bad_Bucket"}, "NotSupported"},
		{"dotted bucket", map[string]any{"LocationARN": "arn:aws:s3:::a..b"}, "NotSupported"},
		{"prefix without name", map[string]any{"LocationARN": "arn:aws:s3:::media-bucket/photos/"}, "InvalidParameters"},
		{"name chars", map[string]any{"FileShareName": "my share"}, "InvalidParameters"},
		{"client", map[string]any{"ClientList": []any{"10.0.0.0/33"}}, "InvalidParameters"},
		{"squash", map[string]any{"Squash": "RootSquashed"}, "InvalidParameters"},
		{"class", map[string]any{"DefaultStorageClass": "GLACIER"}, "InvalidParameters"},
		{"ttl", map[string]any{"CacheAttributes": map[string]any{"CacheStaleTimeoutInSeconds": 299}}, "InvalidParameters"},
		{"ttl high", map[string]any{"CacheAttributes": map[string]any{"CacheStaleTimeoutInSeconds": 2592001}}, "InvalidParameters"},
		{"kms mismatch", map[string]any{"KMSEncrypted": true, "EncryptionType": "SseS3"}, "InvalidParameters"},
		{"kms without key", map[string]any{"EncryptionType": "DsseKms"}, "InvalidParameters"},
	} {
		t.Run(c.name, func(t *testing.T) { expectSGW(t, h.sgw("CreateNFSFileShare", share(c.extra)), c.code) })
	}
	created := h.sgw("CreateNFSFileShare", share(map[string]any{"ClientList": []any{"10.0.0.0/16", "192.168.1.5"}, "Squash": "NoSquash",
		"CacheAttributes": map[string]any{"CacheStaleTimeoutInSeconds": 300}, "NFSFileShareDefaults": map[string]any{"FileMode": "0644"},
		"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}))
	expect(t, created, 200, "")
	arn := str(created.body["FileShareARN"])
	if !regexp.MustCompile(`^arn:aws:storagegateway:us-east-1:000000000000:share/share-[0-9A-F]{8}$`).MatchString(arn) {
		t.Fatalf("created %s", created.raw)
	}
	if replay := h.sgw("CreateNFSFileShare", share(map[string]any{"ClientList": []any{"10.0.0.0/16", "192.168.1.5"}, "Squash": "NoSquash",
		"CacheAttributes": map[string]any{"CacheStaleTimeoutInSeconds": 300}, "NFSFileShareDefaults": map[string]any{"FileMode": "0644"},
		"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})); replay.body["FileShareARN"] != arn {
		t.Fatalf("replay %s", replay.raw)
	}
	// One file share per S3 bucket, the documented quota.
	expectSGW(t, h.sgw("CreateNFSFileShare", share(map[string]any{"ClientToken": "share-token-2", "LocationARN": "arn:aws:s3:::media-bucket/other/", "FileShareName": "other"})), "InvalidParameters")
	described := h.sgw("DescribeNFSFileShares", map[string]any{"FileShareARNList": []any{arn}})
	expect(t, described, 200, "")
	d := described.body["NFSFileShareInfoList"].([]any)[0].(map[string]any)
	if d["FileShareARN"] != arn || d["FileShareStatus"] != "AVAILABLE" || d["GatewayARN"] != gw || !regexp.MustCompile("^/media-bucket-[0-9a-f]{32}$").MatchString(str(d["Path"])) || d["FileShareName"] != "media-bucket" ||
		d["Role"] != role || d["ObjectACL"] != "private" || d["DefaultStorageClass"] != "S3_STANDARD" || d["GuessMIMETypeEnabled"] != true || d["ReadOnly"] != false ||
		d["RequesterPays"] != false || d["EncryptionType"] != "SseS3" || d["KMSEncrypted"] != false || d["Squash"] != "NoSquash" ||
		fmt.Sprint(d["NFSFileShareDefaults"]) != "map[DirectoryMode:0777 FileMode:0644 GroupId:65534 OwnerId:65534]" ||
		fmt.Sprint(d["ClientList"]) != "[10.0.0.0/16 192.168.1.5]" || fmt.Sprint(d["Tags"]) != "[map[Key:k Value:v]]" || d["FileShareType"] != nil {
		t.Fatalf("describe %s", described.raw)
	}
	prefixed := h.sgw("CreateNFSFileShare", share(map[string]any{"ClientToken": "share-token-3", "LocationARN": "arn:aws:s3:::second-bucket/photos/", "FileShareName": "photos",
		"EncryptionType": "SseKms", "KMSKey": "alias/share"}))
	expect(t, prefixed, 200, "")
	listed := h.sgw("ListFileShares", map[string]any{"GatewayARN": gw, "Limit": 1})
	expect(t, listed, 200, "")
	first := listed.body["FileShareInfoList"].([]any)[0].(map[string]any)
	if first["FileShareType"] != "NFS" || first["GatewayARN"] != gw || str(listed.body["NextMarker"]) == "" || listed.body["Marker"] != nil {
		t.Fatalf("list %s", listed.raw)
	}
	next := h.sgw("ListFileShares", map[string]any{"GatewayARN": gw, "Limit": 1, "Marker": listed.body["NextMarker"]})
	if next.body["Marker"] != listed.body["NextMarker"] || next.body["NextMarker"] != nil || len(next.body["FileShareInfoList"].([]any)) != 1 {
		t.Fatalf("next %s", next.raw)
	}
	vtl := h.sgwActivate("VTL")
	expectSGW(t, h.sgw("CreateNFSFileShare", share(map[string]any{"GatewayARN": vtl, "ClientToken": "vtl-share"})), "NotSupported")
	expectSGW(t, h.sgw("ShutdownGateway", map[string]any{"GatewayARN": gw}), "NotSupported")
	expect(t, h.sgw("DeleteFileShare", map[string]any{"FileShareARN": arn, "ForceDelete": true}), 200, "")
	expectSGW(t, h.sgw("DeleteFileShare", map[string]any{"FileShareARN": arn}), "")
	// The bucket can back a new file share once the old one is gone.
	expect(t, h.sgw("CreateNFSFileShare", share(map[string]any{"ClientToken": "share-token-4"})), 200, "")
}

func TestStorageGatewayIAMAllowDenyAndExplicitDeny(t *testing.T) {
	h := sgwHarness(t)
	vtl := h.sgwReady("VTL")
	cached := h.sgwReady("CACHED")
	file := h.sgwActivate("FILE_S3")
	pool := h.sgw("CreateTapePool", map[string]any{"PoolName": "p", "StorageClass": "GLACIER"})
	poolARN := str(pool.body["PoolARN"])
	poolID := poolARN[strings.LastIndex(poolARN, "/")+1:]
	role := "arn:aws:iam::000000000000:role/gateway"
	tags := []any{map[string]any{"Key": "k", "Value": "v"}}
	cases := []struct {
		name, op string
		input    map[string]any
		deny     string
	}{
		{"tape pool", "CreateTapeWithBarcode", map[string]any{"GatewayARN": vtl, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "IAM01", "PoolId": poolID}, "storagegateway:CreateTapeWithBarcode " + poolARN},
		{"tape gateway", "CreateTapes", map[string]any{"GatewayARN": vtl, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "iam-1", "NumTapesToCreate": 1, "TapeBarcodePrefix": "I"}, "storagegateway:CreateTapes " + vtl},
		{"tape tags", "CreateTapeWithBarcode", map[string]any{"GatewayARN": vtl, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "IAM02", "Tags": tags}, "storagegateway:AddTagsToResource arn:aws:storagegateway:us-east-1:000000000000:tape/IAM02"},
		{"volume tags", "CreateCachediSCSIVolume", map[string]any{"GatewayARN": cached, "VolumeSizeInBytes": gib, "TargetName": "iam", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "iam-2", "Tags": tags}, "storagegateway:AddTagsToResource"},
		{"volume", "CreateCachediSCSIVolume", map[string]any{"GatewayARN": cached, "VolumeSizeInBytes": gib, "TargetName": "iam", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "iam-3"}, "storagegateway:CreateCachediSCSIVolume"},
		{"pass role", "CreateNFSFileShare", map[string]any{"GatewayARN": file, "ClientToken": "iam-4", "Role": role, "LocationARN": "arn:aws:s3:::iam-bucket"}, "iam:PassRole " + role},
		{"share tags", "CreateNFSFileShare", map[string]any{"GatewayARN": file, "ClientToken": "iam-5", "Role": role, "LocationARN": "arn:aws:s3:::iam-bucket", "Tags": tags}, "storagegateway:AddTagsToResource"},
		{"cache", "AddCache", map[string]any{"GatewayARN": vtl, "DiskIds": []any{sgwDiskLayout[1]["DiskId"]}}, "storagegateway:AddCache " + vtl},
		{"shutdown", "ShutdownGateway", map[string]any{"GatewayARN": vtl}, "storagegateway:ShutdownGateway " + vtl},
		{"delete", "DeleteGateway", map[string]any{"GatewayARN": vtl}, "storagegateway:DeleteGateway " + vtl},
		{"list", "ListGateways", nil, "storagegateway:ListGateways *"},
		{"list tapes", "ListTapes", nil, "storagegateway:ListTapes *"},
		{"list volumes", "ListVolumes", nil, "storagegateway:ListVolumes *"},
		{"list gateway volumes", "ListVolumes", map[string]any{"GatewayARN": cached}, "storagegateway:ListVolumes *"},
		{"list gateway shares", "ListFileShares", map[string]any{"GatewayARN": file}, "storagegateway:ListFileShares *"},
		{"list shares", "ListFileShares", nil, "storagegateway:ListFileShares *"},
		{"disks", "ListLocalDisks", map[string]any{"GatewayARN": vtl}, "storagegateway:ListLocalDisks " + vtl},
		{"describe tapes", "DescribeTapes", map[string]any{"GatewayARN": vtl}, "storagegateway:DescribeTapes " + vtl},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := sgwRows(t, h)
			h.policy.deny = map[string]bool{c.deny: true}
			expect(t, h.sgw(c.op, c.input), 403, "AccessDeniedException")
			if after := sgwRows(t, h); after != before {
				t.Fatalf("a denied call changed state:\n%s\n%s", before, after)
			}
			h.policy.deny = map[string]bool{}
		})
	}
	// Allowed: every dependent action is checked exactly as listed.
	h.policy.calls = nil
	expect(t, h.sgw("CreateNFSFileShare", map[string]any{"GatewayARN": file, "ClientToken": "iam-6", "Role": role, "LocationARN": "arn:aws:s3:::iam-bucket", "Tags": tags}), 200, "")
	calls := strings.Join(h.policy.calls, "\n")
	if !strings.Contains(calls, "storagegateway:CreateNFSFileShare "+file) || !strings.Contains(calls, "iam:PassRole "+role) || !strings.Contains(calls, "storagegateway:AddTagsToResource arn:aws:storagegateway:us-east-1:000000000000:share/share-") {
		t.Fatalf("calls %s", calls)
	}
	h.policy.calls = nil
	expect(t, h.sgw("CreateCachediSCSIVolume", map[string]any{"GatewayARN": cached, "VolumeSizeInBytes": gib, "TargetName": "ok", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "iam-7"}), 200, "")
	if calls := strings.Join(h.policy.calls, "\n"); strings.Contains(calls, "AddTagsToResource") || strings.Count(calls, "storagegateway:CreateCachediSCSIVolume") != 2 {
		t.Fatalf("untagged volume calls %s", calls)
	}
	// A denied caller learns nothing about whether the gateway exists.
	h.policy.deny = map[string]bool{"storagegateway:DescribeGatewayInformation": true}
	missing := "arn:aws:storagegateway:us-east-1:000000000000:gateway/sgw-00000000"
	expect(t, h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": missing}), 403, "AccessDeniedException")
	expect(t, h.sgw("DescribeGatewayInformation", map[string]any{"GatewayARN": vtl}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"storagegateway:DescribeCachediSCSIVolumes": true}
	expect(t, h.sgw("DescribeCachediSCSIVolumes", map[string]any{"VolumeARNs": []any{cached + "/volume/vol-00000000"}}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"storagegateway:DescribeNFSFileShares": true}
	expect(t, h.sgw("DescribeNFSFileShares", map[string]any{"FileShareARNList": []any{"arn:aws:storagegateway:us-east-1:000000000000:share/share-00000000"}}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"storagegateway:DeleteTape arn:aws:storagegateway:us-east-1:000000000000:tape/NONE1": true}
	expect(t, h.sgw("DeleteTape", map[string]any{"GatewayARN": vtl, "TapeARN": "arn:aws:storagegateway:us-east-1:000000000000:tape/NONE1"}), 403, "AccessDeniedException")
}

func TestStorageGatewayConcurrentTapeCreationHasNo500(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			r := h.sgw("CreateTapes", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "shared-token", "NumTapesToCreate": 2, "TapeBarcodePrefix": "C"})
			statuses <- r.status
		}(i)
		go func(i int) {
			defer wg.Done()
			r := h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": fmt.Sprintf("CC%03d", i%5)})
			statuses <- r.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 && status != 400 {
			t.Fatalf("status %d", status)
		}
	}
	// The shared client token created exactly one pair; each barcode once.
	tapes := h.sgw("ListTapes", nil).body["TapeInfos"].([]any)
	if len(tapes) != 7 {
		t.Fatalf("tapes %d", len(tapes))
	}
}

func TestStorageGatewayDeleteGatewayRemovesChildrenButKeepsBarcodes(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	expect(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "KEEP1"}), 200, "")
	expect(t, h.sgw("DeleteGateway", map[string]any{"GatewayARN": gw}), 200, "")
	if r := h.sgw("ListTapes", nil); len(r.body["TapeInfos"].([]any)) != 0 {
		t.Fatalf("tapes %s", r.raw)
	}
	other := h.sgwReady("VTL")
	expectSGW(t, h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": other, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "KEEP1"}), "InvalidParameters")
}

func TestStorageGatewayWriteRefusesGatewayReplacedAfterAuthorization(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	// The tag authorization runs after the gateway was read: replace the
	// gateway row (same ARN, new sequence number) from inside it.
	original := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "storagegateway:AddTagsToResource" {
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET seq=seq+1000000 WHERE arn=?", gw); err != nil {
				return "", err
			}
		}
		return original(ctx, principal, action, resource)
	}
	r := h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "SWAP1", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	expectSGW(t, r, "GatewayNotFound")
	if rows := sgwRows(t, h); strings.Contains(rows, "SWAP1") {
		t.Fatalf("tape written for a replaced gateway: %s", rows)
	}
}
