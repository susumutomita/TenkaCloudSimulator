package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A CloudFormation stack declares its DB subnet group and DB instance through
// the same request readers as the RDS API. The engine of that DB instance is a
// real PostgreSQL in the virtual machine of the stack, so the instance becomes
// available when the machine reports it. The API describes and tags it, and
// refuses what would have to change, stop or copy that engine.

// rdsStackMember is stored beside the official members of what a stack declares
// and is in no answer.
const rdsStackMember = "SimulatorStack"

// The kinds of records that a stack declares.
const (
	StackDBSubnetGroup = "dbSubnetGroup"
	StackDBInstance    = "dbInstance"
)

// StackDBPlacement says which stack owns a record and, for a DB instance, where
// its engine listens.
type StackDBPlacement struct {
	StackID  string
	SubnetID string
	Address  string
	Endpoint string
	Port     int
}

// withoutStackMember is the document as AWS Config records it.
func withoutStackMember(document string) (string, error) {
	if !strings.Contains(document, `"`+rdsStackMember+`"`) {
		return document, nil
	}
	members := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(document), &members); err != nil {
		return "", err
	}
	delete(members, rdsStackMember)
	out, err := json.Marshal(members)
	return string(out), err
}

func rdsStackPlacement(document map[string]any) (placement StackDBPlacement, declared bool, err error) {
	value, declared := document[rdsStackMember]
	if !declared {
		return placement, false, nil
	}
	raw, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(raw, &placement)
	}
	return placement, true, err
}

// rdsStackOwned refuses to change the DB instance of a stack.
func rdsStackOwned(instance row) error {
	if _, declared := instance.Document[rdsStackMember]; !declared {
		return nil
	}
	return rdsInstanceState("The DB instance %s belongs to a CloudFormation stack, whose virtual machine runs its engine. The simulator changes, stops, copies or deletes it only with the stack.", instance.Name)
}

var stackRDSBinding = sync.OnceValues(func() (*binding, error) { return bind(rds) })

// StackRDS is one validated CreateDBSubnetGroup or CreateDBInstance request.
type StackRDS struct {
	request *request
	state   row
}

func PrepareStackRDS(region, account, operation string, input map[string]any) (*StackRDS, error) {
	b, err := stackRDSBinding()
	if err != nil {
		return nil, err
	}
	q, err := stackRequest(b, operation, region, account, input)
	if err != nil {
		return nil, err
	}
	r, _, err := q.prepareCreate(0)
	return &StackRDS{request: q, state: r}, err
}

func (d *StackRDS) ARN() string  { return d.state.ARN }
func (d *StackRDS) Name() string { return d.state.Name }

func (d *StackRDS) Authorize(authorize func(string, string) error) error {
	err := authorize("rds:"+d.request.op.Name, d.ARN())
	if err == nil && len(d.state.Tags) > 0 {
		err = authorize("rds:AddTagsToResource", d.ARN())
	}
	return err
}

func (d *StackRDS) Create(tx *sql.Tx, zone string, placement StackDBPlacement) error {
	d.state.Document[rdsStackMember] = placement
	if zone != "" {
		d.state.Document["AvailabilityZone"] = zone
	}
	return insertNewResource(tx, d.request.resource(), &d.state, nil)
}

// StackDBSubnets lists the subnets of a stored DB subnet group.
func StackDBSubnets(tx *sql.Tx, region, name string) ([]string, error) {
	group, err := find(tx, "rds", region, StackDBSubnetGroup, "", name)
	if err != nil {
		return nil, err
	}
	subnets, ok := exactTopologyIDs(group.Document["Subnets"], "SubnetIdentifier", rdsSubnetPattern, 2, 20)
	if !ok {
		return nil, fmt.Errorf("the stored DB subnet group %s cannot be read", name)
	}
	return subnets, nil
}

func stackRDSRow(tx *sql.Tx, region, kind, name, stackID string) (row, StackDBPlacement, error) {
	r, err := find(tx, "rds", region, kind, "", name)
	if err != nil {
		return r, StackDBPlacement{}, err
	}
	placement, _, err := rdsStackPlacement(r.Document)
	if err == nil && placement.StackID != stackID {
		err = sql.ErrNoRows // The API deleted it, and another owner took the name.
	}
	return r, placement, err
}

// StackDBInstancePlacement returns where the engine of a stack listens, and
// whether it has been reported.
func StackDBInstancePlacement(tx *sql.Tx, region, name, stackID string) (StackDBPlacement, bool, error) {
	r, placement, err := stackRDSRow(tx, region, StackDBInstance, name, stackID)
	return placement, r.Document["DBInstanceStatus"] == "available", err
}

var rdsStackEngineVersion = regexp.MustCompile(`^15\.[0-9]{1,3}$`)

// StackDBInstanceAvailable records that the engine accepts connections. version
// is the one that runs, which may be another minor version than the declared one.
func StackDBInstanceAvailable(ctx context.Context, tx *sql.Tx, region, name, stackID, version string, now time.Time) error {
	r, placement, err := stackRDSRow(tx, region, StackDBInstance, name, stackID)
	if err != nil {
		return err
	}
	if r.Document["DBInstanceStatus"] != "creating" || !rdsStackEngineVersion.MatchString(version) {
		return fmt.Errorf("the report of the engine of DB instance %s does not fit: it is %v", name, r.Document["DBInstanceStatus"])
	}
	r.Document["DBInstanceStatus"], r.Document["EngineVersion"] = "available", version
	r.Document["Endpoint"] = map[string]any{"Address": placement.Endpoint, "Port": placement.Port}
	if err = updateRow(tx, r); err != nil {
		return err
	}
	return stackRDSRequest(ctx, now).rdsEvent(tx, r, 0, "RDS-EVENT-0005")
}

// DeleteStackRDS deletes what the stack declared, and tolerates a DB subnet group
// that an API call has deleted already.
func DeleteStackRDS(ctx context.Context, tx *sql.Tx, region, kind, name, stackID string, now time.Time) error {
	r, _, err := stackRDSRow(tx, region, kind, name, stackID)
	if errors.Is(err, sql.ErrNoRows) && kind == StackDBSubnetGroup {
		return nil
	}
	if err != nil {
		return err
	}
	if err = deleteRow(tx, r); err != nil || kind != StackDBInstance {
		return err
	}
	return stackRDSRequest(ctx, now).rdsEvents(tx, r, "DeleteDBInstance")
}

func stackRDSRequest(ctx context.Context, now time.Time) *request {
	return &request{ctx: ctx, e: &Engine{cfg: Config{Now: func() time.Time { return now }}}}
}

// CountStackRDS returns 1 while the record of the stack is stored, or 0.
func CountStackRDS(tx *sql.Tx, region, kind, name, stackID string) (int, error) {
	_, _, err := stackRDSRow(tx, region, kind, name, stackID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return 1, err
}
