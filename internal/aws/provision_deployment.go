package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	deploymentDeadline = 5 * time.Minute
	deploymentUploads  = 8
	simulatedResources = 50 // ARNs in one policy simulation
	ownedBucketTag     = "aws-cdk:cr-owned"
)

// deployment performs one bucket deployment with the operator's access to the
// emulator. Every step first asks whether the role of the function that the
// template named may do it.
type deployment struct {
	provision.BucketDeployment
	emulator     *localEmulator
	region, role string
}

func parseDeployment(properties []byte) (provision.BucketDeployment, error) {
	d, err := provision.ParseBucketDeployment(properties)
	for _, bucket := range append([]string{d.DestinationBucketName}, d.SourceBucketNames...) {
		if err == nil && !ValidBucket(bucket) {
			err = fmt.Errorf("invalid bucket name %q", bucket)
		}
	}
	return d, err
}

func (c *provisionChannel) deployBucket(ctx context.Context, region string, request customRequest, status string) (string, map[string]any, error) {
	parsed, err := parseDeployment(request.ResourceProperties)
	if err != nil {
		return "", nil, err
	}
	calls := func(resource stackResource) bool {
		return resource.Type == "AWS::Lambda::Function" && resource.Physical == parsed.TenkaFunction.Name && lambdaName.MatchString(resource.Physical)
	}
	asks := func(resource stackResource) bool {
		return resource.Type == provision.DeploymentType && resource.Status == status
	}
	if !c.confirm(ctx, region, request.StackId, parsed.TenkaFunction.LogicalId, calls) || !c.confirm(ctx, region, request.StackId, request.LogicalResourceId, asks) {
		return "", nil, errors.New("the bucket deployment does not belong to a stack that is changing it")
	}
	var function struct{ Role string }
	data, code, err := c.emulator.rest(ctx, region, "lambda", http.MethodGet, "/2015-03-31/functions/"+parsed.TenkaFunction.Name+"/configuration", nil, nil)
	if err != nil || code != http.StatusOK || json.Unmarshal(data, &function) != nil || function.Role == "" {
		return "", nil, errors.New("cannot read the role of the bucket deployment's function")
	}
	d := deployment{parsed, c.emulator, region, function.Role}
	physical := request.PhysicalResourceId
	if request.RequestType == "Create" {
		physical = "aws.cdk.s3deployment." + request.RequestId
	}
	result, err := d.run(ctx, request)
	return physical, result, err
}

func (d deployment) run(ctx context.Context, request customRequest) (map[string]any, error) {
	if !d.RetainOnDelete {
		var old provision.BucketDeployment
		switch request.RequestType {
		case "Delete":
			owned, err := d.ownedElsewhere(ctx)
			if err != nil {
				return nil, err
			}
			if !owned {
				old = d.BucketDeployment
			}
		case "Update":
			var err error
			if old, err = parseDeployment(request.OldResourceProperties); err != nil {
				return nil, err
			}
		}
		if old.DestinationBucketName != "" && (request.RequestType == "Delete" || old.DestinationBucketName != d.DestinationBucketName || old.Prefix() != d.Prefix()) {
			keys, err := d.list(ctx, old.DestinationBucketName, old.Prefix())
			if err == nil {
				err = d.remove(ctx, old.DestinationBucketName, keys)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	versions := []string{}
	if request.RequestType != "Delete" {
		uploaded, err := d.upload(ctx)
		if err != nil {
			return nil, err
		}
		for _, key := range d.SourceObjectKeys {
			versions = append(versions, uploaded[path.Base(key)])
		}
	}
	if d.DistributionId != "" {
		if err := d.invalidate(ctx, request); err != nil {
			return nil, err
		}
	}
	// A list makes Fn::GetAtt work even when the template asked for no keys.
	result := map[string]any{"SourceObjectKeys": []string{}}
	if d.OutputObjectKeys {
		result["SourceObjectKeys"] = d.SourceObjectKeys
	}
	if d.DestinationBucketArn != nil {
		result["DestinationBucketArn"] = d.DestinationBucketArn
	}
	if d.OutputObjectVersionIds {
		result["SourceObjectVersionIds"] = versions
	}
	return result, nil
}

// upload stores the files and removes what they replace. It returns the
// version of each file.
func (d deployment) upload(ctx context.Context) (map[string]string, error) {
	sources, err := d.sources(ctx, provision.MaxDeployment)
	if err != nil {
		return nil, err
	}
	files, err := d.Files(sources)
	if err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(files))
	targets := make([]string, len(names))
	for i, name := range names {
		targets[i] = objectARN(d.DestinationBucketName, d.Prefix()+name)
	}
	if err := d.allowed(ctx, "s3:PutObject", targets...); err != nil {
		return nil, err
	}
	headers, err := d.Headers("")
	if _, acl := headers["X-Amz-Acl"]; acl {
		err = d.allowed(ctx, "s3:PutObjectAcl", targets...)
	}
	if err != nil {
		return nil, err
	}
	versions := make([]string, len(names))
	err = parallel(ctx, len(names), func(ctx context.Context, i int) error {
		headers, err := d.Headers(names[i])
		if err != nil {
			return err
		}
		response, err := d.s3(ctx, http.MethodPut, d.DestinationBucketName, d.Prefix()+names[i], nil, headers, files[names[i]])
		if err == nil {
			versions[i] = response.Header.Get("X-Amz-Version-Id")
		}
		if _, status, err := readEmulator(response, err); err != nil || status != http.StatusOK {
			return fmt.Errorf("cannot write s3://%s/%s%s (HTTP %d)", d.DestinationBucketName, d.Prefix(), names[i], status)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if d.Prune {
		keys, err := d.list(ctx, d.DestinationBucketName, d.Prefix())
		if err != nil {
			return nil, err
		}
		stale, err := d.Stale(keys, files)
		if err == nil {
			err = d.remove(ctx, d.DestinationBucketName, stale)
		}
		if err != nil {
			return nil, err
		}
	}
	result := make(map[string]string, len(names))
	for i, name := range names {
		result[name] = versions[i]
	}
	return result, nil
}

// sources reads the archives, which together hold at most budget bytes.
func (d deployment) sources(ctx context.Context, budget int64) ([][]byte, error) {
	sources := make([][]byte, len(d.SourceObjectKeys))
	for i, key := range d.SourceObjectKeys {
		bucket := d.SourceBucketNames[i]
		if err := d.allowed(ctx, "s3:GetObject", objectARN(bucket, key)); err != nil {
			return nil, err
		}
		response, err := d.s3(ctx, http.MethodGet, bucket, key, nil, http.Header{}, nil)
		data, status, err := readEmulatorObject(response, err, budget)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("cannot read s3://%s/%s (HTTP %d)", bucket, key, status)
		}
		sources[i], budget = data, budget-int64(len(data))
	}
	return sources, nil
}

func (d deployment) list(ctx context.Context, bucket, prefix string) ([]string, error) {
	if err := d.allowed(ctx, "s3:ListBucket", "arn:aws:s3:::"+bucket); err != nil {
		return nil, err
	}
	var keys []string
	for query := (url.Values{"list-type": {"2"}, "prefix": {prefix}}); ; {
		response, err := d.s3(ctx, http.MethodGet, bucket, "", query, http.Header{}, nil)
		data, status, err := readEmulator(response, err)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents              []struct{ Key string }
			NextContinuationToken string
		}
		if status != http.StatusOK || xml.Unmarshal(data, &page) != nil {
			return nil, fmt.Errorf("cannot list s3://%s/%s (HTTP %d)", bucket, prefix, status)
		}
		for _, object := range page.Contents {
			keys = append(keys, object.Key)
		}
		if page.NextContinuationToken == "" {
			return keys, nil
		}
		query.Set("continuation-token", page.NextContinuationToken)
	}
}

func (d deployment) remove(ctx context.Context, bucket string, keys []string) error {
	targets := make([]string, len(keys))
	for i, key := range keys {
		targets[i] = objectARN(bucket, key)
	}
	if err := d.allowed(ctx, "s3:DeleteObject", targets...); err != nil {
		return err
	}
	return parallel(ctx, len(keys), func(ctx context.Context, i int) error {
		response, err := d.s3(ctx, http.MethodDelete, bucket, keys[i], nil, http.Header{}, nil)
		if _, status, err := readEmulator(response, err); err != nil || status != http.StatusNoContent {
			return fmt.Errorf("cannot delete s3://%s/%s (HTTP %d)", bucket, keys[i], status)
		}
		return nil
	})
}

// ownedElsewhere reports a tag of CDK that says another deployment still uses
// the destination.
func (d deployment) ownedElsewhere(ctx context.Context) (bool, error) {
	if err := d.allowed(ctx, "s3:GetBucketTagging", "arn:aws:s3:::"+d.DestinationBucketName); err != nil {
		return false, err
	}
	response, err := d.s3(ctx, http.MethodGet, d.DestinationBucketName, "", url.Values{"tagging": {""}}, http.Header{}, nil)
	data, status, err := readEmulator(response, err)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil // The bucket has no tags.
	}
	var tags struct {
		Keys []string `xml:"TagSet>Tag>Key"`
	}
	if status != http.StatusOK || xml.Unmarshal(data, &tags) != nil {
		return false, fmt.Errorf("cannot read the tags of s3://%s (HTTP %d)", d.DestinationBucketName, status)
	}
	owner := ownedBucketTag
	if d.DestinationBucketKeyPrefix != "" {
		owner += ":" + d.DestinationBucketKeyPrefix
	}
	return slices.ContainsFunc(tags.Keys, func(key string) bool { return strings.HasPrefix(key, owner) }), nil
}

func (d deployment) invalidate(ctx context.Context, request customRequest) error {
	stack := strings.Split(request.StackId, ":")
	distribution := "arn:aws:cloudfront::" + stack[4] + ":distribution/" + d.DistributionId
	if err := d.allowed(ctx, "cloudfront:CreateInvalidation", distribution); err != nil {
		return err
	}
	type paths struct {
		Quantity int
		Items    []string `xml:"Items>Path"`
	}
	body, err := xml.Marshal(struct {
		XMLName         xml.Name `xml:"http://cloudfront.amazonaws.com/doc/2020-05-31/ InvalidationBatch"`
		Paths           paths
		CallerReference string
	}{Paths: paths{len(d.DistributionPaths), d.DistributionPaths}, CallerReference: request.RequestId + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)})
	if err != nil {
		return err
	}
	location := "/2020-05-31/distribution/" + url.PathEscape(d.DistributionId) + "/invalidation"
	operator := signer{d.emulator.key, d.emulator.secret, ""}
	for method, want := http.MethodPost, http.StatusCreated; ; method, want, body = http.MethodGet, http.StatusOK, nil {
		headers := http.Header{}
		if body != nil {
			headers.Set("Content-Type", "application/xml")
		}
		data, status, err := readEmulator(d.emulator.signedWith(ctx, operator, "us-east-1", "cloudfront", method, location, nil, headers, body))
		if err != nil {
			return err
		}
		var invalidation struct{ Id, Status string }
		if status != want || xml.Unmarshal(data, &invalidation) != nil || invalidation.Id == "" {
			return fmt.Errorf("cannot invalidate the distribution %s (HTTP %d)", d.DistributionId, status)
		}
		if invalidation.Status == "Completed" || !bool(d.WaitForDistributionInvalidation) {
			return nil
		}
		if method == http.MethodPost {
			location += "/" + url.PathEscape(invalidation.Id)
		}
		select {
		case <-ctx.Done():
			return errors.New("the invalidation did not finish in time")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// allowed asks the emulator's IAM whether the function's role may perform
// action on every resource. A resource without an answer is refused.
func (d deployment) allowed(ctx context.Context, action string, resources ...string) error {
	for _, resource := range resources {
		// A server that resolves dot segments could reach another bucket.
		if slices.ContainsFunc(strings.Split(resource, "/"), func(part string) bool { return part == "." || part == ".." }) {
			return fmt.Errorf("unsupported object key in %s", resource)
		}
	}
	for batch := range slices.Chunk(resources, simulatedResources) {
		form := iamForm("SimulatePrincipalPolicy", "PolicySourceArn", d.role, "ActionNames.member.1", action)
		for i, resource := range batch {
			form.Set("ResourceArns.member."+strconv.Itoa(i+1), resource)
		}
		data, status, err := d.emulator.query(ctx, d.region, "iam", form)
		if err != nil {
			return err
		}
		var answer struct {
			Results []struct {
				Name     string `xml:"EvalResourceName"`
				Decision string `xml:"EvalResourceDecision"`
			} `xml:"SimulatePrincipalPolicyResult>EvaluationResults>member>ResourceSpecificResults>member"`
		}
		if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil {
			return fmt.Errorf("cannot check the permissions of %s (HTTP %d)", d.role, status)
		}
		granted := map[string]bool{}
		for _, result := range answer.Results {
			granted[result.Name] = result.Decision == "allowed"
		}
		for _, resource := range batch {
			if !granted[resource] {
				return fmt.Errorf("%s is not allowed to perform %s on %s", d.role, action, resource)
			}
		}
	}
	return nil
}

func objectARN(bucket, key string) string { return "arn:aws:s3:::" + bucket + "/" + key }

func (d deployment) s3(ctx context.Context, method, bucket, key string, query url.Values, headers http.Header, body []byte) (*http.Response, error) {
	return d.emulator.signedWith(ctx, signer{d.emulator.key, d.emulator.secret, ""}, d.region, "s3", method, "/"+bucket+"/"+key, query, headers, body)
}

// parallel runs work for each index and returns the first error.
func parallel(ctx context.Context, count int, work func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var workers sync.WaitGroup
	for range min(count, deploymentUploads) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range next {
				if err := work(ctx, i); err != nil {
					cancel(err)
				}
			}
		}()
	}
	for i := 0; i < count && ctx.Err() == nil; i++ {
		select {
		case next <- i:
		case <-ctx.Done():
		}
	}
	close(next)
	workers.Wait()
	return context.Cause(ctx)
}

// tagTarget gives a scalable target the tags of its template.
func (c *provisionChannel) tagTarget(ctx context.Context, region string, request customRequest, status string) (string, error) {
	type tag struct{ Key, Value string }
	var wanted, old struct {
		Target string
		Tags   []tag
	}
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil || len(request.OldResourceProperties) != 0 && json.Unmarshal(request.OldResourceProperties, &old) != nil {
		return "", errors.New("invalid tags")
	}
	// The physical ID of a scalable target holds its three names.
	names := strings.Split(wanted.Target, "|")
	owns := func(resource stackResource) bool {
		return resource.Type == "AWS::ApplicationAutoScaling::ScalableTarget" && resource.Physical == wanted.Target
	}
	asks := func(resource stackResource) bool {
		return resource.Type == provision.TagsType && resource.Status == status
	}
	if len(names) != 3 || !c.confirm(ctx, region, request.StackId, strings.TrimSuffix(request.LogicalResourceId, provision.TagsSuffix), owns) || !c.confirm(ctx, region, request.StackId, request.LogicalResourceId, asks) {
		return "", errors.New("the scalable target does not belong to a stack that is changing it")
	}
	call := func(operation string, input, output any) error {
		return c.emulator.jsonCall(ctx, region, "application-autoscaling", cognitoMedia, operation, input, output)
	}
	var found struct {
		ScalableTargets []struct{ ScalableTargetARN string }
	}
	physical := wanted.Target + "|tags"
	if err := call("DescribeScalableTargets", map[string]any{"ServiceNamespace": names[2], "ResourceIds": names[:1], "ScalableDimension": names[1]}, &found); err != nil {
		return physical, err
	}
	if len(found.ScalableTargets) != 1 {
		return physical, errors.New("the scalable target is missing")
	}
	arn := found.ScalableTargets[0].ScalableTargetARN
	tags := map[string]string{}
	for _, tag := range wanted.Tags {
		tags[tag.Key] = tag.Value
	}
	var removed []string
	for _, tag := range old.Tags {
		if _, kept := tags[tag.Key]; !kept && old.Target == wanted.Target {
			removed = append(removed, tag.Key)
		}
	}
	if len(removed) != 0 {
		if err := call("UntagResource", map[string]any{"ResourceARN": arn, "TagKeys": removed}, nil); err != nil {
			return physical, err
		}
	}
	if len(tags) == 0 {
		return physical, nil
	}
	return physical, call("TagResource", map[string]any{"ResourceARN": arn, "Tags": tags}, nil)
}
