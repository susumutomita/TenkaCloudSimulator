package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
)

// Player sessions, and the reports of game server processes that move game
// sessions and player sessions on (see gameLiftSessionSchema).

// --- Player sessions --------------------------------------------------------

// glPlayers reads the player sessions p that where selects, as they are at the
// engine clock, with the connection of their game session s.
func (q *request) glPlayers(db querier, where string, args ...any) ([]row, error) {
	now := q.now()
	rows, err := db.Query("SELECT p.seq, p.id, p.document, "+glPlayerStatus+`, p.created_ms, coalesce(p.ended_ms, p.created_ms+?), s.fleet_id, s.location, s.id, s.connection
 FROM aws_gamelift_player_sessions p JOIN aws_gamelift_sessions s ON s.seq=p.session WHERE `+glRetained+" AND "+where+" ORDER BY p.seq",
		append([]any{now.Add(-glReservation).UnixMilli(), glReservation.Milliseconds(), q.region, now.Add(-glRetention).UnixMilli()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	players := []row{}
	for rows.Next() {
		var document, status, fleet, location, session, connection string
		var created, ended int64
		r := row{}
		if err := rows.Scan(&r.Seq, &r.ID, &document, &status, &created, &ended, &fleet, &location, &session, &connection); err != nil {
			return nil, err
		}
		r.Document = map[string]any{"PlayerSessionId": r.ID, "Status": status, "CreationTime": glTime(created), "FleetId": fleet, "FleetArn": q.glARN("fleet", fleet),
			"GameSessionId": q.glSessionARN(fleet, location, session)}
		if status == "COMPLETED" || status == "TIMEDOUT" {
			r.Document["TerminationTime"] = glTime(ended)
		}
		if err := glMerge(r.Document, document, connection); err != nil {
			return nil, err
		}
		players = append(players, r)
	}
	return players, rows.Err()
}

// gameLiftCreatePlayerSessions serves CreatePlayerSession and
// CreatePlayerSessions: it reserves a slot for every player or for none.
func gameLiftCreatePlayerSessions(q *request) (map[string]any, error) {
	ids, many := q.input["PlayerIds"].([]any)
	data, _ := q.input["PlayerDataMap"].(map[string]any)
	if !many {
		ids, data = []any{q.input["PlayerId"]}, map[string]any{}
		if text, ok := q.input["PlayerData"]; ok {
			data[dataText(q.input["PlayerId"])] = text
		}
	}
	seen := map[any]bool{}
	for _, id := range ids {
		if err := glText("PlayerId", id); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, Failure("InvalidRequestException", fmt.Sprintf("PlayerIds must be unique; %v is listed twice.", id))
		}
		seen[id] = true
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var created []row
	err := q.commit(func(tx *sql.Tx) error {
		session, err := q.glSessionTarget(tx)
		if err != nil {
			return err
		}
		if status, policy := session.Document["Status"], session.Document["PlayerSessionCreationPolicy"]; status != "ACTIVE" || policy != "ACCEPT_ALL" {
			return glSessionState("The game session is %s with the player session creation policy %s; it must be ACTIVE and ACCEPT_ALL.", status, policy)
		}
		if held, _ := Number(session.Document["CurrentPlayerSessionCount"]); held+float64(len(ids)) > glCapacity(session) {
			return &fault{kind: "limit", code: "GameSessionFullException", message: fmt.Sprintf("The game session has %g of %g player slots taken.", held, glCapacity(session))}
		}
		var kept int
		if err := tx.QueryRow("SELECT count(*) FROM aws_gamelift_player_sessions WHERE session=?", session.Seq).Scan(&kept); err != nil {
			return err
		}
		if kept+len(ids) > glPlayerSessionLimit {
			return Failure("InvalidRequestException", fmt.Sprintf("The simulator keeps at most %d player sessions per game session, including ended ones.", glPlayerSessionLimit))
		}
		for _, player := range ids {
			id, err := newID("uuid", "")
			if err != nil {
				return err
			}
			document := map[string]any{"PlayerId": player}
			if text, ok := data[dataText(player)]; ok {
				document["PlayerData"] = text
			}
			encoded, err := json.Marshal(document)
			if err != nil {
				return err
			}
			if err := exactlyOne(tx.Exec("INSERT INTO aws_gamelift_player_sessions(session, id, document, created_ms) VALUES(?,?,?,?)", session.Seq, "psess-"+id, string(encoded), q.now().UnixMilli())); err != nil {
				return err
			}
		}
		if created, err = q.glPlayers(tx, "s.seq=?", session.Seq); err == nil {
			created = created[len(created)-len(ids):]
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if !many {
		return q.glOutput(map[string]any{"PlayerSession": created[0].Document}), nil
	}
	documents := []any{}
	for _, player := range created {
		documents = append(documents, player.Document)
	}
	return q.glOutput(map[string]any{"PlayerSessions": documents}), nil
}

func gameLiftDescribePlayerSessions(q *request) (map[string]any, error) {
	if err := glOnly(q.input, "GameSessionId", "PlayerId", "PlayerSessionId"); err != nil {
		return nil, err
	}
	// The status filter has no effect beside a player or player session ID.
	status, filtered := q.input["PlayerSessionStatusFilter"].(string)
	if filtered && !slices.Contains([]string{"RESERVED", "ACTIVE", "COMPLETED", "TIMEDOUT"}, status) {
		return nil, Failure("InvalidRequestException", "PlayerSessionStatusFilter must be RESERVED, ACTIVE, COMPLETED or TIMEDOUT.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	where, value := "json_extract(p.document,'$.PlayerId')=?", q.input["PlayerId"]
	if id, ok := q.input["PlayerSessionId"]; ok {
		where, value = "p.id=?", id
		// Limit and NextToken are ignored, as documented.
		delete(q.input, "NextToken")
	}
	if _, ok := q.input["GameSessionId"]; ok {
		session, err := q.glSessionTarget(q.e.store.db)
		if err != nil {
			return nil, err
		}
		where, value = "s.seq=?", session.Seq
	} else {
		filtered = false
	}
	players, err := q.glPlayers(q.e.store.db, where, value)
	if err != nil {
		return nil, err
	}
	if id, ok := q.input["PlayerSessionId"].(string); ok && len(players) == 0 {
		return nil, glNotFound("Player session", id)
	}
	players = slices.DeleteFunc(players, func(r row) bool { return filtered && r.Document["Status"] != status })
	return q.glPaged("PlayerSessions", players, func(r row) any { return r.Document })
}

// --- Reports of game server processes ---------------------------------------

// GameLiftReport is what a game server process of a registered compute tells
// Amazon GameLift Servers through the server SDK. Action is the name of the
// server SDK action. ProcessReady carries the port players connect to, and
// AcceptPlayerSession and RemovePlayerSession the player session.
type GameLiftReport struct {
	Region          string `json:"region"`
	FleetID         string `json:"fleetId"`
	ComputeName     string `json:"computeName"`
	ProcessID       string `json:"processId"`
	Action          string `json:"action"`
	Port            int64  `json:"port"`
	PlayerSessionID string `json:"playerSessionId"`
}

// GameLiftProcess is a reported process after a report, with the game session
// it hosts or, after ProcessEnding, hosted.
type GameLiftProcess struct {
	ProcessID           string `json:"processId"`
	Location            string `json:"location"`
	GameSessionID       string `json:"gameSessionId,omitempty"`
	GameSessionStatus   string `json:"gameSessionStatus,omitempty"`
	PlayerSessionStatus string `json:"playerSessionStatus,omitempty"`
}

// glProcessID bounds a process ID; the server SDK documents only an example
// (PID1234).
var glProcessID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// GameLiftServerReport takes the report of a synthetic game server process. It
// is the simulator operator's stand-in for the server SDK, not an AWS API; the
// server exposes it to the operator only.
func (e *Engine) GameLiftServerReport(ctx context.Context, report GameLiftReport) (GameLiftProcess, error) {
	out := GameLiftProcess{ProcessID: report.ProcessID}
	player := report.Action == "AcceptPlayerSession" || report.Action == "RemovePlayerSession"
	switch {
	case !slices.Contains([]string{"ProcessReady", "ActivateGameSession", "AcceptPlayerSession", "RemovePlayerSession", "ProcessEnding"}, report.Action):
		return out, controlRefusal(http.StatusBadRequest, "action must be ProcessReady, ActivateGameSession, AcceptPlayerSession, RemovePlayerSession or ProcessEnding.")
	case !glProcessID.MatchString(report.ProcessID):
		return out, controlRefusal(http.StatusBadRequest, "processId must be 1 to 128 letters, digits, dots, underscores, colons or hyphens.")
	case (report.Action == "ProcessReady") != (report.Port != 0) || report.Port < 0 || report.Port > 60000:
		return out, controlRefusal(http.StatusBadRequest, "ProcessReady, and no other action, takes a port of 1 to 60000.")
	case player != (report.PlayerSessionID != ""):
		return out, controlRefusal(http.StatusBadRequest, "AcceptPlayerSession and RemovePlayerSession, and no other action, take a playerSessionId.")
	}
	q, err := e.operatorRequest(ctx, glModel, report.Region)
	if err != nil {
		return out, err
	}
	return out, operatorRefusal(q.commit(func(tx *sql.Tx) error { return q.glReport(tx, report, &out) }))
}

func (q *request) glReport(tx *sql.Tx, report GameLiftReport, out *GameLiftProcess) error {
	c, err := glScanCompute(tx.QueryRow("SELECT "+glComputeColumns+" FROM aws_gamelift_computes WHERE region=? AND fleet_id=? AND name=?", q.region, report.FleetID, report.ComputeName))
	if errors.Is(err, sql.ErrNoRows) {
		return glNotFound("Compute", report.ComputeName+" of fleet "+report.FleetID)
	}
	if err != nil {
		return err
	}
	out.Location = c.location
	var process, port int64
	err = tx.QueryRow("SELECT seq, port FROM aws_gamelift_processes WHERE compute=? AND process_id=?", c.seq, report.ProcessID).Scan(&process, &port)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if report.Action == "ProcessReady" {
		var running int
		if err == nil {
			return controlRefusal(http.StatusConflict, "The process %s already called ProcessReady; a process calls it once.", report.ProcessID)
		}
		if err := tx.QueryRow("SELECT count(*) FROM aws_gamelift_processes WHERE compute=?", c.seq).Scan(&running); err != nil {
			return err
		}
		if running >= glProcessesPerCompute {
			return controlRefusal(http.StatusConflict, "A compute runs at most %d game server processes.", glProcessesPerCompute)
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_gamelift_processes(compute, process_id, port) VALUES(?,?,?)", c.seq, report.ProcessID, report.Port))
	}
	if err != nil {
		return glNotFound("Process", report.ProcessID+" of compute "+c.name)
	}
	hosted, err := q.glSessions(tx, "s.process=?", process)
	if err != nil {
		return err
	}
	if report.Action == "ProcessEnding" {
		if err := q.glEndProcesses(tx, "seq=?", process); err != nil || len(hosted) == 0 {
			return err
		}
	} else if len(hosted) == 0 {
		return controlRefusal(http.StatusConflict, "The process %s hosts no game session.", report.ProcessID)
	}
	session, now := hosted[0], q.now().UnixMilli()
	switch status := session.Document["Status"]; {
	case report.Action == "ActivateGameSession" && status == "ACTIVATING":
		connection := map[string]any{"IpAddress": c.ip, "Port": port}
		if c.dns != "" {
			connection["DnsName"] = c.dns
		}
		text, err := json.Marshal(connection)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_gamelift_sessions SET connection=? WHERE seq=?", string(text), session.Seq)); err != nil {
			return err
		}
	case report.Action == "ActivateGameSession" || report.Action == "AcceptPlayerSession" && status != "ACTIVE":
		return controlRefusal(http.StatusConflict, "The game session is %s; %s does not apply to it.", status, report.Action)
	}
	if report.PlayerSessionID != "" {
		players, err := q.glPlayers(tx, "s.seq=? AND p.id=?", session.Seq, report.PlayerSessionID)
		if err != nil {
			return err
		}
		if len(players) == 0 {
			return glNotFound("Player session", report.PlayerSessionID)
		}
		column, from, to := "accepted_ms", "RESERVED", "ACTIVE"
		if report.Action == "RemovePlayerSession" {
			column, from, to = "ended_ms", "ACTIVE", "COMPLETED"
		}
		if status := players[0].Document["Status"]; status != from {
			return controlRefusal(http.StatusConflict, "The player session is %s; %s needs a %s one.", status, report.Action, from)
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_gamelift_player_sessions SET "+column+"=? WHERE id=?", now, report.PlayerSessionID)); err != nil {
			return err
		}
		out.PlayerSessionStatus = to
	}
	after, err := q.glSessions(tx, "s.seq=?", session.Seq)
	if err == nil {
		out.GameSessionID, out.GameSessionStatus = after[0].ID, dataText(after[0].Document["Status"])
	}
	return err
}

// glEndProcesses ends the processes that where selects. The game sessions they
// hosted are TERMINATED, and the players connected to them are disconnected.
func (q *request) glEndProcesses(tx *sql.Tx, where string, args ...any) error {
	ended := append([]any{q.now().UnixMilli()}, args...)
	processes := "(SELECT seq FROM aws_gamelift_processes WHERE " + where + ")"
	if _, err := tx.Exec("UPDATE aws_gamelift_player_sessions SET ended_ms=? WHERE accepted_ms IS NOT NULL AND ended_ms IS NULL AND session IN (SELECT seq FROM aws_gamelift_sessions WHERE process IN "+processes+")", ended...); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE aws_gamelift_sessions SET ended_ms=?, process=NULL WHERE process IN "+processes, ended...); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_gamelift_processes WHERE "+where, args...)
	return err
}
