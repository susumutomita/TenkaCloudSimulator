package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// RePostMembers provides the simulator's local question board. The native
// re:Post Private control plane continues to authorize management with IAM.
type RePostMembers struct {
	db       *sql.DB
	regions  []string
	bindings map[string]string
}

const rePostMemberSchema = `
CREATE TABLE IF NOT EXISTS aws_repost_member_ids (
 principal TEXT PRIMARY KEY, accessor TEXT UNIQUE NOT NULL
);
CREATE TABLE IF NOT EXISTS aws_repost_questions (
 seq INTEGER PRIMARY KEY,
 channel TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT UNIQUE NOT NULL, author TEXT NOT NULL REFERENCES aws_repost_member_ids(accessor),
 title TEXT NOT NULL, body TEXT NOT NULL, created TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS aws_repost_questions_channel ON aws_repost_questions(channel,seq);`

var rePostPrincipal = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// OpenRePostMembers pins each one-to-one mapping to this database. A restart
// may disable a mapping by omission, but cannot transfer its roles or posts.
func (e *Engine) OpenRePostMembers(entries []string) (*RePostMembers, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if len(entries) > 1000 {
		return nil, errors.New("re:Post Private accepts up to 1000 member bindings")
	}
	m := &RePostMembers{db: e.store.db, regions: e.cfg.Regions, bindings: map[string]string{}}
	tx, err := m.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(rePostMemberSchema); err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name, id, found := strings.Cut(entry, "=")
		_, badID := rePostAccessorID("accessor", id)
		if !found || !rePostPrincipal.MatchString(name) || name == "simulator-admin" || badID != nil || !utf8.ValidString(id) || strings.Contains(id, "=") || m.bindings[name] != "" {
			return nil, errors.New("--repostspace-member requires a unique participant=accessor-id")
		}
		var existing string
		err = tx.QueryRow("SELECT accessor FROM aws_repost_member_ids WHERE principal=?", name).Scan(&existing)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err = tx.Exec("INSERT INTO aws_repost_member_ids(principal,accessor) VALUES(?,?)", name, id); err != nil {
				return nil, errors.New("cannot bind re:Post Private member, each participant and accessor must be unique")
			}
		} else if err != nil {
			return nil, err
		} else if existing != id {
			return nil, errors.New("cannot reassign a re:Post Private member in this database")
		}
		m.bindings[name] = id
	}
	var n int
	if err = tx.QueryRow("SELECT count(*) FROM aws_repost_member_ids").Scan(&n); err != nil {
		return nil, err
	}
	if n > 1000 {
		return nil, errors.New("the re:Post Private database already has its maximum of 1000 member bindings")
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *RePostMembers) accessor(ctx context.Context) string {
	a, ok := provider.ActorFromContext(ctx)
	if m == nil || !ok || a.CredentialRole != provider.CredentialParticipant || a.CredentialIdentity != a.ExerciseIdentity {
		return ""
	}
	return m.bindings[a.CredentialIdentity]
}

// Mapped gates discovery only. Each request checks the actual stored grants.
func (m *RePostMembers) Mapped(ctx context.Context) bool { return m.accessor(ctx) != "" }

var (
	ErrRePostMemberDenied    = errors.New("access to this private re:Post channel is denied")
	ErrRePostQuestionMissing = errors.New("question not found")
	ErrRePostQuestionLimit   = errors.New("this channel has reached the 50 question limit")
	ErrRePostQuestionInvalid = errors.New("invalid question, region or operation")
)

type RePostMemberRequest struct {
	Operation, Region, SpaceID, ChannelID, QuestionID string
	Title, Body                                       string
}

type memberSpace struct {
	ID       string          `json:"spaceId"`
	Name     string          `json:"name"`
	Channels []memberChannel `json:"channels"`
}
type memberChannel struct {
	ID     string `json:"channelId"`
	Name   string `json:"channelName"`
	CanAsk bool   `json:"canAsk"`
}
type memberQuestion struct {
	ID        string `json:"questionId"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Created   string `json:"createdAt"`
	CanDelete bool   `json:"canDelete"`
}

// A role grants access to the local board only while both grants exist.
// Channel grants never imply a space grant, or vice versa.
func memberOfSpace(space row, id string) bool {
	return slices.Contains(rePostStrings(space.Document["userAdmins"]), id) ||
		slices.ContainsFunc(rePostLoad(space.Document, "roles")[id], func(role string) bool { return slices.Contains(rePostRoles, role) })
}
func memberOfChannel(channel row, id string) (memberChannel, bool) {
	roles := rePostLoad(channel.Document, "channelRoles")[id]
	visible := slices.ContainsFunc(roles, func(role string) bool { return slices.Contains(rePostChannelRoles, role) })
	return memberChannel{channel.ID, channel.Name, slices.Contains(roles, "ASKER")}, visible
}

func memberships(tx *sql.Tx, region, id string) (any, error) {
	spaces, err := list(tx, "repostspace", region, "space", "")
	if err != nil {
		return nil, err
	}
	visible := []memberSpace{}
	for _, s := range spaces {
		if !memberOfSpace(s, id) {
			continue
		}
		space := memberSpace{s.ID, s.Name, []memberChannel{}}
		channels, err := list(tx, "repostspace", region, "channel", s.ID)
		if err != nil {
			return nil, err
		}
		for _, c := range channels {
			if channel, ok := memberOfChannel(c, id); ok {
				space.Channels = append(space.Channels, channel)
			}
		}
		visible = append(visible, space)
	}
	return map[string]any{"spaces": visible}, nil
}

func validPostText(text string, limit int, multiline bool) bool {
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > limit {
		return false
	}
	for _, r := range text {
		if r == utf8.RuneError || unicode.IsControl(r) && !(multiline && r == '\n') || !multiline && (r == '\u2028' || r == '\u2029') {
			return false
		}
	}
	return true
}

// MemberRequest uses the same immediate SQLite transaction for checking the
// current space and channel grants and for reading or changing the content.
func (m *RePostMembers) MemberRequest(ctx context.Context, r RePostMemberRequest) (any, error) {
	id := m.accessor(ctx)
	if id == "" {
		return nil, ErrRePostMemberDenied
	}
	if !slices.Contains(m.regions, r.Region) {
		return nil, ErrRePostQuestionInvalid
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := r.apply(tx, id)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (r RePostMemberRequest) apply(tx *sql.Tx, id string) (any, error) {
	if r.Operation == "ListMemberships" {
		return memberships(tx, r.Region, id)
	}
	space, err := findBy(tx, "repostspace", r.Region, "space", "", r.SpaceID, "id")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || !memberOfSpace(space, id) {
		return nil, ErrRePostMemberDenied
	}
	channel, err := findBy(tx, "repostspace", r.Region, "channel", space.ID, r.ChannelID, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRePostMemberDenied
	}
	if err != nil {
		return nil, err
	}
	access, allowed := memberOfChannel(channel, id)
	if !allowed {
		return nil, ErrRePostMemberDenied
	}
	switch r.Operation {
	case "ListQuestions":
		rows, err := tx.Query("SELECT id,title,body,created,author=? FROM aws_repost_questions WHERE channel=? ORDER BY seq DESC", id, channel.ARN)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		questions := []memberQuestion{}
		for rows.Next() {
			var q memberQuestion
			if err = rows.Scan(&q.ID, &q.Title, &q.Body, &q.Created, &q.CanDelete); err != nil {
				return nil, err
			}
			questions = append(questions, q)
		}
		return map[string]any{"canAsk": access.CanAsk, "questions": questions}, rows.Err()
	case "AskQuestion":
		if !access.CanAsk {
			return nil, ErrRePostMemberDenied
		}
		if !validPostText(r.Title, 160, false) || !validPostText(r.Body, 4000, true) {
			return nil, ErrRePostQuestionInvalid
		}
		var n int
		if err = tx.QueryRow("SELECT count(*) FROM aws_repost_questions WHERE channel=?", channel.ARN).Scan(&n); err != nil {
			return nil, err
		}
		if n >= 50 {
			return nil, ErrRePostQuestionLimit
		}
		q := memberQuestion{rand.Text(), r.Title, r.Body, time.Now().UTC().Format(time.RFC3339Nano), true}
		_, err = tx.Exec("INSERT INTO aws_repost_questions(channel,id,author,title,body,created) VALUES(?,?,?,?,?,?)", channel.ARN, q.ID, id, q.Title, q.Body, q.Created)
		return q, err
	case "DeleteQuestion":
		var author string
		err = tx.QueryRow("SELECT author FROM aws_repost_questions WHERE channel=? AND id=?", channel.ARN, r.QuestionID).Scan(&author)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrRePostQuestionMissing
		}
		if err != nil {
			return nil, err
		}
		if author != id {
			return nil, ErrRePostMemberDenied
		}
		return nil, exactlyOne(tx.Exec("DELETE FROM aws_repost_questions WHERE channel=? AND id=? AND author=?", channel.ARN, r.QuestionID, id))
	}
	return nil, ErrRePostQuestionInvalid
}
