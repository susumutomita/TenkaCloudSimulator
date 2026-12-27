package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func rePostMemberContext(t *testing.T, principal string) context.Context {
	return provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: principal, ExerciseIdentity: principal, CredentialRole: provider.CredentialParticipant})
}

func TestRePostMemberMappingBelongsToTeam(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	alice := rePostMemberContext(t, "alice")
	for _, entries := range [][]string{{"simulator-admin=A"}, {"invalid=A B"}, {"name="}, {"a=A", "a=B"}, {"a=A", "b=A"}} {
		if _, err := h.engine.OpenRePostMembers(entries); err == nil {
			t.Fatal("invalid binding accepted", entries)
		}
	}
	m, err := h.engine.OpenRePostMembers([]string{"alice=A", "bob=B"})
	if err != nil {
		t.Fatal(err)
	}
	for _, entries := range [][]string{{"carol=C", "alice=D"}, {"dave=A"}} {
		if _, err = h.engine.OpenRePostMembers(entries); err == nil {
			t.Fatal("reassigned a binding", entries)
		}
	}
	// Failed multi-member startup did not pin the first entry.
	m, err = h.engine.OpenRePostMembers([]string{"alice=A", "carol=D"})
	if err != nil {
		t.Fatal(err)
	}
	operator := provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: "simulator-admin", ExerciseIdentity: "alice", CredentialRole: provider.CredentialOperator})
	for _, ctx := range []context.Context{t.Context(), operator, rePostMemberContext(t, "bob")} {
		if _, err = m.MemberRequest(ctx, RePostMemberRequest{Operation: "ListMemberships", Region: "us-east-1"}); !errors.Is(err, ErrRePostMemberDenied) {
			t.Fatal("unmapped identity admitted", err)
		}
	}
	if !m.Mapped(alice) {
		t.Fatal("participant lost mapping")
	}
	disabled, err := h.engine.OpenRePostMembers(nil)
	if err != nil || disabled.Mapped(alice) {
		t.Fatal("membership enabled without flags")
	}
}

func TestRePostMemberRoleChangesAndCleanup(t *testing.T) {
	const region = "us-east-1"
	h := businessHarness(t, rePostPrivate)
	m, err := h.engine.OpenRePostMembers([]string{"alice=A", "bob=B"})
	if err != nil {
		t.Fatal(err)
	}
	space, channel := rpSpace(t, h, region, "example")
	base := "/spaces/" + space
	roles := base + "/channels/" + channel + "/roles"
	alice, bob := rePostMemberContext(t, "alice"), rePostMemberContext(t, "bob")
	call := func(ctx context.Context, in RePostMemberRequest, want error) any {
		t.Helper()
		result, err := m.MemberRequest(ctx, in)
		if !errors.Is(err, want) || err != nil && result != nil {
			t.Fatalf("%s: got %v, %v, want %v", in.Operation, result, err, want)
		}
		return result
	}
	ask := RePostMemberRequest{Operation: "AskQuestion", Region: region, SpaceID: space, ChannelID: channel, Title: "Question", Body: "使い方を\n教えてください"}
	membership := RePostMemberRequest{Operation: "ListMemberships", Region: region}
	listQuestions := ask
	listQuestions.Operation = "ListQuestions"
	both := map[string]any{"accessorIds": []string{"A", "B"}, "channelRole": "EXPERT"}
	askers := map[string]any{"accessorIds": []string{"A"}, "channelRole": "ASKER"}
	okay(t, rpCall(h, region, "POST", roles, both))
	okay(t, rpCall(h, region, "POST", roles, askers))
	call(alice, ask, ErrRePostMemberDenied)
	if rows := call(alice, membership, nil).(map[string]any)["spaces"].([]memberSpace); len(rows) != 0 {
		t.Fatal("channel alone exposed space")
	}
	okay(t, rpCall(h, region, "POST", base+"/admins/B", nil))
	grant := map[string]any{"accessorIds": []string{"A"}, "role": "MODERATOR"}
	okay(t, rpCall(h, region, "POST", base+"/roles", grant))
	if rows := call(alice, membership, nil).(map[string]any)["spaces"].([]memberSpace); len(rows) != 1 || len(rows[0].Channels) != 1 || !rows[0].Channels[0].CanAsk {
		t.Fatal(rows)
	}
	ctx, cancel := context.WithCancel(alice)
	cancel()
	call(ctx, ask, context.Canceled)
	timeout, stop := context.WithTimeout(alice, -time.Second)
	defer stop()
	call(timeout, ask, context.DeadlineExceeded)
	for _, title := range []string{"", "   ", "line\nbreak", "a\u2029b", strings.Repeat("界", 161)} {
		bad := ask
		bad.Title = title
		call(alice, bad, ErrRePostQuestionInvalid)
	}
	call(bob, ask, ErrRePostMemberDenied)
	first := call(alice, ask, nil).(memberQuestion)
	if !first.CanDelete || first.Body != ask.Body {
		t.Fatal(first)
	}
	seen := call(bob, listQuestions, nil).(map[string]any)["questions"].([]memberQuestion)
	if len(seen) != 1 || seen[0].CanDelete || seen[0].ID != first.ID {
		t.Fatal(seen)
	}
	remove := ask
	remove.Operation, remove.QuestionID = "DeleteQuestion", first.ID
	call(bob, remove, ErrRePostMemberDenied)
	okay(t, rpCall(h, region, "PATCH", roles, askers))
	call(alice, ask, ErrRePostMemberDenied)
	okay(t, rpCall(h, region, "PATCH", base+"/roles", grant))
	call(alice, remove, ErrRePostMemberDenied)
	call(alice, listQuestions, ErrRePostMemberDenied)
	okay(t, rpCall(h, region, "POST", base+"/roles", grant))
	call(alice, remove, nil)
	call(alice, remove, ErrRePostQuestionMissing)
	okay(t, rpCall(h, region, "POST", roles, askers))
	for range 50 {
		call(alice, ask, nil)
	}
	call(alice, ask, ErrRePostQuestionLimit)
	// A failed cascade must preserve the space, channel and all its questions.
	if _, err = h.db.Exec(`CREATE TRIGGER interrupted BEFORE DELETE ON aws_repost_questions BEGIN SELECT RAISE(ABORT,'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	if deleted := rpCall(h, region, "DELETE", base, nil); deleted.status < 400 {
		t.Fatal("reported a failed cascade as success")
	}
	if _, err = h.db.Exec("DROP TRIGGER interrupted"); err != nil {
		t.Fatal(err)
	}
	if qs := call(alice, listQuestions, nil).(map[string]any)["questions"].([]memberQuestion); len(qs) != 50 {
		t.Fatal("lost questions", len(qs))
	}
	okay(t, rpCall(h, region, "DELETE", base, nil))
	call(alice, listQuestions, ErrRePostMemberDenied)
	var n int
	if err = h.db.QueryRow("SELECT count(*) FROM aws_repost_questions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphan count %d: %v", n, err)
	}
}
