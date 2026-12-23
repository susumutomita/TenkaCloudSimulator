package catalog

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"strings"
	"testing"
	"time"
)

// A cluster in two native subnets takes only a certificate signed over its own
// request, never becomes ACTIVE, and leaves backups that age, come back, move
// to another Region and restore a cluster.
func TestCloudHSMClusterCertificateAndBackupLifecycle(t *testing.T) {
	// The Region holds two backups here, so that the last steps fill it.
	small, vault := *cloudHSM, *cloudHSM.resource("backup")
	vault.Limit = 2
	small.Resources = []*Resource{cloudHSM.resource("cluster"), cloudHSM.resource("hsm"), &vault}
	h := newHarness(t, &small)
	net := &efsNet{subnets: map[string]EFSSubnet{
		"us-east-1/" + subnetA: {VPCID: "vpc-1", AvailabilityZone: "us-east-1a"}, "us-east-1/" + subnetB: {VPCID: "vpc-1", AvailabilityZone: "us-east-1b"},
		"us-east-1/" + subnetV2: {VPCID: "vpc-2", AvailabilityZone: "us-east-1c"}}}
	h.engine.cfg.EFSNetwork = net.resolve
	in := func(region, op string, input map[string]any) map[string]any {
		t.Helper()
		r := h.jsonIn(region, cloudHSMModel, op, input)
		expect(t, r, 200, "")
		return r.body
	}
	call := func(op string, input map[string]any) map[string]any { t.Helper(); return in("us-east-1", op, input) }
	refused := func(op string, input map[string]any, code, text string) {
		t.Helper()
		r := h.json1(cloudHSMModel, op, input)
		if expect(t, r, 400, code); !strings.Contains(r.raw, text) {
			t.Fatalf("%s answered %s, not %q", op, r.raw, text)
		}
	}
	const bad, missing = "CloudHsmInvalidRequestException", "CloudHsmResourceNotFoundException"
	request := func(kv ...any) map[string]any {
		out := map[string]any{"HsmType": "hsm2m.medium", "Mode": "FIPS", "SubnetIds": []any{subnetA, subnetB}, "BackupRetentionPolicy": map[string]any{"Type": "DAYS", "Value": "7"}, "TagList": []any{map[string]any{"Key": "team", "Value": "a"}}}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	refused("CreateCluster", request("SubnetIds", []any{subnetA, subnetV2}), bad, "one VPC")
	refused("CreateCluster", request("HsmType", "hsm1.medium"), bad, "hsm2m.medium")
	refused("CreateCluster", request("NetworkType", "DUALSTACK"), bad, "IPv6")
	h.policy.deny["cloudhsm:TagResource"] = true
	refused("CreateCluster", request(), "CloudHsmAccessDeniedException", "explicit-deny")
	delete(h.policy.deny, "cloudhsm:TagResource")
	cluster := at(call("CreateCluster", request()), "Cluster.ClusterId")
	id := map[string]any{"ClusterId": cluster}
	add := func(zone string) map[string]any {
		return map[string]any{"ClusterId": cluster, "AvailabilityZone": zone}
	}
	hsm := at(call("CreateHsm", add("us-east-1a")), "Hsm")
	if at(hsm, "State") != "CREATE_IN_PROGRESS" || at(hsm, "SubnetId") != subnetA || at(hsm, "EniIp") != nil {
		t.Fatalf("HSM %v", hsm)
	}
	refused("CreateHsm", add("us-east-1b"), bad, "UNINITIALIZED")
	described := func() any {
		return at(call("DescribeClusters", map[string]any{"Filters": map[string]any{"vpcIds": []any{"vpc-1"}}}), "Clusters.0")
	}

	// The customer's own authority signs the request; the simulator checks it.
	key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "owner"}, NotBefore: h.now.Add(-time.Hour), NotAfter: h.now.AddDate(9, 0, 0), IsCA: true, BasicConstraintsValid: true}
	anchor, _ := x509.CreateCertificate(rand.Reader, root, root, key.Public(), key)
	csr, err := pcaParseRequest([]byte(str(at(described(), "Certificates.ClusterCsr"))))
	if err != nil {
		t.Fatal(err)
	}
	sign := func(public any, until time.Time) map[string]any {
		leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: csr.Subject, NotBefore: h.now.Add(-time.Hour), NotAfter: until}
		der, err := x509.CreateCertificate(rand.Reader, leaf, root, public, key)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"ClusterId": cluster, "SignedCert": pcaPEM("CERTIFICATE", der), "TrustAnchor": pcaPEM("CERTIFICATE", anchor)}
	}
	refused("InitializeCluster", sign(key.Public(), root.NotAfter), bad, "public key of the certificate signing request")
	refused("InitializeCluster", sign(csr.PublicKey, h.now.Add(-time.Minute)), bad, "expired")
	signed := sign(csr.PublicKey, root.NotAfter)
	if done := call("InitializeCluster", signed); done["State"] != "INITIALIZED" || !strings.Contains(str(done["StateMessage"]), "protects no key") {
		t.Fatalf("initialized %v", done)
	}
	refused("InitializeCluster", signed, bad, "UNINITIALIZED")
	if now := described(); at(now, "Certificates.ClusterCertificate") != signed["SignedCert"] || at(now, "Certificates.ClusterCsr") != nil || at(now, "Hsms.0.HsmId") != at(hsm, "HsmId") || at(now, "TagList.0.Value") != "a" {
		t.Fatalf("cluster %v", now)
	}

	refused("DeleteCluster", id, bad, "dependent")
	call("CreateHsm", add("us-east-1b"))
	h.now = h.now.Add(time.Hour)
	call("DeleteHsm", map[string]any{"ClusterId": cluster, "HsmId": at(hsm, "HsmId")})
	backups := func(filter string, values ...any) []any {
		return call("DescribeBackups", map[string]any{"Filters": map[string]any{filter: values}})["Backups"].([]any)
	}
	if n := len(backups("clusterIds", cluster)); n != 2 {
		t.Fatalf("%d backups after adding and removing an HSM", n)
	}
	// After seven days the policy retires the older backup, never the last one.
	h.now = h.now.Add(8 * cloudHSMDay)
	retired, ready := backups("states", "PENDING_DELETION"), backups("states", "READY")
	if len(retired) != 1 || len(ready) != 1 {
		t.Fatalf("retired %v, ready %v", retired, ready)
	}
	old, last := map[string]any{"BackupId": at(retired, "0.BackupId")}, at(ready, "0.BackupId")
	refused("CreateCluster", request("SourceBackupId", old["BackupId"]), bad, "READY")
	call("ModifyCluster", map[string]any{"ClusterId": cluster, "BackupRetentionPolicy": map[string]any{"Type": "DAYS", "Value": "30"}})
	call("RestoreBackup", old)
	call("DeleteBackup", old)
	h.now = h.now.Add(cloudHSMRestorable)
	refused("RestoreBackup", old, missing, "does not exist")
	call("TagResource", map[string]any{"ResourceId": last, "TagList": []any{map[string]any{"Key": "keep", "Value": "yes"}}})
	if tags := call("ListTags", map[string]any{"ResourceId": last}); at(tags, "TagList.0.Key") != "keep" {
		t.Fatalf("backup tags %v", tags)
	}
	restored := call("CreateCluster", request("SourceBackupId", last))
	if at(restored, "Cluster.State") != "INITIALIZED" || at(restored, "Cluster.Certificates.ClusterCertificate") != signed["SignedCert"] {
		t.Fatalf("restored %v", restored)
	}
	if gone := call("DeleteCluster", map[string]any{"ClusterId": at(restored, "Cluster.ClusterId")}); at(gone, "Cluster.State") != "DELETE_IN_PROGRESS" {
		t.Fatalf("deleted %v", gone)
	}
	refused("DescribeBackups", map[string]any{"SortAscending": true}, bad, "SortAscending")

	// A copy names the cluster of its source, also back in the first Region,
	// but is neither its newest backup nor subject to its retention policy.
	filter := map[string]any{"Filters": map[string]any{"clusterIds": []any{cluster}}}
	call("CopyBackupToRegion", map[string]any{"BackupId": last, "DestinationRegion": "ap-northeast-1"})
	copied := at(in("ap-northeast-1", "DescribeBackups", filter), "Backups.0")
	if at(copied, "SourceBackup") != last || at(copied, "SourceCluster") != cluster {
		t.Fatalf("copy %v", copied)
	}
	in("ap-northeast-1", "CopyBackupToRegion", map[string]any{"BackupId": at(copied, "BackupId"), "DestinationRegion": "us-east-1"})
	back := at(backups("sourceBackupIds", at(copied, "BackupId")), "0.BackupId")
	h.now = h.now.Add(40 * cloudHSMDay)
	if ready := backups("states", "READY"); len(ready) != 2 || len(backups("clusterIds", cluster)) != 2 {
		t.Fatalf("after the retention period %v", ready)
	}
	// A full Region refuses a backup until one is deleted, and then replaces it.
	remove := map[string]any{"ClusterId": cluster, "HsmId": at(described(), "Hsms.0.HsmId")}
	refused("DeleteHsm", remove, bad, "at most 2 backup")
	call("DeleteBackup", map[string]any{"BackupId": back})
	call("DeleteHsm", remove)
	refused("RestoreBackup", map[string]any{"BackupId": back}, missing, "does not exist")
}
