package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// TestStorageGatewayStorageFaultsAreAtomicAndRecoverable fails each storage
// operation of every write in turn: a failed write leaves every table as it
// was, and a retry succeeds.
func TestStorageGatewayStorageFaultsAreAtomicAndRecoverable(t *testing.T) {
	type fixture struct{ vtl, cached, file, tape, volume, share, key string }
	steps := []struct {
		name  string
		op    string
		input func(f fixture) map[string]any
		write bool
	}{
		{"ActivateGateway", "ActivateGateway", func(f fixture) map[string]any {
			return map[string]any{"ActivationKey": f.key, "GatewayName": "new", "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}
		}, true},
		{"AddCache", "AddCache", func(f fixture) map[string]any {
			return map[string]any{"GatewayARN": f.vtl, "DiskIds": []any{sgwDiskLayout[1]["DiskId"]}}
		}, true},
		{"ShutdownGateway", "ShutdownGateway", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl} }, true},
		{"DeleteGateway", "DeleteGateway", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl} }, true},
		{"CreateTapes", "CreateTapes", func(f fixture) map[string]any {
			return map[string]any{"GatewayARN": f.vtl, "TapeSizeInBytes": sgwTapeMin, "ClientToken": "fault-token", "NumTapesToCreate": 2, "TapeBarcodePrefix": "F"}
		}, true},
		{"DeleteTape", "DeleteTape", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl, "TapeARN": f.tape} }, true},
		{"CreateCachediSCSIVolume", "CreateCachediSCSIVolume", func(f fixture) map[string]any {
			return map[string]any{"GatewayARN": f.cached, "VolumeSizeInBytes": gib, "TargetName": "fault", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "fault-token"}
		}, true},
		{"DeleteVolume", "DeleteVolume", func(f fixture) map[string]any { return map[string]any{"VolumeARN": f.volume} }, true},
		{"CreateNFSFileShare", "CreateNFSFileShare", func(f fixture) map[string]any {
			return map[string]any{"GatewayARN": f.file, "ClientToken": "fault-token", "Role": "arn:aws:iam::000000000000:role/r", "LocationARN": "arn:aws:s3:::fault-bucket"}
		}, true},
		{"DeleteFileShare", "DeleteFileShare", func(f fixture) map[string]any { return map[string]any{"FileShareARN": f.share} }, true},
		{"DescribeGatewayInformation", "DescribeGatewayInformation", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl} }, false},
		{"ListGateways", "ListGateways", func(fixture) map[string]any { return nil }, false},
		{"ListLocalDisks", "ListLocalDisks", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl} }, false},
		{"DescribeTapes", "DescribeTapes", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.vtl, "TapeARNs": []any{f.tape}} }, false},
		{"ListTapes", "ListTapes", func(f fixture) map[string]any { return map[string]any{"TapeARNs": []any{f.tape}} }, false},
		{"DescribeCachediSCSIVolumes", "DescribeCachediSCSIVolumes", func(f fixture) map[string]any { return map[string]any{"VolumeARNs": []any{f.volume}} }, false},
		{"ListVolumes", "ListVolumes", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.cached} }, false},
		{"DescribeNFSFileShares", "DescribeNFSFileShares", func(f fixture) map[string]any { return map[string]any{"FileShareARNList": []any{f.share}} }, false},
		{"ListFileShares", "ListFileShares", func(f fixture) map[string]any { return map[string]any{"GatewayARN": f.file} }, false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{storageGateway})
				if err != nil {
					t.Fatal(err)
				}
				b := e.bindings[0]
				send := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
					if input == nil {
						input = map[string]any{}
					}
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.1")
					sign(req, b.signingName(), "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					out := map[string]any{}
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					return out, nil
				}
				must := func(op string, input map[string]any) map[string]any {
					out, err := send(context.Background(), op, input)
					if err != nil {
						t.Fatal(op, err)
					}
					return out
				}
				activate := func(kind string) string {
					key, err := e.IssueStorageGatewayActivationKey(context.Background(), "us-east-1")
					if err != nil {
						t.Fatal(err)
					}
					arn := must("ActivateGateway", map[string]any{"ActivationKey": key, "GatewayName": kind, "GatewayTimezone": "GMT", "GatewayRegion": "us-east-1", "GatewayType": kind})["GatewayARN"].(string)
					if kind != "FILE_S3" {
						must("AddCache", map[string]any{"GatewayARN": arn, "DiskIds": []any{sgwDiskLayout[0]["DiskId"]}})
					}
					return arn
				}
				var f fixture
				f.vtl, f.cached, f.file = activate("VTL"), activate("CACHED"), activate("FILE_S3")
				f.tape = must("CreateTapeWithBarcode", map[string]any{"GatewayARN": f.vtl, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": "FIXED1"})["TapeARN"].(string)
				f.volume = must("CreateCachediSCSIVolume", map[string]any{"GatewayARN": f.cached, "VolumeSizeInBytes": gib, "TargetName": "base", "NetworkInterfaceId": "127.0.0.1", "ClientToken": "base-token"})["VolumeARN"].(string)
				f.share = must("CreateNFSFileShare", map[string]any{"GatewayARN": f.file, "ClientToken": "base-token", "Role": "arn:aws:iam::000000000000:role/r", "LocationARN": "arn:aws:s3:::base-bucket"})["FileShareARN"].(string)
				if f.key, err = e.IssueStorageGatewayActivationKey(context.Background(), "us-east-1"); err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					_, err := send(ctx, s.op, s.input(f))
					return err
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestStorageGatewayActivationKeyIssueIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, []*Service{storageGateway})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			_, err := e.IssueStorageGatewayActivationKey(ctx, "us-east-1")
			return err
		}
	}
	sweepFaultsMode(t, faultAtomic, setup)
	sweepFaultsMode(t, faultRecover, setup)
}

func TestStorageGatewayTapeARNFiltersAndMarkers(t *testing.T) {
	h := sgwHarness(t)
	gw := h.sgwReady("VTL")
	var arns []any
	for _, barcode := range []string{"FLT01", "FLT02", "FLT03"} {
		r := h.sgw("CreateTapeWithBarcode", map[string]any{"GatewayARN": gw, "TapeSizeInBytes": sgwTapeMin, "TapeBarcode": barcode})
		arns = append(arns, r.body["TapeARN"])
	}
	missing := "arn:aws:storagegateway:us-east-1:000000000000:tape/NOPE1"
	wanted := []any{arns[2], arns[0], missing}
	d := h.sgw("DescribeTapes", map[string]any{"GatewayARN": gw, "TapeARNs": wanted, "Limit": 1})
	if tapes := d.body["Tapes"].([]any); len(tapes) != 1 || tapes[0].(map[string]any)["TapeARN"] != arns[0] || str(d.body["Marker"]) == "" {
		t.Fatalf("describe %s", d.raw)
	}
	d2 := h.sgw("DescribeTapes", map[string]any{"GatewayARN": gw, "TapeARNs": wanted, "Limit": 1, "Marker": d.body["Marker"]})
	if tapes := d2.body["Tapes"].([]any); len(tapes) != 1 || tapes[0].(map[string]any)["TapeARN"] != arns[2] || d2.body["Marker"] != nil {
		t.Fatalf("describe page 2 %s", d2.raw)
	}
	// The marker is bound to the requested ARNs.
	expectSGW(t, h.sgw("DescribeTapes", map[string]any{"GatewayARN": gw, "Limit": 1, "Marker": d.body["Marker"]}), "InvalidParameters")
	l := h.sgw("ListTapes", map[string]any{"TapeARNs": wanted})
	if tapes := l.body["TapeInfos"].([]any); len(tapes) != 2 || l.body["Marker"] != nil {
		t.Fatalf("list %s", l.raw)
	}
	expectSGW(t, h.sgw("ListTapes", map[string]any{"TapeARNs": []any{arns[1]}, "Marker": d.body["Marker"]}), "InvalidParameters")
}
