package aws

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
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
	ownedBucketTag     = "aws-cdk:cr-owned"
	cloudFrontRegion   = "us-east-1" // of every request to CloudFront
	maxListing         = 64 << 20    // bytes of object names kept in memory
	listedTime         = time.Second // the unit of the times in a list of Amazon S3
)

// deployment performs one bucket deployment with the operator's access to the
// emulator. Every step first asks whether the role of the function that the
// template named may do it.
type deployment struct {
	provision.BucketDeployment
	emulator *localEmulator
	region   string
	role     rolePrincipal // the one that the function had when the work began
	copying  *gate         // of everybody who stores or removes files
	forward  bool          // The stack is in an update, not in the rollback of one.
	since    time.Time     // A file from this time on, at a place that the deployment leaves, is not its own.
}

var distributionID = regexp.MustCompile(`^[0-9A-Za-z_-]*$`)

// Parts of the public text of a failure. See provision.Fault.
const (
	deploys    = "BucketDeployment"
	incomplete = "the answer of the AWS Emulator is incomplete"
)

// unanswered describes a call without the wanted answer. The status is zero if
// there was no answer.
func unanswered(operation, field provision.Word, status int) error {
	switch status {
	case 0:
		return provision.NewFault(operation, field, "the AWS Emulator gave no usable answer")
	case http.StatusOK:
		return provision.NewFault(operation, field, incomplete)
	}
	return provision.StatusFault(operation, field, status)
}

// publicly gives err, if there is one, the public text of fault.
func publicly(fault, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", fault, err)
}

func parseDeployment(properties []byte) (provision.BucketDeployment, error) {
	d, err := provision.ParseBucketDeployment(properties)
	switch {
	case err != nil:
		return d, err
	case !ValidBucket(d.DestinationBucketName):
		return d, provision.NewFault(deploys, "DestinationBucketName", "invalid bucket name")
	case slices.ContainsFunc(d.SourceBucketNames, func(bucket string) bool { return !ValidBucket(bucket) }):
		return d, provision.NewFault(deploys, "SourceBucketNames", "invalid bucket name")
	case !distributionID.MatchString(d.DistributionId):
		return d, provision.NewFault(deploys, "DistributionId", "invalid distribution ID")
	}
	return d, nil
}

func (c *provisionChannel) deployBucket(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	parsed, err := parseDeployment(request.ResourceProperties)
	if err != nil {
		return "", nil, err
	}
	if !lambdaName.MatchString(parsed.TenkaFunction.Name) {
		return "", nil, about(deploys, "TenkaFunction", errForeign)
	}
	status, since, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about(deploys, "StackId", err)
	}
	function, err := c.stackFunction(ctx, region, request.StackId, parsed.TenkaFunction.Name)
	if err != nil {
		return "", nil, publicly(provision.NewFault("GetFunction", "TenkaFunction", "the function cannot be read or does not belong to the stack"), err)
	}
	if function.Role == "" {
		return "", nil, provision.NewFault("GetFunction", "TenkaFunction", "the function has no role or does not exist")
	}
	// The AWS Emulator shows the second status to the rest of an update in which
	// another custom resource got a new physical ID.
	forward := status == "UPDATE_IN_PROGRESS" || status == "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS"
	// A creation can still store files after another resource made the stack roll
	// back.
	if strings.Contains(status, "ROLLBACK") {
		since = request.sent
	}
	role, err := c.emulator.assume(ctx, region, function.Role, parsed.TenkaFunction.Name)
	if err != nil {
		return "", nil, publicly(provision.NewFault("GetRole", "TenkaFunction", "the permissions of the role of the function cannot be read"), err)
	}
	d := deployment{parsed, c.emulator, region, role, &c.copying, forward, since.Truncate(listedTime)}
	if request.RequestType != "Delete" {
		// Only the text of the versions is still unknown.
		answer := request.success(cmp.Or(request.PhysicalResourceId, writtenID(request.RequestId, parsed)), d.data(make([]string, len(parsed.SourceObjectKeys))))
		if _, err := answer.fit(); err != nil {
			return "", nil, err
		}
	}
	physical, result, err := d.run(ctx, request)
	if err != nil && ctx.Err() != nil {
		err = provision.NewFault(deploys, "", "the work did not finish in time")
	}
	return physical, result, err
}

// run returns the physical ID, which stays empty if a creation wrote nothing.
func (d deployment) run(ctx context.Context, request customRequest) (physical string, result map[string]any, err error) {
	physical = request.PhysicalResourceId
	old, err := d.leaves(request)
	if err != nil {
		return physical, nil, err
	}
	if request.RequestType == "Delete" {
		if err = d.vacate(ctx, request, old, nil); err == nil {
			err = d.invalidate(ctx, request)
		}
		return physical, nil, err
	}
	if d.returns(request) {
		d.Prune = false
	}
	uploaded, err := d.replace(ctx, old)
	if len(uploaded) != 0 && request.RequestType == "Create" {
		physical = writtenID(request.RequestId, d.BucketDeployment)
		if !d.RetainOnDelete {
			// If the stack rolls back at once, its request must come later than the
			// files by a time that a list shows. See vacate.
			later := time.After(listedTime)
			defer func() {
				select {
				case <-later:
				case <-ctx.Done():
				}
			}()
		}
	}
	complete := cmp.Or(physical, writtenPrefix+request.RequestId)
	var versions []string
	if err == nil && bool(d.OutputObjectVersionIds) {
		versions, err = d.versions(ctx, old, uploaded)
	}
	if err != nil {
		return physical, nil, err
	}
	// The files at the old place go last. If anything fails before, the stack
	// goes back to them.
	result = d.data(versions)
	if _, err = request.success(complete, result).fit(); err == nil {
		err = d.invalidate(ctx, request)
	}
	if err == nil {
		err = d.vacate(ctx, request, old, uploaded)
	}
	if err != nil {
		return physical, nil, err
	}
	return complete, result, nil
}

// data returns what Fn::GetAtt can read.
func (d deployment) data(versions []string) map[string]any {
	// A list makes Fn::GetAtt work even when the template asked for no keys.
	result := map[string]any{"SourceObjectKeys": []string{}}
	if d.OutputObjectKeys {
		result["SourceObjectKeys"] = d.SourceObjectKeys
	}
	if d.DestinationBucketArn != nil {
		result["DestinationBucketArn"] = d.DestinationBucketArn
	}
	if d.OutputObjectVersionIds {
		result["SourceObjectVersionIds"] = append([]string{}, versions...)
	}
	return result
}

// writtenPrefix begins the physical ID of a deployment whose creation succeeded
// or stored a file. Any other deployment has its logical ID, and nothing to do
// when it ends. CloudFormation keeps the ID when this process ends, and the
// properties of a request can name a place that a failed change never reached,
// so only the ID says which files a deployment may remove:
//   - A creation that stored a file gets an ID that names their place, even if it
//     failed later. A successful one without a file gets an ID without a place.
//   - An update and its rollback return the ID that they got. With another ID, the
//     AWS Emulator could not roll the stack back when a later resource fails. So
//     a file that only an update stored stays when the deployment ends.
//   - An update that goes forward empties the place that it leaves, and a deletion
//     the place of its properties, if the ID names that place. See vacate for a
//     place that another deployment uses now.
const writtenPrefix = "aws.cdk.s3deployment."

func writtenID(request string, place provision.BucketDeployment) string {
	return writtenPrefix + request + placeSuffix(place)
}

func placeSuffix(place provision.BucketDeployment) string {
	digest := sha256.Sum256([]byte(place.DestinationBucketName + "/" + place.Prefix()))
	return "." + hex.EncodeToString(digest[:16])
}

// leaves returns the place whose files this request removes, or none. It needs a
// physical ID that names the place. An update also needs a stack that goes
// forward: in a rollback, the old properties are the ones that failed.
func (d deployment) leaves(request customRequest) (none provision.BucketDeployment, err error) {
	place := d.BucketDeployment
	switch {
	case bool(d.RetainOnDelete), request.RequestType == "Create", request.RequestType == "Update" && !d.forward:
		return none, nil
	case request.RequestType == "Update":
		if place, err = provision.ParseOldDestination(request.OldResourceProperties); err != nil {
			return none, err
		}
		if !ValidBucket(place.DestinationBucketName) {
			return none, provision.NewFault(deploys, "OldResourceProperties", "invalid bucket name")
		}
		// The function compares the text: a slash at the end is a change.
		if place.DestinationBucketName == d.DestinationBucketName && place.DestinationBucketKeyPrefix == d.DestinationBucketKeyPrefix {
			return none, nil
		}
	}
	if id := request.PhysicalResourceId; !strings.HasPrefix(id, writtenPrefix) || !strings.HasSuffix(id, placeSuffix(place)) {
		return none, nil
	}
	return place, nil
}

// returns reports a rollback to a place that the failed update left. The
// deployment stores all of its files there again. Any other file can come from a
// deployment that used the place since.
func (d deployment) returns(request customRequest) bool {
	if request.RequestType != "Update" || d.forward {
		return false
	}
	failed, err := provision.ParseOldDestination(request.OldResourceProperties)
	return err != nil || failed.DestinationBucketName != d.DestinationBucketName || failed.Prefix() != d.Prefix()
}

// replace stores the new files and removes the others at the destination. A
// place belongs to the deployment that stored files there last, so both happen
// before anybody else stores a file. It returns the version of each file that it
// stored, even if it fails later. The sources and their files can each fill 512
// MiB, which is another reason why one deployment at a time does this.
func (d deployment) replace(ctx context.Context, old provision.BucketDeployment) (uploaded map[string]string, err error) {
	release, err := d.copying.write(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	files, err := d.files(ctx)
	if err != nil {
		return nil, err
	}
	uploaded, err = d.upload(ctx, files)
	if err == nil && bool(d.Prune) {
		err = d.prune(ctx, old, files)
	}
	return uploaded, err
}

// vacate removes the objects at old, if it is a place. The deployment stores
// nothing there now, so another one can have taken the place over since. If a tag
// or a newer file shows that, everything stays. Nobody else stores or removes
// files between that decision and the last request. The two places of an update
// can overlap, so the files that it just uploaded stay and show nothing.
func (d deployment) vacate(ctx context.Context, request customRequest, old provision.BucketDeployment, uploaded map[string]string) error {
	if old.DestinationBucketName == "" {
		return nil
	}
	release, err := d.copying.write(ctx)
	if err != nil {
		return err
	}
	defer release()
	var objects []provision.Object
	taken, err := d.tagged(ctx, old, request.RequestType == "Update")
	if err == nil && !taken {
		objects, err = d.list(ctx, old.DestinationBucketName, old.Prefix())
	}
	if err != nil {
		return err
	}
	var keys []string
	if err := provision.Each(ctx, slices.Values(objects), func(object provision.Object) error {
		if name, below := strings.CutPrefix(object.Key, d.Prefix()); below && old.DestinationBucketName == d.DestinationBucketName {
			if _, fresh := uploaded[name]; fresh {
				return nil
			}
		}
		stored, err := time.Parse(time.RFC3339, object.LastModified)
		if err != nil {
			return provision.NewFault("s3:ListBucket", "DestinationBucketName", "the list has an object without a valid time")
		}
		taken = taken || !stored.Before(d.since)
		keys = append(keys, object.Key)
		return nil
	}); err != nil {
		return err
	}
	if taken {
		log.Printf("The bucket deployment %q of the stack %q removes no file from the prefix %q of the bucket %q, because its tags or a newer file show that a deployment uses it.", request.LogicalResourceId, request.StackId, old.Prefix(), old.DestinationBucketName)
		return nil
	}
	return d.remove(ctx, old.DestinationBucketName, keys)
}

// files reads the sources and returns the files to upload. Before the first
// change of a bucket, it refuses a key and metadata that no upload can have.
func (d deployment) files(ctx context.Context) (map[string][]byte, error) {
	if _, err := d.Headers(""); err != nil {
		return nil, err
	}
	if dotSegment(d.Prefix()) {
		return nil, provision.NewFault(deploys, "DestinationBucketKeyPrefix", unsupportedKey)
	}
	sources, err := d.sources(ctx, provision.MaxDeployment)
	if err != nil {
		return nil, err
	}
	files, err := d.Files(ctx, sources)
	if err != nil {
		return nil, err
	}
	return files, provision.Each(ctx, maps.Keys(files), func(name string) error {
		if dotSegment(name) {
			return provision.NewFault(deploys, "SourceObjectKeys", unsupportedKey)
		}
		if len(d.Prefix()+name) > provision.MaxKey {
			return provision.NewFault(deploys, "DestinationBucketKeyPrefix", "the key of a file is longer than 1024 bytes")
		}
		return nil
	})
}

// upload stores the files. It returns the version of each file that the emulator
// stored, even if another one failed.
func (d deployment) upload(ctx context.Context, files map[string][]byte) (map[string]string, error) {
	var names, keys []string
	if err := provision.Each(ctx, maps.Keys(files), func(name string) error {
		names, keys = append(names, name), append(keys, d.Prefix()+name)
		return nil
	}); err != nil {
		return nil, err
	}
	headers, err := d.Headers("")
	if err != nil {
		return nil, err
	}
	actions := []provision.Word{"s3:PutObject"}
	if _, acl := headers["X-Amz-Acl"]; acl {
		actions = append(actions, "s3:PutObjectAcl")
	}
	uploaded := map[string]string{}
	var mutex sync.Mutex
	err = d.batches(ctx, d.DestinationBucketName, keys, actions, func(ctx context.Context, i int) error {
		headers, err := d.Headers(names[i])
		if err != nil {
			return err
		}
		response, err := d.s3(ctx, http.MethodPut, d.DestinationBucketName, keys[i], nil, headers, files[names[i]])
		version := ""
		if err == nil {
			version = response.Header.Get("X-Amz-Version-Id")
		}
		if _, status, err := readEmulator(response, err); err != nil || status != http.StatusOK {
			return unanswered("s3:PutObject", "DestinationBucketName", status)
		}
		mutex.Lock()
		defer mutex.Unlock()
		uploaded[names[i]] = version
		return nil
	})
	return uploaded, err
}

// prune removes the objects at the destination that are not among the files. The
// ones that are also at the old place go later.
func (d deployment) prune(ctx context.Context, old provision.BucketDeployment, files map[string][]byte) error {
	objects, err := d.list(ctx, d.DestinationBucketName, d.Prefix())
	if err != nil {
		return err
	}
	stale, err := d.Stale(ctx, objects, files, old)
	if err != nil {
		return err
	}
	return d.remove(ctx, d.DestinationBucketName, stale)
}

// versions returns the version of the destination object that has the name of
// each source. An object that this deployment did not write can be there too,
// unless it is at the old place, where it does not stay.
func (d deployment) versions(ctx context.Context, old provision.BucketDeployment, uploaded map[string]string) ([]string, error) {
	versions := make([]string, len(d.SourceObjectKeys))
	for i, source := range d.SourceObjectKeys {
		name := path.Base(source)
		version, known := uploaded[name]
		if known {
			versions[i] = version
			continue
		}
		key := d.Prefix() + name
		if old.Holds(d.DestinationBucketName, key) {
			continue
		}
		if err := d.allowed(ctx, "s3:GetObject", "DestinationBucketName", objectARN(d.DestinationBucketName, key)); err != nil {
			return nil, err
		}
		response, err := d.s3(ctx, http.MethodHead, d.DestinationBucketName, key, nil, http.Header{}, nil)
		if err == nil {
			versions[i] = response.Header.Get("X-Amz-Version-Id")
		}
		_, status, err := readEmulator(response, err)
		if status == http.StatusNotFound && err == nil {
			versions[i] = ""
		} else if err != nil || status != http.StatusOK {
			return nil, unanswered("s3:GetObject", "DestinationBucketName", status)
		}
	}
	return versions, nil
}

// sources reads the archives, which together hold at most budget bytes.
func (d deployment) sources(ctx context.Context, budget int64) ([][]byte, error) {
	sources := make([][]byte, len(d.SourceObjectKeys))
	for i, key := range d.SourceObjectKeys {
		bucket := d.SourceBucketNames[i]
		if err := d.allowed(ctx, "s3:GetObject", "SourceObjectKeys", objectARN(bucket, key)); err != nil {
			return nil, err
		}
		response, err := d.s3(ctx, http.MethodGet, bucket, key, nil, http.Header{}, nil)
		data, status, err := readEmulatorObject(response, err, budget)
		if err != nil {
			return nil, provision.NewFault("s3:GetObject", "SourceObjectKeys", "the AWS Emulator gave no usable answer, or the sources exceed 512 MiB")
		}
		if status != http.StatusOK {
			return nil, unanswered("s3:GetObject", "SourceObjectKeys", status)
		}
		sources[i], budget = data, budget-int64(len(data))
	}
	return sources, nil
}

// list returns the objects below prefix. The role is asked again for each page.
func (d deployment) list(ctx context.Context, bucket, prefix string) ([]provision.Object, error) {
	const action, field = "s3:ListBucket", "DestinationBucketName"
	var objects []provision.Object
	size := 0
	read := map[string]bool{"": true}
	for query := (url.Values{"list-type": {"2"}, "prefix": {prefix}}); ; {
		if err := d.allowed(ctx, action, field, "arn:aws:s3:::"+bucket); err != nil {
			return nil, err
		}
		response, err := d.s3(ctx, http.MethodGet, bucket, "", query, http.Header{}, nil)
		data, status, err := readEmulator(response, err)
		if err != nil || status != http.StatusOK {
			return nil, unanswered(action, field, status)
		}
		var page struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			IsTruncated           bool
			Contents              []provision.Object
			NextContinuationToken string
		}
		if xml.Unmarshal(data, &page) != nil {
			return nil, provision.NewFault(action, field, incomplete)
		}
		// The caller can delete every object of the list.
		if err := provision.Each(ctx, slices.Values(page.Contents), func(object provision.Object) error {
			if object.Key == "" || !strings.HasPrefix(object.Key, prefix) {
				return provision.NewFault(action, field, "the list has an object outside the destination")
			}
			size += len(object.Key)
			return nil
		}); err != nil {
			return nil, err
		}
		if size > maxListing {
			return nil, provision.NewFault(action, field, "the names of the objects exceed 64 MiB")
		}
		objects = append(objects, page.Contents...)
		more := page.NextContinuationToken
		if more == "" && !page.IsTruncated {
			return objects, nil
		}
		if read[more] {
			return nil, provision.NewFault(action, field, "the list names no further page")
		}
		read[more] = true
		query.Set("continuation-token", more)
	}
}

func (d deployment) remove(ctx context.Context, bucket string, keys []string) error {
	return d.batches(ctx, bucket, keys, []provision.Word{"s3:DeleteObject"}, func(ctx context.Context, i int) error {
		response, err := d.s3(ctx, http.MethodDelete, bucket, keys[i], nil, http.Header{}, nil)
		if _, status, err := readEmulator(response, err); err != nil || status != http.StatusNoContent {
			return unanswered("s3:DeleteObject", "DestinationBucketName", status)
		}
		return nil
	})
}

// batches runs work for the index of each key. The role is asked about a batch
// directly before the requests of that batch.
func (d deployment) batches(ctx context.Context, bucket string, keys []string, actions []provision.Word, work func(ctx context.Context, i int) error) error {
	if err := provision.Each(ctx, slices.Values(keys), func(key string) error {
		if dotSegment(key) {
			return provision.NewFault(actions[0], "DestinationBucketName", unsupportedKey)
		}
		return nil
	}); err != nil {
		return err
	}
	first := 0
	for batch := range slices.Chunk(keys, simulatedResources) {
		targets := make([]string, len(batch))
		for i, key := range batch {
			targets[i] = objectARN(bucket, key)
		}
		for _, action := range actions {
			if err := d.allowed(ctx, action, "DestinationBucketName", targets...); err != nil {
				return err
			}
		}
		if err := parallel(ctx, len(batch), func(ctx context.Context, i int) error { return work(ctx, first+i) }); err != nil {
			return err
		}
		first += len(batch)
	}
	return nil
}

// tagged reports a tag of CDK that says another deployment uses old, a folder
// of it or a folder around it. The text of such a tag is ownedBucketTag, the
// prefix after a colon if there is one, and another colon with an ID. The bucket
// of a move has a tag for the new place of the same deployment, too.
func (d deployment) tagged(ctx context.Context, old provision.BucketDeployment, moves bool) (bool, error) {
	const action, field = "s3:GetBucketTagging", "DestinationBucketName"
	if err := d.allowed(ctx, action, field, "arn:aws:s3:::"+old.DestinationBucketName); err != nil {
		return false, err
	}
	response, err := d.s3(ctx, http.MethodGet, old.DestinationBucketName, "", url.Values{"tagging": {""}}, http.Header{}, nil)
	data, status, err := readEmulator(response, err)
	if err == nil && status == http.StatusNotFound {
		return false, nil // The bucket has no tags.
	}
	if err != nil || status != http.StatusOK {
		return false, unanswered(action, field, status)
	}
	var tags struct {
		XMLName xml.Name `xml:"Tagging"`
		Set     *struct {
			Tags []struct{ Key string } `xml:"Tag"`
		} `xml:"TagSet"`
	}
	if xml.Unmarshal(data, &tags) != nil || tags.Set == nil {
		return false, provision.NewFault(action, field, incomplete)
	}
	// The function takes any tag that begins like this for one of the place.
	owner := ownedBucketTag
	if old.DestinationBucketKeyPrefix != "" {
		owner += ":" + old.DestinationBucketKeyPrefix
	}
	own, taken := moves && old.DestinationBucketName == d.DestinationBucketName, false
	for _, tag := range tags.Set.Tags {
		if tag.Key == "" {
			return false, provision.NewFault(action, field, incomplete)
		}
		rest, found := strings.CutPrefix(tag.Key, ownedBucketTag)
		if !found {
			continue
		}
		prefix := strings.TrimPrefix(rest[:max(strings.LastIndexByte(rest, ':'), 0)], ":")
		place := provision.BucketDeployment{DestinationBucketKeyPrefix: strings.TrimSuffix(prefix, "/")}.Prefix()
		if own && place == d.Prefix() {
			own = false
			continue
		}
		taken = taken || strings.HasPrefix(tag.Key, owner) || strings.HasPrefix(old.Prefix(), place)
	}
	return taken, nil
}

// invalidate makes the distribution, if there is one, forget what it cached.
func (d deployment) invalidate(ctx context.Context, request customRequest) error {
	const field = "DistributionId"
	if d.DistributionId == "" {
		return nil
	}
	stack := strings.Split(request.StackId, ":")
	distribution := "arn:aws:cloudfront::" + stack[4] + ":distribution/" + d.DistributionId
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
	method, want, action := http.MethodPost, http.StatusCreated, provision.Word("cloudfront:CreateInvalidation")
	for created := ""; ; {
		if err := d.allowed(ctx, action, field, distribution); err != nil {
			return err
		}
		headers := http.Header{}
		if body != nil {
			headers.Set("Content-Type", "application/xml")
		}
		data, status, err := readEmulator(d.emulator.signedWith(ctx, operator, cloudFrontRegion, "cloudfront", method, location, nil, headers, body))
		if err != nil || status != want {
			return unanswered(action, field, status)
		}
		var invalidation struct {
			XMLName    xml.Name `xml:"Invalidation"`
			Id, Status string
		}
		if xml.Unmarshal(data, &invalidation) != nil || invalidation.Id == "" || created != "" && invalidation.Id != created {
			return provision.NewFault(action, field, incomplete)
		}
		switch invalidation.Status {
		case "Completed":
			return nil
		case "InProgress":
			if !d.WaitForDistributionInvalidation {
				return nil
			}
		default:
			return provision.NewFault(action, field, incomplete)
		}
		if created == "" {
			created = invalidation.Id
			location += "/" + url.PathEscape(created)
			method, want, action, body = http.MethodGet, http.StatusOK, "cloudfront:GetInvalidation", nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

const unsupportedKey = "a key with a dot segment is not supported"

// allowed asks the emulator's IAM whether the function's role may perform
// action on every resource. The session of a function has the function's name.
// field names the property that the resources come from.
func (d deployment) allowed(ctx context.Context, action, field provision.Word, resources ...string) error {
	if slices.ContainsFunc(resources, dotSegment) {
		return provision.NewFault(action, field, unsupportedKey)
	}
	region := d.region
	if strings.HasPrefix(string(action), "cloudfront:") {
		region = cloudFrontRegion
	}
	return d.emulator.permit(ctx, region, d.role, "the role of the function", action, field, resources...)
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

type targetTags struct {
	Target string
	Tags   []struct{ Key, Value string }
}

func (c *provisionChannel) scaling(ctx context.Context, region, operation string, input, output any) error {
	return c.emulator.jsonCall(ctx, region, "application-autoscaling", cognitoMedia, operation, input, output)
}

// targetARN looks up a target. Its physical ID holds its three names.
func (c *provisionChannel) targetARN(ctx context.Context, region, target string) (string, error) {
	names := strings.Split(target, "|")
	if len(names) != 3 {
		return "", provision.NewFault("DescribeScalableTargets", "Target", "not a scalable target")
	}
	var found struct {
		ScalableTargets []struct{ ScalableTargetARN string }
	}
	err := c.scaling(ctx, region, "DescribeScalableTargets", map[string]any{"ServiceNamespace": names[2], "ResourceIds": names[:1], "ScalableDimension": names[1]}, &found)
	if err == nil && len(found.ScalableTargets) != 1 {
		err = provision.NewFault("DescribeScalableTargets", "Target", "the scalable target is missing")
	}
	if err != nil {
		return "", err
	}
	if found.ScalableTargets[0].ScalableTargetARN == "" {
		return "", provision.NewFault("DescribeScalableTargets", "Target", incomplete)
	}
	return found.ScalableTargets[0].ScalableTargetARN, nil
}

// untagTarget removes the tags of a target whose template has none any more.
// If the stack or the target ends, or if the target's own properties hold the
// tags again, there is nothing to do. If nobody can tell, the deletion fails:
// no later update would remove the tags.
func (c *provisionChannel) untagTarget(ctx context.Context, region string, request customRequest) error {
	var managed targetTags
	if json.Unmarshal(request.ResourceProperties, &managed) != nil {
		return provision.NewFault("UntagResource", "Tags", "the value has the wrong type")
	}
	if len(managed.Tags) == 0 {
		return nil // Tenka never tagged this target.
	}
	id := strings.TrimSuffix(request.LogicalResourceId, provision.TagsSuffix)
	if _, _, err := c.asks(ctx, region, request); errors.Is(err, errForeign) {
		return nil // No stack sent this request now.
	} else if err != nil {
		return about("UntagResource", "Target", err)
	}
	var template *provision.Template
	var target stackResource
	if err := c.poll(ctx, func(ctx context.Context) error {
		// Only a template and a resource that one attempt read whole decide.
		read, err := c.currentTemplate(ctx, region, request.StackId)
		if err != nil {
			return err
		}
		found, err := c.listed(ctx, region, request.StackId, id)
		if err == nil {
			template, target = read, found
		}
		return err
	}); err != nil {
		return about("UntagResource", "Target", err)
	}
	if !template.Untagged(id) || target.Type != provision.TargetType || target.Physical != managed.Target || strings.HasPrefix(target.Status, "DELETE_") {
		return nil // The target ends, was replaced, or has the tags itself.
	}
	arn, err := c.targetARN(ctx, region, managed.Target)
	if err != nil {
		return err
	}
	keys := make([]string, len(managed.Tags))
	for i, tag := range managed.Tags {
		keys[i] = tag.Key
	}
	return c.retag(ctx, region, request, arn, keys, nil)
}

// retag changes the tags that differ. It checks the permissions for all changes
// before the first one. A rollback of a refused change finds nothing to change,
// so it needs no permission.
func (c *provisionChannel) retag(ctx context.Context, region string, request customRequest, arn string, removed []string, tags map[string]string) error {
	var present struct{ Tags map[string]string }
	if err := c.scaling(ctx, region, "ListTagsForResource", map[string]any{"ResourceARN": arn}, &present); err != nil {
		return err
	}
	removed = slices.DeleteFunc(removed, func(key string) bool { _, found := present.Tags[key]; return !found })
	maps.DeleteFunc(tags, func(key, value string) bool { now, found := present.Tags[key]; return found && now == value })
	type change struct {
		operation, field provision.Word
		value            any
	}
	var changes []change
	if len(removed) != 0 {
		changes = append(changes, change{"UntagResource", "TagKeys", removed})
	}
	if len(tags) != 0 {
		changes = append(changes, change{"TagResource", "Tags", tags})
	}
	for _, change := range changes {
		if err := c.allow(ctx, region, request, "application-autoscaling:"+change.operation, change.field, arn, nil); err != nil {
			return err
		}
	}
	for _, change := range changes {
		if err := c.scaling(ctx, region, string(change.operation), map[string]any{"ResourceARN": arn, string(change.field): change.value}, nil); err != nil {
			return err
		}
	}
	return nil
}

// currentTemplate reads the template of a stack with everything that Tenka and
// the transforms of the emulator added.
func (c *provisionChannel) currentTemplate(ctx context.Context, region, stack string) (*provision.Template, error) {
	var answer struct {
		Text string `xml:"GetTemplateResult>TemplateBody"`
	}
	if err := c.describe(ctx, region, "GetTemplate", stack, &answer); err != nil {
		return nil, err
	}
	template, err := provision.Parse([]byte(answer.Text), region)
	if err != nil {
		return nil, provision.NewFault("UntagResource", "StackId", "the template of the stack cannot be read")
	}
	return template, nil
}

// tagTarget gives a scalable target the tags of its template.
func (c *provisionChannel) tagTarget(ctx context.Context, region string, request customRequest) (string, error) {
	var wanted, old targetTags
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil || len(request.OldResourceProperties) != 0 && json.Unmarshal(request.OldResourceProperties, &old) != nil {
		return "", provision.NewFault("TagResource", "Tags", "the value has the wrong type")
	}
	physical := wanted.Target + "|tags"
	if len(physical) > physicalLimit {
		return "", provision.NewFault("TagResource", "Target", "the ID of the scalable target is too long to have tags")
	}
	if _, _, err := c.asks(ctx, region, request); err != nil {
		return "", about("TagResource", "Target", err)
	}
	if err := c.owns(ctx, region, request.StackId, strings.TrimSuffix(request.LogicalResourceId, provision.TagsSuffix), provision.TargetType, wanted.Target); err != nil {
		return "", about("TagResource", "Target", err)
	}
	arn, err := c.targetARN(ctx, region, wanted.Target)
	if err != nil {
		return physical, err
	}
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
	return physical, c.retag(ctx, region, request, arn, removed, tags)
}
