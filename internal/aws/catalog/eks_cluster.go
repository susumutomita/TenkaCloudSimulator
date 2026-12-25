package catalog

import (
	"database/sql"
	"errors"
	"net"
	"slices"
)

// eksCreateClusterInput validates CreateCluster and returns the stored
// document. Every member is either stored and returned, or refused.
func (q *request) eksCreateClusterInput() (map[string]any, error) {
	in := q.input
	// The official ClusterName pattern, applied by the decoder, already
	// limits the name to alphanumerics, hyphens and underscores.
	name, _ := in["name"].(string)
	version, given := in["version"].(string)
	if !given {
		return nil, eksInvalid(name, "Specify version: AWS does not publish which version it uses by default, so the simulator does not choose one.")
	}
	if !eksAvailable(version, q.now()) {
		return nil, eksInvalid(name, "Kubernetes version %s is not available. Available versions: %s.", version, eksAvailableList(q.now()))
	}
	role, _ := in["roleArn"].(string)
	if !eksRoleARN.MatchString(role) {
		return nil, eksInvalid(name, "roleArn must be the ARN of an IAM role.")
	}
	for _, refused := range []struct{ member, why string }{
		{"outpostConfig", "Amazon EKS local clusters on AWS Outposts are not simulated."},
		{"encryptionConfig", "Envelope encryption with AWS KMS keys is not simulated."},
		{"remoteNetworkConfig", "EKS Hybrid Nodes networks are not simulated."},
	} {
		if _, ok := in[refused.member]; ok {
			return nil, eksInvalid(name, "%s", refused.why)
		}
	}
	if b, _ := in["deletionProtection"].(bool); b {
		return nil, eksInvalid(name, "Deletion protection is not simulated: without UpdateClusterConfig a protected cluster could never be deleted.")
	}
	compute, _ := in["computeConfig"].(map[string]any)
	storage, _ := in["storageConfig"].(map[string]any)
	block, _ := storage["blockStorage"].(map[string]any)
	network, _ := in["kubernetesNetworkConfig"].(map[string]any)
	balancing, _ := network["elasticLoadBalancing"].(map[string]any)
	if on, _ := compute["enabled"].(bool); on || compute["nodePools"] != nil || compute["nodeRoleArn"] != nil {
		return nil, eksInvalid(name, "EKS Auto Mode compute is not simulated.")
	}
	if on, _ := block["enabled"].(bool); on {
		return nil, eksInvalid(name, "EKS Auto Mode block storage is not simulated.")
	}
	if on, _ := balancing["enabled"].(bool); on {
		return nil, eksInvalid(name, "EKS Auto Mode load balancing is not simulated.")
	}
	if shift, _ := in["zonalShiftConfig"].(map[string]any); shift["enabled"] == true {
		return nil, eksInvalid(name, "ARC zonal shift for clusters is not simulated.")
	}
	if scaling, _ := in["controlPlaneScalingConfig"].(map[string]any); scaling["tier"] != nil && scaling["tier"] != "standard" {
		return nil, eksInvalid(name, "Only the standard control plane tier is simulated.")
	}
	logging, _ := in["logging"].(map[string]any)
	setups, _ := logging["clusterLogging"].([]any)
	for _, setup := range setups {
		if entry, _ := setup.(map[string]any); entry["enabled"] == true {
			return nil, eksInvalid(name, "Exporting control plane logs to CloudWatch Logs is not simulated; send enabled false or omit logging.")
		}
	}
	access, _ := in["accessConfig"].(map[string]any)
	mode, _ := access["authenticationMode"].(string)
	if mode == "" {
		mode = "CONFIG_MAP"
	}
	bootstrap, set := access["bootstrapClusterCreatorAdminPermissions"].(bool)
	if !set {
		bootstrap = true
	}
	if bootstrap && mode != "CONFIG_MAP" {
		return nil, eksInvalid(name, "The simulator cannot create the cluster creator's admin access entry because it does not know the caller's IAM principal ARN. Set bootstrapClusterCreatorAdminPermissions to false and create the access entry with CreateAccessEntry.")
	}
	family, _ := network["ipFamily"].(string)
	if family == "" {
		family = "ipv4"
	}
	outNetwork := map[string]any{"ipFamily": family}
	if cidr, ok := network["serviceIpv4Cidr"].(string); ok {
		if family == "ipv6" {
			return nil, eksInvalid(name, "Don't specify serviceIpv4Cidr for an ipv6 cluster.")
		}
		if !eksServiceCIDR(cidr) {
			return nil, eksInvalid(name, "serviceIpv4Cidr must be a block between /24 and /12 within 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16.")
		}
		outNetwork["serviceIpv4Cidr"] = cidr
	}
	if balancing != nil {
		outNetwork["elasticLoadBalancing"] = map[string]any{"enabled": false}
	}
	vpc, _ := in["resourcesVpcConfig"].(map[string]any)
	subnets := eksStrings(vpc["subnetIds"])
	groups := eksStrings(vpc["securityGroupIds"])
	if len(subnets) < 2 {
		return nil, eksInvalid(name, "Specify at least two subnets.")
	}
	if len(groups) > 5 {
		return nil, eksInvalid(name, "Specify up to five security groups.")
	}
	for _, id := range append(slices.Clone(subnets), groups...) {
		if id == "" {
			return nil, eksInvalid(name, "Subnet and security group IDs must not be empty.")
		}
		if err := eksText(name, "resourcesVpcConfig", id); err != nil {
			return nil, err
		}
	}
	public, ok := vpc["endpointPublicAccess"].(bool)
	if !ok {
		public = true
	}
	private, _ := vpc["endpointPrivateAccess"].(bool)
	if !public && !private {
		return nil, eksInvalid(name, "Enable public access, private access or both for the cluster endpoint.")
	}
	cidrs := []string{"0.0.0.0/0"}
	if family == "ipv6" {
		cidrs = append(cidrs, "::/0")
	}
	if _, given := vpc["publicAccessCidrs"]; given {
		cidrs = eksStrings(vpc["publicAccessCidrs"])
		if len(cidrs) > eksPublicCIDRQuota {
			return nil, eksLimit(name, "A cluster allows at most %d public endpoint access CIDR ranges.", eksPublicCIDRQuota)
		}
		for _, c := range cidrs {
			if !eksCIDR(c, family == "ipv6") {
				return nil, eksInvalid(name, "publicAccessCidrs holds %q, which is not a valid %s CIDR block.", c, family)
			}
		}
	}
	support := "EXTENDED"
	if policy, _ := in["upgradePolicy"].(map[string]any); policy["supportType"] != nil {
		support = policy["supportType"].(string)
	}
	doc := map[string]any{
		"name": name, "arn": q.eksClusterARN(name), "version": version, "roleArn": role,
		"resourcesVpcConfig": map[string]any{"subnetIds": eksAnyStrings(subnets), "securityGroupIds": eksAnyStrings(groups),
			"endpointPublicAccess": public, "endpointPrivateAccess": private, "publicAccessCidrs": eksAnyStrings(cidrs)},
		"kubernetesNetworkConfig": outNetwork,
		"accessConfig":            map[string]any{"authenticationMode": mode, "bootstrapClusterCreatorAdminPermissions": bootstrap},
		"upgradePolicy":           map[string]any{"supportType": support},
		"deletionProtection":      false,
	}
	if logging != nil {
		doc["logging"] = logging
	}
	if _, ok := in["zonalShiftConfig"]; ok {
		doc["zonalShiftConfig"] = map[string]any{"enabled": false}
	}
	if compute != nil {
		doc["computeConfig"] = map[string]any{"enabled": false}
	}
	if storage != nil {
		doc["storageConfig"] = map[string]any{"blockStorage": map[string]any{"enabled": false}}
	}
	if scaling, ok := in["controlPlaneScalingConfig"].(map[string]any); ok {
		doc["controlPlaneScalingConfig"] = scaling
	}
	if token, ok := in["clientRequestToken"].(string); ok {
		doc["clientRequestToken"] = token
	}
	return doc, nil
}

// eksServiceCIDR applies the serviceIpv4Cidr requirements of CreateCluster:
// a prefix between /24 and /12 inside one of the three private blocks.
func eksServiceCIDR(value string) bool {
	if !eksCIDR(value, false) {
		return false
	}
	_, block, _ := net.ParseCIDR(value)
	size, _ := block.Mask.Size()
	if size < 12 || size > 24 {
		return false
	}
	for _, private := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		_, p, _ := net.ParseCIDR(private)
		ps, _ := p.Mask.Size()
		if p.Contains(block.IP) && size >= ps {
			return true
		}
	}
	return false
}

func eksCreateCluster(q *request) (map[string]any, error) {
	doc, err := q.eksCreateClusterInput()
	if err != nil {
		return nil, err
	}
	name := doc["name"].(string)
	if err := eksReservedTags(name, q.input); err != nil {
		return nil, err
	}
	arn := doc["arn"].(string)
	// The service authorization reference gives CreateCluster no resource type.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	tags, err := q.eksTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", doc["roleArn"].(string)); err != nil {
		return nil, err
	}
	now := q.now()
	doc["createdAt"] = eksStamp(now)
	doc["status"] = "CREATING"
	doc[eksReadyAt] = eksStamp(now.Add(eksSettle))
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.eksPurge(tx); err != nil {
			return err
		}
		if replay, ok, err := q.eksTokenReplay(tx, name); err != nil || ok {
			out = replay
			return err
		}
		if _, err := q.eksLive(tx, "cluster", "", name); err == nil {
			return eksInUse(name, "", "Cluster already exists with name: %s.", name)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := q.eksLiveCount(tx, "cluster", "")
		if err != nil {
			return err
		}
		if n >= eksClusterQuota {
			return eksLimit(name, "The Region already has %d clusters, the Amazon EKS quota.", eksClusterQuota)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		out = row{Service: "eks", Region: q.region, Kind: "cluster", ID: name, Name: name, ARN: arn, Document: doc, Tags: tags, Seq: seq}
		if err := insertRow(tx, out); err != nil {
			return err
		}
		return q.eksRecordToken(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("cluster", out), nil
}

func eksDescribeCluster(q *request) (map[string]any, error) {
	name, _ := q.input["name"].(string)
	if err := q.authorize(q.eksClusterARN(name)); err != nil {
		return nil, err
	}
	r, err := q.eksCluster(q.e.store.db, name)
	if err != nil {
		return nil, err
	}
	if status, _ := eksPhase(r.Document, q.now()); status == "ACTIVE" {
		r.Document["endpoint"] = q.eksEndpoint(name)
	}
	return q.eksOutput("cluster", r), nil
}

func eksListClusters(q *request) (map[string]any, error) {
	if include, ok := q.input["include"]; ok {
		for _, value := range eksStrings(include) {
			if value != "all" {
				return nil, eksInvalid("", "include accepts only all.")
			}
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "eks", q.region, "cluster", "")
	if err != nil {
		return nil, err
	}
	var live []row
	var seqs []int64
	for _, r := range rows {
		if _, gone := eksPhase(r.Document, q.now()); !gone {
			live, seqs = append(live, r), append(seqs, r.Seq)
		}
	}
	from, to, next, err := q.eksPage(seqs, "")
	if err != nil {
		return nil, err
	}
	names := []any{}
	for _, r := range live[from:to] {
		names = append(names, r.Name)
	}
	out := map[string]any{"clusters": names}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// eksDeleteCluster starts the deletion of a cluster without node groups and
// Fargate profiles, so no Pod of it runs. Its access entries with their policy
// associations and its namespaces with their Pods go at once.
func eksDeleteCluster(q *request) (map[string]any, error) {
	name, _ := q.input["name"].(string)
	if err := q.authorize(q.eksClusterARN(name)); err != nil {
		return nil, err
	}
	var out row
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.eksPurge(tx); err != nil {
			return err
		}
		r, err := q.eksCluster(tx, name)
		if err != nil {
			return err
		}
		if status, _ := eksPhase(r.Document, q.now()); status == "DELETING" {
			return eksInUse(name, "", "Cluster %s is already being deleted.", name)
		}
		for _, c := range []eksCapacity{eksNodegroups, eksFargateProfiles} {
			n, err := q.eksLiveCount(tx, c.kind, name)
			if err != nil {
				return err
			}
			if n > 0 {
				return eksInUse(name, "", "Cluster has %ss attached; delete them first.", c.label)
			}
		}
		if err := deleteChildren(tx, "eks", q.region, name, []string{"accessEntry"}); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_eks_namespaces WHERE cluster=?", r.ARN); err != nil {
			return err
		}
		r.Document[eksDeleteAt] = eksStamp(q.now())
		r.Document["status"] = "DELETING"
		if err := updateRow(tx, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("cluster", out), nil
}
