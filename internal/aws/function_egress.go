package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	egressName         = "tenka-egress"
	egressHosts        = "hosts.json" // the hosts that the layer hands to Tenka
	egressJudged       = "?"          // stands there for the services whose refusals it hands over
	egressBodyLimit    = 6 << 20      // The layer has the same limit for requests.
	egressMessageLimit = 1_000_000    // SQS accepts 1 MiB. Larger bodies go through S3.
	egressPatience     = time.Minute  // The layer stops waiting after this time.
	egressDeadline     = 45 * time.Second
	egressIdle         = time.Hour // how long a queue of replies stays without a request
	egressParallel     = 16
	egressMaxHosts     = 32
	egressVersionPages = 100 // of 50 versions of a function
)

var (
	egressHostname = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])$`)
	egressLoopback = regexp.MustCompile(`^https://(127\.0\.0\.1:[1-9][0-9]{0,4})$`)
	// A Lambda function's session is the ID of its role and its own name.
	egressSender  = regexp.MustCompile(`^(AROA[A-Z0-9]{8,64}):([A-Za-z0-9_-]{1,64})$`)
	egressID      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	egressBucket  = regexp.MustCompile(`^` + egressName + `-[0-9]{12}-([a-z0-9-]{1,32})$`)
	signedService = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	// ownSignature are the headers that Tenka writes when it signs a request.
	ownSignature = []string{"X-Amz-Content-Sha256", "X-Amz-Date", "X-Amz-Security-Token"}
	// A stored body belongs to one request of one session.
	egressObject = regexp.MustCompile(`^AROA[A-Z0-9]{8,64}:[A-Za-z0-9_-]{1,64}/[0-9a-f]{32}/(?:request|response)$`)
)

// functionEgress carries selected HTTPS requests of Lambda functions out of
// the AWS Emulator. All functions send to one queue, and SQS names the sender.
// Each execution environment has its own queue of replies. Bodies that do not
// fit in a message are in the function's own folder of a bucket. The policies
// name the function's session, so no function reads or impersonates another
// one, whatever its role allows.
type functionEgress struct {
	emulator *localEmulator
	hosts    map[string]functionHost
	images   *FunctionContainers // nil if nobody runs container images
	standIns *standIns           // evaluate conditions for the emulator, or nil
	calls    *roleCalls
	roles    *emulatorRoleGrants
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	patience time.Duration

	mu       sync.Mutex
	account  string
	operator string
	regions  map[string]bool // regions with a worker
	replies  map[string]replyQueue
}

// replyQueue belongs to one execution environment of a function.
type replyQueue struct {
	region, url string
	used        time.Time
}

// functionHost is where Tenka sends the requests for one host name.
type functionHost struct {
	address   string
	transport hostTransport
}

type hostTransport interface {
	http.RoundTripper
	CloseIdleConnections()
}

// SelectFunctionHosts lets Lambda functions send HTTPS requests to hosts,
// which are name=direct or name=https://127.0.0.1:port assignments. ca is a PEM
// file that certifies the loopback addresses. ServeOwned opens the way.
func (r *ServiceRoutes) SelectFunctionHosts(hosts []string, ca string) error {
	if len(hosts) == 0 {
		if ca != "" {
			return errors.New("--aws-lambda-host-ca requires --aws-lambda-host")
		}
		return nil
	}
	if r == nil || !r.provisioner.provisions("AWS::Lambda::Function") {
		return errors.New("--aws-lambda-host requires a policy that lets tenka provision AWS::Lambda::Function")
	}
	var err error
	r.provisioner.hosts, err = functionHosts(hosts, ca)
	return err
}

// serveFunctions opens the way out for functions that have one: to a selected
// host, to a service that Tenka owns, to a container image, or to a service whose
// conditions Tenka evaluates.
func (r *ServiceRoutes) serveFunctions() {
	if !r.provisioner.provisions("AWS::Lambda::Function") || len(r.provisioner.hosts) == 0 && len(r.calls.owners) == 0 && r.provisioner.images == nil && r.standIns == nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	egress := &functionEgress{emulator: r.emulator, hosts: r.provisioner.hosts, calls: r.calls, roles: r.roles, images: r.provisioner.images, standIns: r.standIns, ctx: ctx, stop: stop, patience: egressPatience, regions: map[string]bool{}, replies: map[string]replyQueue{}}
	r.provisioner.egress = egress
	egress.workers.Go(egress.resume)
}

// anyHost stands for every public host that no other assignment names.
const anyHost = "*"

// ownZones are the domains whose names an emulator answers. A request for one of
// them must not leave this computer.
var ownZones = append(slices.Clone(awsZones), ".amazoncognito.com", "."+distributionZone, ".localhost", ".invalid")

// awsZones are the domains of AWS itself. A sign-in or a function URL has
// another one than an API.
var awsZones = []string{".amazonaws.com", ".amazonaws.com.cn", ".amazonaws.eu", ".api.aws", ".on.aws", ".aws.amazon.com", ".awsapps.com", ".awsapprunner.com"}

func ownZone(name string) bool { return inZone(name, ownZones) }

func awsZone(name string) bool { return inZone(name, awsZones) }

// inZone also finds the domain itself.
func inZone(name string, zones []string) bool {
	return slices.ContainsFunc(zones, func(zone string) bool { return strings.HasSuffix("."+name, zone) })
}

// reservedNetworks are those that IANA lists as not globally reachable, and the
// ways to reach an IPv4 address by an IPv6 one. A cloud or a VPN can answer in
// them, for example with credentials of this computer. Among IPv6 addresses,
// only 2000::/3 is public at all.
var reservedNetworks = func() (networks []netip.Prefix) {
	for _, network := range strings.Fields("0.0.0.0/8 100.64.0.0/10 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4 2001::/23 2001:db8::/32 2002::/16 3fff::/20") {
		networks = append(networks, netip.MustParsePrefix(network))
	}
	return networks
}()

// translated is the network in which a provider without IPv4 offers the public
// IPv4 addresses.
var translated, publicIPv6 = netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("2000::/3")

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if translated.Contains(ip) {
		bytes := ip.As16()
		ip = netip.AddrFrom4([4]byte(bytes[12:]))
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || publicIPv6.Contains(ip)) &&
		!slices.ContainsFunc(reservedNetworks, func(network netip.Prefix) bool { return network.Contains(ip) })
}

var ownAddresses = net.InterfaceAddrs // A test has others.

// publicAddress refuses this computer and its networks. A function in AWS does
// not reach them either.
func publicAddress(_, address string, _ syscall.RawConn) error {
	to, err := netip.ParseAddrPort(address)
	if err != nil || !isPublic(to.Addr()) {
		return errors.New("the name does not lead to a public address")
	}
	own, err := ownAddresses()
	if err != nil {
		return err
	}
	for _, one := range own {
		if network, ok := one.(*net.IPNet); ok && network.IP.Equal(to.Addr().Unmap().AsSlice()) {
			return errors.New("the name leads to this computer")
		}
	}
	return nil
}

func functionHosts(assignments []string, ca string) (map[string]functionHost, error) {
	if len(assignments) > egressMaxHosts {
		return nil, fmt.Errorf("--aws-lambda-host accepts at most %d hosts", egressMaxHosts)
	}
	// Redirects, proxies and compression stay with the function. Tenka sends
	// one request to one address.
	transport := func(roots *x509.CertPool) *http.Transport {
		return &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true, DisableCompression: true,
			TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	}
	direct := transport(nil)
	var local *http.Transport
	if ca != "" {
		pem, err := os.ReadFile(ca)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("--aws-lambda-host-ca must name a PEM file with a CA certificate")
		}
		local = transport(roots)
	}
	hosts := make(map[string]functionHost, len(assignments))
	if slices.Contains(assignments, anyHost+"=direct") {
		public := transport(nil)
		public.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: publicAddress}).DialContext
		hosts[anyHost] = functionHost{anyHost, public}
	}
	for _, assignment := range assignments {
		name, target, _ := strings.Cut(assignment, "=")
		if assignment == anyHost+"=direct" {
			continue
		}
		if len(name) > 253 || !egressHostname.MatchString(name) || hosts[name].transport != nil {
			return nil, errors.New("expected distinct --aws-lambda-host <host name>=direct or <host name>=https://127.0.0.1:<port> assignments")
		}
		if awsZone(name) {
			return nil, fmt.Errorf("--aws-lambda-host cannot name %s, because the emulators answer for AWS", name)
		}
		loopback := egressLoopback.FindStringSubmatch(target)
		switch {
		case target == "direct":
			hosts[name] = functionHost{name, direct}
		case loopback == nil:
			return nil, fmt.Errorf("--aws-lambda-host %s must be direct or https://127.0.0.1:<port>", name)
		case local == nil:
			return nil, fmt.Errorf("--aws-lambda-host %s requires --aws-lambda-host-ca", name)
		default:
			hosts[name] = functionHost{loopback[1], local}
		}
	}
	return hosts, nil
}

// close stops the workers and tells the functions that nobody answers.
func (e *functionEgress) close() {
	if e == nil {
		return
	}
	e.stop()
	e.workers.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	for region := range e.regions {
		_ = e.put(ctx, region, egressHosts, []byte("[]"))
	}
	for _, host := range e.hosts {
		host.transport.CloseIdleConnections()
	}
}

// resume serves the functions of earlier stacks. Their regions have a bucket.
func (e *functionEgress) resume() {
	for !e.resumed() {
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (e *functionEgress) resumed() bool {
	ctx, cancel := context.WithTimeout(e.ctx, provisionDeadline)
	defer cancel()
	var list struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Names   []string `xml:"Buckets>Bucket>Name"`
	}
	data, status, err := e.emulator.rest(ctx, "us-east-1", "s3", http.MethodGet, "/", nil, nil)
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &list) != nil {
		return false
	}
	done := true
	for _, name := range list.Names {
		if match := egressBucket.FindStringSubmatch(name); match != nil && slices.Contains(Regions, match[1]) {
			done = e.open(ctx, match[1]) == nil && done
		}
	}
	return done
}

func (e *functionEgress) bucket(region string) string {
	return "/" + egressName + "-" + e.account + "-" + region
}

func (e *functionEgress) object(ctx context.Context, region, method, key string, body []byte) ([]byte, error) {
	data, status, err := e.emulator.rest(ctx, region, "s3", method, e.bucket(region)+"/"+key, nil, body)
	if err == nil && status >= 300 {
		err = fmt.Errorf("the AWS Emulator refused %s of an object (HTTP %d)", method, status)
	}
	return data, err
}

func (e *functionEgress) put(ctx context.Context, region, key string, body []byte) error {
	_, err := e.object(ctx, region, http.MethodPut, key, body)
	return err
}

func (e *functionEgress) sqs(ctx context.Context, region, operation string, input, output any) error {
	return e.emulator.jsonCall(ctx, region, "sqs", sqsMedia, operation, input, output)
}

// open prepares the bucket and the queue of a region, and starts its worker.
// Every step can be repeated, so that a new emulator gets them too.
func (e *functionEgress) open(ctx context.Context, region string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	failed := func(what string) error {
		return errors.New("cannot prepare the " + what + " for the requests of Lambda functions in the AWS Emulator")
	}
	if e.account == "" {
		var identity struct {
			Account string `xml:"GetCallerIdentityResult>Account"`
			ARN     string `xml:"GetCallerIdentityResult>Arn"`
		}
		data, status, err := e.emulator.query(ctx, region, "sts", url.Values{"Action": {"GetCallerIdentity"}, "Version": {routeVersions["sts"]}})
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &identity) != nil || !stsAccount.MatchString(identity.Account) || identity.ARN == "" {
			return failed("account")
		}
		e.account, e.operator = identity.Account, identity.ARN
	}
	var location []byte
	if region != "us-east-1" {
		location = []byte(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>` + region + `</LocationConstraint></CreateBucketConfiguration>`)
	}
	bucketPolicy, queuePolicy := e.policies(region)
	_, status, err := e.emulator.rest(ctx, region, "s3", http.MethodPut, e.bucket(region), nil, location)
	if err != nil || status != http.StatusOK && status != http.StatusConflict {
		return failed("bucket")
	}
	if _, status, err = e.emulator.rest(ctx, region, "s3", http.MethodPut, e.bucket(region), url.Values{"policy": {""}}, []byte(bucketPolicy)); err != nil || status >= 300 {
		return failed("bucket policy")
	}
	var queue struct{ QueueUrl string }
	if err := e.sqs(ctx, region, "CreateQueue", map[string]string{"QueueName": egressName}, &queue); err != nil || queue.QueueUrl == "" {
		return failed("queue")
	}
	// The emulator drops a request that nobody received while the function waited.
	attributes := map[string]string{"Policy": queuePolicy, "MessageRetentionPeriod": strconv.Itoa(int(egressPatience / time.Second))}
	if err := e.sqs(ctx, region, "SetQueueAttributes", map[string]any{"QueueUrl": queue.QueueUrl, "Attributes": attributes}, nil); err != nil {
		return failed("queue policy")
	}
	if !e.regions[region] {
		if err := e.sweep(ctx, region); err != nil {
			return failed("bucket")
		}
		var old struct{ QueueUrls []string }
		if err := e.sqs(ctx, region, "ListQueues", map[string]string{"QueueNamePrefix": egressName + "-"}, &old); err != nil {
			return failed("queue")
		}
		for _, url := range old.QueueUrls {
			e.replies[url] = replyQueue{region, url, time.Now()}
		}
	}
	names := slices.Collect(maps.Keys(e.hosts))
	if e.hosts[anyHost].transport != nil {
		for _, zone := range ownZones {
			names = append(names, "!"+zone)
		}
	}
	for service := range e.calls.owners {
		for _, region := range Regions {
			names = append(names, service+"."+region+".amazonaws.com")
		}
	}
	if e.images != nil {
		names = append(names, provision.ImageHost)
	}
	if e.standIns != nil {
		names = append(names, egressJudged)
	}
	slices.Sort(names)
	hosts, err := json.Marshal(names)
	if err != nil {
		return err
	}
	if e.put(ctx, region, egressHosts, hosts) != nil {
		return failed("list of hosts")
	}
	if !e.regions[region] {
		e.regions[region] = true
		e.workers.Go(func() { e.serve(region, queue.QueueUrl) })
	}
	return nil
}

// others is the condition for everyone except this simulator.
func (e *functionEgress) others() map[string]any {
	return map[string]any{"ArnNotEquals": map[string]string{"aws:PrincipalArn": e.operator}}
}

// policies let a session write its requests, read its responses and send
// messages. The denials also bind roles that may use every bucket and queue.
func (e *functionEgress) policies(region string) (bucket, queue string) {
	arn := "arn:aws:s3:::" + strings.TrimPrefix(e.bucket(region), "/") + "/"
	requests, responses, hosts := arn+"${aws:userid}/*/request", arn+"${aws:userid}/*/response", arn+egressHosts
	target := "arn:aws:sqs:" + region + ":" + e.account + ":" + egressName
	local := map[string]any{"StringEquals": map[string]string{"aws:PrincipalAccount": e.account}}
	readable := []string{responses, hosts}
	return policyDocument(
			policyStatement{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": requests, "Condition": local},
			policyStatement{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": readable, "Condition": local},
			policyStatement{"Effect": "Deny", "Principal": "*", "Action": "s3:*", "NotResource": []string{requests, responses, hosts}, "Condition": e.others()},
			policyStatement{"Effect": "Deny", "Principal": "*", "NotAction": "s3:PutObject", "Resource": requests, "Condition": e.others()},
			policyStatement{"Effect": "Deny", "Principal": "*", "NotAction": "s3:GetObject", "Resource": readable, "Condition": e.others()},
		), policyDocument(
			policyStatement{"Effect": "Allow", "Principal": "*", "Action": "sqs:SendMessage", "Resource": target, "Condition": local},
			policyStatement{"Effect": "Deny", "Principal": "*", "NotAction": "sqs:SendMessage", "Resource": target, "Condition": e.others()},
		)
}

// sweep deletes the bodies that an earlier process left behind. They can hold
// credentials. A function chooses the keys in its folder, so only a key that
// this protocol uses becomes part of a request of the operator.
func (e *functionEgress) sweep(ctx context.Context, region string) error {
	// Escaped keys keep the answer valid XML, whatever a function stored.
	for query := (url.Values{"list-type": {"2"}, "encoding-type": {"url"}}); ; {
		data, status, err := e.emulator.rest(ctx, region, "s3", http.MethodGet, e.bucket(region), query, nil)
		var page struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			EncodingType          string
			Keys                  []string `xml:"Contents>Key"`
			NextContinuationToken string
		}
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &page) != nil {
			return errors.New("cannot list old requests")
		}
		for _, key := range page.Keys {
			if page.EncodingType == "url" {
				if key, err = url.QueryUnescape(key); err != nil {
					continue
				}
			}
			if !egressObject.MatchString(key) {
				continue
			}
			if _, err := e.object(ctx, region, http.MethodDelete, key, nil); err != nil {
				return err
			}
		}
		if page.NextContinuationToken == "" {
			return nil
		}
		if page.NextContinuationToken == query.Get("continuation-token") {
			return errors.New("the list of old requests does not end")
		}
		query.Set("continuation-token", page.NextContinuationToken)
	}
}

func (e *functionEgress) serve(region, queue string) {
	slots := make(chan struct{}, egressParallel)
	for e.ctx.Err() == nil {
		e.retire(region)
		var batch struct{ Messages []queuedMessage }
		call, cancel := context.WithTimeout(e.ctx, 20*time.Second)
		err := e.sqs(call, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 10, "WaitTimeSeconds": 5, "MessageSystemAttributeNames": []string{"SenderId", "SentTimestamp", "ApproximateFirstReceiveTimestamp"}}, &batch)
		cancel()
		received := time.Now()
		if err != nil {
			select {
			case <-e.ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for _, message := range batch.Messages {
			// Delete first: a request that changes something must not run twice,
			// and its headers can hold credentials.
			if e.sqs(e.ctx, region, "DeleteMessage", map[string]string{"QueueUrl": queue, "ReceiptHandle": message.ReceiptHandle}, nil) != nil {
				continue
			}
			var request functionRequest
			if json.Unmarshal([]byte(message.Body), &request) != nil {
				continue
			}
			request.asked = received.Add(-message.waited())
			// A container image may call other functions. Its own function would
			// hold a slot that they need, so events of images have their own. There
			// are more than events, so the ones that run can ask for their answers.
			slot, taken := slots, false
			if target, err := url.Parse(request.URL); err == nil && e.images != nil && target.Hostname() == provision.ImageHost {
				select {
				case e.images.slots <- struct{}{}:
					slot, taken = e.images.slots, true
				default:
					request.crowded = true
				}
			}
			if !taken {
				select {
				case <-e.ctx.Done():
					return
				case slot <- struct{}{}:
				}
			}
			e.workers.Go(func() {
				stored := e.answer(region, message.Attributes.SenderId, message.sent(), request)
				<-slot
				if stored != "" {
					e.forget(region, stored)
				}
			})
		}
	}
}

// retire deletes the queues of environments that sent nothing for a long time.
func (e *functionEgress) retire(region string) {
	var idle []string
	e.mu.Lock()
	for key, queue := range e.replies {
		if queue.region == region && time.Since(queue.used) > egressIdle {
			idle = append(idle, queue.url)
			delete(e.replies, key)
		}
	}
	e.mu.Unlock()
	for _, url := range idle {
		_ = e.sqs(e.ctx, region, "DeleteQueue", map[string]string{"QueueUrl": url}, nil)
	}
}

// functionRequest is what the layer sends. The body is in the bucket if it is
// too large for a message.
type functionRequest struct {
	ID          string      `json:"id"`
	Environment string      `json:"environment"`
	Method      string      `json:"method"`
	URL         string      `json:"url"`
	Headers     [][2]string `json:"headers"`
	Body        []byte      `json:"body"`
	Stored      bool        `json:"stored"`
	crowded     bool        // too many events of container images wait
	asked       time.Time   // by the clock of this process

	// Refusal is set for a request that the emulator refused. Scope is the Region
	// and the service that the function signed it for.
	Refusal *functionRefusal `json:"refusal"`
	Scope   string           `json:"scope"`
}

// functionReply has the form that the Lambda runtime expects from its host.
type functionReply struct {
	ID      string      `json:"id"`
	Status  int         `json:"status,omitempty"`
	Reason  string      `json:"reason,omitempty"`
	Headers [][2]string `json:"headers"`
	Body    []byte      `json:"body"`
	Stored  bool        `json:"stored,omitempty"`
	Refused string      `json:"refused,omitempty"`
	Detail  string      `json:"detail,omitempty"`
}

func refusedReply(kind, format string, values ...any) functionReply {
	return functionReply{Refused: kind, Detail: "TenkaCloud Simulator: " + fmt.Sprintf(format, values...)}
}

// answer returns the key of the response body if it is in the bucket.
func (e *functionEgress) answer(region, sender string, sent time.Time, request functionRequest) (stored string) {
	if !egressSender.MatchString(sender) || !egressID.MatchString(request.ID) || !egressID.MatchString(request.Environment) {
		return ""
	}
	ctx, cancel := context.WithTimeout(e.ctx, egressDeadline)
	defer cancel()
	// Without a way to answer, the request must have no effect.
	caller, err := e.calls.caller(ctx, region, sender)
	if err != nil || !e.function(ctx, region, caller) {
		return ""
	}
	queue, err := e.replyQueue(ctx, region, sender, caller, request.Environment)
	if err != nil {
		return ""
	}
	folder := sender + "/" + request.ID + "/"
	if request.Stored {
		request.Body, err = e.object(ctx, region, http.MethodGet, folder+"request", nil)
		_, gone := e.object(ctx, region, http.MethodDelete, folder+"request", nil)
		err = errors.Join(err, gone)
	}
	reply := refusedReply("failed", "cannot read the request body")
	if e.roles.limits(sender, sent) {
		reply = refusedReply("failed", "a session with the name of this function has policies, tags or MFA that cannot be evaluated. Assume the role with another session name")
	} else if err == nil {
		reply = e.send(ctx, region, sender, caller, request)
	}
	// The function waits for an answer even while this process stops.
	late, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	reply.ID = request.ID
	data, err := json.Marshal(reply)
	if err == nil && len(data) > egressMessageLimit {
		stored = folder + "response"
		if e.put(late, region, stored, reply.Body) != nil {
			reply = refusedReply("failed", "cannot store the response body")
			reply.ID = request.ID
		}
		reply.Body, reply.Stored = nil, reply.Refused == ""
		data, err = json.Marshal(reply)
	}
	if err == nil {
		_ = e.sqs(late, region, "SendMessage", map[string]string{"QueueUrl": queue, "MessageBody": string(data)}, nil)
	}
	return stored
}

// function reports whether the caller can be a function of the region. Every
// principal of the account can send a message, and only a function has its own
// name as the name of its session. A published version keeps the role that the
// function had.
func (e *functionEgress) function(ctx context.Context, region string, caller roleCaller) bool {
	resource := "/2015-03-31/functions/" + caller.session
	read := func(path string, query url.Values, into any) bool {
		data, status, err := e.emulator.rest(ctx, region, "lambda", http.MethodGet, path, query, nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(data, into) == nil
	}
	type configuration struct{ Role string }
	var latest struct{ Configuration configuration }
	if !read(resource, nil, &latest) {
		return false
	}
	if latest.Configuration.Role == caller.role {
		return true
	}
	query := url.Values{}
	for range egressVersionPages {
		var page struct {
			NextMarker string
			Versions   []configuration
		}
		if !read(resource+"/versions", query, &page) {
			return false
		}
		if slices.Contains(page.Versions, configuration{caller.role}) {
			return true
		}
		if page.NextMarker == "" {
			return false
		}
		query.Set("Marker", page.NextMarker)
	}
	return false
}

// forget deletes a response body that the function had time to read.
func (e *functionEgress) forget(region, key string) {
	select {
	case <-e.ctx.Done(): // The next process sweeps the bucket.
	case <-time.After(e.patience):
		_, _ = e.object(e.ctx, region, http.MethodDelete, key, nil)
	}
}

// replyQueue returns the queue of an environment. Its name follows from the
// session, so that no function can name the queue of another one.
func (e *functionEgress) replyQueue(ctx context.Context, region, sender string, caller roleCaller, environment string) (string, error) {
	digest := sha256.Sum256([]byte(sender + "/" + environment))
	name := egressName + "-" + hex.EncodeToString(digest[:16])
	e.mu.Lock()
	defer e.mu.Unlock()
	key := region + "/" + name
	if queue, ok := e.replies[key]; ok {
		queue.used = time.Now()
		e.replies[key] = queue
		return queue.url, nil
	}
	arn := "arn:aws:sqs:" + region + ":" + caller.account + ":" + name
	policy := policyDocument(
		policyStatement{"Effect": "Allow", "Principal": map[string]string{"AWS": caller.arn()}, "Action": "sqs:ReceiveMessage", "Resource": arn},
		policyStatement{"Effect": "Deny", "NotPrincipal": map[string][]string{"AWS": {caller.arn(), e.operator}}, "Action": "sqs:*", "Resource": arn},
		policyStatement{"Effect": "Deny", "Principal": "*", "NotAction": "sqs:ReceiveMessage", "Resource": arn, "Condition": e.others()},
	)
	// A reply is read once and then expires, which saves the function a call.
	attributes := map[string]string{"Policy": policy, "MessageRetentionPeriod": strconv.Itoa(int(egressPatience / time.Second)), "VisibilityTimeout": "43200"}
	var queue struct{ QueueUrl string }
	if err := e.sqs(ctx, region, "CreateQueue", map[string]any{"QueueName": name, "Attributes": attributes}, &queue); err != nil || queue.QueueUrl == "" {
		return "", errors.New("cannot create a queue of replies")
	}
	delete(e.replies, queue.QueueUrl) // from an earlier process
	e.replies[key] = replyQueue{region, queue.QueueUrl, time.Now()}
	return queue.QueueUrl, nil
}

func (e *functionEgress) send(ctx context.Context, region, sender string, caller roleCaller, request functionRequest) functionReply {
	target, err := url.Parse(request.URL)
	if err != nil || target.Scheme != "https" || target.User != nil || target.Port() != "" && target.Port() != "443" {
		return functionReply{Refused: "unknown_service"}
	}
	service, rest, _ := strings.Cut(target.Hostname(), ".")
	if region, ok := strings.CutSuffix(rest, ".amazonaws.com"); ok && e.calls.serves(service) && slices.Contains(Regions, region) {
		return e.call(ctx, region, service, caller, request)
	}
	if request.Refusal != nil && e.standIns != nil && awsZone(target.Hostname()) {
		return e.judge(ctx, sender, request, target)
	}
	if e.images != nil && target.Hostname() == provision.ImageHost {
		if request.crowded {
			return refusedReply("failed", "%d requests for container images wait already", cap(e.images.slots))
		}
		// The stand-in's patience also covers the time before this process took the request.
		ctx, cancel := context.WithDeadline(ctx, request.asked.Add(imageAnswerTime))
		defer cancel()
		return e.images.serve(ctx, region, caller, request, target.Path)
	}
	host, ok := e.hosts[target.Hostname()]
	if !ok && egressHostname.MatchString(target.Hostname()) && !ownZone(target.Hostname()) {
		host, ok = e.hosts[anyHost]
		host.address = target.Hostname()
	}
	if !ok {
		return functionReply{Refused: "unknown_service"}
	}
	return host.send(ctx, request, target)
}

func (h functionHost) send(ctx context.Context, request functionRequest, target *url.URL) functionReply {
	name := target.Hostname()
	target.Host = h.address
	outbound, err := http.NewRequestWithContext(ctx, request.Method, target.String(), bytes.NewReader(request.Body))
	if err != nil || request.Method == http.MethodConnect || request.Method == http.MethodTrace {
		return refusedReply("failed", "invalid request")
	}
	outbound.Header.Set("User-Agent", "") // Go adds its own name otherwise.
	for _, header := range request.Headers {
		switch field := http.CanonicalHeaderKey(header[0]); {
		case slices.Contains(connectionHeaders, field), field == "Content-Length", field == "Host": // The address and the body decide.
		case field == "User-Agent":
			outbound.Header.Set(field, header[1])
		default:
			outbound.Header.Add(field, header[1])
		}
	}
	// A transport follows no redirect. The function decides about the next host.
	response, err := h.transport.RoundTrip(outbound)
	if err != nil {
		if ctx.Err() != nil {
			return refusedReply("timed_out", "%s did not answer in time", name)
		}
		return refusedReply("failed", "cannot reach %s: %v", name, err)
	}
	return replyWith(name, response)
}

// replyWith reads the response of a host or a service.
func replyWith(name string, response *http.Response) functionReply {
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, egressBodyLimit+1))
	if err != nil {
		return refusedReply("failed", "cannot read the response of %s", name)
	}
	if len(content) > egressBodyLimit {
		return refusedReply("failed", "the response of %s has more than 6 MiB", name)
	}
	reply := functionReply{Status: response.StatusCode, Reason: http.StatusText(response.StatusCode), Headers: [][2]string{}, Body: content}
	for _, field := range slices.Sorted(maps.Keys(response.Header)) {
		if slices.Contains(connectionHeaders, field) {
			continue
		}
		for _, value := range response.Header[field] {
			reply.Headers = append(reply.Headers, [2]string{strings.ToLower(field), value})
		}
	}
	return reply
}

// functionRefusal is an answer of the AWS Emulator that a function got.
type functionRefusal struct {
	Status int    `json:"status"`
	Type   string `json:"type"` // the error code, if a header has it
	Body   []byte `json:"body"`
}

// judge sends a request again that the AWS Emulator refused only because it
// cannot evaluate a condition, as Tenka does for a role that sends its requests
// here. The function tells what the emulator refused. It gains nothing if that is
// wrong, because the conditions of its role decide about just this permission. A
// refusal for every resource counts as one that names none: otherwise a denial of
// the resource that the function really uses would seem to be about another one.
// Without a status in the reply, the function keeps the first answer.
func (e *functionEgress) judge(ctx context.Context, sender string, request functionRequest, target *url.URL) functionReply {
	region, service, _ := strings.Cut(request.Scope, "/")
	now := time.Now().UTC().Format("20060102T150405Z")
	sent := &http.Request{Method: request.Method, URL: target, Header: http.Header{"X-Amz-Date": {now}}, ContentLength: int64(len(request.Body))}
	for _, header := range request.Headers {
		if name := http.CanonicalHeaderKey(header[0]); name == "Content-Type" || name == "Content-Encoding" || strings.HasPrefix(name, "X-Amz-") && !slices.Contains(ownSignature, name) {
			sent.Header.Add(name, header[1])
		}
	}
	date := now[:8]
	sig := sdkSignature{date: date, region: region, service: service, scope: date + "/" + region + "/" + service + "/aws4_request"}
	session := roleGrant{session: sender, told: true}
	if !slices.Contains(Regions, region) || !signedService.MatchString(service) || service == "execute-api" || !e.standIns.repeatable(sent, sig, session) {
		return refusedReply("failed", "nobody evaluates the conditions for this request")
	}
	first := &http.Response{StatusCode: request.Refusal.Status, Header: http.Header{"X-Amzn-Errortype": {request.Refusal.Type}}, Body: io.NopCloser(bytes.NewReader(request.Refusal.Body))}
	response, err := e.standIns.repeat(ctx, sent, sig, session, request.Body, first)
	if err != nil {
		return refusedReply("failed", "cannot reach the AWS Emulator")
	}
	if response == first {
		return refusedReply("failed", "the policies of the role do not allow this request")
	}
	return replyWith(service, response)
}

// call sends a request to a service that Tenka owns.
func (e *functionEgress) call(ctx context.Context, region, service string, caller roleCaller, request functionRequest) functionReply {
	var target string
	for _, header := range request.Headers {
		if strings.EqualFold(header[0], "X-Amz-Target") {
			target = header[1]
		}
	}
	status, headers, content := e.calls.call(ctx, region, service, caller, request.Method, target, request.Body)
	if len(content) > egressBodyLimit {
		return refusedReply("failed", "the response of %s has more than 6 MiB", service)
	}
	reply := functionReply{Status: status, Reason: http.StatusText(status), Headers: [][2]string{}, Body: content}
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		reply.Headers = append(reply.Headers, [2]string{strings.ToLower(name), headers[name]})
	}
	return reply
}
