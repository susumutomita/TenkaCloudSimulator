package aws

import (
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
// a client outside the VPC to a port of a running instance.
type StackInstanceDialer interface {
	DialInstance(ctx context.Context, region, instance string, port uint16) (net.Conn, error)
}

func isEC2Web(r *http.Request) bool {
	return r.Header.Get("X-Simulator-Service") == "" && strings.HasPrefix(r.URL.Path, ec2WebPath)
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
	var dialer StackInstanceDialer
	if g.Stacks != nil {
		dialer, _ = g.Stacks.instanceRuntime.(StackInstanceDialer)
	}
	if dialer == nil {
		refuse(404, ErrInstanceMissing.Error()+".")
		return
	}
	headers, err := apirouting.ApplicationHeaderValues(r.Header)
	if err != nil {
		refuse(400, "The request headers cannot be passed on.")
		return
	}
	body := io.Reader(http.NoBody)
	if r.ContentLength != 0 {
		body = http.MaxBytesReader(w, r.Body, apirouting.MaxProxyEventBytes)
	}
	ctx, cancel := context.WithTimeout(r.Context(), ec2WebTimeout)
	defer cancel()
	// No address in the request can lead anywhere: the dialer knows only instances.
	request, err := http.NewRequestWithContext(ctx, r.Method, "http://instance.simulator.invalid/", body)
	if err != nil {
		refuse(400, "The request cannot be passed on.")
		return
	}
	if len(parts) == 4 {
		if request.URL.Path, err = url.PathUnescape("/" + parts[3]); err != nil {
			refuse(400, "The path has an invalid escape.")
			return
		}
		request.URL.RawPath = "/" + parts[3]
	}
	request.URL.RawQuery = r.URL.RawQuery
	request.Host = net.JoinHostPort(EC2InstancePublicDNSName(parts[1]), parts[2])
	request.ContentLength = r.ContentLength
	request.Header = http.Header{"User-Agent": nil} // Only what the caller sent.
	for name, values := range headers {
		request.Header[http.CanonicalHeaderKey(name)] = values
	}
	transport := &http.Transport{
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return dialer.DialInstance(ctx, parts[0], parts[1], uint16(port))
		},
	}
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(request)
	var data []byte
	if err == nil {
		defer response.Body.Close()
		data, err = io.ReadAll(io.LimitReader(response.Body, ec2WebAnswer+1))
	}
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		refuse(413, "A request to a local instance may have at most 256 KiB.")
		return
	case errors.Is(err, ErrInstanceMissing):
		refuse(404, ErrInstanceMissing.Error()+".")
		return
	case errors.Is(err, ErrInstancePortClosed), ctx.Err() != nil:
		// A closed port drops packets, so in AWS the client waits in vain as well.
		message := "The instance did not answer within " + ec2WebTimeout.String() + "."
		if ctx.Err() == nil {
			message = "The instance does not answer: " + ErrInstancePortClosed.Error() + "."
		}
		refuse(504, message)
		return
	case errors.Is(err, guesttcp.ErrExchangeBudget), len(data) > ec2WebAnswer:
		refuse(502, "The answer of the instance has more than 512 KiB, or the exchange took more than about 4,000 packets.")
		return
	case err != nil:
		refuse(502, "The instance refused the connection, or broke it off.")
		return
	case response.StatusCode < 200:
		refuse(502, "The instance answered with an invalid status, or wants to change the protocol.")
		return
	}
	for name, values := range apirouting.DownloadHeaders(apirouting.ProxyResponse{MultiValueHeaders: response.Header}) {
		w.Header()[name] = values
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(data)
}
