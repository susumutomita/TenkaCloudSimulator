package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/kinesisvideo"
)

func TestKinesisVideoMediaRequestContract(t *testing.T) {
	h := newHarness(t, kinesisVideo)
	owner := videoStream(t, h, "native-contract", 24)
	peer := videoStream(t, h, "native-peer", 24)
	clip := videoClip(t)
	videoSaved(t, h, owner, clip, 123)
	videoSaved(t, h, peer, clip, 456)
	before := videoFrame(t, h.db)
	const endpoint = "/getDataEndpoint"
	const playback = "/getMedia"
	const discovery = `{"StreamName":"native-contract","APIName":"GET_MEDIA"}`
	const byName = `"StreamName":"native-contract"`
	var refused = []struct {
		name, method, path, body, code string
		status                         int
	}{
		{"discovery requires POST", "GET", endpoint, "", "InvalidArgumentException", 400},
		{"query parameter outside profile", "POST", endpoint + "?format=json", discovery, "InvalidArgumentException", 400},
		{"JSON size limit", "POST", endpoint, strings.Repeat(" ", 16<<10) + discovery, "InvalidArgumentException", 400},
		{"unexpected array", "POST", endpoint, "[]", "InvalidArgumentException", 400},
		{"duplicate selector member", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":"EARLIEST","StartSelectorType":"NOW"}}`, "InvalidArgumentException", 400},
		{"additional JSON object", "POST", endpoint, discovery + "{}", "InvalidArgumentException", 400},
		{"nested object not completed", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":"EARLIEST"`, "InvalidArgumentException", 400},
		{"empty request field", "POST", endpoint, `{"StreamName":"","APIName":"GET_MEDIA"}`, "InvalidArgumentException", 400},
		{"empty ARN field", "POST", endpoint, `{"StreamARN":"","APIName":"GET_MEDIA"}`, "InvalidArgumentException", 400},
		{"missing stream selector", "POST", endpoint, `{"APIName":"GET_MEDIA"}`, "InvalidArgumentException", 400},
		{"multiple stream selectors", "POST", endpoint, `{` + byName + `,"StreamARN":"` + owner.ARN + `","APIName":"GET_MEDIA"}`, "InvalidArgumentException", 400},
		{"unknown stream", "POST", endpoint, `{"StreamName":"absent","APIName":"GET_MEDIA"}`, "ResourceNotFoundException", 404},
		{"unsupported endpoint kind", "POST", endpoint, `{` + byName + `,"APIName":"LIST_FRAGMENTS"}`, "InvalidArgumentException", 400},
		{"selector missing", "POST", playback, `{` + byName + `}`, "InvalidArgumentException", 400},
		{"empty selector type", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":""}}`, "InvalidArgumentException", 400},
		{"secondary member on earliest", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":"EARLIEST","ContinuationToken":"previous"}}`, "InvalidArgumentException", 400},
		{"wrong continuation shape", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":"CONTINUATION_TOKEN","ContinuationToken":"short"}}`, "InvalidArgumentException", 400},
		{"unsupported latest selector", "POST", playback, `{` + byName + `,"StartSelector":{"StartSelectorType":"NOW"}}`, "InvalidArgumentException", 400},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			sign(req, "kinesisvideo", "us-east-1")
			out := h.do(req)
			if out.status != tc.status || out.header.Get("X-Amzn-ErrorType") != tc.code || out.raw == "" {
				t.Fatalf("status %d error %q body %q", out.status, out.header.Get("X-Amzn-ErrorType"), out.raw)
			}
		})
	}
	t.Run("native media requires an actual loopback listener", func(t *testing.T) {
		for _, addr := range []*net.TCPAddr{nil, {IP: net.ParseIP("192.0.2.1"), Port: 12345}, {IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("::1"), Port: 12345, Zone: "local"}} {
			req := httptest.NewRequest("POST", endpoint, strings.NewReader(discovery))
			sign(req, "kinesisvideo", "us-east-1")
			if addr != nil {
				req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, addr))
			}
			out := h.do(req)
			if out.status != 400 || out.header.Get("X-Amzn-ErrorType") != "InvalidArgumentException" {
				t.Fatalf("unexpected address result %d %q", out.status, out.raw)
			}
		}
	})
	t.Run("TLS endpoint from accepted socket by ARN", func(t *testing.T) {
		srv := httptest.NewTLSServer(h.engine)
		defer srv.Close()
		for _, api := range []string{"GET_MEDIA", "PUT_MEDIA"} {
			body, err := json.Marshal(map[string]string{"StreamARN": owner.ARN, "APIName": api})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, srv.URL+endpoint, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			sign(req, "kinesisvideo", "us-east-1")
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var answer map[string]string
			err = json.NewDecoder(res.Body).Decode(&answer)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || len(answer) != 1 || answer["DataEndpoint"] != srv.URL {
				t.Fatalf("TLS discovery: %v %d %v", err, res.StatusCode, answer)
			}
		}
	})
	t.Run("unavailable policy has no successful reply", func(t *testing.T) {
		h.policy.mu.Lock()
		h.policy.err = errors.New("test policy offline")
		h.policy.mu.Unlock()
		defer func() { h.policy.mu.Lock(); h.policy.err = nil; h.policy.mu.Unlock() }()
		req := httptest.NewRequest("POST", endpoint, strings.NewReader(discovery))
		sign(req, "kinesisvideo", "us-east-1")
		out := h.do(req)
		if out.status != 500 || out.header.Get("X-Amzn-ErrorType") != "InternalFailure" || strings.Contains(out.raw, "test policy offline") {
			t.Fatal(out.status, out.raw)
		}
	})
	if !reflect.DeepEqual(before, videoFrame(t, h.db)) {
		t.Fatal("discovery or a refused media request changed stored native streams")
	}
	req := httptest.NewRequest("POST", playback, strings.NewReader(`{"StreamARN":"`+owner.ARN+`","StartSelector":{"StartSelectorType":"EARLIEST"}}`))
	sign(req, "kinesisvideo", "us-east-1")
	out := h.do(req)
	f, err := kinesisvideo.ParseFragment([]byte(out.raw))
	if out.status != 200 || err != nil || f.Frames != 2 {
		t.Fatalf("readback %d frames %d err %v", out.status, f.Frames, err)
	}
}

func TestKinesisVideoUploadClockAndHeaders(t *testing.T) {
	h := newHarness(t, kinesisVideo)
	owner := videoStream(t, h, "producer-clock", 24)
	peer := videoStream(t, h, "unrelated-clock", 24)
	clip := videoClip(t)
	videoSaved(t, h, peer, clip, 891)
	before := videoFrame(t, h.db)
	newRequest := func(body io.Reader, stamp string) *http.Request {
		req := httptest.NewRequest("POST", "/putMedia", body)
		sign(req, "kinesisvideo", "us-east-1")
		req.Header.Set("X-Amzn-Stream-Arn", owner.ARN)
		req.Header.Set("X-Amzn-Fragment-Timecode-Type", "RELATIVE")
		req.Header.Set("X-Amzn-Producer-Start-Timestamp", stamp)
		return req
	}
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"multiple start headers", func(r *http.Request) { r.Header.Add("X-Amzn-Producer-Start-Timestamp", "5") }},
		{"absolute fragment mode", func(r *http.Request) { r.Header.Set("X-Amzn-Fragment-Timecode-Type", "ABSOLUTE") }},
		{"no stream identity", func(r *http.Request) { r.Header.Del("X-Amzn-Stream-Arn") }},
		{"pre-epoch start time", func(r *http.Request) { r.Header.Set("X-Amzn-Producer-Start-Timestamp", "1969-12-31T23:59:59Z") }},
		{"fraction without seconds", func(r *http.Request) { r.Header.Set("X-Amzn-Producer-Start-Timestamp", ".2") }},
		{"bounded complete upload", func(r *http.Request) {
			r.Body = io.NopCloser(bytes.NewReader(make([]byte, kinesisvideo.MaxFragmentBytes+1)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := newRequest(bytes.NewReader(clip), "5.125")
			tc.change(req)
			out := h.do(req)
			if out.status != 400 || out.header.Get("X-Amzn-ErrorType") != "InvalidArgumentException" {
				t.Fatal(out.status, out.raw)
			}
		})
	}
	if !reflect.DeepEqual(before, videoFrame(t, h.db)) {
		t.Fatal("refused producer input changed durable state")
	}
	for _, tc := range []struct {
		stamp string
		ms    int64
	}{{"1970-01-01T00:00:05.123999Z", 5123}, {"5.987654", 5987}} {
		out := h.do(newRequest(bytes.NewReader(clip), tc.stamp))
		if out.status != 200 || !strings.Contains(out.raw, `"EventType":"PERSISTED"`) {
			t.Fatal(out.status, out.raw)
		}
		var saved []byte
		err := h.db.QueryRow("SELECT media FROM aws_kinesisvideo_fragments WHERE stream_arn=? AND producer_ms=?", owner.ARN, tc.ms).Scan(&saved)
		if err != nil || !bytes.Equal(saved, clip) {
			t.Fatalf("timestamp %s persisted bytes %d: %v", tc.stamp, len(saved), err)
		}
	}
	var preserved int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_kinesisvideo_fragments WHERE stream_arn=? AND producer_ms=891", peer.ARN).Scan(&preserved); err != nil || preserved != 1 {
		t.Fatalf("peer count %d: %v", preserved, err)
	}
}

// The client accepted headers, then stopped receiving the response body.
// The server still uses its normal handler and storage transactions.
type stoppedVideoClient struct {
	*httptest.ResponseRecorder
	attempts int
}

func (w *stoppedVideoClient) Write(_ []byte) (int, error) {
	w.attempts++
	return 0, io.ErrClosedPipe
}

func TestKinesisVideoCommittedUploadAfterLostResponse(t *testing.T) {
	h := newHarness(t, kinesisVideo)
	owner := videoStream(t, h, "lost-reply", 24)
	peer := videoStream(t, h, "other-producer", 24)
	clip := videoClip(t)
	firstPeer := videoSaved(t, h, peer, clip, 123)
	request := httptest.NewRequest("POST", "/putMedia", bytes.NewReader(clip))
	sign(request, "kinesisvideo", "us-east-1")
	request.Header.Set("X-Amzn-Stream-Arn", owner.ARN)
	request.Header.Set("X-Amzn-Producer-Start-Timestamp", "1.001")
	request.Header.Set("X-Amzn-Fragment-Timecode-Type", "RELATIVE")
	stop := &stoppedVideoClient{ResponseRecorder: httptest.NewRecorder()}
	h.engine.ServeHTTP(stop, request)
	if stop.Code != 200 || stop.attempts != 1 || stop.Body.Len() != 0 {
		t.Fatal("client did not lose its acknowledgement", stop.Code, stop.attempts, stop.Body.Len())
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_kinesisvideo_fragments WHERE stream_arn=?", owner.ARN).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retained uploads %d, %v", count, err)
	}
	videoReopen(t, h)
	play := func() *http.Request {
		r := httptest.NewRequest("POST", "/getMedia", strings.NewReader(`{"StreamARN":"`+owner.ARN+`","StartSelector":{"StartSelectorType":"EARLIEST"}}`))
		sign(r, "kinesisvideo", "us-east-1")
		return r
	}
	before := videoFrame(t, h.db)
	stop = &stoppedVideoClient{ResponseRecorder: httptest.NewRecorder()}
	h.engine.ServeHTTP(stop, play())
	if stop.Code != 200 || stop.attempts != 1 || stop.Body.Len() != 0 {
		t.Fatal("playback did not hit a closed reader")
	}
	out := h.do(play())
	back, err := kinesisvideo.ParseFragment([]byte(out.raw))
	if out.status != 200 || err != nil || back.Frames != 2 || !strings.Contains(out.raw, "1.001") {
		t.Fatalf("lost-ack recovery %d, %d frames, %v", out.status, back.Frames, err)
	}
	var same []byte
	if err := h.db.QueryRow("SELECT media FROM aws_kinesisvideo_fragments WHERE stream_arn=? AND number=? AND cursor=?", peer.ARN, firstPeer.number, firstPeer.cursor).Scan(&same); err != nil || !bytes.Equal(same, clip) {
		t.Fatalf("separate producer readback %v", err)
	}
	if !reflect.DeepEqual(before, videoFrame(t, h.db)) {
		t.Fatal("readback or downstream cancellation changed stored data")
	}
}

func TestKinesisVideoDiscoveryRequiresCurrentStream(t *testing.T) {
	for _, tc := range []struct {
		event  string
		status int
		code   string
	}{
		{"cancel", 500, "InternalFailure"},
		{"delete", 404, "ResourceNotFoundException"},
		{"mismatched region", 400, "InvalidArgumentException"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			h := newHarness(t, kinesisVideo)
			owner := videoStream(t, h, "current-stream", 24)
			original := h.engine.cfg.Authorize
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var observed bool
			h.engine.cfg.Authorize = func(rctx context.Context, principal, action, resource string) (string, error) {
				decision, err := original(rctx, principal, action, resource)
				if action == "kinesisvideo:GetDataEndpoint" && resource == owner.ARN && err == nil && decision == "allowed" {
					observed = true
					if tc.event == "cancel" {
						cancel()
					}
					if tc.event == "delete" {
						expect(t, h.rest("kinesisvideo", "POST", "/deleteStream", map[string]any{"StreamARN": owner.ARN}), 200, "")
					}
				}
				return decision, err
			}
			r := httptest.NewRequest("POST", "/getDataEndpoint", strings.NewReader(`{"StreamARN":"`+owner.ARN+`","APIName":"GET_MEDIA"}`)).WithContext(ctx)
			sign(r, "kinesisvideo", "us-east-1")
			if tc.event == "mismatched region" {
				r.Header.Set("X-Simulator-Region", "us-west-2")
			}
			out := h.do(r)
			if out.status != tc.status || out.header.Get("X-Amzn-ErrorType") != tc.code || strings.Contains(out.raw, "DataEndpoint") || observed != (tc.event != "mismatched region") {
				t.Fatalf("request result %d, %s, policy reached %t", out.status, out.raw, observed)
			}
		})
	}
}
