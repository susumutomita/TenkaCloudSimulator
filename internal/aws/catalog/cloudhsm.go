package catalog

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS CloudHSM (cloudhsmv2) keeps clusters, the inventory of their HSMs and
// their backups. There is no HSM: nothing generates, stores or uses a key, a
// client has nothing to connect to, and every HSM stays CREATE_IN_PROGRESS.
// What the control plane can do without hardware is real: the subnets are
// native ones, InitializeCluster verifies the signed certificate, and backups
// age on the engine clock. docs/aws-cloudhsm.md lists every rule and limit.
const (
	cloudHSMModel = "cloudhsmv2"
	cloudHSMType  = "hsm2m.medium"

	// Quotas of the CloudHSM user guide, per account and Region.
	cloudHSMClusters  = 4
	cloudHSMInstances = 6
	// cloudHSMBackups is the simulator's own bound of the backups of a Region.
	cloudHSMBackups = 200

	cloudHSMDay = 24 * time.Hour
	// cloudHSMRestorable is how long a deleted backup can be restored.
	cloudHSMRestorable = 7 * cloudHSMDay

	// Documented bounds of the certificates that InitializeCluster takes.
	cloudHSMMaxCertificate = 8192
	cloudHSMMaxAnchor      = 16384
	cloudHSMMaxChain       = 4

	// cloudHSMCertificate is a private member of a backup: the certificate of
	// the cluster, which a cluster restored from the backup has too.
	cloudHSMCertificate = "simulatorClusterCertificate"

	cloudHSMNoHardware = "No HSM exists in this simulator: this cluster protects no key and performs no cryptographic operation."
)

var cloudHSM = &Service{
	Model: cloudHSMModel, Title: "AWS CloudHSM", IAMPrefix: "cloudhsm", Issues: []int{116}, Preflight: (*request).cloudHSMAge,
	Resources: []*Resource{
		{Kind: "cluster", Shape: "Cluster", ID: "base32:11:cluster-", IDMember: "ClusterId", IdentityOnly: true, Limit: cloudHSMClusters, TagOnCreate: "TagResource",
			ARN: "arn:{partition}:cloudhsm:{region}:{account}:cluster/{id}",
			Generate: map[string]any{"CreateTimestamp": "$now", "BackupPolicy": "DEFAULT", "NetworkType": "IPV4", "State": "UNINITIALIZED", "StateMessage": cloudHSMNoHardware,
				"BackupRetentionPolicy": map[string]any{"Type": "DAYS", "Value": "90"}}},
		// No resource type of the service authorization reference is an HSM: its
		// ARN is only its key in the store.
		{Kind: "hsm", Shape: "Hsm", ID: "base32:11:hsm-", IDMember: "HsmId", IdentityOnly: true, Parent: "cluster", Limit: cloudHSMInstances,
			ARN: "arn:{partition}:cloudhsm:{region}:{account}:hsm/{id}",
			Generate: map[string]any{"ClusterId": "$parentId", "HsmType": cloudHSMType, "State": "CREATE_IN_PROGRESS",
				"StateMessage": "This entry is inventory only. No HSM exists in this simulator, so it never becomes ACTIVE."}},
		{Kind: "backup", Shape: "Backup", ID: "base32:11:backup-", IDMember: "BackupId", ARNMember: "BackupArn", IdentityOnly: true, Limit: cloudHSMBackups,
			ARN: "arn:{partition}:cloudhsm:{region}:{account}:backup/{id}",
			Gone: func(q *request, _ querier, r row) (bool, error) {
				return cloudHSMPurged(r.Document, q.now()), nil
			}},
	},
	// The console offers the last update of a kind as its edit form.
	Ops: []Op{
		{Name: "CreateCluster", Kind: Create, Resource: "cluster", Accept: []string{"SubnetIds"}, Check: cloudHSMClusterRequest, AuthorizeResource: cloudHSMSource, Record: cloudHSMPlace},
		{Name: "DescribeClusters", Kind: List, Resource: "cluster", ListRequiresWildcard: true, Accept: []string{"Filters"},
			Check: cloudHSMClusterFilters.check, Keep: cloudHSMClusterFilters.keep},
		{Name: "InitializeCluster", Kind: Update, Resource: "cluster", Lookup: "ClusterId", Accept: []string{"SignedCert", "TrustAnchor"}, Guard: cloudHSMInitialize,
			Set: map[string]any{"State": "INITIALIZED"}, Merged: func(document, supplied map[string]any) error {
				document["Certificates"] = map[string]any{"ClusterCertificate": supplied["SignedCert"]}
				return nil
			}},
		{Name: "ModifyCluster", Kind: Update, Resource: "cluster", Lookup: "ClusterId", Fields: []string{"BackupRetentionPolicy"}, Check: cloudHSMRetention},
		{Name: "DeleteCluster", Kind: Delete, Resource: "cluster", Lookup: "ClusterId", Set: map[string]any{"State": "DELETE_IN_PROGRESS"}},
		{Name: "CreateHsm", Kind: Create, Resource: "hsm", Parent: "ClusterId", AuthorizeParent: true, Record: cloudHSMAdd},
		{Name: "DeleteHsm", Kind: Delete, Resource: "hsm", Parent: "ClusterId", Lookup: "HsmId", AuthorizeResource: func(*request, string) string { return "*" },
			Check: func(input map[string]any) error {
				if input["HsmId"] == nil {
					return invalid("HsmId is required: an HSM of this simulator has no elastic network interface that EniId or EniIp could name.")
				}
				return nil
			}, Record: cloudHSMRemove},
		{Name: "DescribeBackups", Kind: List, Resource: "backup", ListRequiresWildcard: true, Accept: []string{"Filters", "Shared"}, Check: cloudHSMBackupFilters.check,
			// No other account exists, so nobody shares a backup with this one.
			Keep: func(input, document map[string]any) bool {
				return input["Shared"] != true && cloudHSMBackupFilters.keep(input, document)
			}},
		{Name: "CopyBackupToRegion", Kind: Create, Resource: "backup", Lookup: "BackupId", Handle: cloudHSMCopy},
		{Name: "DeleteBackup", Kind: Delete, Resource: "backup", Lookup: "BackupId", Handle: cloudHSMDeleteBackup, Described: true},
		{Name: "RestoreBackup", Kind: Update, Resource: "backup", Lookup: "BackupId", Merged: func(document, _ map[string]any) error {
			if document["BackupState"] != "PENDING_DELETION" {
				return invalid("Only a backup in the PENDING_DELETION state can be restored; this one is %v.", document["BackupState"])
			}
			delete(document, "DeleteTimestamp")
			document["BackupState"] = "READY"
			return nil
		}},
		{Name: "ModifyBackupAttributes", Kind: Update, Resource: "backup", Lookup: "BackupId", Fields: []string{"NeverExpires"},
			Merged: func(document, _ map[string]any) error { return cloudHSMReady(document) }},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceId", By: "id"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceId", By: "id"},
		{Name: "ListTags", Kind: ListTags, Lookup: "ResourceId", By: "id"},
	},
	Bounds: []string{
		"No HSM exists. A cluster protects no key: there is no cryptographic operation, no PKCS #11, JCE, OpenSSL or KSP client endpoint, no HSM user and no key material, also not in a backup. Every HSM stays CREATE_IN_PROGRESS, and a cluster never becomes ACTIVE, because AWS activates it with the CloudHSM CLI on a real HSM.",
		"CreateCluster places a cluster in one to ten subnets of the native EC2 store: one VPC and at most one subnet per Availability Zone. The cluster is UNINITIALIZED at once. The only HsmType is hsm2m.medium: AWS accepts no new hsm1.medium cluster since April 2025 and ended its support on March 31, 2026. Mode FIPS or NON_FIPS is required. NetworkType DUALSTACK is refused, because the simulator gives an HSM no IPv6 address. No security group and no elastic network interface is created, so SecurityGroup, EniId and EniIp are never reported, IpAddress is refused, and the EC2 store does not see the cluster when a subnet is deleted.",
		"The first HSM of an UNINITIALIZED cluster gives it a certificate signing request. The simulator signs it with a new P-256 key and discards the private key, so nobody can prove possession of the cluster certificate. A second HSM needs an initialized cluster. The HSM, AWS hardware and manufacturer hardware certificates are not reported.",
		"InitializeCluster verifies the certificates: SignedCert must carry the public key of ClusterCsr and chain, at the simulator time, to the self-signed root in TrustAnchor. TrustAnchor holds the root alone or a chain of at most four certificates in issuing order. RSA 2048, 3072 and 4096 (PKCS #1 v1.5 and PSS) and ECDSA P-256, P-384 and P-521 with SHA-256, SHA-384 or SHA-512 are accepted; SHA-224, which AWS also lists, is refused. The trust anchor is not stored.",
		"AWS backs up an active cluster when an HSM is added or removed, and at least every 24 hours. Here a cluster stops at INITIALIZED, so removing an HSM from an initialized cluster, or adding one beside another, creates the backup. No periodic backup is made. A backup is READY at once and holds the cluster certificate only.",
		"Backups age on the simulator clock. A READY backup older than the BackupRetentionPolicy of its cluster (7 to 379 days, 90 by default) becomes PENDING_DELETION, except the newest one of the cluster and one with NeverExpires. DeleteBackup and the policy leave seven days for RestoreBackup; then the backup is gone. The rules are applied when a CloudHSM request arrives in the Region. Copies and the backups of a deleted cluster have no retention policy.",
		"CopyBackupToRegion copies a READY backup to another Region of the simulator at once, with the given tags or else those of the source. The copy keeps the ClusterId of its source. CreateCluster with SourceBackupId needs a READY backup of the same Region and the same Mode; the new cluster is INITIALIZED with the certificate of the backup.",
		"DescribeClusters and DescribeBackups accept only the documented filter names. SortAscending is refused: backups are listed in the order in which the Region received them. Shared true answers an empty list, and PutResourcePolicy, GetResourcePolicy and DeleteResourcePolicy return UnknownOperationException with HTTP 501, because a team has one account. ListTags refuses MaxResults and NextToken. HsmType of ModifyCluster is refused: it only moves hsm1.medium clusters.",
		"Quotas of the user guide: 4 clusters and 6 HSMs per Region (CloudHsmInvalidRequestException). 200 backups per Region is a simulator bound: in a full Region a new backup replaces the PENDING_DELETION one that is nearest to its deletion, and is refused if there is none.",
	},
}

// cloudHSMFilters maps the documented filter names of a describe operation to
// the members they compare.
type cloudHSMFilters map[string]string

var (
	cloudHSMClusterFilters = cloudHSMFilters{"clusterIds": "ClusterId", "vpcIds": "VpcId", "states": "State"}
	cloudHSMBackupFilters  = cloudHSMFilters{"backupIds": "BackupId", "sourceBackupIds": "SourceBackup", "clusterIds": "ClusterId", "states": "BackupState", "neverExpires": "NeverExpires"}
)

func (f cloudHSMFilters) check(input map[string]any) error {
	filters, _ := input["Filters"].(map[string]any)
	for name := range filters {
		if f[name] == "" {
			return invalid("The filter %s is not supported by this operation.", name)
		}
	}
	return nil
}

func (f cloudHSMFilters) keep(input, document map[string]any) bool {
	filters, _ := input["Filters"].(map[string]any)
	for name, values := range filters {
		wanted, _ := values.([]any)
		value, stored := document[f[name]]
		if !stored || !slices.ContainsFunc(wanted, func(want any) bool { return strings.EqualFold(fmt.Sprint(value), fmt.Sprint(want)) }) {
			return false
		}
	}
	return true
}

// cloudHSMRetention checks the retention policy a request carries. ModifyCluster
// changes nothing else.
func cloudHSMRetention(input map[string]any) error {
	policy, sent := input["BackupRetentionPolicy"].(map[string]any)
	if !sent {
		return invalid("BackupRetentionPolicy is required: it is the only property of a cluster the simulator can modify.")
	}
	if days, err := strconv.Atoi(dataText(policy["Value"])); policy["Type"] != "DAYS" || err != nil || days < 7 || days > 379 {
		return invalid("BackupRetentionPolicy needs Type DAYS and a Value from 7 to 379.")
	}
	return nil
}

func cloudHSMClusterRequest(input map[string]any) error {
	if input["HsmType"] != cloudHSMType {
		return invalid("HsmType must be %s, the only type AWS CloudHSM still accepts for a new cluster.", cloudHSMType)
	}
	if input["Mode"] == nil {
		return invalid("Mode is required for %s: FIPS or NON_FIPS.", cloudHSMType)
	}
	if input["NetworkType"] == "DUALSTACK" {
		return invalid("NetworkType DUALSTACK needs subnets with an IPv6 block, which the simulator does not have.")
	}
	if input["BackupRetentionPolicy"] == nil {
		return nil
	}
	return cloudHSMRetention(input)
}

// cloudHSMSource authorizes CreateCluster on the backup it restores. A cluster
// that restores none has no resource in the service authorization reference.
func cloudHSMSource(q *request, _ string) string {
	source := dataText(q.input["SourceBackupId"])
	if source == "" {
		return "*"
	}
	if strings.HasPrefix(source, "arn:") {
		return source
	}
	return q.formatARN(q.b.spec.resource("backup"), source, source, nil)
}

// cloudHSMPlace resolves the native subnets of a new cluster and the backup it
// restores, in the transaction that stores the cluster.
func cloudHSMPlace(q *request, tx *sql.Tx, r *row) error {
	if q.e.cfg.EFSNetwork == nil {
		return invalid("The native EC2 store that clusters are placed in is not connected.")
	}
	zones := map[string]any{}
	subnets, _ := q.input["SubnetIds"].([]any)
	for _, id := range subnets {
		subnet, err := q.e.cfg.EFSNetwork(q.ctx, tx, EFSNetworkRequest{Region: q.region, SubnetID: dataText(id)})
		var problem *EFSNetworkProblem
		if errors.As(err, &problem) {
			return invalid("%s", problem.Message)
		} else if err != nil {
			return err
		}
		if vpc := r.Document["VpcId"]; vpc != nil && vpc != subnet.VPCID {
			return invalid("The subnets of a cluster must belong to one VPC; %s is in %s, not in %s.", id, subnet.VPCID, vpc)
		}
		if other := zones[subnet.AvailabilityZone]; other != nil {
			return invalid("A cluster takes one subnet per Availability Zone; %s and %s are both in %s.", other, id, subnet.AvailabilityZone)
		}
		r.Document["VpcId"], zones[subnet.AvailabilityZone] = subnet.VPCID, id
	}
	r.Document["SubnetMapping"] = zones
	if q.input["SourceBackupId"] == nil {
		return nil
	}
	arn := cloudHSMSource(q, "")
	backup, err := findARN(tx, cloudHSMModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && backup.Region != q.region {
		return &fault{kind: "notfound", message: "The backup " + arn + " does not exist in this Region."}
	} else if err != nil {
		return err
	}
	if err := cloudHSMReady(backup.Document); err != nil {
		return err
	}
	if backup.Document["Mode"] != r.Document["Mode"] {
		return invalid("A backup of a %v cluster restores only to a cluster of the same mode.", backup.Document["Mode"])
	}
	r.Document["SourceBackupId"], r.Document["State"] = backup.ID, "INITIALIZED"
	r.Document["Certificates"] = map[string]any{"ClusterCertificate": backup.Document[cloudHSMCertificate]}
	return nil
}

// cloudHSMView gives a described cluster its HSMs.
func (q *request) cloudHSMView(cluster row, document map[string]any) {
	rows, err := list(q.readStore(), cloudHSMModel, cluster.Region, "hsm", cluster.ID)
	if err != nil {
		q.useErr = err
		return
	}
	hsms := make([]any, len(rows))
	for i, r := range rows {
		hsms[i] = r.Document
	}
	document["Hsms"] = hsms
}

// cloudHSMOf reads the cluster of an HSM and the HSMs it has now.
func cloudHSMOf(tx *sql.Tx, hsm *row) (row, []row, error) {
	cluster, err := findIdentity(tx, cloudHSMModel, hsm.Region, "cluster", "", hsm.Parent)
	if errors.Is(err, sql.ErrNoRows) {
		err = &fault{kind: "notfound", message: "The cluster " + hsm.Parent + " no longer exists."}
	}
	if err != nil {
		return row{}, nil, err
	}
	hsms, err := list(tx, cloudHSMModel, hsm.Region, "hsm", hsm.Parent)
	return cluster, hsms, err
}

func cloudHSMAdd(q *request, tx *sql.Tx, r *row) error {
	cluster, siblings, err := cloudHSMOf(tx, r)
	if err != nil {
		return err
	}
	if all, err := listRegion(tx, cloudHSMModel, q.region, "hsm"); err != nil {
		return err
	} else if len(all) >= cloudHSMInstances {
		return &fault{kind: "limit", message: fmt.Sprintf("The AWS CloudHSM quota allows %d HSMs per Region.", cloudHSMInstances)}
	}
	zones, _ := cluster.Document["SubnetMapping"].(map[string]any)
	if r.Document["SubnetId"] = zones[dataText(r.Document["AvailabilityZone"])]; r.Document["SubnetId"] == nil {
		return invalid("The cluster has no subnet in Availability Zone %v.", r.Document["AvailabilityZone"])
	}
	switch {
	case len(siblings) == 0 && cluster.Document["State"] == "UNINITIALIZED":
		csr, err := cloudHSMRequest(r.ID)
		if err != nil {
			return err
		}
		cluster.Document["Certificates"] = map[string]any{"ClusterCsr": csr}
		return updateRow(tx, cluster)
	case len(siblings) == 0:
		return nil
	case cluster.Document["State"] == "UNINITIALIZED":
		return invalid("An UNINITIALIZED cluster has one HSM; initialize the cluster before you add another.")
	}
	return q.cloudHSMBackup(tx, cluster)
}

// cloudHSMRequest is the certificate signing request of an uninitialized
// cluster. Its private key would live in the HSM; here nobody keeps it.
func cloudHSMRequest(hsm string) (string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{
		Country: []string{"US"}, Organization: []string{"TenkaCloud Simulator"}, OrganizationalUnit: []string{"No HSM"}, CommonName: "HSM:" + hsm}}, key)
	return pcaPEM("CERTIFICATE REQUEST", der) + "\n", err
}

func cloudHSMRemove(q *request, tx *sql.Tx, r *row) error {
	cluster, _, err := cloudHSMOf(tx, r)
	if err != nil {
		return err
	}
	if cluster.Document["State"] != "UNINITIALIZED" {
		return q.cloudHSMBackup(tx, cluster)
	}
	// The signing request belongs to the one HSM of the cluster.
	delete(cluster.Document, "Certificates")
	return updateRow(tx, cluster)
}

// cloudHSMBackup stores a backup of an initialized cluster.
func (q *request) cloudHSMBackup(tx *sql.Tx, cluster row) error {
	backup, err := q.cloudHSMNew(q.region, map[string]string{}, map[string]any{
		"ClusterId": cluster.ID, "HsmType": cluster.Document["HsmType"], "Mode": cluster.Document["Mode"], "CreateTimestamp": eksStamp(q.now()),
		cloudHSMCertificate: lookupPath(cluster.Document, "Certificates.ClusterCertificate")})
	if err != nil {
		return err
	}
	return cloudHSMStore(tx, q.b.spec.resource("backup"), &backup)
}

// cloudHSMStore stores a new backup. In a full Region it replaces the pending
// backup that is nearest to its deletion, so that DeleteBackup makes room.
func cloudHSMStore(tx *sql.Tx, res *Resource, backup *row) error {
	stored, err := listRegion(tx, backup.Service, backup.Region, res.Kind)
	if err != nil {
		return err
	}
	if len(stored) >= res.liveLimit() {
		oldest, due := -1, time.Time{}
		for i, r := range stored {
			if at, pending := eksTime(r.Document["DeleteTimestamp"]); pending && (oldest < 0 || at.Before(due)) {
				oldest, due = i, at
			}
		}
		if oldest >= 0 {
			if err := deleteRow(tx, stored[oldest]); err != nil {
				return err
			}
		}
	}
	return insertNewResource(tx, res, backup, nil)
}

// cloudHSMNew is a READY backup in a Region, with its identity.
func (q *request) cloudHSMNew(region string, tags map[string]string, document map[string]any) (row, error) {
	res := q.b.spec.resource("backup")
	id, err := newID(res.ID, "")
	if err != nil {
		return row{}, err
	}
	r := row{Service: cloudHSMModel, Region: region, Kind: res.Kind, ID: id, Name: id, Tags: tags, Document: document,
		ARN: strings.Replace(q.formatARN(res, id, id, nil), ":"+q.region+":", ":"+region+":", 1)}
	document["BackupId"], document["BackupArn"], document["BackupState"], document["NeverExpires"] = r.ID, r.ARN, "READY", false
	return r, nil
}

func cloudHSMReady(backup map[string]any) error {
	if backup["BackupState"] != "READY" {
		return invalid("The backup must be READY; it is %v.", backup["BackupState"])
	}
	return nil
}

// cloudHSMRetire marks a backup for deletion; it can be restored until then.
func cloudHSMRetire(backup map[string]any, now time.Time) {
	backup["BackupState"], backup["DeleteTimestamp"] = "PENDING_DELETION", eksStamp(now.Add(cloudHSMRestorable))
}

// cloudHSMPurged reports whether the time to restore a backup is over.
func cloudHSMPurged(backup map[string]any, now time.Time) bool {
	at, pending := eksTime(backup["DeleteTimestamp"])
	return pending && !now.Before(at)
}

// cloudHSMAge does, at the start of every request, what AWS does to the backups
// of a Region as time passes. A copy names the cluster of its source, but the
// retention policy of that cluster does not manage it.
func (q *request) cloudHSMAge() error { return q.commit(q.cloudHSMAgeBackups) }

func (q *request) cloudHSMAgeBackups(tx *sql.Tx) error {
	backups, err := listRegion(tx, cloudHSMModel, q.region, "backup")
	if err != nil || len(backups) == 0 {
		return err
	}
	clusters, err := listRegion(tx, cloudHSMModel, q.region, "cluster")
	if err != nil {
		return err
	}
	now, retention, newest := q.now(), map[any]time.Duration{}, map[any]string{}
	for _, cluster := range clusters {
		days, _ := strconv.Atoi(dataText(lookupPath(cluster.Document, "BackupRetentionPolicy.Value")))
		retention[cluster.ID] = time.Duration(days) * cloudHSMDay
	}
	for _, backup := range backups {
		if cloudHSMReady(backup.Document) == nil && backup.Document["SourceBackup"] == nil {
			newest[backup.Document["ClusterId"]] = backup.ID
		}
	}
	for _, backup := range backups {
		cluster := backup.Document["ClusterId"]
		created, dated := eksTime(backup.Document["CreateTimestamp"])
		switch {
		case cloudHSMPurged(backup.Document, now):
			err = deleteRow(tx, backup)
		case cloudHSMReady(backup.Document) == nil && backup.Document["SourceBackup"] == nil && dated && retention[cluster] > 0 && newest[cluster] != backup.ID &&
			backup.Document["NeverExpires"] != true && !now.Before(created.Add(retention[cluster])):
			cloudHSMRetire(backup.Document, now)
			err = updateRow(tx, backup)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cloudHSMDeleteBackup(q *request) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if err := cloudHSMReady(r.Document); err != nil {
		return nil, err
	}
	cloudHSMRetire(r.Document, q.now())
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) }); err != nil {
		return nil, err
	}
	return q.output(r, nil), nil
}

// cloudHSMCopy copies a backup to another Region.
func cloudHSMCopy(q *request) (map[string]any, error) {
	source, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	region := dataText(q.input["DestinationRegion"])
	if region == q.region || !slices.Contains(q.e.cfg.Regions, region) {
		return nil, invalid("DestinationRegion must be another Region of this simulator (%s).", strings.Join(q.e.cfg.Regions, ", "))
	}
	if err := cloudHSMReady(source.Document); err != nil {
		return nil, err
	}
	tags := source.Tags
	if given, sent := q.input["TagList"]; sent {
		tags = q.tagsFrom("TagList", given)
	}
	cluster := source.Document["ClusterId"]
	document := map[string]any{"ClusterId": cluster, "CreateTimestamp": source.Document["CreateTimestamp"], "CopyTimestamp": eksStamp(q.now()), "HsmType": source.Document["HsmType"], "Mode": source.Document["Mode"],
		"SourceRegion": q.region, "SourceBackup": source.ID, "SourceCluster": cluster, cloudHSMCertificate: source.Document[cloudHSMCertificate]}
	backup, err := q.cloudHSMNew(region, tags, document)
	if err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("cloudhsm:TagResource", backup.ARN); err != nil {
			return nil, err
		}
	}
	if err := q.commit(func(tx *sql.Tx) error { return cloudHSMStore(tx, q.resource(), &backup) }); err != nil {
		return nil, err
	}
	return q.output(row{Kind: backup.Kind, Document: map[string]any{"DestinationBackup": document}}, nil), nil
}

// cloudHSMInitialize refuses a certificate that does not make the cluster the
// customer's own: before anything changes and outside the write transaction.
func cloudHSMInitialize(q *request, cluster row, _ *row) error {
	csr := dataText(lookupPath(cluster.Document, "Certificates.ClusterCsr"))
	if csr == "" {
		return invalid("A cluster is initialized while it is UNINITIALIZED and has an HSM, whose certificate signing request is in Certificates.ClusterCsr.")
	}
	signed, err := cloudHSMCertificates("SignedCert", dataText(q.input["SignedCert"]), cloudHSMMaxCertificate, 1)
	if err != nil {
		return err
	}
	chain, err := cloudHSMCertificates("TrustAnchor", dataText(q.input["TrustAnchor"]), cloudHSMMaxAnchor, cloudHSMMaxChain)
	if err != nil {
		return err
	}
	request, err := pcaParseRequest([]byte(csr))
	if err != nil {
		return err
	}
	if !bytes.Equal(signed[0].RawSubjectPublicKeyInfo, request.RawSubjectPublicKeyInfo) {
		return invalid("SignedCert does not carry the public key of the certificate signing request of this cluster.")
	}
	for i, authority := range chain {
		if !cloudHSMKey(authority) {
			return invalid("Certificate %d of TrustAnchor has an unsupported key; use RSA 2048, 3072 or 4096, or ECDSA P-256, P-384 or P-521.", i+1)
		}
	}
	if problem := x509ChainProblem(signed[0], chain, "TrustAnchor", q.now()); problem != "" {
		return invalid("%s", problem)
	}
	return nil
}

var cloudHSMSignatures = []x509.SignatureAlgorithm{x509.SHA256WithRSA, x509.SHA384WithRSA, x509.SHA512WithRSA, x509.SHA256WithRSAPSS, x509.SHA384WithRSAPSS, x509.SHA512WithRSAPSS,
	x509.ECDSAWithSHA256, x509.ECDSAWithSHA384, x509.ECDSAWithSHA512}

// cloudHSMCertificates reads the PEM certificates of an input member within the
// documented bounds.
func cloudHSMCertificates(member, text string, size, count int) ([]*x509.Certificate, error) {
	blocks, ok := pcaBlocks([]byte(text), "CERTIFICATE")
	if !ok || len(text) > size || len(blocks) > count {
		return nil, invalid("%s must be PEM certificates only: at most %d in at most %d bytes.", member, count, size)
	}
	out := make([]*x509.Certificate, len(blocks))
	for i, der := range blocks {
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, invalid("Certificate %d of %s is not a valid X.509 certificate.", i+1, member)
		}
		if len(pcaPEM("CERTIFICATE", der)) > cloudHSMMaxCertificate || !slices.Contains(cloudHSMSignatures, certificate.SignatureAlgorithm) {
			return nil, invalid("Certificate %d of %s is larger than %d bytes or not signed with RSA or ECDSA and SHA-256, SHA-384 or SHA-512.", i+1, member, cloudHSMMaxCertificate)
		}
		out[i] = certificate
	}
	return out, nil
}

func cloudHSMKey(authority *x509.Certificate) bool {
	switch key := authority.PublicKey.(type) {
	case *rsa.PublicKey:
		return slices.Contains([]int{2048, 3072, 4096}, key.N.BitLen())
	case *ecdsa.PublicKey:
		return key.Curve != elliptic.P224()
	}
	return false
}
