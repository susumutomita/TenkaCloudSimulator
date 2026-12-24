package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestMediaPackageURLsNeedACredentialAndAPermission drives the ingest and
// playback URLs through the authenticated listener, where no service header
// says who answers them.
func TestMediaPackageURLsNeedACredentialAndAPermission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	h := startPorts(t, path)
	operator := map[string]string{"X-Simulator-Token": h.token, "X-Simulator-Service": "mediapackage"}
	var channel struct {
		Arn       string
		HlsIngest struct{ IngestEndpoints []struct{ URL string } }
	}
	if err := json.Unmarshal(status(t, h.Server, "POST", "/channels", `{"id":"live"}`, 200, operator), &channel); err != nil {
		t.Fatal(err)
	}
	var endpoint struct{ Arn, URL string }
	if err := json.Unmarshal(status(t, h.Server, "POST", "/origin_endpoints", `{"id":"web","channelId":"live","hlsPackage":{}}`, 200, operator), &endpoint); err != nil {
		t.Fatal(err)
	}
	ingest, inside := strings.CutPrefix(channel.HlsIngest.IngestEndpoints[0].URL, h.URL)
	play, served := strings.CutPrefix(endpoint.URL, h.URL)
	if !inside || !served {
		t.Fatalf("%s and %s are not on this listener", channel.HlsIngest.IngestEndpoints[0].URL, endpoint.URL)
	}
	sender := h.participant("sender", `{"Effect":"Allow","Action":"mediapackage:RotateIngestEndpointCredentials","Resource":"`+channel.Arn+`"}`)
	viewer := h.participant("viewer", `{"Effect":"Allow","Action":"mediapackage:DescribeOriginEndpoint","Resource":"`+endpoint.Arn+`"}`)
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nchannel-a.m3u8\n"
	for _, try := range []struct {
		token     string
		put, play int
	}{{"", 401, 401}, {strings.Repeat("0", 64), 401, 401}, {sender, 201, 403}, {viewer, 403, 404}} {
		headers := map[string]string{}
		if try.token != "" {
			headers["X-Simulator-Token"] = try.token
		}
		status(t, h.Server, "PUT", ingest+".m3u8", master, try.put, headers)
		status(t, h.Server, "GET", play, "", try.play, headers)
	}
	h.stop()
	h = startPorts(t, path)
	if got := status(t, h.Server, "GET", play, "", 404, map[string]string{"X-Simulator-Token": h.token}); !strings.Contains(string(got), "channel-a.m3u8") {
		t.Fatalf("the restarted simulator forgot the playlist: %s", got)
	}
}
