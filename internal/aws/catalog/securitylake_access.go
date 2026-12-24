package catalog

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
)

// SecurityLakeResources creates the resources that Security Lake owns in the
// team's account: the bucket of a data lake, and the role and queue of a
// subscriber. Every function runs in the caller's transaction and refuses with
// an *ObjectRefusal.
type SecurityLakeResources struct {
	// Objects writes records to the bucket.
	Objects B2BIObjects
	Bucket  func(ctx context.Context, tx *sql.Tx, region, bucket string) error
	// RoleID is the unique ID of the role that has the name now, or "". Whoever
	// may delete and create roles in IAM can put another role under the name.
	RoleID func(ctx context.Context, db *sql.DB, role string) (string, error)
	// Grant replaces the trust and the permissions of the role with that unique
	// ID and returns the ID. An empty policy leaves the role without
	// permissions. If that role is gone, Grant makes a new one only with create,
	// which needs a caller with iam:CreateRole; otherwise it changes nothing and
	// returns "". It never changes another role that has the name.
	Grant func(ctx context.Context, tx *sql.Tx, role, roleID, trust, policy string, create bool) (string, error)
	// Revoke deletes the role with that unique ID. A role that is gone is no
	// refusal, and another role that has the name stays.
	Revoke func(ctx context.Context, tx *sql.Tx, role, roleID string) error
	// Queue creates the queue and returns a value that tells it from a later
	// queue with the name. It refuses a name that a queue already has.
	Queue func(ctx context.Context, tx *sql.Tx, region, queue string) (string, error)
	// QueueStands reports whether the queue that Queue returned the value for is
	// still there, and not another one with its name.
	QueueStands func(ctx context.Context, tx *sql.Tx, region, queue, made string) (bool, error)
	// DropQueue deletes the queue that Queue returned the value for. A queue
	// that is gone is no refusal, and another queue that has the name stays.
	DropQueue func(ctx context.Context, tx *sql.Tx, region, queue, made string) error
}

// The names start as the AWS managed policy AmazonSecurityLakePermissionsBoundary
// requires: aws-security-data-lake for buckets, AmazonSecurityLake for queues.
func slRoleName(id string) string  { return "AmazonSecurityLake-" + id }
func slQueueName(id string) string { return "AmazonSecurityLake-" + id + "-Main-Queue" }

func (q *request) slRoleARN(id string) string {
	return "arn:aws:iam::" + q.e.cfg.Account + ":role/" + slRoleName(id)
}

func (q *request) slQueueARN(region, id string) string {
	return "arn:aws:sqs:" + region + ":" + q.e.cfg.Account + ":" + slQueueName(id)
}

// slSourcePrefix is where the records of a source are in the bucket.
func slSourcePrefix(kind, name, version string) string {
	if kind == "customLogSource" {
		return "ext/" + name + "/"
	}
	return "aws/" + name + "/" + slSourceVersion(version) + "/"
}

// slRefused reports a refusal of the local S3, IAM or SQS as the request's own.
func slRefused(err error) error {
	var refused *ObjectRefusal
	if errors.As(err, &refused) {
		return slBad("%s", refused.Message)
	}
	return err
}

// slBucketARN is the bucket of a Region's data lake. It is empty without a data
// lake, and for one of an earlier version until UpdateDataLake gives it a bucket.
func slBucketARN(tx querier, region string) (string, error) {
	l, err := slReadLake(tx, region)
	if err != nil || l == nil {
		return "", err
	}
	return slString(l.document["s3BucketArn"]), nil
}

// slGiveBucket creates the bucket of a data lake that has none and moves the
// roles of the Region's subscribers to it. It makes no role, because it does
// not check that the caller may: a subscriber whose role is missing stays as
// it is until UpdateSubscriber.
func (q *request) slGiveBucket(tx *sql.Tx, l *slLake) error {
	if q.e.cfg.SecurityLake == nil || l.document["s3BucketArn"] != nil {
		return nil
	}
	name, err := newID("alnum:20:aws-security-data-lake-"+l.region+"-", "")
	if err != nil {
		return err
	}
	if err := q.e.cfg.SecurityLake.Bucket(q.ctx, tx, l.region, name); err != nil {
		return slRefused(err)
	}
	arn := "arn:aws:s3:::" + name
	l.document["s3BucketArn"] = arn
	if err := q.slStartCollection(tx, l.region); err != nil {
		return err
	}
	subscribers, err := q.slDataSubscribers(tx, l.region)
	if err != nil {
		return err
	}
	for _, sub := range subscribers {
		if sub.document["roleArn"] == nil {
			continue
		}
		err := q.slGrant(tx, sub, arn, false)
		if errors.Is(err, errSLRoleGone) {
			continue
		}
		if err != nil {
			return err
		}
		if err := q.slWriteSubscriber(tx, sub, false); err != nil {
			return err
		}
	}
	return nil
}

// slDataSubscribers reads the subscribers of a Region with S3 access. A damaged
// one is left out here and reported by the operations that name it.
func (q *request) slDataSubscribers(tx *sql.Tx, region string) ([]*slSubscriber, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT "+slSubscriberColumns+" FROM aws_securitylake_subscribers WHERE region=? ORDER BY seq", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*slSubscriber
	for rows.Next() {
		if sub, err := slScanSubscriber(rows); err == nil && slHasS3Access(sub.document) {
			out = append(out, sub)
		}
	}
	return out, rows.Err()
}

var slAccount = regexp.MustCompile(`^[0-9]{12}$`)

func slAsksS3(accessTypes any) bool { return slices.Contains(slList(accessTypes), any("S3")) }

// slHasS3Access reports whether a subscriber reads the bucket with a role. The
// role trusts an account; a service that an earlier version stored gets none.
func slHasS3Access(document map[string]any) bool {
	return slAsksS3(document["accessTypes"]) && slAccount.MatchString(slString(slObject(document["subscriberIdentity"])["principal"]))
}

// slCheckS3Access refuses S3 access for an identity that cannot assume a role
// in the simulator.
func (q *request) slCheckS3Access(accessTypes, identity any) error {
	if q.e.cfg.SecurityLake == nil || identity == nil || !slAsksS3(accessTypes) || slAccount.MatchString(slString(slObject(identity)["principal"])) {
		return nil
	}
	return slBad("S3 access needs the 12-digit account ID of the subscriber as principal; the simulator gives no role to a service.")
}

// slRoleID and slQueueMade are the members of a stored subscriber that tell the
// role and the queue it was given from later ones with the same names. The API
// model has no such members, so slOutput leaves them out.
const (
	slRoleID    = "roleId"
	slQueueMade = "queueMade"
)

// errSLRoleGone says that the role of a subscriber is missing and that the
// caller was not checked for iam:CreateRole.
var errSLRoleGone = errors.New("the role of the subscriber does not exist")

// slRoleMissing reports whether a grant to the subscriber would make its role.
func (q *request) slRoleMissing(sub *slSubscriber) (bool, error) {
	if q.e.cfg.SecurityLake == nil {
		return false, nil
	}
	current, err := q.e.cfg.SecurityLake.RoleID(q.ctx, q.e.store.db, slRoleName(sub.id))
	return current == "" || current != slString(sub.document[slRoleID]), err
}

// slGrant gives a subscriber with S3 access the role of its account and external
// ID. The role reads the objects of exactly the subscriber's sources and, with a
// notification, the messages of its queue. An empty bucketARN means the bucket
// of the Region's data lake. The caller passes create only after a check of
// iam:CreateRole; without it a missing role is errSLRoleGone.
func (q *request) slGrant(tx *sql.Tx, sub *slSubscriber, bucketARN string, create bool) error {
	if bucketARN == "" {
		var err error
		if bucketARN, err = slBucketARN(tx, sub.region); err != nil {
			return err
		}
	}
	if bucketARN == "" {
		// Without a data lake a subscriber keeps the bucket it had.
		bucketARN = slString(sub.document["s3BucketArn"])
	}
	if q.e.cfg.SecurityLake == nil || bucketARN == "" || !slHasS3Access(sub.document) {
		return nil
	}
	identity := slObject(sub.document["subscriberIdentity"])
	trust, err := slJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "sts:AssumeRole",
		"Principal": map[string]any{"AWS": "arn:aws:iam::" + slString(identity["principal"]) + ":root"}, "Condition": map[string]any{"StringEquals": map[string]any{"sts:ExternalId": identity["externalId"]}}}}})
	if err != nil {
		return err
	}
	var statements, objects []any
	for _, item := range slList(sub.document["sources"]) {
		for kind, value := range slObject(item) {
			source := slObject(value)
			objects = append(objects, bucketARN+"/"+slSourcePrefix(kind, slString(source["sourceName"]), slString(source["sourceVersion"]))+"*")
		}
	}
	if len(objects) > 0 {
		statements = append(statements, map[string]any{"Effect": "Allow", "Action": []string{"s3:GetObject", "s3:GetObjectVersion"}, "Resource": objects})
	}
	if queue, ok := sub.document["subscriberEndpoint"]; ok {
		statements = append(statements, map[string]any{"Effect": "Allow", "Resource": queue,
			"Action": []string{"sqs:ReceiveMessage", "sqs:ChangeMessageVisibility", "sqs:DeleteMessage", "sqs:GetQueueUrl", "sqs:GetQueueAttributes"}})
	}
	policy := ""
	if len(statements) > 0 {
		if policy, err = slJSON(map[string]any{"Version": "2012-10-17", "Statement": statements}); err != nil {
			return err
		}
	}
	roleID, err := q.e.cfg.SecurityLake.Grant(q.ctx, tx, slRoleName(sub.id), slString(sub.document[slRoleID]), trust, policy, create)
	if err != nil {
		return slRefused(err)
	}
	if roleID == "" {
		return errSLRoleGone
	}
	sub.document[slRoleID] = roleID
	sub.document["roleArn"], sub.document["s3BucketArn"], sub.document["subscriberStatus"] = q.slRoleARN(sub.id), bucketARN, "ACTIVE"
	return nil
}

// slAuthorizeGrant checks the permissions that the User Guide asks of a caller
// who gives a subscriber access, on the resources that Security Lake creates.
func (q *request) slAuthorizeGrant(resource string, actions ...string) error {
	if q.e.cfg.SecurityLake == nil {
		return nil
	}
	for _, action := range actions {
		if err := q.authorizeAction(action, resource); err != nil {
			return err
		}
	}
	return nil
}

// slNotification implements CreateSubscriberNotification and
// DeleteSubscriberNotification: an SQS queue that the subscriber's role polls.
// Neither makes a role that was deleted in IAM.
func (q *request) slNotification() (map[string]any, error) {
	id := slString(q.input["subscriberId"])
	create := q.op.Name == "CreateSubscriberNotification"
	if create {
		configuration := slObject(q.input["configuration"])
		if _, sqs := configuration["sqsNotificationConfiguration"]; !sqs || len(configuration) != 1 {
			return nil, slBad("Give exactly one configuration, sqsNotificationConfiguration. The simulator sends nothing to an HTTPS endpoint.")
		}
	}
	if err := q.authorize(q.slSubscriberARN(q.region, id)); err != nil {
		return nil, err
	}
	queue := q.slQueueARN(q.region, id)
	action := "sqs:DeleteQueue"
	if create {
		action = "sqs:CreateQueue"
	}
	if err := q.slAuthorizeGrant(queue, action); err != nil {
		return nil, err
	}
	if err := q.slAuthorizeGrant(q.slRoleARN(id), "iam:PutRolePolicy"); err != nil {
		return nil, err
	}
	err := q.slTx(func(tx *sql.Tx) error {
		sub, err := q.slReadSubscriber(tx, q.region, id)
		if err != nil {
			return err
		}
		_, exists := sub.document["subscriberEndpoint"]
		switch {
		case create && exists:
			return slConflict("The subscriber already has a notification.", id)
		case create && (q.e.cfg.SecurityLake == nil || sub.document["roleArn"] == nil):
			return slBad("Only a subscriber with S3 access to a data lake bucket is notified of new objects.")
		case create:
			sub.document["subscriberEndpoint"] = queue
			sub.document[slQueueMade], err = q.e.cfg.SecurityLake.Queue(q.ctx, tx, q.region, slQueueName(id))
		case !exists:
			return slNotFound("The subscriber has no notification.", id)
		default:
			err = q.slDropQueue(tx, sub)
		}
		if err != nil {
			return slRefused(err)
		}
		err = q.slGrant(tx, sub, "", false)
		if errors.Is(err, errSLRoleGone) && create {
			return slBad("The role of the subscriber was deleted, so nobody could poll the queue. Send UpdateSubscriber to give the subscriber a role first.")
		}
		if err != nil && !errors.Is(err, errSLRoleGone) {
			return err
		}
		sub.document["updatedAt"] = q.slStamp()
		return q.slWriteSubscriber(tx, sub, false)
	})
	if err != nil {
		return nil, err
	}
	if !create {
		return map[string]any{}, nil
	}
	return q.slOutput(map[string]any{"subscriberEndpoint": queue})
}

// slDropQueue takes the notification from a subscriber, with the queue that
// was made for it.
func (q *request) slDropQueue(tx *sql.Tx, sub *slSubscriber) error {
	made := slString(sub.document[slQueueMade])
	delete(sub.document, "subscriberEndpoint")
	delete(sub.document, slQueueMade)
	if q.e.cfg.SecurityLake == nil || made == "" {
		return nil
	}
	return q.e.cfg.SecurityLake.DropQueue(q.ctx, tx, sub.region, slQueueName(sub.id), made)
}

// slRevoke removes the role and the queue of a subscriber.
func (q *request) slRevoke(tx *sql.Tx, sub *slSubscriber) error {
	if q.e.cfg.SecurityLake == nil {
		return nil
	}
	if err := q.e.cfg.SecurityLake.Revoke(q.ctx, tx, slRoleName(sub.id), slString(sub.document[slRoleID])); err != nil {
		return slRefused(err)
	}
	return slRefused(q.slDropQueue(tx, sub))
}
