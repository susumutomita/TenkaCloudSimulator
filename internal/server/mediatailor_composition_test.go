package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// The MediaTailor playback data plane reads its origin from the real S3
// store through the composed server, on the endpoint prefix the control
// plane returns, and is reached only with the mediatailor routing header.
func TestMediaTailorPlaybackReadsTheLocalS3Store(t *testing.T) {
	s := instance(t)
	status(t, s, "PUT", "/media-origin", "", 200, nil)
	status(t, s, "PUT", "/media-origin/vod/index.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg0.ts\n#EXT-X-CUE-OUT:30\n#EXTINF:6,\nseg1.ts\n#EXT-X-CUE-IN\n#EXT-X-ENDLIST\n", 200, nil)
	route := map[string]string{"X-Simulator-Service": "mediatailor", "X-Simulator-Region": "us-east-1", "Content-Type": "application/json"}
	created := status(t, s, "PUT", "/playbackConfiguration", `{"Name":"vod","VideoContentSourceUrl":"https://media-origin.s3.us-east-1.amazonaws.com/vod/"}`, 200, route)
	var config struct {
		HlsConfiguration struct{ ManifestEndpointPrefix string }
	}
	if err := json.Unmarshal(created, &config); err != nil || !strings.HasPrefix(config.HlsConfiguration.ManifestEndpointPrefix, "/_simulator/providers/aws/v1/master/") {
		t.Fatalf("configuration %s", created)
	}
	playlist := string(status(t, s, "GET", config.HlsConfiguration.ManifestEndpointPrefix+"index.m3u8", "", 200, route))
	if !strings.Contains(playlist, "https://media-origin.s3.us-east-1.amazonaws.com/vod/seg1.ts") || strings.Contains(playlist, "CUE") {
		t.Fatalf("playlist %s", playlist)
	}
	// Without the routing header the path is not a MediaTailor request: the
	// unsigned request falls through to S3, which refuses "v1" as a bucket.
	resp, body := call(t, s, "GET", config.HlsConfiguration.ManifestEndpointPrefix+"index.m3u8", "", nil)
	if resp.StatusCode != 400 || !strings.Contains(string(body), "InvalidBucketName") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	// The control plane paths need the header too.
	resp, body = call(t, s, "GET", "/playbackConfigurations", "", nil)
	if resp.StatusCode == 200 && strings.Contains(string(body), "Items") {
		t.Fatalf("unsigned control plane request routed without the header: %s", body)
	}
}
