package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	tideCode    = "/2015-03-31/functions/high-tide/code"
	refusedCode = `{"Type":"User","message":"Please don't provide ImageUri when updating a function with packageType Zip."}`
)

func codeRequest(t *testing.T, path, body string) (r *http.Request, sig sdkSignature) {
	now := time.Now().UTC()
	r = httptest.NewRequest(http.MethodPut, "https://127.0.0.1:443/", strings.NewReader(body)).WithContext(t.Context())
	r.URL, r.TLS = &url.URL{Path: path}, &tls.ConnectionState{}
	r.Header = http.Header{"Content-Type": {"application/json"}, "X-Amz-Date": {now.Format("20060102T150405Z")}}
	sig = sdkSignature{service: "lambda", region: "us-east-1", date: now.Format("20060102"), headers: "content-type;host;x-amz-date"}
	sig.scope = sig.date + "/us-east-1/lambda/aws4_request"
	return r, sig
}

// tideUpdates makes the emulator accept only code in an archive, as it does for
// every function with a runtime. It returns the bodies that it got.
func tideUpdates(cloud *tideCloud) *[]string {
	bodies, serve := &[]string{}, cloud.more
	cloud.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if !strings.HasPrefix(operation, "PUT ") {
			return serve(w, r, operation, form, body)
		}
		*bodies = append(*bodies, string(body))
		var in struct {
			ZipFile []byte
			DryRun  bool
		}
		_ = json.Unmarshal(body, &in)
		w.Header().Set("Content-Type", "application/json")
		if in.ZipFile == nil {
			w.Header().Set("X-Amzn-Errortype", "InvalidParameterValueException")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, refusedCode)
			return true
		}
		if archive, err := zip.NewReader(bytes.NewReader(in.ZipFile), int64(len(in.ZipFile))); err == nil && !in.DryRun {
			file, err := archive.Open("index.js")
			if err != nil {
				cloud.t.Error(err)
				return true
			}
			code, _ := io.ReadAll(file)
			cloud.code = string(code)
		}
		_, _ = io.WriteString(w, `{"FunctionName":"high-tide"}`)
		return true
	}
	return bodies
}

func TestAnImageFunctionGetsAnotherImage(t *testing.T) {
	cloud := newTideCloud(t)
	cloud.code = standInLine(`{"Command":["ebb"]}`)
	bodies := tideUpdates(cloud)
	c, _ := tideContainers(t, cloud)
	c.routes.external["lambda"] = true
	c.routes.ServeOwned(http.NotFoundHandler(), "secret")
	pinned := tideRegistry + ":45489/tides@" + cloud.image.digest
	update := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		*bodies = nil
		r, sig := codeRequest(t, path, body)
		sig.key = "TCSIMOPERATOR"
		w := httptest.NewRecorder()
		if !c.routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, sig))) {
			t.Fatal("not delegated")
		}
		return w
	}
	want := func(uri, image string) {
		t.Helper()
		if name, config, ok := provision.ParseStandIn(cloud.code); !ok || name != image || strings.Join(config.Command, " ") != "ebb" || !strings.Contains(cloud.code, " "+uri+"\n") || !strings.Contains(cloud.code, "exports.handler = async") {
			t.Errorf("%q %v %t in %.300s", name, config, ok, cloud.code)
		}
	}
	if w := update(tideCode, `{"ImageUri":"`+tideURI+`","Publish":false,"RevisionId":"one"}`); w.Code != http.StatusOK || w.Body.String() != `{"FunctionName":"high-tide"}` || len(*bodies) != 2 {
		t.Fatalf("%d %s after %d requests", w.Code, w.Body, len(*bodies))
	}
	want(tideURI, pinned)
	var sent map[string]any
	if err := json.Unmarshal([]byte((*bodies)[1]), &sent); err != nil || len(sent) != 3 || sent["Publish"] != false || sent["RevisionId"] != "one" {
		t.Errorf("%v, %v", sent, err)
	}
	if w := update("/2015-03-31/functions/"+tideARN+"/code", `{"ImageUri":"`+pinned+`","Architectures":["arm64"]}`); w.Code != http.StatusOK {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	want(pinned, pinned)
	present := cloud.code
	if w := update(tideCode, `{"ImageUri":"`+tideURI+`","DryRun":true}`); w.Code != http.StatusOK || len(*bodies) != 2 || cloud.code != present {
		t.Errorf("a dry run: %d %s after %d requests", w.Code, w.Body, len(*bodies))
	}
	for name, body := range map[string]string{"an image that does not exist": `{"ImageUri":"` + tideRegistry + `/tides:none"}`, "another architecture": `{"ImageUri":"` + tideURI + `","Architectures":["x86_64"]}`, "another registry": `{"ImageUri":"registry.example.com/tides:low"}`} {
		w := update(tideCode, body)
		if w.Code != http.StatusBadRequest || w.Header().Get("X-Amzn-Errortype") != "InvalidParameterValueException" || !strings.Contains(w.Body.String(), "Provide a valid source image.") || len(*bodies) != 1 || !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s: %d %s after %d requests", name, w.Code, w.Body, len(*bodies))
		}
	}
	// The emulator decides about all others.
	for name, body := range map[string]string{"two kinds of code": `{"ImageUri":"` + tideURI + `","S3Bucket":"shelf"}`, "no image": `{"S3Bucket":"shelf","S3Key":"code"}`, "no JSON": `code`, "two architectures": `{"ImageUri":"` + tideURI + `","Architectures":["arm64","x86_64"]}`} {
		if w := update(tideCode, body); w.Code != http.StatusBadRequest || w.Body.String() != refusedCode || len(*bodies) != 1 {
			t.Errorf("%s: %d %s after %d requests", name, w.Code, w.Body, len(*bodies))
		}
	}
	cloud.code = "exports.handler = 1"
	if w := update(tideCode, `{"ImageUri":"`+tideURI+`"}`); w.Body.String() != refusedCode || cloud.code != "exports.handler = 1" {
		t.Errorf("a function with a runtime: %d %s", w.Code, w.Body)
	}
}

func TestARoleGivesAFunctionAnotherImage(t *testing.T) {
	cloud := newTideCloud(t)
	bodies := tideUpdates(cloud)
	serve, keys := cloud.more, []string{}
	cloud.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if strings.HasPrefix(operation, "PUT ") {
			_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
			key, _, _ := strings.Cut(credential, "/")
			if keys = append(keys, key); key != "ASIATIDE01" || r.Header.Get("X-Amz-Security-Token") != "tide-token" {
				t.Errorf("sent as %s", key)
			}
		}
		return serve(w, r, operation, form, body)
	}
	cloud.secrets = map[string]string{"ASIATIDE01": "tide-secret"}
	cloud.signed = map[string]int{}
	c, _ := tideContainers(t, cloud)
	c.routes.external["lambda"] = true
	c.routes.ServeOwned(http.NotFoundHandler(), "secret")
	as := signer{"ASIATIDE01", "tide-secret", "tide-token"}
	grantRole(t, c.routes, as, time.Now().Add(time.Hour))
	send := func(as signer) *httptest.ResponseRecorder {
		body := `{"ImageUri":"` + tideURI + `"}`
		r, sig := codeRequest(t, tideCode, body)
		r.Header.Set("X-Amz-Security-Token", as.token)
		sig.headers += ";x-amz-security-token"
		signLikeSDK(r, as, sig, []byte(body))
		w := httptest.NewRecorder()
		if !c.routes.ForwardEmulatorRole(w, r) {
			t.Fatal("not delegated")
		}
		return w
	}
	if w := send(as); w.Code != http.StatusOK || len(*bodies) != 2 || len(keys) != 2 || !strings.HasPrefix(cloud.code, "// tenka-image ") {
		t.Errorf("%d %s after %d requests", w.Code, w.Body, len(*bodies))
	}
}
