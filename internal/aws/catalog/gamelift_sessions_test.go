package catalog

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// Only the reports of a game server process move a session on: without one no
// session is created, activated, joined or ended.
func TestGameLiftSessionFollowsTheReportsOfItsProcess(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-lab")
	fleet := h.fleet("us-east-1", "custom-lab")["FleetId"].(string)
	box := map[string]any{"FleetId": fleet, "ComputeName": "box", "IpAddress": "192.0.2.10", "Location": "custom-lab"}
	expect(t, h.gl("RegisterCompute", box), 200, "")
	report := func(process, action string, port int64, player string) (GameLiftProcess, int) {
		out, err := h.engine.GameLiftServerReport(t.Context(), GameLiftReport{Region: "us-east-1", FleetID: fleet, ComputeName: "box", ProcessID: process, Action: action, Port: port, PlayerSessionID: player})
		var refused *ControlError
		if err != nil && !errors.As(err, &refused) {
			t.Fatal(err)
		}
		if refused != nil {
			return out, refused.Status
		}
		return out, 200
	}
	create := func(token string, players int) reply {
		return h.gl("CreateGameSession", map[string]any{"FleetId": fleet, "Location": "custom-lab", "MaximumPlayerSessionCount": players, "IdempotencyToken": token,
			"Name": "it's " + token, "GameProperties": []any{map[string]any{"Key": "map", "Value": token}}})
	}
	session := func(r reply) map[string]any {
		t.Helper()
		expect(t, r, 200, "")
		return r.body["GameSession"].(map[string]any)
	}
	h.policy.deny["gamelift:CreateGameSession *"] = true
	expect(t, create("one", 2), 403, "AccessDeniedException")
	delete(h.policy.deny, "gamelift:CreateGameSession *")
	expect(t, create("one", 2), 400, "FleetCapacityExceededException")

	for _, process := range []string{"p1", "p2"} {
		if out, status := report(process, "ProcessReady", 7777, ""); status != 200 || out.Location != "custom-lab" || out.GameSessionID != "" {
			t.Fatalf("ready %d %+v", status, out)
		}
	}
	started := session(create("one", 2))
	id := started["GameSessionId"].(string)
	if _, connected := started["IpAddress"]; id != "arn:aws:gamelift:us-east-1::gamesession/"+fleet+"/custom-lab/one" || started["Status"] != "ACTIVATING" || connected {
		t.Fatalf("created %v", started)
	}
	named := map[string]any{"GameSessionId": id}
	expect(t, h.gl("CreatePlayerSession", map[string]any{"GameSessionId": id, "PlayerId": "ann"}), 400, "InvalidGameSessionStatusException")
	if out, status := report("p1", "ActivateGameSession", 0, ""); status != 200 || out.GameSessionStatus != "ACTIVE" {
		t.Fatalf("activated %d %+v", status, out)
	}
	// A repeated token answers the same session as it is now, and takes no process.
	if again := session(create("one", 2)); again["Status"] != "ACTIVE" || again["IpAddress"] != "192.0.2.10" || again["Port"] != json.Number("7777") {
		t.Fatalf("replay %v", again)
	}
	expect(t, create("one", 3), 400, "IdempotentParameterMismatchException")
	second := session(create("two", 0))["GameSessionId"]
	expect(t, create("three", 2), 400, "FleetCapacityExceededException")
	if _, status := report("p2", "ActivateGameSession", 0, ""); status != 200 {
		t.Fatal(status)
	}

	joined := h.gl("CreatePlayerSessions", map[string]any{"GameSessionId": id, "PlayerIds": []any{"ann", "bob"}, "PlayerDataMap": map[string]any{"ann": "blue"}})
	expect(t, joined, 200, "")
	ann := joined.body["PlayerSessions"].([]any)[0].(map[string]any)
	if ann["Status"] != "RESERVED" || ann["PlayerData"] != "blue" || ann["Port"] != json.Number("7777") {
		t.Fatalf("reserved %v", ann)
	}
	expect(t, h.gl("CreatePlayerSession", map[string]any{"GameSessionId": id, "PlayerId": "cat"}), 400, "GameSessionFullException")
	player := ann["PlayerSessionId"].(string)
	if out, status := report("p1", "AcceptPlayerSession", 0, player); status != 200 || out.PlayerSessionStatus != "ACTIVE" {
		t.Fatalf("accepted %d %+v", status, out)
	}
	if _, status := report("p2", "RemovePlayerSession", 0, player); status != 404 {
		t.Fatalf("another process removed the player: %d", status)
	}
	h.now = h.now.Add(glReservation) // bob never connected, which frees the slot
	if timed := h.gl("DescribePlayerSessions", map[string]any{"GameSessionId": id, "PlayerSessionStatusFilter": "TIMEDOUT"}); len(timed.body["PlayerSessions"].([]any)) != 1 {
		t.Fatal(timed.raw)
	}
	for expression, want := range map[string][]any{
		"": {second, id}, "hasAvailablePlayerSessions=true AND playerSessionCount >= 1": {id}, `gameSessionName = 'it\'s two'`: {second},
		"NOT (gameSessionProperties.map = 'one' OR maximumSessions>5)": {second}, "gameSessionProperties.mode <> 'x' AND maximumSessions < 1 OR playerSessionCount=1": {second, id},
	} {
		input := map[string]any{"FleetId": fleet, "SortExpression": "gameSessionProperties.map DESC"}
		if expression != "" {
			input["FilterExpression"] = expression
		}
		found := h.gl("SearchGameSessions", input)
		expect(t, found, 200, "")
		got := found.body["GameSessions"].([]any)
		for i := range got {
			got[i] = got[i].(map[string]any)["GameSessionId"]
		}
		if a, b := jsonText(got), jsonText(want); a != b {
			t.Fatalf("search %q: %s, want %s", expression, a, b)
		}
	}
	expect(t, h.gl("SearchGameSessions", map[string]any{"FleetId": fleet, "FilterExpression": "gameSessionName > 'a'"}), 400, "InvalidRequestException")
	expect(t, h.gl("UpdateGameSession", map[string]any{"GameSessionId": id, "ProtectionPolicy": "FullProtection", "GameProperties": []any{map[string]any{"Key": "map", "Value": "sea"}}}), 200, "")
	detail := lookupPath(h.gl("DescribeGameSessionDetails", named).body, "GameSessionDetails").([]any)[0].(map[string]any)
	if detail["ProtectionPolicy"] != "FullProtection" || jsonText(lookupPath(detail, "GameSession.GameProperties")) != `[{"Key":"map","Value":"sea"}]` {
		t.Fatalf("updated %v", detail)
	}

	expect(t, h.gl("TerminateGameSession", map[string]any{"GameSessionId": id, "TerminationMode": "FORCE_TERMINATE"}), 400, "InvalidRequestException")
	if ending := session(h.gl("TerminateGameSession", map[string]any{"GameSessionId": id, "TerminationMode": "TRIGGER_ON_PROCESS_TERMINATE"})); ending["Status"] != "TERMINATING" || ending["TerminationTime"] != nil {
		t.Fatalf("terminating %v", ending)
	}
	if out, status := report("p1", "ProcessEnding", 0, ""); status != 200 || out.GameSessionStatus != "TERMINATED" {
		t.Fatalf("ended %d %+v", status, out)
	}
	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": fleet, "ComputeName": "box"}), 200, "") // ends p2
	over := h.gl("DescribeGameSessions", map[string]any{"FleetId": fleet, "StatusFilter": "TERMINATED"}).body["GameSessions"].([]any)
	if len(over) != 2 || over[0].(map[string]any)["StatusReason"] != "TRIGGERED_ON_PROCESS_TERMINATE" || over[1].(map[string]any)["StatusReason"] != nil {
		t.Fatalf("terminated %v", over)
	}
	if left := h.gl("DescribePlayerSessions", map[string]any{"PlayerId": "ann"}); lookupPath(left.body, "PlayerSessions").([]any)[0].(map[string]any)["Status"] != "COMPLETED" {
		t.Fatal(left.raw)
	}
	h.now = h.now.Add(30 * 24 * time.Hour)
	expect(t, h.gl("DescribeGameSessions", named), 400, "NotFoundException")
	// The token is free again, and a fleet takes its open sessions with it.
	expect(t, h.gl("RegisterCompute", box), 200, "")
	if _, status := report("p1", "ProcessReady", 7778, ""); status != 200 || session(create("one", 9))["Status"] != "ACTIVATING" {
		t.Fatal(status)
	}
	expect(t, h.gl("DeleteFleet", map[string]any{"FleetId": fleet}), 200, "")
	if n := h.count("SELECT (SELECT count(*) FROM aws_gamelift_sessions)+(SELECT count(*) FROM aws_gamelift_processes)+(SELECT count(*) FROM aws_gamelift_player_sessions)"); n != 0 {
		t.Fatalf("%d rows outlived their fleet", n)
	}
}
