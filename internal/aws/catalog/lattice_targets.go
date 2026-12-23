package catalog

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
)

// latticeTargetKey is the stored member of a LAMBDA target group that holds
// the ARN of its registered function: "you can register a single Lambda
// function". One string cannot name two targets and goes with its target
// group. It is not a member of any official shape, so no response carries it.
const latticeTargetKey = "simulatorLambdaTarget"

// LatticeForward is one resolved and authorized request to a LAMBDA target group.
type LatticeForward struct {
	Region, VPC, Domain, Path string
	// NetworkARN, ServiceARN and GroupARN name the route, Function the target.
	NetworkARN, ServiceARN, GroupARN, Function string
	// EventVersion is the target group's lambdaEventStructureVersion, V1 or V2.
	EventVersion string
	// Caller is the simulator identity an auth policy admitted, or "" when
	// neither the service network nor the service uses AWS_IAM.
	Caller string
	// Epoch is the time of the request in microseconds.
	Epoch int64
}

// LatticeLambda is the trusted native Lambda composition of VPC Lattice.
type LatticeLambda struct {
	// Permit requires, inside the registering transaction, that the function
	// exists and that its resource policy lets VPC Lattice invoke it for the
	// target group. It adds the statement when it is missing and mayAdd is
	// set, and otherwise returns ErrLatticePermission. A function that cannot
	// be a target is a *LatticeTargetProblem.
	Permit func(ctx context.Context, tx *sql.Tx, region, function, group string, mayAdd bool) error
	// Forward invokes the function and writes its response. When it wrote
	// nothing it returns the status and the reason of the refusal.
	Forward func(w http.ResponseWriter, r *http.Request, f LatticeForward) (status int, reason string)
}

// LatticeTargetProblem reports why a function cannot be registered.
type LatticeTargetProblem struct{ Message string }

func (p *LatticeTargetProblem) Error() string { return p.Message }

// ErrLatticePermission reports that the function's resource policy needs a
// statement for VPC Lattice that the caller may not add.
var ErrLatticePermission = errors.New("the caller may not add the VPC Lattice statement to the function's resource policy")

// latticeForwardID is the target group ID or ARN a listener forwards to, or "".
func latticeForwardID(listener row) string {
	groups := refValues(listener.Document, "defaultAction.forward.targetGroups[].targetGroupIdentifier")
	if len(groups) == 0 {
		return ""
	}
	return groups[0]
}

// latticeForwardGroup loads the target group a listener forwards to from the
// Region of the listener. It is the zero row for a fixed response.
func latticeForwardGroup(db querier, listener row) (row, error) {
	identifier := latticeForwardID(listener)
	if identifier == "" {
		return row{}, nil
	}
	arn := identifier
	if !strings.HasPrefix(arn, "arn:") {
		prefix, _, _ := strings.Cut(listener.ARN, "service/")
		arn = prefix + latticeTypes["targetGroup"] + "/" + identifier
	}
	return latticeFind(db, listener.Region, "targetGroup", arn, identifier)
}

// latticeCheckForward admits a listener whose target group exists and can
// receive a request in the simulator.
func latticeCheckForward(tx querier, listener row) error {
	group, err := latticeForwardGroup(tx, listener)
	if err != nil || group.ID == "" {
		return err
	}
	return latticeLambdaOnly(group)
}

func latticeLambdaOnly(group row) error {
	if group.Document["type"] != "LAMBDA" {
		return Failure("ValidationException", "The simulator has targets only for LAMBDA target groups: no instance, IP address or load balancer could receive a request.")
	}
	return nil
}

// latticeForwards maps the ID of each target group of a Region to the ARNs of
// the services whose listeners forward to it. The listeners are the only
// record of that use, so no stored list can disagree with them.
func latticeForwards(db querier, region string) (map[string][]any, error) {
	listeners, err := listKind(db, latticeModel, "listener")
	if err != nil {
		return nil, err
	}
	services := map[string][]any{}
	for _, listener := range listeners {
		identifier := latticeForwardID(listener)
		if listener.Region != region || identifier == "" {
			continue
		}
		id := identifier[strings.LastIndex(identifier, "/")+1:]
		if arn := listener.Document["serviceArn"]; !slices.Contains(services[id], arn) {
			services[id] = append(services[id], arn)
		}
	}
	return services, nil
}

// latticeGroupInUse refuses DeleteTargetGroup while a listener forwards to
// the target group: "You can't delete a target group if it is used in a
// listener rule".
func latticeGroupInUse(_ *request, db querier, r row) error {
	services, err := latticeForwards(db, r.Region)
	if err != nil {
		return err
	}
	if len(services[r.ID]) > 0 {
		return latticeConflict("targetGroup", r.ID, "A listener still forwards to the target group "+r.ID+"; update or delete the listener first.")
	}
	return nil
}

// latticeServiceArns reports the services that use a target group in the
// responses whose official shape has serviceArns.
func (q *request) latticeServiceArns(out map[string]any) error {
	groups, listed := out["items"].([]any)
	if _, ok := q.b.model.shape(q.official.Output).Members["serviceArns"]; ok {
		groups = []any{out}
	} else if !listed {
		return nil
	}
	services, err := latticeForwards(q.e.store.db, q.region)
	if err != nil {
		return err
	}
	for _, item := range groups {
		if group, ok := item.(map[string]any); ok {
			id, _ := group["id"].(string)
			group["serviceArns"] = append([]any{}, services[id]...)
		}
	}
	return nil
}

// latticeTargetPorts refuses a port: "This parameter doesn't apply if the
// target is a Lambda function."
func latticeTargetPorts(input map[string]any) error {
	targets, _ := input["targets"].([]any)
	for _, item := range targets {
		target, _ := item.(map[string]any)
		if _, sent := target["port"]; sent {
			return Failure("ValidationException", "A target has no port in the simulator, which registers only Lambda functions.")
		}
	}
	return nil
}

// latticeTargets implements RegisterTargets, DeregisterTargets and ListTargets.
func latticeTargets(q *request) (map[string]any, error) {
	identifier, _ := q.input["targetGroupIdentifier"].(string)
	arn := q.latticeARN("targetGroup", identifier)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	named := refValues(q.input, "targets[].id")
	if q.op.Name == "ListTargets" {
		return q.latticeListTargets(arn, identifier, named)
	}
	lambda, decision := q.e.cfg.LatticeLambda, ""
	if q.op.Name == "RegisterTargets" {
		if lambda == nil {
			return nil, &fault{kind: "unsupported", message: "This simulator composition has no Lambda functions to register."}
		}
		if len(named) != 1 {
			return nil, Failure("ValidationException", "A LAMBDA target group takes a single Lambda function.")
		}
		var err error
		if decision, err = q.e.cfg.Authorize(q.ctx, q.principal, "lambda:AddPermission", named[0]); err != nil {
			return nil, err
		}
	}
	successful, unsuccessful := []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		group, err := q.latticeRow(tx, "targetGroup", arn, identifier)
		if err != nil {
			return err
		}
		if err := latticeLambdaOnly(group); err != nil {
			return err
		}
		current, _ := group.Document[latticeTargetKey].(string)
		if q.op.Name == "DeregisterTargets" {
			for _, id := range named {
				if id != current {
					unsuccessful = append(unsuccessful, map[string]any{"id": id, "failureCode": "TargetNotRegistered", "failureMessage": "The target is not registered with the target group."})
					continue
				}
				successful, current = append(successful, map[string]any{"id": id}), ""
				delete(group.Document, latticeTargetKey)
			}
			return updateRow(tx, group)
		}
		if current != "" && current != named[0] {
			return latticeConflict("targetGroup", group.ID, "The target group "+group.ID+" already has a Lambda function; deregister it first or use another target group.")
		}
		var problem *LatticeTargetProblem
		if err := lambda.Permit(q.ctx, tx, q.region, named[0], group.ARN, decision == "allowed"); errors.Is(err, ErrLatticePermission) {
			return q.checkDecision(decision)
		} else if errors.As(err, &problem) {
			return Failure("ValidationException", problem.Message)
		} else if err != nil {
			return err
		}
		successful, group.Document[latticeTargetKey] = append(successful, map[string]any{"id": named[0]}), named[0]
		return updateRow(tx, group)
	})
	if err != nil {
		return nil, err
	}
	return q.latticeProject(q.official.Output, map[string]any{"successful": successful, "unsuccessful": unsuccessful})
}

// latticeListTargets reports the registered function: UNUSED without a
// listener that forwards to the target group, and else UNAVAILABLE, because
// "Health checks do not support Lambda target groups".
func (q *request) latticeListTargets(arn, identifier string, named []string) (map[string]any, error) {
	if _, sent := q.input["nextToken"]; sent {
		return nil, Failure("ValidationException", "The nextToken is not valid for this request.")
	}
	group, err := q.latticeRow(q.e.store.db, "targetGroup", arn, identifier)
	if err != nil {
		return nil, err
	}
	services, err := latticeForwards(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if function, ok := group.Document[latticeTargetKey].(string); ok && (len(named) == 0 || slices.Contains(named, function)) {
		status := "UNAVAILABLE"
		if len(services[group.ID]) == 0 {
			status = "UNUSED"
		}
		items = append(items, map[string]any{"id": function, "status": status})
	}
	return q.latticeProject(q.official.Output, map[string]any{"items": items})
}

// latticeForward sends an authorized request to the function registered with
// the target group of the route.
func (e *Engine) latticeForward(w http.ResponseWriter, r *http.Request, route latticeRoute, f LatticeForward) {
	w.Header().Set("X-Simulator-Lattice-Listener", route.listener.ID)
	w.Header().Set("X-Simulator-Lattice-Target-Group", route.group.ID)
	f.Function, _ = route.group.Document[latticeTargetKey].(string)
	if f.Function == "" {
		latticeRefuse(w, http.StatusServiceUnavailable, "The target group has no registered target.")
		return
	}
	if e.cfg.LatticeLambda == nil {
		latticeRefuse(w, http.StatusNotImplemented, "This simulator composition runs no Lambda functions.")
		return
	}
	f.NetworkARN, f.ServiceARN, f.GroupARN = route.network.ARN, route.service.ARN, route.group.ARN
	f.Domain, f.Epoch = latticeDomain(route.service.Name, route.service.ID, f.Region), e.cfg.Now().UnixMicro()
	config, _ := route.group.Document["config"].(map[string]any)
	if f.EventVersion, _ = config["lambdaEventStructureVersion"].(string); f.EventVersion == "" {
		f.EventVersion = "V1" // The documented default.
	}
	if !route.usesIAM() {
		f.Caller = ""
	}
	if status, reason := e.cfg.LatticeLambda.Forward(w, r, f); status != 0 {
		latticeRefuse(w, status, reason)
	}
}
