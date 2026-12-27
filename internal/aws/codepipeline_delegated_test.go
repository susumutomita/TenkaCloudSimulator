package aws

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestPipelineObjectsOfTheEmulator(t *testing.T) {
	stored := map[string]string{"/drafts/app.zip": "one"}
	fail := func(w http.ResponseWriter, status int, code string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code></Error>")
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, found := stored[r.URL.Path]
		switch {
		case r.URL.Path == "/far/app.zip":
			w.Header().Set("X-Amz-Bucket-Region", "eu-west-1")
		case r.URL.Path == "/broken/app.zip":
			fail(w, 500, "InternalError")
		case r.URL.RawQuery == "versioning=" && r.URL.Path == "/drafts":
			_, _ = io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
		case r.URL.RawQuery != "" || r.URL.Path == "/absent/app.zip":
			fail(w, 404, "NoSuchBucket")
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			stored[r.URL.Path] = string(body)
		case !found:
			fail(w, 404, "NoSuchKey")
		default:
			w.Header().Set("Last-Modified", "Fri, 06 Nov 2026 12:00:00 GMT")
			w.Header().Set("X-Amz-Version-Id", "v1")
			w.Header().Set("ETag", `"e"`)
			_, _ = io.WriteString(w, data)
		}
	}))
	t.Cleanup(server.Close)
	routes := &ServiceRoutes{external: map[string]bool{"s3": true}, emulator: &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}}
	b := routes.CodePipelineS3()
	versioned, err := b.Versioned(t.Context(), nil, "us-east-1", "drafts")
	object, readErr := b.Read(t.Context(), nil, "us-east-1", "drafts", "app.zip")
	if !versioned || err != nil || readErr != nil || string(object.Data) != "one" || object.VersionID != "v1" || object.ETag != `"e"` || !object.Modified.Equal(time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("%v %v, %+v %v", versioned, err, object, readErr)
	}
	if err := b.Write(t.Context(), nil, "us-east-1", "drafts", "a b/c+d.zip", []byte("two")); err != nil || stored["/drafts/a b/c+d.zip"] != "two" {
		t.Errorf("%v %v", err, stored)
	}
	for path, want := range map[string]error{"absent": catalog.ErrCodePipelineBucketMissing, "far": catalog.ErrCodePipelineBucketMissing, "other": catalog.ErrCodePipelineObjectMissing} {
		if _, err := b.Read(t.Context(), nil, "us-east-1", path, "app.zip"); !errors.Is(err, want) {
			t.Errorf("%s: %v", path, err)
		}
	}
	if _, err := b.Read(t.Context(), nil, "us-east-1", "broken", "app.zip"); err == nil || errors.Is(err, catalog.ErrCodePipelineObjectMissing) {
		t.Errorf("a failure of the owner: %v", err)
	}
	if err := b.Write(t.Context(), nil, "us-east-1", "drafts", "../other/app.zip", nil); !errors.Is(err, catalog.ErrCodePipelineKeyInvalid) {
		t.Error(err)
	}
}
