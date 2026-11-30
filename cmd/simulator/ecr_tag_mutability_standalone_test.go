package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	ecrCLITagPath = "/_simulator/v1/ecr/tag-mutability"
	ecrCLIRegion  = "us-east-1"
	ecrCLIName    = "standalone/tag-settings"
	ecrCLIToken   = "test-local-operator-ecr-standalone-00000000"
)

type ecrCLIReady chan string

func (w ecrCLIReady) Write(data []byte) (int, error) {
	for line := range strings.SplitSeq(string(data), "\n") {
		if origin, ready := strings.CutPrefix(line, "AWS simulation endpoint "); ready {
			select {
			case w <- origin:
			default:
			}
		}
	}
	return len(data), nil
}

func startECRCLI(t *testing.T, extra ...string) string {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "operator-token")
	if err := os.WriteFile(tokenFile, []byte(ecrCLIToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--listen", "127.0.0.1:0", "--state", filepath.Join(dir, "state.db"), "--token-file", tokenFile}, extra...)
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(ecrCLIReady, 1)
	stopped := make(chan struct{})
	var exit error
	go func() {
		exit = run(ctx, args, ready)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
			if exit != nil {
				t.Errorf("standalone shutdown: %v", exit)
			}
		case <-time.After(8 * time.Second):
			t.Error("standalone server did not stop")
		}
	})
	select {
	case origin := <-ready:
		dst, err := url.Parse(origin)
		if err != nil || dst.Scheme != "http" || dst.Path != "" || dst.User != nil {
			t.Fatal("expected a direct standalone origin")
		}
		addr, err := netip.ParseAddrPort(dst.Host)
		if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
			t.Fatal("expected the actual allocated numeric loopback listener")
		}
		return origin
	case <-stopped:
		t.Fatalf("standalone exited before readiness: %v", exit)
	case <-time.After(45 * time.Second):
		t.Fatal("standalone did not publish its bound listener")
	}
	return ""
}

func ecrCLIClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{
		Jar: jar, Transport: transport, Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type ecrCLIResponse struct {
	Header http.Header
	Status int
	Body   map[string]any
}

func ecrCLICall(t *testing.T, client *http.Client, origin, method, path, body string, headers http.Header) ecrCLIResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, origin+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for key, values := range headers {
		req.Header[key] = values
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	got := ecrCLIResponse{response.Header, response.StatusCode, nil}
	_ = json.NewDecoder(io.LimitReader(response.Body, 256<<10)).Decode(&got.Body)
	return got
}

func ecrCLILogin(t *testing.T, client *http.Client, origin, token string) {
	t.Helper()
	out := ecrCLICall(t, client, origin, http.MethodPost, "/_simulator/login", url.Values{"token": {token}}.Encode(),
		http.Header{"Origin": {origin}, "Content-Type": {"application/x-www-form-urlencoded"}})
	if out.Status != http.StatusSeeOther || len(out.Header.Values("Set-Cookie")) != 1 {
		t.Fatalf("standalone sign-in status %d", out.Status)
	}
}

func ecrCLICapability(t *testing.T, client *http.Client, origin string, headers http.Header, want bool) {
	t.Helper()
	r := ecrCLICall(t, client, origin, http.MethodGet, "/_simulator/v1/capabilities", "", headers)
	services, _ := r.Body["services"].(map[string]any)
	catalog, _ := services["catalog"].(map[string]any)
	profile, present := catalog["ecrTagMutabilityProfile"]
	if r.Status != http.StatusOK || present != want || want && profile != "conditional-v1" {
		t.Fatalf("wrong conditional profile visibility: status %d, present=%t, profile=%v", r.Status, present, profile)
	}
	if catalog["descriptors"] != "/_simulator/v1/catalog/aws" {
		t.Fatal("normal native discovery changed")
	}
}

func ecrCLITagTarget() string {
	return ecrCLITagPath + "?" + (url.Values{
		"region": {ecrCLIRegion}, "registryId": {"000000000000"}, "repositoryName": {ecrCLIName},
		"repositoryArn": {"arn:aws:ecr:" + ecrCLIRegion + ":000000000000:repository/" + ecrCLIName},
	}).Encode()
}

func ecrCLINative(t *testing.T, client *http.Client, origin, op, body string, status int) ecrCLIResponse {
	t.Helper()
	out := ecrCLICall(t, client, origin, http.MethodPost, "/", body, http.Header{
		"Content-Type": {"application/x-amz-json-1.1"}, "X-Amz-Target": {"AmazonEC2ContainerRegistry_V20150921." + op},
		"X-Simulator-Region": {ecrCLIRegion},
	})
	if out.Status != status || out.Header.Get("ETag") != "" {
		t.Fatalf("ordinary AWS %s status %d, want %d with no private ETag: %v", op, out.Status, status, out.Body)
	}
	return out
}

func TestECRTagMutabilityStandaloneMainServesCommittedConditionalState(t *testing.T) {
	origin := startECRCLI(t)
	operator := ecrCLIClient(t)
	ecrCLILogin(t, operator, origin, ecrCLIToken)
	ecrCLICapability(t, operator, origin, nil, true)
	ecrCLICapability(t, operator, origin, http.Header{"X-Simulator-Principal": {"learner"}}, false)
	ecrCLICapability(t, operator, origin, http.Header{"Via": {"1.1 fixture"}}, false)
	issued := ecrCLICall(t, operator, origin, http.MethodPost, "/_simulator/v1/access", `{"Principal":"learner"}`,
		http.Header{"Origin": {origin}, "Content-Type": {"application/json"}})
	token, ok := issued.Body["AccessToken"].(string)
	if issued.Status != http.StatusOK || !ok || token == "" {
		t.Fatal("ordinary participant issuance failed")
	}
	participant := ecrCLIClient(t)
	ecrCLILogin(t, participant, origin, token)
	ecrCLICapability(t, participant, origin, nil, false)

	const name = `{"repositoryName":"standalone/tag-settings"}`
	const names = `{"repositoryNames":["standalone/tag-settings"]}`
	ecrCLINative(t, operator, origin, "CreateRepository", name, http.StatusOK)
	target := ecrCLITagTarget()
	refused := ecrCLICall(t, participant, origin, http.MethodGet, target, "", nil)
	if refused.Status != http.StatusForbidden || refused.Header.Get("ETag") != "" {
		t.Fatalf("participant reached the settings route: %d", refused.Status)
	}
	selected := ecrCLICall(t, operator, origin, http.MethodGet, target, "", nil)
	revision := selected.Header.Get("ETag")
	if selected.Status != http.StatusOK || selected.Body["repositoryName"] != ecrCLIName || selected.Body["imageTagMutability"] != "MUTABLE" ||
		!strings.HasPrefix(revision, `"ecr-tm-v1.`) {
		t.Fatalf("mounted route failed to read exact settings: %d %v", selected.Status, selected.Body)
	}
	write := func(tag, mode string) ecrCLIResponse {
		return ecrCLICall(t, operator, origin, http.MethodPut, target, `{"imageTagMutability":"`+mode+`"}`,
			http.Header{"Content-Type": {"application/json"}, "Origin": {origin}, "If-Match": {tag}})
	}
	saved := write(revision, "IMMUTABLE")
	newRevision := saved.Header.Get("ETag")
	if saved.Status != http.StatusOK || !strings.HasPrefix(newRevision, `"ecr-tm-v1.`) || newRevision == revision ||
		saved.Body["imageTagMutability"] != "IMMUTABLE" {
		t.Fatalf("mounted settings did not save: %d %v", saved.Status, saved.Body)
	}
	nativeMode := func(mode string) {
		t.Helper()
		body := ecrCLINative(t, operator, origin, "DescribeRepositories", names, http.StatusOK).Body
		rows, _ := body["repositories"].([]any)
		if len(rows) != 1 {
			t.Fatalf("expected one native repository: %v", body)
		}
		row, _ := rows[0].(map[string]any)
		if row["repositoryName"] != ecrCLIName || row["imageTagMutability"] != mode {
			t.Fatalf("wrong actual AWS readback: %v", body)
		}
	}
	nativeMode("IMMUTABLE")
	ordinary := ecrCLINative(t, operator, origin, "PutImageTagMutability",
		`{"repositoryName":"standalone/tag-settings","imageTagMutability":"MUTABLE"}`, http.StatusOK)
	if ordinary.Body["imageTagMutability"] != "MUTABLE" {
		t.Fatal("ordinary AWS mutation did not persist")
	}
	stale := write(newRevision, "IMMUTABLE")
	if stale.Status != http.StatusPreconditionFailed || stale.Body["code"] != "StaleRevision" || stale.Header.Get("ETag") != "" {
		t.Fatalf("old edit was not refused: %d %v", stale.Status, stale.Body)
	}
	nativeMode("MUTABLE")
	ecrCLINative(t, operator, origin, "DeleteRepository", name, http.StatusOK)
	nativeMissing := ecrCLINative(t, operator, origin, "DescribeRepositories", names, http.StatusBadRequest)
	missing := ecrCLICall(t, operator, origin, http.MethodGet, target, "", nil)
	if nativeMissing.Body["__type"] != "RepositoryNotFoundException" || missing.Status != http.StatusNotFound ||
		missing.Body["code"] != "RepositoryNotFound" || missing.Header.Get("ETag") != "" {
		t.Fatal("native cleanup is not visible through both routes")
	}
}

func TestECRTagMutabilityStandaloneExcludedCLIModesRemainDark(t *testing.T) {
	for _, mode := range []string{"--unsafe-no-auth", "--allow-remote"} {
		t.Run(mode, func(t *testing.T) {
			// Both invocations remain bound to real numeric loopback. The
			// allow-remote option itself must disable the presentation.
			origin := startECRCLI(t, mode)
			client := ecrCLIClient(t)
			if mode == "--allow-remote" {
				ecrCLILogin(t, client, origin, ecrCLIToken)
			}
			ecrCLICapability(t, client, origin, nil, false)
			got := ecrCLICall(t, client, origin, http.MethodGet, ecrCLITagTarget(), "", nil)
			if got.Status != http.StatusNotFound || got.Header.Get("ETag") != "" {
				t.Fatalf("excluded CLI mode exposed the private route: %d", got.Status)
			}
			ecrCLINative(t, client, origin, "CreateRepository", `{"repositoryName":"standalone/tag-settings"}`, http.StatusOK)
			ecrCLINative(t, client, origin, "DescribeRepositories", `{"repositoryNames":["standalone/tag-settings"]}`, http.StatusOK)
			ecrCLINative(t, client, origin, "DeleteRepository", `{"repositoryName":"standalone/tag-settings"}`, http.StatusOK)
		})
	}
}
