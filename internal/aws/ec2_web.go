package aws

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guesttcp"
)

// ec2WebPath is the public address of an instance: a browser or a scoring host
// outside AWS uses http://{public DNS name}:{port}/{path}, which has no address
// here. This simulator answers at /_ec2/{region}/{instance-id}/{port}/{path}.
const ec2WebPath = "/_ec2/"

const (
	ec2WebTimeout = guesttcp.DialLifetime // of one exchange with the guest
	ec2WebAnswer  = 512 << 10
)

var (
	ErrInstanceMissing    = errors.New("this simulator runs no such instance")
	ErrInstancePortClosed = errors.New("no security group of the instance opens the port to 198.51.100.2, the address of every client outside the VPC")

	ec2InstanceLocalID = regexp.MustCompile(`^i-[0-9a-f]{17}$`)
)

// StackInstanceDialer is an optional StackInstanceRuntime capability: it connects
// to a port of a running instance, as a client outside the VPC or as the source.
type StackInstanceDialer interface {
	DialInstance(ctx context.Context, region, instance string, port uint16, source *EC2PrivateSource) (net.Conn, error)
}

func isEC2Web(r *http.Request) bool {
	return r.Header.Get("X-Simulator-Service") == "" && strings.HasPrefix(r.URL.Path, ec2WebPath)
}

// instanceExchange is one plain HTTP request to a port of an instance.
type instanceExchange struct {
	region, instance          string
	port                      int
	source                    *EC2PrivateSource // nil for a client outside the VPC
	method, path, query, host string            // path is escaped and starts with /
	header                    http.Header
	body                      []byte
}
type instanceAnswer struct {
	status int
	header http.Header
	body   []byte
}

var (
	errInstanceRequest = errors.New("the request cannot be passed on to an instance")
	errInstanceAnswer  = errors.New("the instance answered with an invalid status, wants to change the protocol, or sent more than 512 KiB")
)

// askInstance is the only way of HTTP into a local virtual machine. No address in
// the exchange can lead anywhere: the dialer knows only instances. After limit
// the error is context.DeadlineExceeded.
func (g *Gateway) askInstance(parent context.Context, q instanceExchange, limit time.Duration) (instanceAnswer, error) {
	var none instanceAnswer
	var dialer StackInstanceDialer
	if g.Stacks != nil {
		dialer, _ = g.Stacks.instanceRuntime.(StackInstanceDialer)
	}
	if dialer == nil {
		return none, ErrInstanceMissing
	}
	headers, err := apirouting.ApplicationHeaderValues(q.header)
	if err != nil {
		return none, errors.Join(errInstanceRequest, err)
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, q.method, "http://instance.simulator.invalid/", bytes.NewReader(q.body))
	if err != nil {
		return none, errors.Join(errInstanceRequest, err)
	}
	if request.URL.Path, err = url.PathUnescape(q.path); err != nil {
		return none, errors.Join(errInstanceRequest, err)
	}
	request.URL.RawPath, request.URL.RawQuery, request.Host = q.path, q.query, q.host
	request.Header = http.Header{"User-Agent": nil} // Only what the caller sent.
	for name, values := range headers {
		request.Header[http.CanonicalHeaderKey(name)] = values
	}
	transport := &http.Transport{
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return dialer.DialInstance(ctx, q.region, q.instance, uint16(q.port), q.source)
		},
	}
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(request)
	var data []byte
	if err == nil {
		defer response.Body.Close()
		data, err = io.ReadAll(io.LimitReader(response.Body, ec2WebAnswer+1))
	}
	switch {
	case ctx.Err() != nil:
		return none, ctx.Err()
	case err != nil:
		return none, err
	case response.StatusCode < 200 || len(data) > ec2WebAnswer:
		return none, errInstanceAnswer
	}
	return instanceAnswer{response.StatusCode, response.Header, data}, nil
}

// write answers without letting the page of an instance run on the console origin.
func (a instanceAnswer) write(w http.ResponseWriter) {
	for name, values := range apirouting.DownloadHeaders(apirouting.ProxyResponse{MultiValueHeaders: a.header}) {
		w.Header()[name] = values
	}
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// serveEC2Web passes one plain HTTP request to a port of an instance. Reaching a
// public address needs no IAM permission; the security groups decide.
func (g *Gateway) serveEC2Web(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, message string) {
		lambdaJSON(w, status, map[string]string{"Message": message})
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), ec2WebPath), "/", 4)
	if len(parts) < 3 || !slices.Contains(Regions, parts[0]) || !ec2InstanceLocalID.MatchString(parts[1]) || !apiHTTPMethod(r.Method) || r.Method == "ANY" {
		refuse(400, "Use an HTTP method and /_ec2/{region}/{instance-id}/{port}/{path}.")
		return
	}
	port, err := strconv.ParseUint(parts[2], 10, 16)
	if err != nil || port == 0 {
		refuse(400, "Use a port from 1 to 65535.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, apirouting.MaxProxyEventBytes))
	if err != nil {
		refuse(413, "A request to a local instance may have at most 256 KiB.")
		return
	}
	path := "/"
	if len(parts) == 4 {
		path += parts[3]
	}
	answer, err := g.askInstance(r.Context(), instanceExchange{
		region: parts[0], instance: parts[1], port: int(port), method: r.Method, path: path, query: r.URL.RawQuery,
		host: net.JoinHostPort(EC2InstancePublicDNSName(parts[1]), parts[2]), header: r.Header, body: body,
	}, ec2WebTimeout)
	switch {
	case err == nil:
		answer.write(w)
	case errors.Is(err, errInstanceRequest):
		refuse(400, "The request headers or the path cannot be passed on.")
	case errors.Is(err, ErrInstanceMissing):
		refuse(404, ErrInstanceMissing.Error()+".")
	case errors.Is(err, ErrInstancePortClosed):
		// A closed port drops packets, so in AWS the client waits in vain as well.
		refuse(504, "The instance does not answer: "+ErrInstancePortClosed.Error()+".")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		refuse(504, "The instance did not answer within "+ec2WebTimeout.String()+".")
	case errors.Is(err, guesttcp.ErrExchangeBudget), errors.Is(err, errInstanceAnswer):
		refuse(502, "The instance answered with an invalid status, wants to change the protocol, or sent more than 512 KiB or about 4,000 packets.")
	default:
		refuse(502, "The instance refused the connection, or broke it off.")
	}
}
