package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Amazon Chime SDK messaging channels and their memberships, and the
// AppInstanceUsers of Amazon Chime SDK identity that act as their bearers.
// App instances stay generic rows of aws_catalog_resources; users, channels
// and memberships live in their own tables and go with their app instance.
// No message, websocket session or push notification exists.
const chimeMessagingModel = "chime-sdk-messaging"

const chimeMessagingSchema = `
CREATE TABLE IF NOT EXISTS aws_chime_app_users(seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, app_instance TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, region TEXT NOT NULL, name TEXT NOT NULL, metadata TEXT, token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_chime_app_users_instance ON aws_chime_app_users(app_instance, seq);
CREATE TABLE IF NOT EXISTS aws_chime_channels(seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, app_instance TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, region TEXT NOT NULL, name TEXT NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('UNRESTRICTED','RESTRICTED')), privacy TEXT NOT NULL CHECK(privacy IN ('PUBLIC','PRIVATE')), metadata TEXT, created_by TEXT NOT NULL, moderator INTEGER REFERENCES aws_chime_app_users(seq) ON DELETE SET NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_chime_channels_instance ON aws_chime_channels(app_instance, seq);
CREATE TABLE IF NOT EXISTS aws_chime_memberships(seq INTEGER PRIMARY KEY AUTOINCREMENT, channel TEXT NOT NULL REFERENCES aws_chime_channels(arn) ON DELETE CASCADE, member TEXT NOT NULL REFERENCES aws_chime_app_users(arn) ON DELETE CASCADE, type TEXT NOT NULL CHECK(type IN ('DEFAULT','HIDDEN')), invited_by TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, UNIQUE(channel, member));
`

const (
	// Documented quotas of the Amazon Chime SDK endpoints and quotas page.
	chimeUsersPerInstance     = 100000
	chimeMembershipsPerChanel = 10000
	// chimeMessagingPage is the simulator's default page size; the references
	// document only the 1 to 50 range of MaxResults.
	chimeMessagingPage = 50
)

// chimeMessagingRegions are the Regions with a messaging-chime endpoint.
var chimeMessagingRegions = map[string]bool{"us-east-1": true, "eu-central-1": true}

// The JSON decoder has already replaced invalid UTF-8.
// chimeTextRune reports whether r is inside the documented character class
// of NonEmptyResourceName and ResourceName, which RE2 cannot compile from
// its \u escapes.
func chimeTextRune(r rune) bool {
	switch {
	case r == '\t' || r == '\n' || r == '\r' || r == 0x85:
		return true
	case r >= 0x20 && r <= 0x7e:
		return true
	case r >= 0xa0 && r <= 0xd7ff, r >= 0xe000 && r <= 0xfffd, r >= 0x10000 && r <= 0x10ffff:
		return true
	}
	return false
}

func chimeText(member, value string) error {
	for _, r := range value {
		if !chimeTextRune(r) {
			return invalid("%s contains a character outside the documented character class.", member)
		}
	}
	return nil
}

// chimeMetadata applies the 1 KB UTF-8 limit and refuses NUL, which the
// model's ".*" pattern does not exclude but storage cannot hold faithfully.
func chimeMetadata(input map[string]any) error {
	metadata, ok := input["Metadata"].(string)
	if !ok {
		return nil
	}
	if len(metadata) > 1024 {
		return Failure("BadRequestException", "Metadata must be at most 1024 UTF-8 bytes.")
	}
	if strings.ContainsRune(metadata, 0) {
		return Failure("BadRequestException", "Metadata must not contain NUL characters.")
	}
	return nil
}

func chimeUserCheck(input map[string]any) error {
	if err := chimeNoTags(input); err != nil {
		return err
	}
	if _, ok := input["ExpirationSettings"]; ok {
		return Failure("BadRequestException", "ExpirationSettings is not supported: the simulator deletes no AppInstanceUser on a schedule.")
	}
	if name, ok := input["Name"].(string); ok && strings.ContainsFunc(name, chimeControl) {
		return Failure("BadRequestException", "Name must not contain control characters.")
	}
	return chimeMetadata(input)
}

func chimeChannelCheck(input map[string]any) error {
	for _, member := range []string{"Tags", "ElasticChannelConfiguration", "ExpirationSettings", "ModeratorArns", "SubChannelId"} {
		if _, ok := input[member]; ok {
			return Failure("BadRequestException", member+" is not supported by the simulator's channels.")
		}
	}
	if name, ok := input["Name"].(string); ok {
		if err := chimeText("Name", name); err != nil {
			return err
		}
	}
	return chimeMetadata(input)
}

// chimeUserParts splits an AppInstanceUser ARN of this Region and account
// into its app instance ARN; ok is false for any other ARN.
func (q *request) chimeInstanceOf(arn, kind string) (string, bool) {
	prefix := "arn:aws:chime:" + q.region + ":" + q.e.cfg.Account + ":app-instance/"
	rest, ok := strings.CutPrefix(arn, prefix)
	if !ok {
		return "", false
	}
	instance, id, ok := strings.Cut(rest, "/"+kind+"/")
	if !ok || instance == "" || id == "" || strings.Contains(instance, "/") || strings.Contains(id, "/") {
		return "", false
	}
	return prefix + instance, true
}

func (q *request) chimeInstanceExists(db querier, arn string) (bool, error) {
	var n int
	err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='chime-sdk-identity' AND kind='appInstance' AND region=? AND arn=?", q.region, arn).Scan(&n)
	return n == 1, err
}

func chimeMS(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// chimeIdentityUsers serves the AppInstanceUser operations of the identity model.
func chimeIdentityUsers(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "CreateAppInstanceUser":
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		instance := chimeStr(q.input["AppInstanceArn"])
		arn := instance + "/user/" + chimeStr(q.input["AppInstanceUserId"])
		token, sum := chimeStr(q.input["ClientRequestToken"]), fingerprint(q.input)
		err := q.commit(func(tx *sql.Tx) error {
			exists, err := q.chimeInstanceExists(tx, instance)
			if err != nil {
				return err
			}
			if !exists {
				return &fault{kind: "notfound", message: "The AppInstance does not exist."}
			}
			var saved string
			err = tx.QueryRowContext(q.ctx, "SELECT fingerprint FROM aws_chime_app_users WHERE arn=?", arn).Scan(&saved)
			if err == nil {
				if saved == sum {
					return nil
				}
				return &fault{kind: "conflict", message: "The AppInstanceUser already exists."}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var count int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_app_users WHERE app_instance=?", instance).Scan(&count); err != nil {
				return err
			}
			if count >= chimeUsersPerInstance {
				return &fault{kind: "limit", message: "The AppInstance already has 100,000 AppInstanceUsers."}
			}
			now := q.now().UnixMilli()
			_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_chime_app_users(arn,app_instance,region,name,metadata,token,fingerprint,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?)",
				arn, instance, q.region, chimeStr(q.input["Name"]), q.input["Metadata"], token, sum, now, now)
			return err
		})
		if err != nil {
			return nil, err
		}
		return q.mqOutput(map[string]any{"AppInstanceUserArn": arn})
	case "DescribeAppInstanceUser":
		arn := chimeStr(q.input["AppInstanceUserArn"])
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		var name string
		var metadata sql.NullString
		var created, updated int64
		err := q.e.store.db.QueryRowContext(q.ctx, "SELECT name,metadata,created_ms,updated_ms FROM aws_chime_app_users WHERE arn=? AND region=?", arn, q.region).Scan(&name, &metadata, &created, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: "The AppInstanceUser does not exist."}
		}
		if err != nil {
			return nil, err
		}
		user := map[string]any{"AppInstanceUserArn": arn, "Name": name, "CreatedTimestamp": chimeMS(created), "LastUpdatedTimestamp": chimeMS(updated)}
		if metadata.Valid {
			user["Metadata"] = metadata.String
		}
		return q.mqOutput(map[string]any{"AppInstanceUser": user})
	case "ListAppInstanceUsers":
		instance := chimeStr(q.input["AppInstanceArn"])
		if err := q.authorize(instance + "/user/*"); err != nil {
			return nil, err
		}
		limit, after, err := q.chimePage(instance)
		if err != nil {
			return nil, err
		}
		tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if exists, err := q.chimeInstanceExists(tx, instance); err != nil || !exists {
			if err == nil {
				err = &fault{kind: "notfound", message: "The AppInstance does not exist."}
			}
			return nil, err
		}
		users := []any{}
		next, err := chimeRows(tx, q, "SELECT seq,arn,name,metadata FROM aws_chime_app_users WHERE app_instance=? AND seq>? ORDER BY seq LIMIT ?", []any{instance, after, limit + 1}, limit, func(scan func(...any) error) error {
			var arn, name string
			var metadata sql.NullString
			var seq int64
			if err := scan(&seq, &arn, &name, &metadata); err != nil {
				return err
			}
			user := map[string]any{"AppInstanceUserArn": arn, "Name": name}
			if metadata.Valid {
				user["Metadata"] = metadata.String
			}
			users = append(users, user)
			after = seq
			return nil
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"AppInstanceArn": instance, "AppInstanceUsers": users}
		if next {
			out["NextToken"] = pageToken(q.op.Name, q.region, instance, after)
		}
		return q.mqOutput(out)
	case "DeleteAppInstanceUser":
		arn := chimeStr(q.input["AppInstanceUserArn"])
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		return nil, q.commit(func(tx *sql.Tx) error {
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chime_app_users WHERE arn=? AND region=?", arn, q.region)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				if err == nil {
					err = &fault{kind: "notfound", message: "The AppInstanceUser does not exist."}
				}
				return err
			}
			return nil
		})
	}
	return nil, errors.New("unknown Amazon Chime SDK identity operation")
}

// chimePage returns the page size and cursor of a list in scope.
func (q *request) chimePage(scope string) (int64, int64, error) {
	limit := int64(chimeMessagingPage)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, invalid("The NextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}

// chimeRows reads at most limit rows and reports whether more follow.
func chimeRows(tx *sql.Tx, q *request, query string, args []any, limit int64, each func(func(...any) error) error) (bool, error) {
	rows, err := tx.QueryContext(q.ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := int64(0)
	for rows.Next() {
		if n == limit {
			return true, rows.Err()
		}
		if err := each(rows.Scan); err != nil {
			return false, err
		}
		n++
	}
	return false, rows.Err()
}

func chimeForbidden(message string) error {
	return Failure("ForbiddenException", message)
}

type chimeChannel struct {
	arn, instance, name, mode, privacy, createdBy string
	// moderator is the user row of the creator. It is cleared when that user
	// is deleted, so a user recreated with the same ARN is not a moderator.
	moderator        sql.NullInt64
	metadata         sql.NullString
	created, updated int64
}

// chimeBearer checks, inside tx, that the x-amz-chime-bearer is an
// AppInstanceUser of instance in the request Region and returns its user row.
func (q *request) chimeBearer(tx *sql.Tx, instance string) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(q.ctx, "SELECT seq FROM aws_chime_app_users WHERE arn=? AND app_instance=? AND region=?", chimeStr(q.input["ChimeBearer"]), instance, q.region).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, chimeForbidden("The x-amz-chime-bearer is not an AppInstanceUser of this AppInstance.")
	}
	return seq, err
}

func (q *request) chimeLoadChannel(tx *sql.Tx, arn string) (*chimeChannel, error) {
	c := &chimeChannel{arn: arn}
	err := tx.QueryRowContext(q.ctx, "SELECT app_instance,name,mode,privacy,metadata,created_by,moderator,created_ms,updated_ms FROM aws_chime_channels WHERE arn=? AND region=?", arn, q.region).
		Scan(&c.instance, &c.name, &c.mode, &c.privacy, &c.metadata, &c.createdBy, &c.moderator, &c.created, &c.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "The channel does not exist."}
	}
	return c, err
}

func (q *request) chimeIsMember(tx *sql.Tx, channel, user string) (bool, error) {
	var n int
	err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_memberships WHERE channel=? AND member=?", channel, user).Scan(&n)
	return n == 1, err
}

// chimeVisible applies privacy: a private channel is visible to its
// moderator and members only, and to anyone else it answers exactly as a
// missing channel does, so its existence is not disclosed.
func (q *request) chimeVisible(tx *sql.Tx, c *chimeChannel, bearer string, bearerSeq int64) error {
	if c.privacy == "PUBLIC" || c.isModerator(bearerSeq) {
		return nil
	}
	member, err := q.chimeIsMember(tx, c.arn, bearer)
	if err != nil || member {
		return err
	}
	return &fault{kind: "notfound", message: "The channel does not exist."}
}

func (c *chimeChannel) isModerator(bearerSeq int64) bool {
	return c.moderator.Valid && c.moderator.Int64 == bearerSeq
}

func (q *request) chimeIdentity(tx *sql.Tx, arn string) (map[string]any, error) {
	out := map[string]any{"Arn": arn}
	var name string
	err := tx.QueryRowContext(q.ctx, "SELECT name FROM aws_chime_app_users WHERE arn=?", arn).Scan(&name)
	if err == nil {
		out["Name"] = name
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return out, nil
}

// chimeMessaging serves the channel and membership operations. Every
// operation is authorized on the bearer ARN and, when it names one, the
// channel ARN, before anything is read.
func chimeMessaging(q *request) (map[string]any, error) {
	bearer := chimeStr(q.input["ChimeBearer"])
	if err := q.authorize(bearer); err != nil {
		return nil, err
	}
	channelArn := chimeStr(q.input["ChannelArn"])
	if channelArn != "" {
		if err := q.authorize(channelArn); err != nil {
			return nil, err
		}
	}
	instance := chimeStr(q.input["AppInstanceArn"])
	// CreateChannel lists chime:CreateChannelMembership as a dependent action
	// in the service authorization reference; it is evaluated on the bearer
	// and the new channel's ARN, as CreateChannelMembership is, before any
	// write when the request names MemberArns. ModeratorArns,
	// ExpirationSettings and Tags, which need the other dependent actions, are
	// refused by chimeChannelCheck before this handler runs.
	newChannel := ""
	if q.op.Name == "CreateChannel" {
		id, ok := q.input["ChannelId"].(string)
		if !ok {
			var err error
			if id, err = newID("uuid", ""); err != nil {
				return nil, err
			}
		}
		newChannel = instance + "/channel/" + id
		if members, _ := q.input["MemberArns"].([]any); len(members) > 0 {
			for _, arn := range []string{bearer, newChannel} {
				if err := q.authorizeAction("chime:CreateChannelMembership", arn); err != nil {
					return nil, err
				}
			}
		}
	}
	if channelArn != "" {
		var ok bool
		if instance, ok = q.chimeInstanceOf(channelArn, "channel"); !ok {
			return nil, &fault{kind: "notfound", message: "The channel does not exist."}
		}
	}
	var out map[string]any
	tx, err := q.beginMutation()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var bearerSeq int64
	if q.op.Name != "CreateChannel" {
		if bearerSeq, err = q.chimeBearer(tx, instance); err != nil {
			return nil, err
		}
	}
	switch q.op.Name {
	case "CreateChannel":
		out, err = q.chimeCreateChannel(tx, instance, bearer, newChannel)
	case "ListChannels":
		out, err = q.chimeListChannels(tx, instance)
	default:
		var c *chimeChannel
		if c, err = q.chimeLoadChannel(tx, channelArn); err != nil {
			return nil, err
		}
		if err = q.chimeVisible(tx, c, bearer, bearerSeq); err != nil {
			return nil, err
		}
		out, err = q.chimeChannelOp(tx, c, bearer, bearerSeq)
	}
	if err != nil {
		return nil, err
	}
	if err := q.commitMutation(tx); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, nil
	}
	return q.mqOutput(out)
}

func (q *request) chimeCreateChannel(tx *sql.Tx, instance, bearer, arn string) (map[string]any, error) {
	exists, err := q.chimeInstanceExists(tx, instance)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, &fault{kind: "notfound", message: "The AppInstance does not exist."}
	}
	bearerSeq, err := q.chimeBearer(tx, instance)
	if err != nil {
		return nil, err
	}
	token, sum := chimeStr(q.input["ClientRequestToken"]), fingerprint(q.input, "ClientRequestToken")
	var replay, saved string
	err = tx.QueryRowContext(q.ctx, "SELECT arn,fingerprint FROM aws_chime_channels WHERE app_instance=? AND token=? AND created_ms>? ORDER BY seq DESC LIMIT 1", instance, token, q.now().UnixMilli()-idempotencyLifetime*1000).Scan(&replay, &saved)
	if err == nil {
		if saved != sum {
			return nil, invalid("The ClientRequestToken already created a channel with different parameters.")
		}
		return map[string]any{"ChannelArn": replay}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	mode, privacy := chimeStr(q.input["Mode"]), chimeStr(q.input["Privacy"])
	if mode == "" {
		mode = "UNRESTRICTED"
	}
	if privacy == "" {
		privacy = "PUBLIC"
	}
	now := q.now().UnixMilli()
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_chime_channels(arn,app_instance,region,name,mode,privacy,metadata,created_by,moderator,token,fingerprint,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		arn, instance, q.region, chimeStr(q.input["Name"]), mode, privacy, q.input["Metadata"], bearer, bearerSeq, token, sum, now, now)); err != nil {
		return nil, err
	}
	members, _ := q.input["MemberArns"].([]any)
	for _, member := range members {
		if err := q.chimeAddMember(tx, arn, instance, chimeStr(member), "DEFAULT", bearer, true); err != nil {
			return nil, err
		}
	}
	return map[string]any{"ChannelArn": arn}, nil
}

// chimeAddMember inserts one membership; repeated ARNs in a create request
// are joined once.
func (q *request) chimeAddMember(tx *sql.Tx, channel, instance, member, kind, invitedBy string, tolerateRepeat bool) error {
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_app_users WHERE arn=? AND app_instance=?", member, instance).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return &fault{kind: "notfound", message: "The member " + member + " is not an AppInstanceUser of this AppInstance."}
	}
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_chime_memberships WHERE channel=?", channel).Scan(&n); err != nil {
		return err
	}
	if n >= chimeMembershipsPerChanel {
		return &fault{kind: "limit", message: "The channel already has 10,000 memberships."}
	}
	now := q.now().UnixMilli()
	statement := "INSERT INTO aws_chime_memberships(channel,member,type,invited_by,created_ms,updated_ms) VALUES(?,?,?,?,?,?)"
	if tolerateRepeat {
		statement += " ON CONFLICT(channel,member) DO NOTHING"
	}
	_, err := tx.ExecContext(q.ctx, statement, channel, member, kind, invitedBy, now, now)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return &fault{kind: "conflict", message: "The AppInstanceUser is already a member of the channel."}
	}
	return err
}

func (q *request) chimeListChannels(tx *sql.Tx, instance string) (map[string]any, error) {
	if q.input["Privacy"] == "PRIVATE" {
		return nil, chimeForbidden("Only an AppInstanceAdmin can list private channels, and the simulator serves no AppInstanceAdmin.")
	}
	limit, after, err := q.chimePage(instance)
	if err != nil {
		return nil, err
	}
	channels := []any{}
	next, err := chimeRows(tx, q, "SELECT seq,arn,name,mode,privacy,metadata FROM aws_chime_channels WHERE app_instance=? AND region=? AND privacy='PUBLIC' AND seq>? ORDER BY seq LIMIT ?", []any{instance, q.region, after, limit + 1}, limit, func(scan func(...any) error) error {
		var arn, name, mode, privacy string
		var metadata sql.NullString
		if err := scan(&after, &arn, &name, &mode, &privacy, &metadata); err != nil {
			return err
		}
		channel := map[string]any{"ChannelArn": arn, "Name": name, "Mode": mode, "Privacy": privacy}
		if metadata.Valid {
			channel["Metadata"] = metadata.String
		}
		channels = append(channels, channel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Channels": channels}
	if next {
		out["NextToken"] = pageToken(q.op.Name, q.region, instance, after)
	}
	return out, nil
}

func (q *request) chimeChannelOp(tx *sql.Tx, c *chimeChannel, bearer string, bearerSeq int64) (map[string]any, error) {
	moderator := c.isModerator(bearerSeq)
	switch q.op.Name {
	case "DescribeChannel":
		creator, err := q.chimeIdentity(tx, c.createdBy)
		if err != nil {
			return nil, err
		}
		channel := map[string]any{"ChannelArn": c.arn, "Name": c.name, "Mode": c.mode, "Privacy": c.privacy, "CreatedBy": creator,
			"CreatedTimestamp": chimeMS(c.created), "LastUpdatedTimestamp": chimeMS(c.updated)}
		if c.metadata.Valid {
			channel["Metadata"] = c.metadata.String
		}
		return map[string]any{"Channel": channel}, nil
	case "DeleteChannel":
		if !moderator {
			return nil, chimeForbidden("Only the channel's moderator can delete it.")
		}
		_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chime_channels WHERE arn=?", c.arn)
		return nil, err
	case "CreateChannelMembership":
		member, err := q.chimeIsMember(tx, c.arn, bearer)
		if err != nil {
			return nil, err
		}
		kind := chimeStr(q.input["Type"])
		switch {
		case kind == "HIDDEN" && !moderator:
			return nil, chimeForbidden("Only moderators can create HIDDEN memberships.")
		case c.mode == "RESTRICTED" && !moderator:
			return nil, chimeForbidden("Only administrators and moderators can add members to restricted channels.")
		case !moderator && !member:
			return nil, chimeForbidden("Only administrators, moderators and channel members can add members to unrestricted channels.")
		}
		target := chimeStr(q.input["MemberArn"])
		if err := q.chimeAddMember(tx, c.arn, c.instance, target, kind, bearer, false); err != nil {
			return nil, err
		}
		identity, err := q.chimeIdentity(tx, target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ChannelArn": c.arn, "Member": identity}, nil
	case "DescribeChannelMembership":
		target := chimeStr(q.input["MemberArn"])
		var kind, invitedBy string
		var created, updated int64
		err := tx.QueryRowContext(q.ctx, "SELECT type,invited_by,created_ms,updated_ms FROM aws_chime_memberships WHERE channel=? AND member=?", c.arn, target).Scan(&kind, &invitedBy, &created, &updated)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: "The AppInstanceUser is not a member of the channel."}
		}
		if err != nil {
			return nil, err
		}
		member, err := q.chimeIdentity(tx, target)
		if err != nil {
			return nil, err
		}
		inviter, err := q.chimeIdentity(tx, invitedBy)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ChannelMembership": map[string]any{"ChannelArn": c.arn, "Type": kind, "Member": member, "InvitedBy": inviter,
			"CreatedTimestamp": chimeMS(created), "LastUpdatedTimestamp": chimeMS(updated)}}, nil
	case "ListChannelMemberships":
		kind := chimeStr(q.input["Type"])
		if kind == "" {
			kind = "DEFAULT"
		}
		limit, after, err := q.chimePage(c.arn + "\x00" + kind)
		if err != nil {
			return nil, err
		}
		list := []any{}
		next, err := chimeRows(tx, q, "SELECT m.seq,m.member,u.name FROM aws_chime_memberships m JOIN aws_chime_app_users u ON u.arn=m.member WHERE m.channel=? AND m.type=? AND m.seq>? ORDER BY m.seq LIMIT ?", []any{c.arn, kind, after, limit + 1}, limit, func(scan func(...any) error) error {
			var arn, name string
			if err := scan(&after, &arn, &name); err != nil {
				return err
			}
			list = append(list, map[string]any{"Member": map[string]any{"Arn": arn, "Name": name}})
			return nil
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"ChannelArn": c.arn, "ChannelMemberships": list}
		if next {
			out["NextToken"] = pageToken(q.op.Name, q.region, c.arn+"\x00"+kind, after)
		}
		return out, nil
	case "DeleteChannelMembership":
		target := chimeStr(q.input["MemberArn"])
		if target != bearer && !moderator {
			return nil, chimeForbidden("Members can remove only themselves; the channel's moderator can remove others.")
		}
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chime_memberships WHERE channel=? AND member=?", c.arn, target)
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = &fault{kind: "notfound", message: "The AppInstanceUser is not a member of the channel."}
			}
			return nil, err
		}
		return nil, nil
	}
	return nil, errors.New("unknown Amazon Chime SDK messaging operation")
}
