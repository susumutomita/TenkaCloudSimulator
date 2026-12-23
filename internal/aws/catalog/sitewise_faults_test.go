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

// Every native SiteWise operation is rerun once per storage operation with
// that operation failing: each failure must be reported, writes must leave
// every table unchanged and a fault-free retry must succeed.
func TestSiteWiseEveryOperationReportsStorageFaults(t *testing.T) {
	type step struct {
		method, path string
		body         func(ids map[string]string) any
		write        bool
	}
	steps := []step{
		{"GET", "/asset-models/{model}", nil, false},
		{"GET", "/asset-models", nil, false},
		{"GET", "/assets/{child}", nil, false},
		{"GET", "/assets?assetModelId={childModel}", nil, false},
		{"GET", "/assets?filter=TOP_LEVEL", nil, false},
		{"GET", "/assets/{parent}/hierarchies", nil, false},
		{"GET", "/assets/{child}/hierarchies?traversalDirection=PARENT", nil, false},
		{"GET", "/properties/latest?assetId={child}&propertyId={prop}", nil, false},
		{"GET", "/properties/history?assetId={child}&propertyId={prop}", nil, false},
		{"POST", "/asset-models", func(ids map[string]string) any {
			return map[string]any{"assetModelName": "new", "clientToken": "client-token-0000000000000000000000002", "tags": map[string]any{"k": "v"},
				"assetModelHierarchies": []any{map[string]any{"name": "h", "childAssetModelId": ids["childModel"]}}}
		}, true},
		{"POST", "/assets", func(ids map[string]string) any {
			return map[string]any{"assetName": "new", "assetModelId": ids["childModel"], "clientToken": "client-token-0000000000000000000000003"}
		}, true},
		{"POST", "/assets/{parent}/associate", func(ids map[string]string) any {
			return map[string]any{"hierarchyId": ids["hierarchy"], "childAssetId": ids["spare"]}
		}, true},
		{"POST", "/assets/{parent}/disassociate", func(ids map[string]string) any {
			return map[string]any{"hierarchyId": ids["hierarchy"], "childAssetId": ids["child"]}
		}, true},
		{"POST", "/properties", func(ids map[string]string) any {
			return map[string]any{"entries": []any{map[string]any{"entryId": "e", "assetId": ids["child"], "propertyId": ids["prop"],
				"propertyValues": []any{map[string]any{"value": map[string]any{"doubleValue": 2.5}, "timestamp": map[string]any{"timeInSeconds": ids["now"]}}}}}}
		}, true},
		{"DELETE", "/assets/{spare}", nil, true},
		{"DELETE", "/asset-models/{spareModel}", nil, true},
	}
	for _, s := range steps {
		t.Run(s.method+" "+s.path, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{iotSiteWise})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, method, path string, body any) (map[string]any, error) {
					var data []byte
					if body != nil {
						data, _ = json.Marshal(body)
					}
					req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
					sign(req, "iotsitewise", "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					var out map[string]any
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					return out, nil
				}
				must := func(method, path string, body any) map[string]any {
					out, err := send(context.Background(), method, path, body)
					if err != nil {
						t.Fatal(method, path, err)
					}
					return out
				}
				ids := map[string]string{"now": "0"}
				ids["childModel"] = must("POST", "/asset-models", map[string]any{"assetModelName": "child",
					"assetModelProperties": []any{map[string]any{"name": "m", "dataType": "DOUBLE", "type": map[string]any{"measurement": map[string]any{}}}}})["assetModelId"].(string)
				now = now.Add(time.Hour)
				ids["model"] = must("POST", "/asset-models", map[string]any{"assetModelName": "parent",
					"assetModelHierarchies": []any{map[string]any{"name": "kids", "childAssetModelId": ids["childModel"]}}})["assetModelId"].(string)
				ids["spareModel"] = must("POST", "/asset-models", map[string]any{"assetModelName": "spare"})["assetModelId"].(string)
				now = now.Add(time.Hour)
				model := must("GET", "/asset-models/"+ids["model"], nil)
				ids["hierarchy"] = model["assetModelHierarchies"].([]any)[0].(map[string]any)["id"].(string)
				ids["prop"] = must("GET", "/asset-models/"+ids["childModel"], nil)["assetModelProperties"].([]any)[0].(map[string]any)["id"].(string)
				ids["parent"] = must("POST", "/assets", map[string]any{"assetName": "p", "assetModelId": ids["model"]})["assetId"].(string)
				ids["child"] = must("POST", "/assets", map[string]any{"assetName": "c", "assetModelId": ids["childModel"]})["assetId"].(string)
				ids["spare"] = must("POST", "/assets", map[string]any{"assetName": "s", "assetModelId": ids["childModel"]})["assetId"].(string)
				now = now.Add(time.Hour)
				must("POST", "/assets/"+ids["parent"]+"/associate", map[string]any{"hierarchyId": ids["hierarchy"], "childAssetId": ids["child"]})
				must("POST", "/properties", map[string]any{"entries": []any{map[string]any{"entryId": "e", "assetId": ids["child"], "propertyId": ids["prop"],
					"propertyValues": []any{map[string]any{"value": map[string]any{"doubleValue": 1.5}, "timestamp": map[string]any{"timeInSeconds": now.Unix() - 60}}}}}})
				path := s.path
				for k, v := range ids {
					path = replaceAll(path, "{"+k+"}", v)
				}
				return func(ctx context.Context) error {
					var body any
					if s.body != nil {
						body = s.body(map[string]string{"childModel": ids["childModel"], "hierarchy": ids["hierarchy"], "spare": ids["spare"],
							"child": ids["child"], "prop": ids["prop"], "now": ""})
						if s.path == "/properties" {
							entry := body.(map[string]any)["entries"].([]any)[0].(map[string]any)
							entry["propertyValues"].([]any)[0].(map[string]any)["timestamp"] = map[string]any{"timeInSeconds": now.Unix() - 30}
						}
					}
					_, err := send(ctx, s.method, path, body)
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

func replaceAll(s, old, new string) string {
	return string(bytes.ReplaceAll([]byte(s), []byte(old), []byte(new)))
}
