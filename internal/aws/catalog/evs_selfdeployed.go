package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
)

// The environments that the simulator can really provide: with SELF_DEPLOYED,
// "Amazon EVS provisions only the VLAN subnets; no hosts are added and no VCF
// installation is performed".
const (
	evsSelfDeployed = "SELF_DEPLOYED"
	// Simulator choice: the records of failed hosts that an environment keeps. The
	// documented quota of 5 hosts can't be reached, because no host is ever created.
	evsMaxHosts = 20

	evsSelfDeployedDetails = "The VLAN subnets exist in the simulator's Amazon EC2. The simulator has no bare-metal hosts, so VMware Cloud Foundation cannot be installed."
	evsHostDetails         = "The simulator has no Amazon EC2 bare-metal instances, so it cannot create this ESX host. Delete the host before you delete the environment."
)

// EVSNetwork reaches the subnets of the native EC2 store inside the transaction
// that creates or deletes an environment. A refusal is an *EC2NetworkProblem.
type EVSNetwork interface {
	// Provide creates a subnet for each CIDR block in the Availability Zone of
	// the service access subnet, and keeps all that the owner uses from being
	// deleted.
	Provide(ctx context.Context, tx *sql.Tx, region, owner, vpc, service string, groups, cidrs []string) (zone string, subnets []string, err error)
	Release(ctx context.Context, tx *sql.Tx, region, owner string, subnets []string) error
}

// evsCheckMode holds what depends on who installs VCF.
func evsCheckMode(input map[string]any) error {
	self := input["vcfVersion"] == evsSelfDeployed
	for _, member := range []string{"licenseInfo", "hosts", "vcfHostnames", "siteId", "connectivityInfo"} {
		if _, given := input[member]; given && self {
			return evsValidation("%s is not supported when vcfVersion is SELF_DEPLOYED.", member)
		} else if !given && !self {
			return evsValidation("%s is required unless vcfVersion is SELF_DEPLOYED.", member)
		}
	}
	if !self {
		for _, host := range input["hosts"].([]any) {
			if kind := host.(map[string]any)["instanceType"]; !slices.Contains([]any{"i4i.metal", "i7i.metal-24xl", "i7i.metal-48xl"}, kind) {
				return evsValidation("instanceType %v can only be used with SELF_DEPLOYED.", kind)
			}
		}
		return nil
	}
	vlans, _ := input["initialVlans"].(map[string]any)
	if _, acl := vlans["hcxNetworkAclId"]; acl || vlans["isHcxPublic"] == true {
		return evsValidation("The simulator has no public IPv4 blocks of Amazon VPC IPAM and creates the HCX VLAN subnet as a private one with the default network ACL. Omit isHcxPublic and hcxNetworkAclId.")
	}
	return nil
}

// evsAuthorizeSubnets checks the caller's own permission to create the VLAN
// subnets. The policy of the service-linked role has no ec2:CreateSubnet, and the
// AWS guide lists it among the permissions of the caller.
func (q *request) evsAuthorizeSubnets() error {
	for _, resource := range []string{"vpc/" + dataText(q.input["vpcId"]), "subnet/*"} {
		if err := q.authorizeAction("ec2:CreateSubnet", "arn:aws:ec2:"+q.region+":"+q.e.cfg.Account+":"+resource); err != nil {
			return err
		}
	}
	return nil
}

// evsVPCFree holds "A VPC can't be used by more than one deployed Amazon EVS
// environment". An environment that stays CREATING is not deployed.
func (q *request) evsVPCFree(tx *sql.Tx) error {
	var other string
	err := tx.QueryRowContext(q.ctx, "SELECT id FROM aws_evs_environments WHERE region=? AND json_extract(document,'$.vcfVersion')=? AND json_extract(document,'$.vpcId')=?",
		q.region, evsSelfDeployed, q.input["vpcId"]).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return evsStateRefusal("validation", "The environment %s already uses this VPC. A VPC can't be used by more than one deployed Amazon EVS environment.", other)
}

// evsNetworkRefusal turns a refusal by EC2 into one of Amazon EVS.
func evsNetworkRefusal(err error) error {
	var problem *EC2NetworkProblem
	if errors.As(err, &problem) {
		return evsStateRefusal("validation", "%s", problem.Message)
	}
	return err
}

// evsProvideVlans creates the VLAN subnets of a new environment and returns the
// VLANs as ListEnvironmentVlans reports them.
func (q *request) evsProvideVlans(tx *sql.Tx, env evsEnvironment) ([]any, error) {
	if q.e.cfg.EVSNetwork == nil {
		return nil, evsStateRefusal("validation", "This simulator composition has no VPC store, so it cannot create VLAN subnets.")
	}
	initial := q.input["initialVlans"].(map[string]any)
	var cidrs, groups []string
	for _, member := range evsVlanMembers {
		cidrs = append(cidrs, netip.MustParsePrefix(dataText(initial[member].(map[string]any)["cidr"])).Masked().String())
	}
	given, _ := lookupPath(q.input, "serviceAccessSecurityGroups.securityGroups").([]any)
	for _, group := range given {
		groups = append(groups, dataText(group))
	}
	zone, subnets, err := q.e.cfg.EVSNetwork.Provide(q.ctx, tx, q.region, q.evsARN(env.ID), dataText(q.input["vpcId"]), dataText(q.input["serviceAccessSubnetId"]), groups, cidrs)
	if err != nil {
		return nil, evsNetworkRefusal(err)
	}
	var vlans []any
	for i, member := range evsVlanMembers {
		// AWS assigns other VLAN IDs in each environment and documents no range.
		vlans = append(vlans, map[string]any{"vlanId": 10 * (i + 1), "functionName": member, "cidr": cidrs[i], "availabilityZone": zone, "subnetId": subnets[i],
			"vlanState": "CREATED", "isPublic": false, "createdAt": evsTime(env.CreatedMS), "modifiedAt": evsTime(env.CreatedMS)})
	}
	return vlans, nil
}

func (q *request) evsReleaseVlans(tx *sql.Tx, env evsEnvironment) error {
	if len(env.Hosts) > 0 {
		return evsStateRefusal("validation", "Environment %s still has hosts. Delete them with DeleteEnvironmentHost first.", env.ID)
	}
	var subnets []string
	for _, vlan := range env.Vlans {
		subnets = append(subnets, dataText(vlan.(map[string]any)["subnetId"]))
	}
	return evsNetworkRefusal(q.e.cfg.EVSNetwork.Release(q.ctx, tx, q.region, q.evsARN(env.ID), subnets))
}

// evsDeployed loads an environment that has hosts and VLANs of its own.
func (q *request) evsDeployed(db evsQuerier, id string) (evsEnvironment, error) {
	env, err := q.evsLoad(db, id)
	if err == nil && !env.selfDeployed() {
		err = evsStateRefusal("validation", "Environment %s is still initializing (CREATING). Its hosts and VLANs can only be used after the environment is deployed, and the simulator never deploys VMware Cloud Foundation.", id)
	}
	return env, err
}

func (q *request) evsListParts(id string) (map[string]any, error) {
	limit, after, err := q.evsPage()
	if err != nil {
		return nil, err
	}
	env, err := q.evsDeployed(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	member, parts, number := "environmentHosts", env.Hosts, evsHostNumber
	if q.op.Name == "ListEnvironmentVlans" {
		member, parts, number = "environmentVlans", env.Vlans, "vlanId"
	}
	// A token holds the number of the last item of its page, so that a host which
	// is deleted between two pages doesn't move the others.
	parts = slices.DeleteFunc(slices.Clone(parts), func(part any) bool { return evsNumber(part, number) <= after })
	out := map[string]any{member: parts[:min(limit, len(parts))]}
	if limit < len(parts) {
		out["nextToken"] = q.evsToken(evsNumber(parts[limit-1], number))
	}
	return q.evsProject(out)
}

// evsHostNumber is a stored member that no answer shows, because the model doesn't
// have it: it grows with every host of an environment.
const evsHostNumber = "number"

func evsNumber(part any, member string) int64 {
	n, _ := Number(part.(map[string]any)[member])
	return int64(n)
}

// evsCreateHost records the host in the state that AWS gives one that it could
// not create. It has no instance, address or network interface.
func (q *request) evsCreateHost(id string) (map[string]any, error) {
	return q.evsChangeHosts(id, func(tx *sql.Tx, env *evsEnvironment, now string) (map[string]any, error) {
		if len(env.Hosts) >= evsMaxHosts {
			return nil, evsStateRefusal("validation", "Environment %s already keeps %d hosts that could not be created. Delete them with DeleteEnvironmentHost.", id, evsMaxHosts)
		}
		host := map[string]any{"hostState": "CREATE_FAILED", "stateDetails": evsHostDetails, "createdAt": now, "modifiedAt": now}
		for name, value := range q.input["host"].(map[string]any) {
			host[name] = value
		}
		number := q.now().UnixMilli()
		if n := len(env.Hosts); n > 0 {
			number = max(number, evsNumber(env.Hosts[n-1], evsHostNumber)+1)
		}
		host[evsHostNumber] = number
		env.Hosts = append(env.Hosts, host)
		return host, q.evsTakeHostName(tx, id, dataText(host["hostName"]))
	})
}

func (q *request) evsDeleteHost(id string) (map[string]any, error) {
	given := dataText(q.input["hostName"])
	name := strings.ToLower(given)
	return q.evsChangeHosts(id, func(tx *sql.Tx, env *evsEnvironment, now string) (map[string]any, error) {
		at := slices.IndexFunc(env.Hosts, func(host any) bool { return strings.ToLower(dataText(host.(map[string]any)["hostName"])) == name })
		if at < 0 {
			refusal := evsNotFound(given, "Environment "+id+" has no host "+given+".").(*fault)
			refusal.fields["resourceType"] = "host"
			return nil, refusal
		}
		host := env.Hosts[at].(map[string]any)
		env.Hosts = slices.Delete(env.Hosts, at, at+1)
		host["hostState"], host["modifiedAt"] = "DELETED", now
		return host, exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_evs_host_names WHERE region=? AND host_name=? AND environment=?", q.region, name, id))
	})
}

func (q *request) evsChangeHosts(id string, change func(tx *sql.Tx, env *evsEnvironment, now string) (map[string]any, error)) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		env, err := q.evsDeployed(tx, id)
		if err != nil {
			return err
		}
		host, err := change(tx, &env, evsTime(q.now().UnixMilli()))
		if err != nil {
			return err
		}
		hosts, err := json.Marshal(env.Hosts)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_evs_environments SET hosts=? WHERE id=? AND region=?", string(hosts), id, q.region)); err != nil {
			return err
		}
		out, err = q.evsProject(map[string]any{"environmentSummary": q.evsSummary(env), "host": host})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
