package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Satellites and ground stations are not created through the AWS Ground
// Station API. The simulator has none of its own: they are synthetic records
// of a file the operator names at start-up. A contact is a stored reservation.
// No antenna exists, so a contact never becomes a pass.

const (
	// Default service quotas: https://docs.aws.amazon.com/general/latest/gr/gs.html
	gsLeadTime         = 7 * 24 * time.Hour
	gsContactDuration  = 20 * time.Minute
	gsScheduled        = 100
	gsScheduledMinutes = 1000 * time.Minute

	gsNoAntenna = "The simulator has no antenna. No satellite was contacted and no data was transferred, so the contact failed at its start time."
)

// GroundStationData is the validated content of the operator's file.
type GroundStationData struct{ stations, satellites []map[string]any }

func groundStationSatellites(cfg *Config) []map[string]any {
	if cfg.GroundStation == nil {
		return nil
	}
	return cfg.GroundStation.satellites
}

func groundStationStations(cfg *Config) []map[string]any {
	if cfg.GroundStation == nil {
		return nil
	}
	return cfg.GroundStation.stations
}

// LoadGroundStationData reads and validates the operator's file. A file with
// any invalid content is refused whole: nothing is loaded from it.
func LoadGroundStationData(path string) (*GroundStationData, error) {
	document, err := readOperatorDocument("Ground Station data file", path)
	if err != nil {
		return nil, err
	}
	data, err := parseGroundStationData(document)
	if err != nil {
		return nil, fmt.Errorf("Ground Station data file: %w", err)
	}
	return data, nil
}

func parseGroundStationData(document map[string]any) (*GroundStationData, error) {
	model, err := loadModel("groundstation")
	if err != nil {
		return nil, err
	}
	data := &GroundStationData{}
	if data.stations, err = operatorRecords(model, document, "groundStations", "GroundStationData", "groundStationId", "groundStationName", "region"); err != nil {
		return nil, err
	}
	if data.satellites, err = operatorRecords(model, document, "satellites", "SatelliteListItem", "satelliteId", "noradSatelliteID", "groundStations"); err != nil {
		return nil, err
	}
	if len(document) != 0 {
		return nil, errors.New("the only members of the file are groundStations and satellites (names are exact and case-sensitive)")
	}
	stations, names := map[any]map[string]any{}, map[any]bool{}
	for _, station := range data.stations {
		if name := station["groundStationName"]; names[name] {
			return nil, fmt.Errorf("two ground stations are named %v", name)
		}
		names[station["groundStationName"]] = true
		stations[station["groundStationId"]] = station
		station["satelliteIds"] = []any{}
	}
	for _, satellite := range data.satellites {
		id := satellite["satelliteId"]
		for _, name := range satellite["groundStations"].([]any) {
			station := stations[name]
			if station == nil {
				return nil, fmt.Errorf("satellite %v names the ground station %v, which the file does not list", id, name)
			}
			onboarded := station["satelliteIds"].([]any)
			if slices.Contains(onboarded, id) {
				return nil, fmt.Errorf("satellite %v names the ground station %v twice", id, name)
			}
			station["satelliteIds"] = append(onboarded, id)
		}
	}
	return data, nil
}

// groundStationOnboarded selects the ground stations of one satellite.
func groundStationOnboarded(input, station map[string]any) bool {
	satellite, given := input["satelliteId"]
	return !given || slices.Contains(station["satelliteIds"].([]any), satellite)
}

func gsTime(document map[string]any, member string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, dataText(document[member]))
	return t
}

// groundStationContactAt ends a contact that reaches its start time: the
// service has no antenna to serve it, which AWS_FAILED reports. FAILED would
// blame the caller's resource configuration.
func groundStationContactAt(contact map[string]any, now time.Time) {
	if contact["contactStatus"] == "SCHEDULED" && !now.Before(gsTime(contact, "startTime")) {
		contact["contactStatus"], contact["errorMessage"] = "AWS_FAILED", gsNoAntenna
	}
}

func groundStationReservation(input map[string]any) error {
	start, _ := input["startTime"].(time.Time)
	end, _ := input["endTime"].(time.Time)
	switch {
	case input["trackingOverrides"] != nil:
		return invalid("trackingOverrides names an ephemeris, and the simulator serves no ephemerides.")
	case input["satelliteArn"] == nil:
		return invalid("satelliteArn is required, because the simulator serves no azimuth elevation ephemeris to track instead.")
	case !end.After(start) || end.Sub(start) > gsContactDuration:
		return invalid("endTime must follow startTime by at most %v.", gsContactDuration)
	}
	return nil
}

// groundStationReserve admits a contact in the transaction that stores it.
func groundStationReserve(q *request, tx *sql.Tx, r *row) error {
	start, end := gsTime(r.Document, "startTime"), gsTime(r.Document, "endTime")
	if now := q.now(); !start.After(now) || start.After(now.Add(gsLeadTime)) {
		return invalid("startTime must be in the future and at most 7 days ahead.")
	}
	missing := func(member string) error {
		return &fault{kind: "notfound", message: fmt.Sprintf("The %s %v does not exist.", member, r.Document[member])}
	}
	profile, err := findARN(tx, r.Service, dataText(r.Document["missionProfileArn"]))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (profile.Kind != "missionProfile" || profile.Region != r.Region) {
		return missing("missionProfileArn")
	}
	if err != nil {
		return err
	}
	satellite, err := suppliedRow(q.current(q.b.spec.resource("satellite"), nil), func(s row) bool { return s.ARN == r.Document["satelliteArn"] })
	if err != nil {
		return missing("satelliteArn")
	}
	station, err := suppliedRow(q.current(q.b.spec.resource("groundStation"), nil), func(s row) bool { return s.Name == r.Document["groundStation"] })
	if err != nil {
		return missing("groundStation")
	}
	if !groundStationOnboarded(map[string]any{"satelliteId": satellite.ID}, station.Document) {
		return invalid("The satellite is not on-boarded to the ground station %s.", station.Name)
	}
	contacts, err := list(tx, r.Service, r.Region, r.Kind, "")
	if err != nil {
		return err
	}
	scheduled, reserved := 1, end.Sub(start)
	for _, other := range q.current(q.resource(), contacts) {
		if other.Document["contactStatus"] == "SCHEDULED" {
			scheduled++
			reserved += gsTime(other.Document, "endTime").Sub(gsTime(other.Document, "startTime"))
		}
	}
	if scheduled > gsScheduled || reserved > gsScheduledMinutes {
		return &fault{kind: "limit", message: "At most 100 contacts and 1,000 minutes can be scheduled in a Region."}
	}
	return nil
}

// groundStationCancelable refuses to leave a terminal state, as the contact
// lifecycle of the user guide does.
func groundStationCancelable(contact, _ map[string]any) error {
	if status := contact["contactStatus"]; status != "SCHEDULED" {
		return invalid("A contact in the status %v cannot be cancelled.", status)
	}
	return nil
}

func groundStationContactQuery(input map[string]any) error {
	statuses, _ := input["statusList"].([]any)
	if len(statuses) == 0 || slices.Contains(statuses, any("AVAILABLE")) {
		return invalid("statusList must name a status other than AVAILABLE. The simulator computes no satellite trajectory, so it knows no available contacts.")
	}
	return nil
}

// groundStationContactListed selects the contacts in one of the statuses that
// lie within the requested time range.
func groundStationContactListed(input, contact map[string]any) bool {
	statuses, _ := input["statusList"].([]any)
	from, _ := input["startTime"].(time.Time)
	to, _ := input["endTime"].(time.Time)
	return slices.Contains(statuses, contact["contactStatus"]) && !gsTime(contact, "startTime").Before(from) && !gsTime(contact, "endTime").After(to)
}
