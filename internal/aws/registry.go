package aws

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

// registryPart is the most that the relay sends in one request. The main
// endpoint of the AWS Emulator accepts 16 MiB, and a layer can have more.
const registryPart = 8 << 20

// emulatorRegistry is the container registry of one Region in the AWS Emulator.
// The host in the URI of a repository exists only where the emulator runs, but
// its main endpoint also answers the registry's requests. The token of a
// request names the Region.
type emulatorRegistry struct {
	name     string
	port     int
	emulator *localEmulator
	proxy    http.Handler
}

// registry returns nil for a Region without a repository.
func (e *localEmulator) registry(ctx context.Context, region string) (*emulatorRegistry, error) {
	var list struct {
		Repositories []struct{ RepositoryURI string }
	}
	if err := e.jsonCall(ctx, region, "ecr", cognitoMedia, "DescribeRepositories", map[string]any{"maxResults": 1}, &list); err != nil {
		return nil, err
	}
	if len(list.Repositories) == 0 {
		return nil, nil
	}
	location, err := url.Parse("https://" + list.Repositories[0].RepositoryURI)
	if err != nil || !buildHostName.MatchString(location.Hostname()) {
		return nil, errors.New("the AWS Emulator does not name its container registry")
	}
	port := 443
	if text := location.Port(); text != "" {
		if port, err = strconv.Atoi(text); err != nil || port < 1 || port > 65535 {
			return nil, errors.New("the container registry of the AWS Emulator has no valid port")
		}
	}
	return &emulatorRegistry{name: location.Hostname(), port: port, emulator: e, proxy: &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "https", Host: e.host})
			r.Out.Host = r.In.Host
		},
		Transport: e.transport, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
	}}, nil
}

// ServeHTTP passes the requests of a registry client on. The same endpoint
// serves the AWS APIs, and API Gateway has paths that start in the same way.
func (r *emulatorRegistry) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	authorization := request.Header.Get("Authorization")
	if !strings.HasPrefix(request.URL.Path, "/v2/") || request.URL.Query().Has("X-Amz-Algorithm") || authorization != "" && !strings.HasPrefix(authorization, "Basic ") {
		http.Error(w, "not a request for a container registry", http.StatusNotFound)
		return
	}
	if strings.Contains(request.URL.Path, "/blobs/uploads/") && (request.Method == http.MethodPatch || request.Method == http.MethodPut) {
		r.upload(w, request)
		return
	}
	r.proxy.ServeHTTP(w, request)
}

// upload sends the content of a layer in parts. The registry appends each
// part, and the answer to the last request counts for the client.
func (r *emulatorRegistry) upload(w http.ResponseWriter, request *http.Request) {
	content := bufio.NewReader(request.Body)
	buffer := make([]byte, registryPart)
	target := url.URL{Scheme: "https", Host: r.emulator.host, Path: request.URL.Path}
	for split := false; ; split = true {
		n, err := io.ReadFull(content, buffer)
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err == nil {
			_, err = content.Peek(1)
			last = errors.Is(err, io.EOF)
		}
		if err != nil && !last {
			http.Error(w, "the layer is incomplete", http.StatusBadRequest)
			return
		}
		method := http.MethodPatch
		if last {
			method, target.RawQuery = request.Method, request.URL.RawQuery
		}
		part, err := http.NewRequestWithContext(request.Context(), method, target.String(), bytes.NewReader(buffer[:n]))
		if err != nil {
			http.Error(w, "invalid upload", http.StatusBadRequest)
			return
		}
		part.Host = request.Host
		part.Header.Set("Authorization", request.Header.Get("Authorization"))
		part.Header.Set("Content-Type", "application/octet-stream")
		if place := request.Header.Get("Content-Range"); place != "" && last && !split {
			part.Header.Set("Content-Range", place)
		}
		response, err := r.emulator.transport.RoundTrip(part)
		if err != nil {
			http.Error(w, "the AWS Emulator does not answer", http.StatusBadGateway)
			return
		}
		if last || response.StatusCode >= 300 {
			for name, values := range response.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(response.StatusCode)
			_, _ = io.Copy(w, response.Body)
			_ = response.Body.Close()
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if location, err := response.Location(); err == nil {
			target.Path = location.Path
		}
	}
}
