package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Game sessions and player sessions of Anywhere fleets. In Amazon GameLift
// Servers a game server process on a registered compute hosts one game session
// and tells the service about it through the server SDK. The simulator runs no
// such process and serves no server SDK endpoint: the simulator operator
// reports what a process would say (GameLiftReport), and nothing else makes a
// session ACTIVE or a player connected.
//
// No status is stored. It follows from what was reported and when, and the
// constraints keep an open session on exactly one live process: a process
// cannot leave while it hosts a session, and an ended session has none.
const gameLiftSessionSchema = `
CREATE TABLE IF NOT EXISTS aws_gamelift_processes(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 compute INTEGER NOT NULL REFERENCES aws_gamelift_computes(seq),
 process_id TEXT NOT NULL, port INTEGER NOT NULL,
 UNIQUE(compute, process_id));
CREATE TABLE IF NOT EXISTS aws_gamelift_sessions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, fleet_id TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL,
 process INTEGER UNIQUE REFERENCES aws_gamelift_processes(seq),
 request TEXT NOT NULL, document TEXT NOT NULL, connection TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL, terminating_ms INTEGER, ended_ms INTEGER,
 UNIQUE(region, fleet_id, id), CHECK((process IS NULL) = (ended_ms IS NOT NULL)));
CREATE TABLE IF NOT EXISTS aws_gamelift_player_sessions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 session INTEGER NOT NULL REFERENCES aws_gamelift_sessions(seq) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE, document TEXT NOT NULL,
 created_ms INTEGER NOT NULL, accepted_ms INTEGER, ended_ms INTEGER,
 CHECK(ended_ms IS NULL OR accepted_ms IS NOT NULL));
CREATE INDEX IF NOT EXISTS aws_gamelift_player_sessions_session ON aws_gamelift_player_sessions(session);`

const (
	// AWS General Reference quotas: "Player sessions per game session" and
	// "Player session timeout". RuntimeConfiguration limits an instance to 50
	// concurrent processes; the simulator applies that to a compute.
	glPlayersPerSession   = 200
	glReservation         = 60 * time.Second
	glProcessesPerCompute = 50
	// "Amazon GameLift Servers retains a game session resource for 30 days
	// after the game session ends", and its player sessions with it.
	glRetention = 30 * 24 * time.Hour
	// Simulator bounds on what is kept, including ended sessions.
	glSessionLimit       = 1000 // game sessions per Region
	glPlayerSessionLimit = 1000 // player sessions per game session

	// glPlayerStatus derives the status of player session p; its parameter is
	// the time before which an unanswered reservation has timed out.
	glPlayerStatus = `CASE WHEN p.ended_ms IS NOT NULL THEN 'COMPLETED' WHEN p.accepted_ms IS NOT NULL THEN 'ACTIVE'
 WHEN p.created_ms>? THEN 'RESERVED' ELSE 'TIMEDOUT' END`
	// glRetained selects game sessions s of a Region that are still kept.
	glRetained = "s.region=? AND (s.ended_ms IS NULL OR s.ended_ms>?)"
)

// glSessionMembers are the members of a game session that are stored as given.
// ProtectionPolicy belongs to GameSessionDetail; it is stored with them.
var glSessionMembers = []string{"Name", "MaximumPlayerSessionCount", "GameProperties", "GameSessionData", "CreatorId", "PlayerSessionCreationPolicy", "ProtectionPolicy"}

func glSessionState(message string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidGameSessionStatusException", message: fmt.Sprintf(message, args...)}
}

// glSessionARN is the documented identifier of a session in a remote or custom
// location: arn:aws:gamelift:REGION::gamesession/FLEET/LOCATION/ID.
func (q *request) glSessionARN(path ...string) string {
	return "arn:aws:gamelift:" + q.region + "::gamesession/" + strings.Join(path, "/")
}

func glTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// glMerge adds the members of stored JSON objects to a document.
func glMerge(document map[string]any, stored ...string) error {
	for _, text := range stored {
		members, err := decodeJSONObject([]byte(text))
		if err != nil {
			return err
		}
		maps.Copy(document, members)
	}
	return nil
}

// glSessions reads the kept game sessions s that where selects, as they are at
// the engine clock. The documents also carry the attributes only a search uses.
func (q *request) glSessions(db querier, where string, args ...any) ([]row, error) {
	now := q.now()
	rows, err := db.Query(`SELECT s.seq, s.fleet_id, s.location, s.id, s.document, s.connection, s.created_ms, s.terminating_ms, s.ended_ms,
 (SELECT count(*) FROM aws_gamelift_player_sessions p WHERE p.session=s.seq AND `+glPlayerStatus+` IN ('RESERVED','ACTIVE'))
 FROM aws_gamelift_sessions s WHERE `+glRetained+" AND "+where+" ORDER BY s.seq",
		append([]any{now.Add(-glReservation).UnixMilli(), q.region, now.Add(-glRetention).UnixMilli()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []row{}
	for rows.Next() {
		var fleet, location, id, document, connection string
		var created, players int64
		var terminating, ended sql.NullInt64
		r := row{}
		if err := rows.Scan(&r.Seq, &fleet, &location, &id, &document, &connection, &created, &terminating, &ended, &players); err != nil {
			return nil, err
		}
		r.ID = q.glSessionARN(fleet, location, id)
		r.Document = map[string]any{"GameSessionId": r.ID, "FleetId": fleet, "FleetArn": q.glARN("fleet", fleet), "Location": location,
			"CreationTime": glTime(created), "creationTimeMillis": created, "CurrentPlayerSessionCount": players, "Status": "ACTIVATING"}
		if err := glMerge(r.Document, document, connection); err != nil {
			return nil, err
		}
		if connection != "" {
			r.Document["Status"] = "ACTIVE"
		}
		if terminating.Valid {
			r.Document["Status"] = "TERMINATING"
		}
		if ended.Valid {
			r.Document["Status"], r.Document["TerminationTime"] = "TERMINATED", glTime(ended.Int64)
			if terminating.Valid {
				r.Document["StatusReason"] = "TRIGGERED_ON_PROCESS_TERMINATE"
			}
		}
		r.Document["hasAvailablePlayerSessions"] = float64(players) < glCapacity(r)
		sessions = append(sessions, r)
	}
	return sessions, rows.Err()
}

func glCapacity(session row) float64 {
	n, _ := Number(session.Document["MaximumPlayerSessionCount"])
	return n
}

// glSessionTarget reads the game session that GameSessionId names.
func (q *request) glSessionTarget(db querier) (row, error) {
	arn := dataText(q.input["GameSessionId"])
	path, ok := strings.CutPrefix(arn, q.glSessionARN())
	if part := strings.Split(path, "/"); ok && len(part) == 3 {
		found, err := q.glSessions(db, "s.fleet_id=? AND s.location=? AND s.id=?", part[0], part[1], part[2])
		if err != nil {
			return row{}, err
		}
		if len(found) == 1 {
			return found[0], nil
		}
	}
	return row{}, glNotFound("Game session", arn)
}

// glSessionFleet reads the fleet that FleetId or AliasId names. Every stored
// alias is terminal, which the service answers with the alias's own message.
func (q *request) glSessionFleet(db querier) (row, error) {
	kind, member, what := "fleet", "FleetId", "Fleet"
	if _, ok := q.input[member]; !ok {
		kind, member, what = "alias", "AliasId", "Alias"
	}
	value := dataText(q.input[member])
	id, _, ok := q.glIdentity(kind, value)
	if !ok {
		return row{}, glNotFound(what, value)
	}
	r, err := q.glRead(db, kind, id, what)
	if err != nil || kind == "fleet" {
		return r, err
	}
	message := dataText(lookupPath(r.Document, "RoutingStrategy.Message"))
	if message == "" {
		message = "The alias " + id + " has a terminal routing strategy."
	}
	return row{}, &fault{kind: "conflict", code: "TerminalRoutingStrategyException", message: message}
}

// glOnly requires exactly one of the members in a request.
func glOnly(input map[string]any, members ...string) error {
	named := slices.DeleteFunc(slices.Clone(members), func(member string) bool { _, ok := input[member]; return !ok })
	if len(named) != 1 {
		return Failure("InvalidRequestException", "Supply exactly one of "+strings.Join(members, ", ")+".")
	}
	return nil
}

// glSessionInput checks the members CreateGameSession and UpdateGameSession share.
func glSessionInput(input map[string]any) error {
	if n, ok := Number(input["MaximumPlayerSessionCount"]); ok && n > glPlayersPerSession {
		return Failure("InvalidRequestException", fmt.Sprintf("MaximumPlayerSessionCount is at most %d.", glPlayersPerSession))
	}
	return glTexts(input, "Name", "CreatorId")
}

// glProperties adds new game properties to stored ones and replaces the values
// of existing keys. No property is ever removed.
func glProperties(document map[string]any, supplied any) error {
	properties, _ := document["GameProperties"].([]any)
	given := map[string]bool{}
	items, _ := supplied.([]any)
	for _, item := range items {
		key := dataText(item.(map[string]any)["Key"])
		if given[key] {
			return Failure("InvalidRequestException", fmt.Sprintf("GameProperties lists the key %q twice.", key))
		}
		given[key] = true
		if at := slices.IndexFunc(properties, func(p any) bool { return p.(map[string]any)["Key"] == key }); at >= 0 {
			properties[at] = item
		} else {
			properties = append(properties, item)
		}
	}
	if len(properties) > 16 {
		return Failure("InvalidRequestException", "A game session has at most 16 game properties.")
	}
	if len(properties) > 0 {
		document["GameProperties"] = properties
	}
	return nil
}

// glStored encodes the members of a session document that are stored.
func glStored(document map[string]any) (string, error) {
	kept := map[string]any{}
	for _, member := range glSessionMembers {
		if value, ok := document[member]; ok {
			kept[member] = stored(value)
		}
	}
	data, err := json.Marshal(kept)
	return string(data), err
}

func gameLiftCreateGameSession(q *request) (map[string]any, error) {
	if err := glOnly(q.input, "FleetId", "AliasId"); err != nil {
		return nil, err
	}
	location, ok := q.input["Location"].(string)
	if !ok {
		return nil, Failure("InvalidRequestException", "Location is required for an Anywhere fleet and must be one of its custom locations.")
	}
	if err := glSessionInput(q.input); err != nil {
		return nil, err
	}
	// GameSessionId is the deprecated name of IdempotencyToken.
	id, token := q.input["IdempotencyToken"].(string)
	if former, ok := q.input["GameSessionId"].(string); ok {
		if token {
			return nil, Failure("InvalidRequestException", "GameSessionId is deprecated; supply only IdempotencyToken.")
		}
		id, token = former, true
	}
	if !token {
		unique, err := newID("uuid", "")
		if err != nil {
			return nil, err
		}
		id = "gsess-" + unique
	}
	document := map[string]any{"PlayerSessionCreationPolicy": "ACCEPT_ALL"}
	for _, member := range []string{"Name", "MaximumPlayerSessionCount", "GameSessionData", "CreatorId"} {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	if err := glProperties(document, q.input["GameProperties"]); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var session row
	err := q.commit(func(tx *sql.Tx) error {
		fleet, err := q.glSessionFleet(tx)
		if err != nil {
			return err
		}
		if !slices.Contains(glFleetLocations(fleet), location) {
			return Failure("InvalidRequestException", fmt.Sprintf("Location %s is not a location of fleet %s.", location, fleet.ID))
		}
		now := q.now()
		// A token is free again 30 days after its game session ended.
		if _, err := tx.Exec("DELETE FROM aws_gamelift_sessions WHERE ended_ms<=?", now.Add(-glRetention).UnixMilli()); err != nil {
			return err
		}
		input := maps.Clone(q.input)
		input["FleetId"] = fleet.ID
		request, previous := fingerprint(input, "IdempotencyToken", "GameSessionId"), ""
		read := func() error {
			found, err := q.glSessions(tx, "s.fleet_id=? AND s.id=?", fleet.ID, id)
			if err == nil {
				session = found[0]
			}
			return err
		}
		switch err := tx.QueryRow("SELECT request FROM aws_gamelift_sessions WHERE region=? AND fleet_id=? AND id=?", q.region, fleet.ID, id).Scan(&previous); {
		case err == nil && previous == request:
			return read()
		case err == nil:
			return &fault{kind: "mismatch", code: "IdempotentParameterMismatchException", message: fmt.Sprintf("A game session with the ID string %s already exists in fleet %s with other parameters.", id, fleet.ID)}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := q.glCreatorLimit(tx, fleet); err != nil {
			return err
		}
		var process int64
		err = tx.QueryRow(`SELECT p.seq FROM aws_gamelift_processes p JOIN aws_gamelift_computes c ON c.seq=p.compute
 WHERE c.region=? AND c.fleet_id=? AND c.location=? AND NOT EXISTS(SELECT 1 FROM aws_gamelift_sessions s WHERE s.process=p.seq) ORDER BY p.seq LIMIT 1`,
			q.region, fleet.ID, location).Scan(&process)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "limit", code: "FleetCapacityExceededException", message: fmt.Sprintf("No game server process in location %s of fleet %s is ready to host a game session. The simulator runs none: the simulator operator reports them.", location, fleet.ID)}
		}
		if err != nil {
			return err
		}
		document["ProtectionPolicy"] = fleet.Document["NewGameSessionProtectionPolicy"]
		text, err := glStored(document)
		if err != nil {
			return err
		}
		var kept, size int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(length(document)),0) FROM aws_gamelift_sessions WHERE region=?", q.region).Scan(&kept, &size); err != nil {
			return err
		}
		if kept >= glSessionLimit || size+len(text) > maxStoredBytes {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The simulator keeps at most %d game sessions and %d MiB of their data per Region, including those that ended in the last 30 days.", glSessionLimit, maxStoredBytes>>20)}
		}
		if _, err := tx.Exec("INSERT INTO aws_gamelift_sessions(region, fleet_id, location, id, process, request, document, created_ms) VALUES(?,?,?,?,?,?,?,?)",
			q.region, fleet.ID, location, id, process, request, text, now.UnixMilli()); err != nil {
			return err
		}
		return read()
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"GameSession": session.Document}), nil
}

// glCreatorLimit applies the fleet's resource creation limit policy, or without
// one the documented limit of one request per CreatorId per second.
func (q *request) glCreatorLimit(tx *sql.Tx, fleet row) error {
	creator, named := q.input["CreatorId"].(string)
	sessions, limited := Number(lookupPath(fleet.Document, "ResourceCreationLimitPolicy.NewGameSessionsPerCreator"))
	minutes, period := Number(lookupPath(fleet.Document, "ResourceCreationLimitPolicy.PolicyPeriodInMinutes"))
	window := time.Duration(minutes) * time.Minute
	if !limited || !period {
		if !named {
			return nil
		}
		sessions, window = 1, time.Second
	}
	if !named {
		return Failure("InvalidRequestException", "CreatorId is required: the fleet has a resource creation limit policy.")
	}
	var created float64
	err := tx.QueryRow("SELECT count(*) FROM aws_gamelift_sessions WHERE region=? AND fleet_id=? AND created_ms>? AND json_extract(document,'$.CreatorId')=?",
		q.region, fleet.ID, q.now().Add(-window).UnixMilli(), creator).Scan(&created)
	if err == nil && created >= sessions {
		err = &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The creator may create at most %g game sessions in fleet %s every %s.", sessions, fleet.ID, window)}
	}
	return err
}

// gameLiftGameSessions serves DescribeGameSessions, DescribeGameSessionDetails
// and SearchGameSessions.
func gameLiftGameSessions(q *request) (map[string]any, error) {
	search := q.op.Name == "SearchGameSessions"
	targets := []string{"FleetId", "AliasId", "GameSessionId"}
	if search {
		targets = targets[:2]
	}
	if err := glOnly(q.input, targets...); err != nil {
		return nil, err
	}
	status, filtered := q.input["StatusFilter"].(string)
	if filtered && !slices.Contains([]string{"ACTIVE", "TERMINATED", "ACTIVATING", "TERMINATING"}, status) {
		return nil, Failure("InvalidRequestException", "StatusFilter must be ACTIVE, TERMINATED, ACTIVATING or TERMINATING.")
	}
	matches, err := glFilter(q.input["FilterExpression"])
	if err != nil {
		return nil, err
	}
	order, err := glOrder(q.input["SortExpression"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if search {
		status, filtered = "ACTIVE", true
	}
	location := dataText(q.input["Location"])
	var sessions []row
	if _, one := q.input["GameSessionId"]; one {
		r, err := q.glSessionTarget(q.e.store.db)
		if err != nil {
			return nil, err
		}
		sessions = []row{r}
	} else {
		fleet, err := q.glSessionFleet(q.e.store.db)
		if err != nil {
			return nil, err
		}
		if location != "" && !slices.Contains(glFleetLocations(fleet), location) {
			return nil, Failure("InvalidRequestException", fmt.Sprintf("Location %s is not a location of fleet %s.", location, fleet.ID))
		}
		if sessions, err = q.glSessions(q.e.store.db, "s.fleet_id=?", fleet.ID); err != nil {
			return nil, err
		}
	}
	sessions = slices.DeleteFunc(sessions, func(r row) bool {
		return location != "" && r.Document["Location"] != location || filtered && r.Document["Status"] != status || !matches(r.Document)
	})
	if order != nil {
		// The position in the sorted result is the page position.
		slices.SortStableFunc(sessions, order)
		for i := range sessions {
			sessions[i].Seq = int64(i + 1)
		}
	}
	member, item := "GameSessions", func(r row) any { return r.Document }
	if q.op.Name == "DescribeGameSessionDetails" {
		member, item = "GameSessionDetails", func(r row) any {
			return map[string]any{"GameSession": r.Document, "ProtectionPolicy": r.Document["ProtectionPolicy"]}
		}
	}
	return q.glPaged(member, sessions, item)
}

// glPaged answers one page of rows; its token is bound to the whole request.
func (q *request) glPaged(member string, rows []row, item func(row) any) (map[string]any, error) {
	page, next, err := q.glPage(rows, fingerprint(q.input, "Limit", "NextToken"))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, r := range page {
		items = append(items, item(r))
	}
	out := map[string]any{member: items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}

// glChangeSession changes the identified game session in one transaction and
// answers the session as it is afterwards.
func (q *request) glChangeSession(change func(*sql.Tx, row) error) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var session row
	err := q.commit(func(tx *sql.Tx) error {
		before, err := q.glSessionTarget(tx)
		if err != nil {
			return err
		}
		if err := change(tx, before); err != nil {
			return err
		}
		session, err = q.glSessionTarget(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"GameSession": session.Document}), nil
}

func gameLiftUpdateGameSession(q *request) (map[string]any, error) {
	if err := glSessionInput(q.input); err != nil {
		return nil, err
	}
	return q.glChangeSession(func(tx *sql.Tx, session row) error {
		if session.Document["Status"] != "ACTIVE" {
			return glSessionState("The game session is %s; only an ACTIVE game session can be updated.", session.Document["Status"])
		}
		for _, member := range []string{"Name", "MaximumPlayerSessionCount", "PlayerSessionCreationPolicy", "ProtectionPolicy"} {
			if value, ok := q.input[member]; ok {
				session.Document[member] = value
			}
		}
		if err := glProperties(session.Document, q.input["GameProperties"]); err != nil {
			return err
		}
		text, err := glStored(session.Document)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_gamelift_sessions SET document=? WHERE seq=?", text, session.Seq))
	})
}

// gameLiftTerminateGameSession asks the hosting process to shut down. The
// session stays TERMINATING until the operator reports that the process ended.
func gameLiftTerminateGameSession(q *request) (map[string]any, error) {
	if q.input["TerminationMode"] == "FORCE_TERMINATE" {
		return nil, Failure("InvalidRequestException", "FORCE_TERMINATE is not available for an Anywhere fleet without the Amazon GameLift Servers Agent; use TRIGGER_ON_PROCESS_TERMINATE.")
	}
	return q.glChangeSession(func(tx *sql.Tx, session row) error {
		if session.Document["Status"] == "TERMINATED" {
			return glSessionState("The game session is already TERMINATED.")
		}
		_, err := tx.Exec("UPDATE aws_gamelift_sessions SET terminating_ms=? WHERE seq=? AND terminating_ms IS NULL", q.now().UnixMilli(), session.Seq)
		return err
	})
}
