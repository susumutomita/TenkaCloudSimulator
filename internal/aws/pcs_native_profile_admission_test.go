package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const pcsEC2Trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}}]}`

func pcsProfileNativeSeed(t *testing.T, p managedQueryProbe, name, trust string) IAMInstanceProfile {
	t.Helper()
	clusterARN := pcsProfileNativeCluster(t, p)
	roleName := "AWSPCS" + name
	p.call("CreateRole", "", url.Values{"RoleName": {roleName}, "AssumeRolePolicyDocument": {trust}}, 200, "CreateRoleResponse")
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {name}}, 200, "CreateInstanceProfileResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {name}, "RoleName": {roleName}}, 200, "AddRoleToInstanceProfileResponse")
	pcsProfileRegistrationPolicy(t, p, roleName, clusterARN)
	body := p.call("GetInstanceProfile", "", url.Values{"InstanceProfileName": {name}}, 200, "GetInstanceProfileResponse")
	var out struct {
		Result struct {
			Profile IAMInstanceProfile `xml:"InstanceProfile"`
		} `xml:"GetInstanceProfileResult"`
	}
	if err := xml.Unmarshal([]byte(body), &out); err != nil || len(out.Result.Profile.Roles) != 1 {
		t.Fatalf("actual native profile seed: %v", err)
	}
	return out.Result.Profile
}

func TestPCSNativeProfilePassRoleAndCurrentLifetime(t *testing.T) {
	p := newManagedQueryProbe(t)
	peer := newManagedQueryProbe(t)
	original := pcsProfileNativeSeed(t, p, "Compute", pcsEC2Trust)
	clusterARN := pcsProfileNativeCluster(t, p)
	pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pcs:GetCluster","Resource":"*"},{"Effect":"Allow","Action":"iam:PassRole","Resource":"arn:aws:iam::000000000000:role/AWSPCSCompute","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.gateway.Identities.Set("learner", policy); err != nil {
		t.Fatal(err)
	}
	decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	read := func(arn string, expected *pcsNativeProfileBinding, eval func(string, string, core.PolicyContext) string) (pcsNativeProfileBinding, error) {
		t.Helper()
		tx, err := p.gateway.Store.Database().BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return admitPCSInstanceProfile(context.Background(), tx, arn, clusterARN, expected, eval)
	}
	before, other := launchTemplateFrame(t, p.gateway.Store.Database()), launchTemplateFrame(t, peer.gateway.Store.Database())
	observed := false
	checked := func(action, resource string, values core.PolicyContext) string {
		observed = true
		if action != "iam:PassRole" || resource != original.Roles[0].Arn || !reflect.DeepEqual(values, core.PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}) {
			t.Fatal("profile consumer used noncanonical role or caller-selected service context")
		}
		return decide(action, resource, values)
	}
	bound, err := read(original.Arn, nil, checked)
	if !observed {
		t.Fatal("current profile admission omitted exact role authorization")
	}

	if err != nil || bound.ProfileID != original.InstanceProfileID || bound.RoleID != original.Roles[0].RoleID || bound.RoleARN != original.Roles[0].Arn {
		t.Fatalf("actual profile/role admission failed: %v", err)
	}
	if _, err = read(original.Arn, &bound, nil); err == nil {
		t.Fatal("missing captured evaluator inherited authority")
	}
	for _, arn := range []string{"arn:aws:iam::111111111111:instance-profile/Compute", iamInstanceProfileARN + "missing", iamInstanceProfileARN + "compute", iamInstanceProfileARN + "path/Compute"} {
		if _, err = read(arn, nil, decide); !errors.Is(err, errPCSProfileDependency) {
			t.Fatalf("invalid profile accepted: %v", err)
		}
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("read-only current admission changed owner or peer")
	}
	p.call("UpdateAssumeRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyDocument": {lambdaServiceTrust}}, 200, "UpdateAssumeRolePolicyResponse")
	if _, err = read(original.Arn, &bound, decide); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("current role trust drift was ignored: %v", err)
	}
	p.call("UpdateAssumeRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyDocument": {pcsEC2Trust}}, 200, "UpdateAssumeRolePolicyResponse")
	if _, err = read(original.Arn, &bound, decide); err != nil {
		t.Fatalf("actual repaired trust failed: %v", err)
	}
	denied := core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Deny", Action: core.StringList{"*"}, Resource: core.StringList{"*"}}}}
	if err = p.gateway.Identities.Set("learner", denied); err != nil {
		t.Fatal(err)
	}
	fresh, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = read(original.Arn, &bound, fresh); !errors.Is(err, errPCSProfileAuthority) {
		t.Fatalf("revoked current role admitted: %v", err)
	}
	if _, err = read(original.Arn, &bound, decide); err != nil {
		t.Fatalf("captured policy was reread while holding provider Tx: %v", err)
	}
	// Policy replacement is intentional; every admission itself is read-only.
	before = launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(original.Arn, &bound, fresh); !errors.Is(err, errPCSProfileAuthority) {
		t.Fatal(err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("refused authority changed owner or peer")
	}
	p.call("RemoveRoleFromInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"AWSPCSCompute"}}, 200, "RemoveRoleFromInstanceProfileResponse")
	p.call("DeleteRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyName": {"pcs-registration"}}, 200, "DeleteRolePolicyResponse")
	p.call("DeleteRole", "", url.Values{"RoleName": {"AWSPCSCompute"}}, 200, "DeleteRoleResponse")
	p.call("CreateRole", "", url.Values{"RoleName": {"AWSPCSCompute"}, "AssumeRolePolicyDocument": {pcsEC2Trust}}, 200, "CreateRoleResponse")
	pcsProfileRegistrationPolicy(t, p, "AWSPCSCompute", clusterARN)
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"AWSPCSCompute"}}, 200, "AddRoleToInstanceProfileResponse")
	if _, err = read(original.Arn, &bound, decide); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("same-name role adopted an old binding: %v", err)
	}
	replacement, err := read(original.Arn, nil, decide)
	if err != nil || replacement.RoleID == bound.RoleID || replacement.ProfileID != bound.ProfileID {
		t.Fatalf("new actual role lifetime not independently admitted: %v", err)
	}
	p.call("RemoveRoleFromInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"AWSPCSCompute"}}, 200, "RemoveRoleFromInstanceProfileResponse")
	p.call("DeleteInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}}, 200, "DeleteInstanceProfileResponse")
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}}, 200, "CreateInstanceProfileResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"AWSPCSCompute"}}, 200, "AddRoleToInstanceProfileResponse")
	if _, err = read(original.Arn, &replacement, decide); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("same-name profile adopted an old binding: %v", err)
	}
	newest, err := read(original.Arn, nil, decide)
	if err != nil || newest.ProfileID == replacement.ProfileID || newest.RoleID != replacement.RoleID {
		t.Fatalf("new profile lifetime not independently admitted: %v", err)
	}
	if launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("native IAM lifecycle changed independent peer")
	}
}

func TestPCSNativeProfileRequiresActualEC2Trust(t *testing.T) {
	for _, trial := range []struct{ name, trust string }{
		{"lambda", lambdaServiceTrust},
		{"deny", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}},{"Effect":"Deny","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}}]}`},
	} {
		t.Run(trial.name, func(t *testing.T) {
			p := newManagedQueryProbe(t)
			profile := pcsProfileNativeSeed(t, p, "Compute", trial.trust)
			clusterARN := pcsProfileNativeCluster(t, p)
			decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
			if err != nil {
				t.Fatal(err)
			}
			before := launchTemplateFrame(t, p.gateway.Store.Database())
			tx, err := p.gateway.Store.Database().BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = admitPCSInstanceProfile(context.Background(), tx, profile.Arn, clusterARN, nil, decide)
			tx.Rollback()
			if !errors.Is(err, errPCSProfileDependency) {
				t.Fatalf("non-EC2 or explicit-deny trust admitted: %v", err)
			}
			if !reflect.DeepEqual(before, launchTemplateFrame(t, p.gateway.Store.Database())) {
				t.Fatal("trust refusal mutated profile state")
			}
		})
	}
}

func TestPCSNativeProfileUnrelatedDenyAndUnavailableState(t *testing.T) {
	p := newManagedQueryProbe(t)
	peer := newManagedQueryProbe(t)
	trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}},{"Effect":"Deny","Action":"sts:AssumeRole","Principal":{"Service":"lambda.amazonaws.com"}}]}`
	profile := pcsProfileNativeSeed(t, p, "Compute", trust)
	clusterARN := pcsProfileNativeCluster(t, p)
	pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
	decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
	if err != nil {
		t.Fatal(err)
	}
	read := func(arn string) (pcsNativeProfileBinding, error) {
		t.Helper()
		tx, err := p.gateway.Store.Database().BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return admitPCSInstanceProfile(context.Background(), tx, arn, clusterARN, nil, decide)
	}
	before, other := launchTemplateFrame(t, p.gateway.Store.Database()), launchTemplateFrame(t, peer.gateway.Store.Database())
	if _, err = read(profile.Arn); err != nil {
		t.Fatalf("unrelated service Deny incorrectly blocked explicit EC2 trust: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("positive admission mutated owner or peer")
	}
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {"Empty"}}, 200, "CreateInstanceProfileResponse")
	before = launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(iamInstanceProfileARN + "Empty"); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("empty actual profile admitted: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("empty-profile refusal mutated state")
	}
	badTrust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"},"Condition":{"StringEquals":{"sts:ExternalId":"conditional"}}}]}`
	p.call("CreateRole", "", url.Values{"RoleName": {"Conditional"}, "AssumeRolePolicyDocument": {badTrust}}, 400, "MalformedPolicyDocument")
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("unsupported native EC2 conditional trust created authority")
	}
	// The direct malformed-input guard is not a claim this trust can be saved
	// through the ordinary native IAM API.
	if err = pcsEC2ServiceTrust(badTrust); err == nil {
		t.Fatal("direct bounded trust guard ignored a conditional service statement")
	}
	var created string
	if err = p.gateway.Store.Database().QueryRow(`SELECT created FROM aws_iam_instance_profiles WHERE name='Compute'`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if _, err = p.gateway.Store.Database().Exec(`UPDATE aws_iam_instance_profiles SET created='damaged' WHERE name='Compute'`); err != nil {
		t.Fatal(err)
	}
	damaged := launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(profile.Arn); err == nil || errors.Is(err, errPCSProfileAuthority) {
		t.Fatalf("corrupt profile was admitted or mislabeled IAM denial: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != damaged || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("corrupt-profile read changed owner/peer frame")
	}
	if _, err = p.gateway.Store.Database().Exec(`UPDATE aws_iam_instance_profiles SET created=? WHERE name='Compute'`, created); err != nil {
		t.Fatal(err)
	}
	repaired, err := read(profile.Arn)
	if err != nil || repaired.ProfileID != profile.InstanceProfileID {
		t.Fatalf("actual profile repair was not observed: %v", err)
	}
	if _, err = p.gateway.Store.Database().Exec(`ALTER TABLE aws_iam_instance_profiles RENAME TO unavailable_profiles`); err != nil {
		t.Fatal(err)
	}
	unavailable := launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(profile.Arn); err == nil || errors.Is(err, errPCSProfileAuthority) || errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("unavailable native store inherited or mislabeled authority: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != unavailable || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("unavailable-store read changed owner/peer frame")
	}
	if _, err = p.gateway.Store.Database().Exec(`ALTER TABLE unavailable_profiles RENAME TO aws_iam_instance_profiles`); err != nil {
		t.Fatal(err)
	}
	final, err := read(profile.Arn)
	if err != nil || final != repaired {
		t.Fatalf("restored actual profile differs: %v", err)
	}
}

func TestPCSNativeProfileInterruptedActualRead(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "elapsed deadline", true: "cancel at read"}[canceled], func(t *testing.T) {
			p := newManagedQueryProbe(t)
			peer := newManagedQueryProbe(t)
			profile := pcsProfileNativeSeed(t, p, "Compute", pcsEC2Trust)
			clusterARN := pcsProfileNativeCluster(t, p)
			pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
			decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
			if err != nil {
				t.Fatal(err)
			}
			before, other := launchTemplateFrame(t, p.gateway.Store.Database()), launchTemplateFrame(t, peer.gateway.Store.Database())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			seen := make(chan error, 1)
			conn, err := p.gateway.Store.Database().Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				return raw.(driver.Conn).Raw().SetAuthorizer(func(action sqlite3.AuthorizerActionCode, table, field, _, _ string) sqlite3.AuthorizerReturnCode {
					if action == sqlite3.AUTH_READ && table == "aws_iam_instance_profiles" && field == "name" {
						select {
						case seen <- ctx.Err():
						default:
						}
						if canceled {
							cancel()
						}
						<-ctx.Done()
					}
					return sqlite3.AUTH_OK
				})
			})
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			tx, err := p.gateway.Store.Database().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			_, err = admitPCSInstanceProfile(ctx, tx, profile.Arn, clusterARN, nil, decide)
			tx.Rollback()
			if err == nil || errors.Is(err, errPCSProfileAuthority) {
				t.Fatalf("interrupted actual native read admitted or mislabeled IAM: %v", err)
			}
			reason := context.DeadlineExceeded
			if canceled {
				reason = context.Canceled
			}
			if ctx.Err() != reason || (!canceled && time.Since(began) < 900*time.Millisecond) {
				t.Fatal("requested actual read interruption was not observed")
			}
			select {
			case prior := <-seen:
				if prior != nil {
					t.Fatal("context ended before actual profile SQL read")
				}
			default:
				t.Fatal("no actual native profile read observed")
			}
			conn, err = p.gateway.Store.Database().Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error { return raw.(driver.Conn).Raw().SetAuthorizer(nil) })
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if launchTemplateFrame(t, p.gateway.Store.Database()) != before || launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
				t.Fatal("interrupted read changed owner or peer")
			}
			tx, err = p.gateway.Store.Database().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			repaired, err := admitPCSInstanceProfile(t.Context(), tx, profile.Arn, clusterARN, nil, decide)
			tx.Rollback()
			if err != nil || repaired.ProfileID != profile.InstanceProfileID || repaired.RoleID != profile.Roles[0].RoleID {
				t.Fatalf("healthy current native read did not recover: %v", err)
			}
		})
	}
}

func pcsProfileNativeJSON(t *testing.T, p managedQueryProbe, action string, input map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/x-amz-json-1.0")
	request.Header.Set("X-Amz-Target", "AWSParallelComputingService."+action)
	request.Header.Set("X-Simulator-Service", "pcs")
	response := httptest.NewRecorder()
	p.gateway.ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("actual PCS %s failed: HTTP%d %s", action, response.Code, response.Body.String())
	}
	var out map[string]any
	if err = json.Unmarshal(response.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func pcsProfileNativeCluster(t *testing.T, p managedQueryProbe) string {
	t.Helper()
	if p.gateway.Catalog == nil {
		stacks, err := NewStackStore(p.gateway.Store.Database())
		if err != nil {
			t.Fatal(err)
		}
		p.gateway.Stacks = stacks
		f := ec2VPCFixture{t, p.gateway, stacks, p.gateway.Store}
		group := launchTemplateNativeSeed(t, f)
		body := f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeSecurityGroups"}, "GroupId.1": {group}}), 200, "")
		var groups struct {
			Items []struct {
				VPC string `xml:"vpcId"`
			} `xml:"securityGroupInfo>item"`
		}
		if err = xml.Unmarshal([]byte(body), &groups); err != nil || len(groups.Items) != 1 || groups.Items[0].VPC == "" {
			t.Fatalf("native parent scope: %v %s", err, body)
		}
		body = f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"CreateSubnet"}, "VpcId": {groups.Items[0].VPC}, "CidrBlock": {"10.90.1.0/24"}}), 200, "")
		var subnet struct {
			ID string `xml:"subnet>subnetId"`
		}
		if err = xml.Unmarshal([]byte(body), &subnet); err != nil || subnet.ID == "" {
			t.Fatalf("native subnet: %v %s", err, body)
		}
		engine, err := catalog.New(p.gateway.Store.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: p.gateway.Identities.DecisionContext, AuthorizeSnapshot: p.gateway.Identities.DecisionSnapshot}, catalog.Services())
		if err != nil {
			t.Fatal(err)
		}
		p.gateway.Catalog = engine
		p.gateway.CatalogOwns = engine.Owns
		out := pcsProfileNativeJSON(t, p, "CreateCluster", map[string]any{"clusterName": "profile-cluster", "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL", "networking": map[string]any{"subnetIds": []string{subnet.ID}, "securityGroupIds": []string{group}}})
		cluster, ok := out["cluster"].(map[string]any)
		if !ok || cluster["status"] != "CREATING" {
			t.Fatal("cluster seed invented provisioned scheduler")
		}
		arn, ok := cluster["arn"].(string)
		if !ok || arn == "" {
			t.Fatal("cluster seed omitted native identity")
		}
		return arn
	}
	out := pcsProfileNativeJSON(t, p, "ListClusters", map[string]any{})
	rows, ok := out["clusters"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatal("expected owned actual cluster")
	}
	cluster := rows[0].(map[string]any)
	arn, ok := cluster["arn"].(string)
	if !ok || arn == "" {
		t.Fatal("actual cluster identity missing")
	}
	return arn
}

func pcsProfileRegistrationPolicy(t *testing.T, p managedQueryProbe, role, clusterARN string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "pcs:RegisterComputeNodeGroupInstance", "Resource": clusterARN}}})
	if err != nil {
		t.Fatal(err)
	}
	p.call("PutRolePolicy", "", url.Values{"RoleName": {role}, "PolicyName": {"pcs-registration"}, "PolicyDocument": {string(raw)}}, 200, "PutRolePolicyResponse")
}

func TestPCSNativeProfileRequiresPCSRoleNameAndRegistrationPermission(t *testing.T) {
	p := newManagedQueryProbe(t)
	peer := newManagedQueryProbe(t)
	profile := pcsProfileNativeSeed(t, p, "Compute", pcsEC2Trust)
	pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
	clusterARN, peerCluster := pcsProfileNativeCluster(t, p), pcsProfileNativeCluster(t, peer)
	decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
	if err != nil {
		t.Fatal(err)
	}
	read := func(arn string) (pcsNativeProfileBinding, error) {
		t.Helper()
		tx, err := p.gateway.Store.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return admitPCSInstanceProfile(t.Context(), tx, arn, clusterARN, nil, decide)
	}
	other := launchTemplateFrame(t, peer.gateway.Store.Database())
	p.call("CreateRole", "", url.Values{"RoleName": {"Compute"}, "AssumeRolePolicyDocument": {pcsEC2Trust}}, 200, "CreateRoleResponse")
	pcsProfileRegistrationPolicy(t, p, "Compute", clusterARN)
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {"Unprefixed"}}, 200, "CreateInstanceProfileResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {"Unprefixed"}, "RoleName": {"Compute"}}, 200, "AddRoleToInstanceProfileResponse")
	before := launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(iamInstanceProfileARN + "Unprefixed"); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("root role without required AWSPCS prefix admitted: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("role-name refusal changed state")
	}
	p.call("DeleteRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyName": {"pcs-registration"}}, 200, "DeleteRolePolicyResponse")
	before = launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(profile.Arn); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("role without registration permission admitted: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("missing-role-permission refusal changed state")
	}
	pcsProfileRegistrationPolicy(t, p, "AWSPCSCompute", peerCluster)
	before = launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(profile.Arn); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("unrelated cluster registration authority was adopted: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("wrong-cluster refusal changed state")
	}
	pcsProfileRegistrationPolicy(t, p, "AWSPCSCompute", clusterARN)
	deny, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Deny", "Action": "pcs:RegisterComputeNodeGroupInstance", "Resource": clusterARN}}})
	p.call("PutRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyName": {"registration-deny"}, "PolicyDocument": {string(deny)}}, 200, "PutRolePolicyResponse")
	before = launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(profile.Arn); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("contained role's actual explicit registration Deny lost: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("denied-role read changed state")
	}
	p.call("DeleteRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyName": {"registration-deny"}}, 200, "DeleteRolePolicyResponse")
	repaired, err := read(profile.Arn)
	if err != nil || repaired.ClusterARN != clusterARN {
		t.Fatalf("actual repaired cluster registration permission not observed: %v", err)
	}
	if launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("role eligibility checks changed peer")
	}
}

func TestPCSNativeProfileCurrentManagedRegistrationAndAggregate(t *testing.T) {
	p := newManagedQueryProbe(t)
	peer := newManagedQueryProbe(t)
	profile := pcsProfileNativeSeed(t, p, "Compute", pcsEC2Trust)
	pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
	clusterARN := pcsProfileNativeCluster(t, p)
	decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
	if err != nil {
		t.Fatal(err)
	}
	read := func() (pcsNativeProfileBinding, error) {
		t.Helper()
		tx, err := p.gateway.Store.Database().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return admitPCSInstanceProfile(t.Context(), tx, profile.Arn, clusterARN, nil, decide)
	}
	other := launchTemplateFrame(t, peer.gateway.Store.Database())
	p.call("DeleteRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyName": {"pcs-registration"}}, 200, "DeleteRolePolicyResponse")
	allow, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "pcs:RegisterComputeNodeGroupInstance", "Resource": clusterARN}}})
	body := p.call("CreatePolicy", "", url.Values{"PolicyName": {"PCSRegistration"}, "PolicyDocument": {string(allow)}}, 200, "CreatePolicyResponse")
	managed := queryPolicy(t, body)
	p.call("AttachRolePolicy", "", url.Values{"RoleName": {"AWSPCSCompute"}, "PolicyArn": {managed.Arn}}, 200, "AttachRolePolicyResponse")
	current, err := read()
	if err != nil {
		t.Fatalf("actual attached default managed registration grant not observed: %v", err)
	}
	deny, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Deny", "Action": "pcs:RegisterComputeNodeGroupInstance", "Resource": clusterARN}}})
	p.call("CreatePolicyVersion", "", url.Values{"PolicyArn": {managed.Arn}, "PolicyDocument": {string(deny)}, "SetAsDefault": {"true"}}, 200, "<VersionId>v2</VersionId>")
	before := launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("old managed grant was cached after current default Deny: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != before {
		t.Fatal("current managed denial changed stored frame")
	}
	p.call("SetDefaultPolicyVersion", "", url.Values{"PolicyArn": {managed.Arn}, "VersionId": {"v1"}}, 200, "SetDefaultPolicyVersionResponse")
	restored, err := read()
	if err != nil || restored != current {
		t.Fatalf("actual managed policy repair did not restore same binding: %v", err)
	}
	var aggregate string
	if err = p.gateway.Store.Database().QueryRow(`SELECT document FROM identity_policies WHERE name='AWSPCSCompute'`).Scan(&aggregate); err != nil {
		t.Fatal(err)
	}
	if _, err = p.gateway.Store.Database().Exec(`UPDATE identity_policies SET document=? WHERE name='AWSPCSCompute'`, string(deny)); err != nil {
		t.Fatal(err)
	}
	damaged := launchTemplateFrame(t, p.gateway.Store.Database())
	if _, err = read(); err == nil || errors.Is(err, errPCSProfileAuthority) || errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("stale aggregate was adopted or mislabeled caller/policy denial: %v", err)
	}
	if launchTemplateFrame(t, p.gateway.Store.Database()) != damaged {
		t.Fatal("aggregate inconsistency read changed stored frame")
	}
	if _, err = p.gateway.Store.Database().Exec(`UPDATE identity_policies SET document=? WHERE name='AWSPCSCompute'`, aggregate); err != nil {
		t.Fatal(err)
	}
	repaired, err := read()
	if err != nil || repaired != current {
		t.Fatalf("actual aggregate repair not observed: %v", err)
	}
	if launchTemplateFrame(t, peer.gateway.Store.Database()) != other {
		t.Fatal("managed role authorization changed populated peer")
	}
}
