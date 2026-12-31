package aws

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestStackS3HistoryRequiresTheOriginalWriterAndBucket(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	record := c.create("ownership", "good", "60")
	call, err := c.g.Stacks.advance(t.Context(), record.ID, stackRun{})
	c.check(err)
	c.check(c.g.Stacks.callbacks.Start(t.Context(), call.request.Ref, time.Minute))
	ctx := context.WithValue(t.Context(), stackS3RequestKey{}, call.request)
	s3, db := c.g.S3, c.g.Store.Database()
	const bucket, key = "custom-data", "same-key"
	put := func(ctx context.Context) (S3Version, error) {
		return s3.PutContext(ctx, bucket, key, "text/plain", []byte("same bytes"), "", "")
	}

	// If the provenance row cannot be saved, the object cannot be published.
	_, err = db.Exec(`CREATE TRIGGER lost_claim BEFORE INSERT ON aws_cfn_custom_versions BEGIN SELECT RAISE(IGNORE); END`)
	c.check(err)
	if _, err = put(ctx); err == nil {
		t.Fatal("a missing claim committed a version")
	}
	history, err := s3.Versions(bucket)
	c.check(err)
	if len(history) != 0 {
		t.Fatal("the S3 write outlived the failed ownership write")
	}
	_, err = db.Exec("DROP TRIGGER lost_claim")
	c.check(err)
	owned, err := put(ctx)
	c.check(err)
	external, err := put(t.Context())
	c.check(err)
	for _, id := range []string{"", external.ID} {
		if _, err := s3.DeleteContext(ctx, bucket, key, id); core.Code(err) != "AccessDenied" {
			t.Fatal("the function could hide or remove an external write", id, err)
		}
	}
	current, err := s3.Get(bucket, key, "")
	c.check(err)
	if current.ID != external.ID {
		t.Fatal("identical bytes do not establish ownership")
	}
	_, err = s3.Delete(bucket, key, external.ID)
	c.check(err)
	marker, err := s3.DeleteContext(ctx, bucket, key, "")
	c.check(err)
	remove := func() error {
		tx, err := db.Begin()
		c.check(err)
		defer tx.Rollback()
		return removeStackBucket(tx, record.ID, bucket)
	}
	if err = remove(); core.Code(err) != "BucketNotEmpty" {
		t.Fatal("a Create marker is not a successful Delete", err)
	}

	// A suspended bucket can have an unrelated null row hidden under a
	// newer, owned version. Neither a PUT nor a delete may discard it.
	status := func(state string) {
		_, err := db.Exec("UPDATE aws_s3_config SET status=? WHERE bucket=?", state, bucket)
		c.check(err)
	}
	status("Suspended")
	_, err = put(t.Context())
	c.check(err)
	status("Enabled")
	newer, err := put(ctx)
	c.check(err)
	status("Suspended")
	if _, err = put(ctx); core.Code(err) != "AccessDenied" {
		t.Fatal("overwrote the unrelated null row", err)
	}
	if _, err = s3.DeleteContext(ctx, bucket, key, ""); core.Code(err) != "AccessDenied" {
		t.Fatal("deleted the unrelated null row", err)
	}

	// A later bucket with this name must not be adopted, even when empty.
	for _, id := range []string{owned.ID, marker.ID, newer.ID, "null"} {
		_, err = s3.Delete(bucket, key, id)
		c.check(err)
	}
	c.check(s3.DeleteBucket(bucket))
	c.check(s3.Create(bucket, record.Region))
	if _, err = put(ctx); core.Code(err) != "AccessDenied" {
		t.Fatal("a new bucket accepted an old stack's write", err)
	}
	if err = remove(); iamCode(err) != "ValidationError" {
		t.Fatal("a new bucket could be deleted", err)
	}
}

// The usual custom resource that empties a bucket before its stack goes. Other
// writers filled the bucket, and only its history would be protected.
const emptyBucketTemplate = `
Resources:
  Data: {Type: AWS::S3::Bucket, Properties: {BucketName: emptied}}
  Role:
    Type: AWS::IAM::Role
    Properties:
      Policies:
        - PolicyName: empty
          PolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Action: ['s3:ListBucket', 's3:PutObject', 's3:DeleteObject'], Resource: ['arn:aws:s3:::emptied', 'arn:aws:s3:::emptied/*']}]}
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.12
      Handler: index.handler
      Timeout: 60
      Role: !GetAtt Role.Arn
      Code:
        ZipFile: |
          import json, urllib.request
          import boto3
          s3 = boto3.client('s3')
          def empty(bucket):
              token = None
              while True:
                  asked = {'Bucket': bucket, 'MaxKeys': 950}
                  if token:
                      asked['ContinuationToken'] = token
                  page = s3.list_objects_v2(**asked)
                  objects = [{'Key': item['Key']} for item in page.get('Contents', [])]
                  if objects:
                      answer = s3.delete_objects(Bucket=bucket, Delete={'Objects': objects, 'Quiet': True})
                      if 'Errors' in answer:
                          raise ValueError(answer['Errors'][0]['Message'])
                  if not page['IsTruncated']:
                      return
                  if len(objects) != 950 or page['KeyCount'] != 950 or page['Contents'][0]['LastModified'].year < 2000:
                      raise ValueError('not a page of S3')
                  token = page['NextContinuationToken']
          def handler(event, context):
              status, reason = 'SUCCESS', 'OK'
              try:
                  if event['RequestType'] == 'Create':
                      s3.put_object(Bucket=event['ResourceProperties']['Bucket'], Key='own', Body=b'x')
                  else:
                      empty(event['ResourceProperties']['Bucket'])
              except Exception as error:
                  status, reason = 'FAILED', str(error)
              body = json.dumps({'Status': status, 'Reason': reason, 'PhysicalResourceId': 'empty', 'StackId': event['StackId'],
                                 'RequestId': event['RequestId'], 'LogicalResourceId': event['LogicalResourceId'], 'Data': {}}).encode()
              request = urllib.request.Request(event['ResponseURL'], data=body, method='PUT', headers={'Content-Type': '', 'Content-Length': str(len(body))})
              urllib.request.urlopen(request, timeout=10)
  Empty:
    Type: Custom::Empty
    Properties: {ServiceToken: !GetAtt Function.Arn, Bucket: !Ref Data}
`

func TestCustomResourceEmptiesItsBucket(t *testing.T) {
	c := newCustomStacks(t, ":memory:")
	c.run()
	create := func() StackRecord {
		record, err := compileStack("us-east-1", "empty", emptyBucketTemplate, nil, "CAPABILITY_IAM")
		c.check(err)
		c.check(c.g.Stacks.Create(record))
		if saved := c.settled(record.ID); saved.Status != "CREATE_COMPLETE" {
			t.Fatal(saved.Status, saved.StatusReason, c.statuses(record.ID, "Empty"))
		}
		return record
	}
	remove := func(record StackRecord) StackRecord {
		c.check(c.g.Stacks.Delete("us-east-1", "empty"))
		return c.settled(record.ID)
	}
	record := create()
	tx, err := c.g.Store.Database().Begin()
	c.check(err)
	for i := range 1100 { // more than one page of S3, and more than one exchange
		_, err = tx.Exec("INSERT INTO objects(bucket,key,etag,content_type,modified,data) VALUES('emptied',?,'\"e\"','text/plain',?,x'00')", fmt.Sprintf("<%04d>&%s", i, strings.Repeat("é", 60)), time.Now().UTC().Format(time.RFC3339Nano))
		c.check(err)
	}
	c.check(tx.Commit())
	if saved := remove(record); saved.ID != "" {
		t.Fatal(saved.Status, saved.StatusReason, c.statuses(record.ID, "Empty"))
	}

	// With versioning a delete only hides. The history that goes with the stack
	// is that of its own functions, however many keys one request named.
	version := func() {
		_, err := c.g.Store.Database().Exec("INSERT INTO aws_s3_config(bucket,status) VALUES('emptied','Enabled') ON CONFLICT(bucket) DO UPDATE SET status='Enabled'")
		c.check(err)
	}
	record = create()
	version()
	if saved := remove(record); saved.ID != "" {
		t.Fatal(saved.Status, saved.StatusReason, c.statuses(record.ID, "Empty"))
	}
	record = create()
	version()
	_, err = c.g.S3.Put("emptied", "foreign", "text/plain", []byte("x"), "", "")
	c.check(err)
	if saved, got := remove(record), strings.Join(c.statuses(record.ID, "Empty"), ","); saved.Status != "DELETE_FAILED" || !strings.Contains(got, "does not own this object version") {
		t.Fatal(saved.Status, saved.StatusReason, got)
	}
}
