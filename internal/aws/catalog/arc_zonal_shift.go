package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Zonal shift of Amazon Application Recovery Controller over the native
// Application Load Balancers. A shift is recorded state with an expiry: the
// local load balancer has one loopback route and no per-zone traffic, so
// nothing is moved. docs/aws-arc.md lists the rules and their sources.
const arcZonalModel = "arc-zonal-shift"

// The status of a shift is never stored: arcShiftSelect derives it from the
// engine clock, so no shift can stay ACTIVE after its expiry. A shift belongs
// to its load balancer and is removed with it.
const arcZonalSchema = `
CREATE TABLE IF NOT EXISTS aws_arc_zonal_shifts(
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 resource TEXT NOT NULL REFERENCES aws_elb_load_balancers(arn) ON DELETE CASCADE,
 away_from TEXT NOT NULL, comment TEXT NOT NULL, started_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL CHECK(expires_ms>started_ms),
 canceled INTEGER NOT NULL DEFAULT 0 CHECK(canceled IN (0,1)));
CREATE INDEX IF NOT EXISTS aws_arc_zonal_shifts_by_resource ON aws_arc_zonal_shifts(resource,seq);`

const (
	// Documented: a zonal shift lasts at most three days (72 hours).
	arcShiftLongest = 72 * time.Hour
	// Simulator choices: the finished shifts kept for one load balancer, the
	// new one included, and the page size when maxResults is omitted.
	arcShiftsKept  = 100
	arcZonalPaging = 100
)

// ZonalResource is one native resource that a zonal shift can name. Seq
// orders the resources of a Region and never changes for one of them; Zones
// are Availability Zone names in order.
type ZonalResource struct {
	Seq       int64
	ARN, Name string
	Zones     []string
}

var zonalShift = &Service{
	Model: arcZonalModel, Title: "Amazon Application Recovery Controller - Zonal Shift", IAMPrefix: "arc-zonal-shift", Issues: []int{242},
	Resources: []*Resource{
		{Kind: "managedResource", Shape: "ManagedResourceSummary", ID: "name", ARN: "arn:{partition}:elasticloadbalancing:{region}:{account}:loadbalancer/app/{name}/{id}",
			ARNMember: "arn", NameMember: "name", IDMember: "arn", Limit: 50},
		// A shift has no ARN of its own: IAM decides on the load balancer.
		{Kind: "zonalShift", Shape: "ZonalShiftSummary", ID: "uuid", ARN: "arn:{partition}:elasticloadbalancing:{region}:{account}:loadbalancer/*",
			IDMember: "zonalShiftId", Limit: arcShiftsKept},
	},
	Ops: []Op{
		{Name: "ListManagedResources", Kind: List, Resource: "managedResource", Described: true, Handle: arcZonalOperation((*request).arcListManaged)},
		{Name: "GetManagedResource", Kind: Read, Resource: "managedResource", Lookup: "resourceIdentifier", Described: true, Handle: arcZonalOperation((*request).arcGetManaged)},
		{Name: "StartZonalShift", Kind: Create, Resource: "zonalShift", Described: true, Handle: arcZonalOperation((*request).arcStartShift)},
		{Name: "ListZonalShifts", Kind: List, Resource: "zonalShift", Described: true, Handle: arcZonalOperation((*request).arcListShifts)},
		{Name: "UpdateZonalShift", Kind: Update, Resource: "zonalShift", Lookup: "zonalShiftId", Fields: []string{"comment", "expiresIn"}, Described: true, Handle: arcZonalOperation((*request).arcUpdateShift)},
		// Not a Delete: a canceled shift stays readable as CANCELED.
		{Name: "CancelZonalShift", Kind: Native, Handle: arcZonalOperation((*request).arcCancelShift)},
	},
	Bounds: []string{
		"A zonal shift is recorded state and moves no traffic: the simulator's Application Load Balancer answers on one loopback route and has no traffic per Availability Zone. appliedStatus APPLIED and an appliedWeights value of 0 therefore say that ARC holds an active shift away from that zone, not that requests avoid it.",
		"The managed resources are the native Application Load Balancers of the Region that were created in subnets. AWS manages an Application Load Balancer only after its attribute zonal_shift.config.enabled is set; the simulator has no load balancer attributes and treats every such load balancer as enabled. Load balancers stored by a release without subnets have no zones and are not managed. Network Load Balancers, Auto Scaling groups and Amazon EKS clusters are not managed.",
		"awayFrom takes an Availability Zone ID of the load balancer. The simulator maps the zones a, b and c of a Region to az1, az2 and az3 (us-east-1a is use1-az1); AWS chooses this mapping for each account. GetManagedResource and ListManagedResources return the IDs.",
		"A shift lasts from 1 minute to 72 hours (expiresIn such as 90m or 2h) and becomes EXPIRED at its expiry on the engine clock, evaluated on every request without a background task. A load balancer has at most one active shift. UpdateZonalShift counts a new expiresIn from the time of the update and needs a comment or an expiresIn. An expired or canceled shift can no longer be updated or canceled.",
		"The simulator keeps the newest 100 shifts of a load balancer and removes them with it. Lists return 100 entries when maxResults is omitted, in creation order. Get, Start, Update and Cancel are authorized on the load balancer ARN, an unknown zonalShiftId on loadbalancer/*, and the lists on *. The arc-zonal-shift condition keys are not evaluated: the local policy language does not support them.",
		"Zonal autoshift, practice runs and the autoshift observer notification return UnknownOperationException with HTTP 501, so autoshifts is always empty and the autoshift and practice run states are DISABLED.",
	},
}

// arcZonalOperation encodes the result of a handler as the official output.
func arcZonalOperation(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		out, err := handle(q)
		if err != nil {
			return nil, err
		}
		enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		projected, _ := enc.project(q.official.Output, out, 0)
		wire, ok := projected.(map[string]any)
		if !ok {
			return nil, errors.New("cannot encode zonal shift output")
		}
		return wire, nil
	}
}

func arcZonalInvalid(reason, format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": reason}}
}

// arcZonalReasons gives the modeled reason for a request that the shared
// decoder refused, by what its message says. The first match counts.
var arcZonalReasons = [][2]string{
	{"Missing required member", "MissingValue"}, {"pagination token", "InvalidToken"}, {"nextToken", "InvalidToken"},
	{"expiresIn", "InvalidExpiresIn"}, {"status", "InvalidStatus"}, {"resourceIdentifier", "InvalidResourceIdentifier"}, {"awayFrom", "InvalidAz"},
}

// arcZonalErrorMembers fills the exception members beside message. A reason
// that is not known is left out.
func arcZonalErrorMembers(shape *Shape, f *fault) map[string]any {
	out := map[string]any{}
	for name, value := range f.fields {
		if _, ok := shape.Members[name]; ok {
			out[name] = value
		}
	}
	if f.fields == nil && (f.kind == "validation" || f.kind == "token") {
		for _, known := range arcZonalReasons {
			if strings.Contains(f.message, known[0]) {
				out["reason"] = known[1]
				break
			}
		}
	}
	return out
}

// ----- managed resources -----

var arcZoneWords = strings.NewReplacer("north", "n", "south", "s", "east", "e", "west", "w", "central", "c", "-", "")

// arcZoneID is the Availability Zone ID of a zone name: us-east-1a is use1-az1.
func arcZoneID(region, zone string) string {
	return fmt.Sprintf("%s-az%d", arcZoneWords.Replace(region), strings.Index("abc", strings.TrimPrefix(zone, region))+1)
}

func (q *request) arcManagedResources(tx *sql.Tx) ([]ZonalResource, error) {
	if q.e.cfg.ZonalShiftResources == nil {
		return nil, nil
	}
	return q.e.cfg.ZonalShiftResources(q.ctx, tx, q.region)
}

func (q *request) arcManagedResource(tx *sql.Tx, arn string) (ZonalResource, error) {
	resources, err := q.arcManagedResources(tx)
	if err != nil {
		return ZonalResource{}, err
	}
	for _, r := range resources {
		if r.ARN == arn {
			return r, nil
		}
	}
	return ZonalResource{}, &fault{kind: "notfound", message: "The load balancer " + arn + " is not managed for zonal shifts: it does not exist or has no Availability Zones."}
}

// arcManagedDocument describes a resource with its share of the active shifts.
func (q *request) arcManagedDocument(r ZonalResource, active []arcShift) map[string]any {
	zones, weights, shifts := []any{}, map[string]any{}, []any{}
	for _, zone := range r.Zones {
		id := arcZoneID(q.region, zone)
		zones, weights[id] = append(zones, id), 1.0
	}
	for _, s := range active {
		if s.Resource == r.ARN {
			shifts, weights[s.AwayFrom] = append(shifts, s.document()), 0.0
		}
	}
	return map[string]any{"arn": r.ARN, "name": r.Name, "availabilityZones": zones, "appliedWeights": weights, "zonalShifts": shifts,
		"autoshifts": []any{}, "zonalAutoshiftStatus": "DISABLED", "practiceRunStatus": "DISABLED"}
}

// arcAuthorizeLoadBalancer authorizes the operation on the load balancer that
// resourceIdentifier names in this account and Region.
func (q *request) arcAuthorizeLoadBalancer() (string, error) {
	arn, _ := q.input["resourceIdentifier"].(string)
	match := gaLoadBalancerARN.FindStringSubmatch(arn)
	if match == nil || match[1] != q.region || match[2] != q.e.cfg.Account {
		return "", arcZonalInvalid("InvalidResourceIdentifier", "resourceIdentifier must be the ARN of a load balancer of this account in %s.", q.region)
	}
	return arn, q.authorize(arn)
}

func (q *request) arcGetManaged() (map[string]any, error) {
	arn, err := q.arcAuthorizeLoadBalancer()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.bkRead(func(tx *sql.Tx) error {
		resource, err := q.arcManagedResource(tx, arn)
		if err != nil {
			return err
		}
		active, err := q.arcShifts(tx, " AND status='ACTIVE' AND resource=?3", arn)
		out = q.arcManagedDocument(resource, active)
		return err
	})
	return out, err
}

func (q *request) arcListManaged() (map[string]any, error) {
	limit, after, err := q.arcZonalPage("")
	if err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{}
	err = q.bkRead(func(tx *sql.Tx) error {
		resources, err := q.arcManagedResources(tx)
		if err != nil {
			return err
		}
		active, err := q.arcShifts(tx, " AND status='ACTIVE'")
		if err != nil {
			return err
		}
		for _, r := range resources {
			if r.Seq <= after {
				continue
			}
			if len(items) == limit {
				out["nextToken"] = pageToken(q.op.Name, q.region, "", after)
				break
			}
			items, after = append(items, q.arcManagedDocument(r, active)), r.Seq
		}
		return nil
	})
	out["items"] = items
	return out, err
}

// arcZonalPage authorizes a list and reads its page members. The scope binds a
// token to the filters of the request that returned it.
func (q *request) arcZonalPage(scope string) (limit int, after int64, err error) {
	if err := q.authorize("*"); err != nil {
		return 0, 0, err
	}
	limit = arcZonalPaging
	if n, ok := Number(q.input["maxResults"]); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return 0, 0, arcZonalInvalid("InvalidToken", "Invalid pagination token for this request.")
		}
	}
	return limit, after, nil
}

// ----- zonal shifts -----

type arcShift struct {
	Seq                                     int64
	ID, Resource, AwayFrom, Comment, Status string
	Started, Expires                        int64
	Canceled                                bool
}

func (s arcShift) document() map[string]any {
	return map[string]any{"zonalShiftId": s.ID, "resourceIdentifier": s.Resource, "awayFrom": s.AwayFrom, "comment": s.Comment, "status": s.Status,
		"startTime": time.UnixMilli(s.Started).UTC(), "expiryTime": time.UnixMilli(s.Expires).UTC(), "appliedStatus": "APPLIED", "shiftType": "ZONAL_SHIFT"}
}

const arcShiftSelect = `SELECT seq,id,resource,away_from,comment,started_ms,expires_ms,canceled,
 CASE WHEN canceled=1 THEN 'CANCELED' WHEN expires_ms<=?1 THEN 'EXPIRED' ELSE 'ACTIVE' END AS status
 FROM aws_arc_zonal_shifts WHERE region=?2`

// arcShifts is the only reader of stored shifts. The condition may use the
// derived status; its own parameters start at ?3.
func (q *request) arcShifts(tx *sql.Tx, condition string, args ...any) ([]arcShift, error) {
	rows, err := tx.QueryContext(q.ctx, arcShiftSelect+condition, append([]any{q.now().UnixMilli(), q.region}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []arcShift
	for rows.Next() {
		var s arcShift
		if err := rows.Scan(&s.Seq, &s.ID, &s.Resource, &s.AwayFrom, &s.Comment, &s.Started, &s.Expires, &s.Canceled, &s.Status); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (q *request) arcShift(tx *sql.Tx, id string) (arcShift, error) {
	found, err := q.arcShifts(tx, " AND id=?3", id)
	if err == nil && len(found) == 0 {
		err = &fault{kind: "notfound", message: "The zonal shift " + id + " does not exist."}
	}
	if err != nil {
		return arcShift{}, err
	}
	return found[0], nil
}

func arcShiftConflict(s arcShift, reason, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": reason, "zonalShiftId": s.ID}}
}

// arcExpiry returns the expiry that expiresIn gives from now on. The official
// pattern leaves a positive number of m or h.
func (q *request) arcExpiry() (int64, error) {
	text, _ := q.input["expiresIn"].(string)
	unit := time.Minute
	if strings.HasSuffix(text, "h") {
		unit = time.Hour
	}
	n, err := strconv.Atoi(strings.TrimRight(text, "mh"))
	length := time.Duration(n) * unit
	if err != nil || length < unit || length > arcShiftLongest {
		return 0, arcZonalInvalid("InvalidExpiresIn", "expiresIn must be from 1m to 72h.")
	}
	return q.now().Add(length).UnixMilli(), nil
}

func (q *request) arcStartShift() (map[string]any, error) {
	arn, err := q.arcAuthorizeLoadBalancer()
	if err != nil {
		return nil, err
	}
	expires, err := q.arcExpiry()
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	var shift arcShift
	err = q.commit(func(tx *sql.Tx) error {
		resource, err := q.arcManagedResource(tx, arn)
		if err != nil {
			return err
		}
		zones := map[string]bool{}
		choices := []string{}
		for _, zone := range resource.Zones {
			zones[arcZoneID(q.region, zone)] = true
			choices = append(choices, arcZoneID(q.region, zone)+" ("+zone+")")
		}
		away, _ := q.input["awayFrom"].(string)
		if !zones[away] {
			return arcZonalInvalid("InvalidAz", "awayFrom must be the ID of an Availability Zone of the load balancer: %s.", strings.Join(choices, ", "))
		}
		active, err := q.arcShifts(tx, " AND status='ACTIVE' AND resource=?3", arn)
		if err != nil {
			return err
		}
		if len(active) != 0 {
			return arcShiftConflict(active[0], "ZonalShiftAlreadyExists", "The load balancer already has the active zonal shift %s.", active[0].ID)
		}
		if _, err := tx.Exec("DELETE FROM aws_arc_zonal_shifts WHERE resource=?1 AND seq NOT IN (SELECT seq FROM aws_arc_zonal_shifts WHERE resource=?1 ORDER BY seq DESC LIMIT ?2)", arn, arcShiftsKept-1); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_arc_zonal_shifts(seq,id,region,resource,away_from,comment,started_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)",
			seq, id, q.region, arn, away, q.input["comment"], q.now().UnixMilli(), expires)); err != nil {
			return err
		}
		shift, err = q.arcShift(tx, id)
		return err
	})
	return shift.document(), err
}

func (q *request) arcListShifts() (map[string]any, error) {
	status, _ := q.input["status"].(string)
	resource, _ := q.input["resourceIdentifier"].(string)
	scope := status + "\x00" + resource
	limit, after, err := q.arcZonalPage(scope)
	if err != nil {
		return nil, err
	}
	items := []any{}
	out := map[string]any{}
	err = q.bkRead(func(tx *sql.Tx) error {
		shifts, err := q.arcShifts(tx, " AND seq>?3 AND (?4='' OR status=?4) AND (?5='' OR resource=?5) ORDER BY seq LIMIT ?6", after, status, resource, limit+1)
		for i, s := range shifts {
			if i == limit {
				out["nextToken"] = pageToken(q.op.Name, q.region, scope, shifts[i-1].Seq)
				break
			}
			items = append(items, s.document())
		}
		return err
	})
	out["items"] = items
	return out, err
}

// arcChangeShift applies one change to an active shift. The caller is
// authorized on the shift's load balancer, or on every load balancer of the
// Region when the shift does not exist.
func (q *request) arcChangeShift(change func(*arcShift) error) (map[string]any, error) {
	id, _ := q.input["zonalShiftId"].(string)
	var shift arcShift
	load := func(tx *sql.Tx) (err error) {
		shift, err = q.arcShift(tx, id)
		return err
	}
	target := "arn:aws:elasticloadbalancing:" + q.region + ":" + q.e.cfg.Account + ":loadbalancer/*"
	var missing *fault
	if err := q.bkRead(load); err == nil {
		target = shift.Resource
	} else if !errors.As(err, &missing) {
		return nil, err
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := load(tx); err != nil {
			return err
		}
		if shift.Status != "ACTIVE" {
			return arcShiftConflict(shift, "ZonalShiftStatusNotActive", "The zonal shift %s is %s; only an active shift can change.", id, shift.Status)
		}
		if err := change(&shift); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_arc_zonal_shifts SET comment=?,expires_ms=?,canceled=? WHERE id=?", shift.Comment, shift.Expires, shift.Canceled, id)); err != nil {
			return err
		}
		return load(tx)
	})
	return shift.document(), err
}

func (q *request) arcUpdateShift() (map[string]any, error) {
	return q.arcChangeShift(func(s *arcShift) (err error) {
		comment, commented := q.input["comment"].(string)
		_, extended := q.input["expiresIn"]
		if !commented && !extended {
			return arcZonalInvalid("MissingValue", "Give a comment or an expiresIn to update the zonal shift.")
		}
		if commented {
			s.Comment = comment
		}
		if extended {
			s.Expires, err = q.arcExpiry()
		}
		return err
	})
}

func (q *request) arcCancelShift() (map[string]any, error) {
	return q.arcChangeShift(func(s *arcShift) error {
		s.Canceled = true
		return nil
	})
}

// EC2ZoneID is the Availability Zone ID that EC2 answers for a zone.
func EC2ZoneID(region, zone string) string { return arcZoneID(region, zone) }
