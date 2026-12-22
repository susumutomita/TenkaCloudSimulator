package aws

import (
	"bytes"
	"cmp"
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
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	egressName         = "tenka-egress"
	egressHosts        = "hosts.json" // the hosts that the layer hands to Tenka
	egressBodyLimit    = 6 << 20      // The layer has the same limit for requests.
	egressMessageLimit = 1_000_000    // SQS accepts 1 MiB. Larger bodies go through S3.
	egressPatience     = time.Minute  // The layer stops waiting after this time.
	egressDeadline     = 45 * time.Second
	egressIdle         = time.Hour // how long a queue of replies stays without a request
	egressParallel     = 16
	egressMaxHosts     = 32
)

var (
	egressHostname = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])$`)
	egressLoopback = regexp.MustCompile(`^https://(127\.0\.0\.1:[1-9][0-9]{0,4})$`)
	// A Lambda function's session is the ID of its role and its own name.
	egressSender = regexp.MustCompile(`^(AROA[A-Z0-9]{8,64}):([A-Za-z0-9_-]{1,64})$`)
	egressID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	egressBucket = regexp.MustCompile(`^` + egressName + `-[0-9]{12}-([a-z0-9-]{1,32})$`)
	// A stored body belongs to one request of one session.
	egressObject = regexp.MustCompile(`^AROA[A-Z0-9]{8,64}:[A-Za-z0-9_-]{1,64}/[0-9a-f]{32}/(?:request|response)$`)
)

// functionServer answers requests of Lambda functions for an AWS service that
// Tenka owns. Its caller has checked that the role allows the operation in
// target, which is the X-Amz-Target header.
type functionServer interface {
	serve(ctx context.Context, region, role, service, target string, body []byte) (status int, headers map[string]string, response []byte)
}

// functionEgress carries selected HTTPS requests of Lambda functions out of
// the AWS Emulator. All functions send to one queue, and SQS names the sender.
// Each execution environment has its own queue of replies. Bodies that do not
// fit in a message are in the function's own folder of a bucket. The policies
// name the function's session, so no function reads or impersonates another
// one, whatever its role allows.
type functionEgress struct {
	emulator *localEmulator
	hosts    map[string]functionHost
	owners   map[string]functionServer // service to its owner
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	patience time.Duration

	mu       sync.Mutex
	account  string
	operator string
	regions  map[string]bool   // regions with a worker
	roles    map[string]string // role ID to ARN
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
	transport *http.Transport
}

// ConfigureFunctionEgress lets Lambda functions send HTTPS requests to hosts,
// which are name=direct or name=https://127.0.0.1:port assignments, and to the
// services in owners. ca is a PEM file that certifies the loopback addresses.
func (r *ServiceRoutes) ConfigureFunctionEgress(hosts []string, ca string, owners map[string]functionServer) error {
	if len(hosts) == 0 && ca != "" {
		return errors.New("--aws-lambda-host-ca requires --aws-lambda-host")
	}
	if len(hosts) == 0 && len(owners) == 0 {
		return nil
	}
	if r == nil || r.provisioner == nil || !slices.Contains(r.provisioner.types, "AWS::Lambda::Function") {
		return errors.New("--aws-lambda-host requires a policy that lets tenka provision AWS::Lambda::Function")
	}
	selected, err := functionHosts(hosts, ca)
	if err != nil {
		return err
	}
	for service := range owners {
		if functionResources[service] == nil {
			return fmt.Errorf("functions cannot use %s of tenka", service)
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	egress := &functionEgress{emulator: r.emulator, hosts: selected, owners: owners, ctx: ctx, stop: stop, patience: egressPatience, regions: map[string]bool{}, roles: map[string]string{}, replies: map[string]replyQueue{}}
	r.provisioner.egress = egress
	egress.workers.Go(egress.resume)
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
	for _, assignment := range assignments {
		name, target, _ := strings.Cut(assignment, "=")
		if len(name) > 253 || !egressHostname.MatchString(name) || hosts[name].transport != nil {
			return nil, errors.New("expected distinct --aws-lambda-host <host name>=direct or <host name>=https://127.0.0.1:<port> assignments")
		}
		if strings.HasSuffix(name, ".amazonaws.com") || strings.HasSuffix(name, ".amazonaws.com.cn") || strings.HasSuffix(name, ".api.aws") {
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
	for service := range e.owners {
		for _, region := range Regions {
			names = append(names, service+"."+region+".amazonaws.com")
		}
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

type policyStatement map[string]any

func policyDocument(statements ...policyStatement) string {
	data, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	return string(data)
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
		var batch struct {
			Messages []struct {
				Body, ReceiptHandle string
				Attributes          struct{ SenderId string }
			}
		}
		call, cancel := context.WithTimeout(e.ctx, 20*time.Second)
		err := e.sqs(call, region, "ReceiveMessage", map[string]any{"QueueUrl": queue, "MaxNumberOfMessages": 10, "WaitTimeSeconds": 5, "MessageSystemAttributeNames": []string{"SenderId"}}, &batch)
		cancel()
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
			select {
			case <-e.ctx.Done():
				return
			case slots <- struct{}{}:
			}
			e.workers.Go(func() {
				stored := e.answer(region, message.Attributes.SenderId, []byte(message.Body))
				<-slots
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
func (e *functionEgress) answer(region, sender string, message []byte) (stored string) {
	var request functionRequest
	session := egressSender.FindStringSubmatch(sender)
	if session == nil || json.Unmarshal(message, &request) != nil || !egressID.MatchString(request.ID) || !egressID.MatchString(request.Environment) {
		return ""
	}
	ctx, cancel := context.WithTimeout(e.ctx, egressDeadline)
	defer cancel()
	// Without a way to answer, the request must have no effect.
	caller, err := e.caller(ctx, region, session[1], session[2])
	if err != nil {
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
	if err == nil {
		reply = e.send(ctx, caller, request)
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

// forget deletes a response body that the function had time to read.
func (e *functionEgress) forget(region, key string) {
	select {
	case <-e.ctx.Done(): // The next process sweeps the bucket.
	case <-time.After(e.patience):
		_, _ = e.object(e.ctx, region, http.MethodDelete, key, nil)
	}
}

// functionCaller is the session of a function, as SQS and IAM report it.
type functionCaller struct{ account, role, session string }

func (c functionCaller) arn() string {
	return "arn:aws:sts::" + c.account + ":assumed-role/" + c.role[strings.LastIndexByte(c.role, '/')+1:] + "/" + c.session
}

// replyQueue returns the queue of an environment. Its name follows from the
// session, so that no function can name the queue of another one.
func (e *functionEgress) replyQueue(ctx context.Context, region, sender string, caller functionCaller, environment string) (string, error) {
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

func (e *functionEgress) send(ctx context.Context, caller functionCaller, request functionRequest) functionReply {
	target, err := url.Parse(request.URL)
	if err != nil || target.Scheme != "https" || target.User != nil || target.Port() != "" && target.Port() != "443" {
		return functionReply{Refused: "unknown_service"}
	}
	service, rest, _ := strings.Cut(target.Hostname(), ".")
	if owner := e.owners[service]; owner != nil {
		if region, ok := strings.CutSuffix(rest, ".amazonaws.com"); ok && slices.Contains(Regions, region) {
			return e.call(ctx, owner, region, service, caller, request)
		}
	}
	host, ok := e.hosts[target.Hostname()]
	if !ok {
		return functionReply{Refused: "unknown_service"}
	}
	return host.send(ctx, request, target)
}

// connectionHeaders describe one connection. Host follows from the address.
var connectionHeaders = map[string]bool{"Connection": true, "Content-Length": true, "Expect": true, "Host": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true}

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
		case connectionHeaders[field]:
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
		if connectionHeaders[field] && field != "Content-Length" {
			continue
		}
		for _, value := range response.Header[field] {
			reply.Headers = append(reply.Headers, [2]string{strings.ToLower(field), value})
		}
	}
	return reply
}

// functionResources returns the resources that IAM checks for an operation, or
// nothing for an operation that functions cannot use.
var functionResources = map[string]func(region, account, operation string, body []byte) []string{"codebuild": codeBuildResources}

// codeBuildResources follows the Service Authorization Reference: builds
// belong to the resource of their project.
func codeBuildResources(region, account, operation string, body []byte) []string {
	var input struct {
		ProjectName, ID string
		Names, IDs      []string
	}
	if json.Unmarshal(body, &input) != nil {
		return nil
	}
	var projects []string
	switch operation {
	case "ListProjects", "ListBuilds":
		return []string{"*"}
	case "StartBuild", "ListBuildsForProject":
		projects = []string{input.ProjectName}
	case "BatchGetProjects":
		projects = input.Names
	case "StopBuild", "RetryBuild":
		input.IDs = []string{input.ID}
		fallthrough
	case "BatchGetBuilds":
		for _, id := range input.IDs {
			project, _, _ := strings.Cut(strings.TrimPrefix(id, "arn:aws:codebuild:"+region+":"+account+":build/"), ":")
			projects = append(projects, project)
		}
	}
	prefix := "arn:aws:codebuild:" + region + ":" + account + ":project/"
	var resources []string
	for _, project := range projects {
		project = strings.TrimPrefix(project, prefix)
		if !codeBuildProjectName.MatchString(project) {
			return nil
		}
		resources = append(resources, prefix+project)
	}
	return resources
}

var codeBuildProjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{1,149}$`)

// call serves one request for a service that Tenka owns.
func (e *functionEgress) call(ctx context.Context, owner functionServer, region, service string, caller functionCaller, request functionRequest) functionReply {
	answer := func(status int, headers map[string]string, content []byte) functionReply {
		reply := functionReply{Status: status, Reason: http.StatusText(status), Headers: [][2]string{}, Body: content}
		for _, name := range slices.Sorted(maps.Keys(headers)) {
			reply.Headers = append(reply.Headers, [2]string{strings.ToLower(name), headers[name]})
		}
		return reply
	}
	failure := func(status int, code, message string) functionReply {
		content, _ := json.Marshal(map[string]string{"__type": code, "message": message})
		return answer(status, map[string]string{"content-type": cognitoMedia}, content)
	}
	var target string
	for _, header := range request.Headers {
		if strings.EqualFold(header[0], "X-Amz-Target") {
			target = header[1]
		}
	}
	operation, ok := strings.CutPrefix(target, routeTargets[service])
	resources := functionResources[service](region, caller.account, operation, request.Body)
	if !ok || request.Method != http.MethodPost || len(resources) == 0 {
		return failure(http.StatusBadRequest, "UnknownOperationException", "TenkaCloud Simulator does not offer "+cmp.Or(operation, "this operation")+" with this input to Lambda functions.")
	}
	for _, resource := range resources {
		allowed, err := e.emulator.allowed(ctx, caller.role, service+":"+operation, resource)
		if err != nil {
			return failure(http.StatusInternalServerError, "InternalFailure", "TenkaCloud Simulator cannot check the role of the function.")
		}
		if !allowed {
			return failure(http.StatusBadRequest, "AccessDeniedException", "User: "+caller.arn()+" is not authorized to perform: "+service+":"+operation+" on resource: "+resource)
		}
	}
	status, headers, content := owner.serve(ctx, region, caller.role, service, target, request.Body)
	if len(content) > egressBodyLimit {
		return failure(http.StatusInternalServerError, "InternalFailure", "The response has more than 6 MiB.")
	}
	return answer(status, headers, content)
}

// caller finds the role with an ID. IAM never uses an ID again.
func (e *functionEgress) caller(ctx context.Context, region, id, session string) (functionCaller, error) {
	e.mu.Lock()
	account, known := e.account, e.roles[id]
	e.mu.Unlock()
	if known != "" {
		return functionCaller{account, known, session}, nil
	}
	for marker := ""; ; {
		form := iamForm("ListRoles")
		if marker != "" {
			form.Set("Marker", marker)
		}
		data, status, err := e.emulator.query(ctx, region, "iam", form)
		var page struct {
			XMLName xml.Name `xml:"ListRolesResponse"`
			Roles   []struct {
				ID  string `xml:"RoleId"`
				ARN string `xml:"Arn"`
			} `xml:"ListRolesResult>Roles>member"`
			Marker string `xml:"ListRolesResult>Marker"`
		}
		if err != nil || status != http.StatusOK || xml.Unmarshal(data, &page) != nil {
			return functionCaller{}, errors.New("cannot list the roles of the AWS Emulator")
		}
		for _, role := range page.Roles {
			if role.ID == id && emulatorRoleARN.MatchString(role.ARN) {
				e.mu.Lock()
				e.roles[id] = role.ARN
				e.mu.Unlock()
				return functionCaller{account, role.ARN, session}, nil
			}
		}
		if page.Marker == "" || page.Marker == marker {
			return functionCaller{}, errors.New("unknown role")
		}
		marker = page.Marker
	}
}
