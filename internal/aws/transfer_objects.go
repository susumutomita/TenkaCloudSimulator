package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// transferObjects are the S3 objects of an SFTP user. S3 has no directories: one
// exists while a key continues its name after a slash.
type transferObjects struct {
	tx      *s3RequestTx
	role    func(action, resource string) bool
	session func(action, resource, prefix string) bool
	writer  s3Attributes
}

// LocalTransferObjects lets AWS Transfer Family use local S3 objects as the
// role of a user, narrowed by the session policy of the user.
func LocalTransferObjects(ctx context.Context, tx *sql.Tx, user catalog.TransferUser) (catalog.TransferObjects, error) {
	role, err := serviceRolePolicy(ctx, tx, user.Role, "transfer.amazonaws.com",
		transferDenied("The IAM role of this user must exist in this account and trust transfer.amazonaws.com without a condition."))
	if err != nil {
		return nil, err
	}
	session, err := transferSession(user)
	if err != nil {
		return nil, err
	}
	// AWS documents both names. S3 keeps them as x-amz-meta- headers.
	writer := s3Attributes{User: map[string]string{"user-agent": "AWSTransfer", "user-agent-id": user.Name + "@" + user.Server}}
	return &transferObjects{tx: &s3RequestTx{Tx: tx, context: ctx}, role: transferDecision(role), session: session, writer: writer}, nil
}

func transferDenied(message string) *catalog.TransferRefusal {
	return &catalog.TransferRefusal{Code: catalog.ErrTransferDenied.Code, Message: message}
}

// transferDecision answers as core.Evaluate does, but compares the actions of
// the policy with an action only once: a directory asks about many keys.
func transferDecision(policy core.Policy) func(action, resource string) bool {
	everything := core.StringList{"*"}
	allows := func(action, resource string, statements ...core.Statement) bool {
		return core.Evaluate(core.Policy{Statement: statements}, action, resource) == "allowed"
	}
	relevant := map[string][]core.Statement{}
	return func(action, resource string) bool {
		statements, known := relevant[action]
		if !known {
			// A statement that core cannot evaluate voids every other, also one
			// that allows this action.
			whole := []core.Statement{{Effect: "Allow", Action: core.StringList{action}, Resource: everything}}
			for _, s := range policy.Statement {
				whole = append(whole, core.Statement{Effect: "Allow", Action: s.Action, Resource: s.Resource, Condition: s.Condition})
				if allows(action, "", core.Statement{Effect: "Allow", Action: s.Action, Resource: everything}) {
					statements = append(statements, core.Statement{Effect: s.Effect, Action: core.StringList{action}, Resource: s.Resource})
				}
			}
			if !allows(action, "", whole...) {
				statements = nil
			}
			relevant[action] = statements
		}
		return allows(action, resource, statements...)
	}
}

var transferVariable = regexp.MustCompile(`(?i)\$\{transfer:([a-z]+)\}`)

// transferSession returns what the session policy of a user leaves of its role.
// core decides every statement; only the condition on s3:prefix, which the
// policy in the user guide needs, is decided here. A policy that cannot be
// evaluated allows nothing.
// https://docs.aws.amazon.com/transfer/latest/userguide/users-policies-session.html
func transferSession(user catalog.TransferUser) (func(action, resource, prefix string) bool, error) {
	if user.Policy == "" {
		return func(string, string, string) bool { return true }, nil
	}
	unusable := transferDenied("The simulator cannot evaluate the session policy of this user, so nothing is allowed.")
	values := map[string]string{"username": user.Name}
	if home := strings.TrimPrefix(user.HomeDirectory, "/"); home != "" && !user.Logical {
		values["homedirectory"] = home
		values["homebucket"], values["homefolder"], _ = strings.Cut(home, "/")
	}
	usable := true
	text := transferVariable.ReplaceAllStringFunc(user.Policy, func(variable string) string {
		value, known := values[strings.ToLower(transferVariable.FindStringSubmatch(variable)[1])]
		// A value that is a pattern itself would allow more than the policy says.
		usable = usable && known && !strings.ContainsAny(value, "*?$")
		quoted, _ := json.Marshal(value)
		return string(quoted[1 : len(quoted)-1])
	})
	var document map[string]any
	if !usable || !stsUniqueJSON([]byte(text)) || json.Unmarshal([]byte(text), &document) != nil {
		return nil, unusable
	}
	statements, several := document["Statement"].([]any)
	if !several {
		statements = []any{document["Statement"]}
	}
	like, equal := make([]core.StringList, len(statements)), make([]core.StringList, len(statements))
	for i, item := range statements {
		statement, _ := item.(map[string]any)
		for key, value := range statement {
			// core would read null, under a name in any case, as no condition.
			if _, object := value.(map[string]any); strings.EqualFold(key, "Condition") && !object {
				return nil, unusable
			}
		}
		conditions, _ := statement["Condition"].(map[string]any)
		for operator, prefixes := range map[string]*core.StringList{"StringLike": &like[i], "StringEquals": &equal[i]} {
			keys, _ := conditions[operator].(map[string]any)
			value, found := keys["s3:prefix"]
			if !found {
				continue
			}
			if *prefixes = transferPrefixes(value); len(*prefixes) == 0 || strings.Contains(strings.Join(*prefixes, "\n"), "${") {
				return nil, unusable
			}
			if delete(keys, "s3:prefix"); len(keys) == 0 {
				delete(conditions, operator)
			}
		}
		if len(conditions) == 0 {
			delete(statement, "Condition")
		}
	}
	document["Statement"] = statements
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, unusable
	}
	policy, err := core.ParsePolicy(raw)
	if err != nil || len(policy.Statement) != len(statements) {
		return nil, unusable
	}
	decisions := map[string]func(action, resource string) bool{}
	return func(action, resource, prefix string) bool {
		if decide := decisions[action+prefix]; decide != nil {
			return decide(action, resource)
		}
		// Only a listing has a prefix; without one the condition is not met.
		meets := func(i int) bool {
			if like[i] == nil && equal[i] == nil {
				return true
			}
			matching := core.Policy{Statement: core.Statements{{Effect: "Allow", Action: core.StringList{action}, Resource: like[i]}}}
			return action == "s3:ListBucket" && (equal[i] == nil || slices.Contains(equal[i], prefix)) && (like[i] == nil || core.Evaluate(matching, action, prefix) == "allowed")
		}
		applying := core.Policy{Version: policy.Version}
		for i, statement := range policy.Statement {
			if meets(i) {
				applying.Statement = append(applying.Statement, statement)
			}
		}
		decisions[action+prefix] = transferDecision(applying)
		return decisions[action+prefix](action, resource)
	}, nil
}

// transferPrefixes reads the values of a condition: a text, or a list of
// nothing else. Anything other has none.
func transferPrefixes(value any) core.StringList {
	if one, ok := value.(string); ok {
		return core.StringList{one}
	}
	values, _ := value.([]any)
	var texts core.StringList
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil
		}
		texts = append(texts, text)
	}
	return texts
}

// may decides an action on an object, or the listing of a prefix.
func (o *transferObjects) may(action, bucket, key string) error {
	resource, prefix := "arn:aws:s3:::"+bucket, ""
	if action == "s3:ListBucket" {
		prefix = key
	} else {
		resource += "/" + key
	}
	if !o.role(action, resource) || !o.session(action, resource, prefix) {
		return catalog.ErrTransferDenied
	}
	return nil
}

// below is the key prefix of a directory. The bucket itself has none.
func below(key string) string {
	if key == "" {
		return ""
	}
	return key + "/"
}

// missing is the answer for an object that does not exist. As in S3, only who
// may list the bucket learns that.
func (o *transferObjects) missing(bucket, key string) error {
	if err := o.may("s3:ListBucket", bucket, below(key)); err != nil {
		return err
	}
	if _, err := o.first(bucket, below(key), ""); err == nil {
		return catalog.TransferFailure("This path is a directory, which S3 cannot read, rename or remove as a file.")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return catalog.ErrTransferMissing
}

// head reads the current version of an object, whose name is its key.
func (o *transferObjects) head(where string, args ...any) (catalog.TransferEntry, error) {
	var entry catalog.TransferEntry
	var modified string
	err := o.tx.QueryRow("SELECT key,length(data),modified FROM objects WHERE bucket=? AND "+where, args...).Scan(&entry.Name, &entry.Size, &modified)
	if err == nil {
		entry.Modified, err = time.Parse(time.RFC3339Nano, modified)
	}
	return entry, err
}

// first returns the first object whose key begins with prefix and is not less
// than from.
func (o *transferObjects) first(bucket, prefix, from string) (catalog.TransferEntry, error) {
	entry, err := o.head("key>=? ORDER BY key LIMIT 1", bucket, max(prefix, from))
	if err == nil && !strings.HasPrefix(entry.Name, prefix) {
		err = sql.ErrNoRows
	}
	return entry, err
}

func (o *transferObjects) Head(bucket, key string) (catalog.TransferEntry, error) {
	if err := o.may("s3:GetObject", bucket, key); err != nil {
		return catalog.TransferEntry{}, err
	}
	entry, err := o.head("key=?", bucket, key)
	if errors.Is(err, sql.ErrNoRows) {
		err = o.missing(bucket, key)
	}
	return entry, err
}

func (o *transferObjects) Readable(bucket, key string) error {
	return o.may("s3:GetObject", bucket, key)
}

func (o *transferObjects) Read(bucket, key string) ([]byte, error) {
	if err := o.may("s3:GetObject", bucket, key); err != nil {
		return nil, err
	}
	var data []byte
	err := o.tx.QueryRow("SELECT data FROM objects WHERE bucket=? AND key=?", bucket, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		err = o.missing(bucket, key)
	}
	return data, err
}

func (o *transferObjects) Directory(bucket, key string) (catalog.TransferEntry, error) {
	directory := catalog.TransferEntry{Directory: true}
	if err := o.may("s3:ListBucket", bucket, below(key)); err != nil {
		return directory, err
	}
	if key == "" {
		return directory, transferStatus(s3BucketExists(o.tx, bucket))
	}
	entry, err := o.first(bucket, below(key), "")
	if errors.Is(err, sql.ErrNoRows) {
		return directory, catalog.ErrTransferMissing
	}
	if entry.Name == below(key) {
		directory.Modified = entry.Modified
	}
	return directory, err
}

func (o *transferObjects) List(bucket, key, cursor string, most int) ([]catalog.TransferEntry, string, error) {
	prefix := below(key)
	if err := o.may("s3:ListBucket", bucket, prefix); err != nil {
		return nil, "", err
	}
	if err := s3BucketExists(o.tx, bucket); err != nil {
		return nil, "", transferStatus(err)
	}
	var entries []catalog.TransferEntry
	for range most {
		entry, err := o.first(bucket, prefix, cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return entries, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		name, _, directory := strings.Cut(entry.Name[len(prefix):], "/")
		if directory {
			cursor = prefix + name + "0" // what follows a slash
			if entry.Name != prefix+name+"/" {
				entry.Modified = time.Time{}
			}
			// SFTP cannot tell an object from a directory of the same name.
			if _, err := o.head("key=?", bucket, prefix+name); !errors.Is(err, sql.ErrNoRows) {
				if err != nil {
					return nil, "", err
				}
				continue
			}
		} else {
			cursor = entry.Name + "\x01" // no key has a control character
		}
		// A path cannot lead to these keys, the first of which is the directory.
		if name != "" && name != "." && name != ".." {
			entry.Name, entry.Directory = name, directory
			entries = append(entries, entry)
		}
	}
	return entries, cursor, nil
}

// Writable also refuses a key that would hide a directory of the same name.
func (o *transferObjects) Writable(bucket, key string) (bool, error) {
	if err := o.may("s3:PutObject", bucket, key); err != nil {
		return false, err
	}
	if !validS3Key(key) {
		return false, catalog.TransferFailure("The path is not a valid S3 object key.")
	}
	if err := s3BucketExists(o.tx, bucket); err != nil {
		return false, transferStatus(err)
	}
	if _, err := o.first(bucket, below(key), ""); err == nil {
		return false, catalog.TransferFailure("This path is a directory.")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	_, err := o.head("key=?", bucket, key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (o *transferObjects) Write(bucket, key string, data []byte, fresh bool) error {
	exists, err := o.Writable(bucket, key)
	if err != nil {
		return err
	}
	if exists && fresh {
		return catalog.TransferFailure("The file exists already.")
	}
	return o.put(bucket, key, s3Write{ContentType: "application/octet-stream", Data: data, Attributes: o.writer})
}

func (o *transferObjects) put(bucket, key string, write s3Write) error {
	write.ETag = s3BodyETag(write.Data)
	_, err := s3WriteTx(o.tx, bucket, key, write)
	return transferStatus(err)
}

func (o *transferObjects) Remove(bucket, key string) error {
	if err := o.may("s3:DeleteObject", bucket, key); err != nil {
		return err
	}
	if _, err := o.head("key=?", bucket, key); errors.Is(err, sql.ErrNoRows) {
		return o.missing(bucket, key)
	} else if err != nil {
		return err
	}
	state, err := s3State(o.tx, bucket)
	if err == nil {
		_, err = s3DeleteTx(o.tx, bucket, state, key, "", &s3Rows{})
	}
	return transferStatus(err)
}

// Rename copies the object as CopyObject does and deletes it.
func (o *transferObjects) Rename(bucket, key, toBucket, toKey string) error {
	entry, err := o.Head(bucket, key)
	if err != nil {
		return err
	}
	exists, err := o.Writable(toBucket, toKey)
	if err != nil {
		return err
	}
	if exists {
		return catalog.TransferFailure("The new name exists already. AWS Transfer Family does not replace a file by a rename.")
	}
	source, err := s3CopyRead(o.tx, s3CopySource{bucket: bucket, key: entry.Name})
	if err != nil {
		return transferStatus(err)
	}
	// Deleted first, so that a full store can still rename. Both or none remain.
	if err := o.Remove(bucket, key); err != nil {
		return err
	}
	if checksum := source.Attributes.Checksum; checksum != nil && checksum.Type != s3FullObject {
		if source.Attributes.Checksum, err = s3FullChecksum(checksum.Algorithm, source.Data); err != nil {
			return err
		}
	}
	return o.put(toBucket, toKey, s3Write{ContentType: source.ContentType, Data: source.Data, Attributes: source.Attributes})
}

func (o *transferObjects) MakeDirectory(bucket, key string) error {
	if err := o.may("s3:PutObject", bucket, below(key)); err != nil {
		return err
	}
	if _, err := o.Directory(bucket, key); err == nil {
		return catalog.TransferFailure("The directory exists already.")
	} else if !errors.Is(err, catalog.ErrTransferMissing) {
		return err
	}
	if _, err := o.head("key=?", bucket, key); err == nil {
		return catalog.TransferFailure("A file has this name.")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !validS3Key(below(key)) {
		return catalog.TransferFailure("The path is not a valid S3 object key.")
	}
	return o.put(bucket, below(key), s3Write{ContentType: "application/octet-stream", Attributes: o.writer})
}

func (o *transferObjects) RemoveDirectory(bucket, key string) error {
	if _, err := o.Directory(bucket, key); err != nil {
		return err
	}
	if _, err := o.first(bucket, below(key), below(key)+"\x01"); err == nil {
		return catalog.TransferFailure("The directory is not empty.")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return o.Remove(bucket, below(key))
}

// transferStatus tells the client why the store refused, and nothing about an
// error of the simulator itself.
func transferStatus(err error) error {
	var refused *core.Error
	if !errors.As(err, &refused) || refused.Code == "InternalError" {
		return err
	}
	if refused.Code == "NoSuchBucket" {
		return catalog.ErrTransferMissing
	}
	return catalog.TransferFailure(refused.Message)
}
