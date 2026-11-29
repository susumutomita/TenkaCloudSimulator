package cfncallback

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

func TestCallbackTrustedPythonModule(t *testing.T) {
	s, _ := openStore(t, "")
	runtime, err := python.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(context.Background())

	var code bytes.Buffer
	zipWriter := zip.NewWriter(&code)
	source, err := zipWriter.Create("index.py")
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Write([]byte(`import cfnresponse

def handler(event, ctx):
    if event['RequestType'] == 'Delete':
        cfnresponse.send(event, ctx, cfnresponse.SUCCESS, {})
    elif event['RequestType'] == 'Update':
        cfnresponse.send(event, ctx, cfnresponse.FAILED, {'error': 'not prepared'})
    else:
        cfnresponse.send(event, ctx, cfnresponse.SUCCESS, {'written': True},
                         physicalResourceId='evidence/item.json', noEcho=True)
`))
	if err != nil {
		t.Fatal(err)
	}
	if err = zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"Create", "Update", "Delete"} {
		t.Run(op, func(t *testing.T) {
			req := request("wasm-" + op)
			req.Type = op
			if op != "Create" {
				req.PhysicalID = "evidence/item.json"
			}
			sink := issue(t, s, req)
			event, err := json.Marshal(map[string]string{"RequestType": op, "PhysicalResourceId": req.PhysicalID,
				"ResponseURL": sink.ResponseURL(), "StackId": req.StackID, "RequestId": req.RequestID, "LogicalResourceId": req.LogicalID})
			if err != nil {
				t.Fatal(err)
			}
			call := python.Invocation{Code: code.Bytes(), Handler: "index.handler", Event: event, Timeout: 20 * time.Second,
				Modules: os.DirFS("../bridge"), Exchange: sink.Exchange(nil)}
			result, err := runtime.Run(t.Context(), call)
			if err != nil || result.FunctionError || string(result.Payload) != "null" {
				t.Fatal("provider callback failed", err, string(result.Payload))
			}
			if strings.Contains(result.Logs, sink.ResponseURL()) || strings.Contains(result.Logs, "written") {
				t.Fatal("callback logged private response")
			}
			got := inspect(t, s, req.Ref)
			var body map[string]any
			if err = json.Unmarshal(got.Response, &body); err != nil {
				t.Fatal(err)
			}
			if body["PhysicalResourceId"] != "evidence/item.json" || body["LogicalResourceId"] != req.LogicalID ||
				body["RequestId"] != req.RequestID || body["StackId"] != req.StackID || got.State != body["Status"] {
				t.Fatal("wrong callback binding")
			}
			switch op {
			case "Create":
				if got.State != Succeeded || body["Data"].(map[string]any)["written"] != true || body["NoEcho"] != true {
					t.Fatal("lost typed Create response")
				}
			case "Update":
				if got.State != Failed || body["Reason"] == "" || body["Data"].(map[string]any)["error"] != "not prepared" || body["NoEcho"] != false {
					t.Fatal("lost FAILED or optional defaults")
				}
			case "Delete":
				if got.State != Succeeded || body["Data"] != nil || body["NoEcho"] != nil {
					t.Fatal("invalid Delete acknowledgement")
				}
			}
			// No capability fallback gets to turn a closed callback into success.
			call.Exchange = sink.Exchange(func(context.Context, json.RawMessage) (json.RawMessage, error) {
				t.Fatal("callback escaped to SDK exchange")
				return nil, nil
			})
			duplicate, err := runtime.Run(t.Context(), call)
			if err != nil || !duplicate.FunctionError || !strings.Contains(string(duplicate.Payload), "no longer pending") {
				t.Fatal("duplicate response did not reach closed sink", err)
			}
		})
	}
}

func TestCallbackLeavesOtherSDKMessagesWithSavedRoleExchange(t *testing.T) {
	s, _ := openStore(t, "")
	sink := issue(t, s, request("sdk"))
	body := json.RawMessage(`{"service":"s3","operation":"PutObject","parameters":{"Bucket":"example","Key":"one","Body":"eA=="}}`)
	ctx := t.Context()
	called := false
	fallback := func(gotCtx context.Context, wire json.RawMessage) (json.RawMessage, error) {
		called = true
		if ctx != gotCtx || !bytes.Equal(wire, body) {
			t.Fatal("existing SDK invocation context or body changed")
		}
		return json.RawMessage(`{"result":{"ETag":"saved-role-response"}}`), nil
	}
	reply, err := sink.Exchange(fallback)(ctx, body)
	if err != nil || !called || !bytes.Contains(reply, []byte("saved-role-response")) {
		t.Fatal("SDK result not forwarded", err)
	}
	if inspect(t, s, sink.request.Ref).State != Pending {
		t.Fatal("SDK operation consumed callback")
	}
}
