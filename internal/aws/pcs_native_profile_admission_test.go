package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const pcsEC2Trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}}]}`

func pcsProfileNativeSeed(t *testing.T, p managedQueryProbe, name, trust string) IAMInstanceProfile {
	t.Helper()
	p.call("CreateRole", "", url.Values{"RoleName": {name}, "AssumeRolePolicyDocument": {trust}}, 200, "CreateRoleResponse")
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {name}}, 200, "CreateInstanceProfileResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {name}, "RoleName": {name}}, 200, "AddRoleToInstanceProfileResponse")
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
	pcsProfileNativeSeed(t, peer, "Compute", pcsEC2Trust)
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pcs:GetCluster","Resource":"*"},{"Effect":"Allow","Action":"iam:PassRole","Resource":"arn:aws:iam::000000000000:role/Compute","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}]}`))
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
		return admitPCSInstanceProfile(context.Background(), tx, arn, expected, eval)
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
	p.call("UpdateAssumeRolePolicy", "", url.Values{"RoleName": {"Compute"}, "PolicyDocument": {lambdaServiceTrust}}, 200, "UpdateAssumeRolePolicyResponse")
	if _, err = read(original.Arn, &bound, decide); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("current role trust drift was ignored: %v", err)
	}
	p.call("UpdateAssumeRolePolicy", "", url.Values{"RoleName": {"Compute"}, "PolicyDocument": {pcsEC2Trust}}, 200, "UpdateAssumeRolePolicyResponse")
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
	p.call("RemoveRoleFromInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"Compute"}}, 200, "RemoveRoleFromInstanceProfileResponse")
	p.call("DeleteRole", "", url.Values{"RoleName": {"Compute"}}, 200, "DeleteRoleResponse")
	p.call("CreateRole", "", url.Values{"RoleName": {"Compute"}, "AssumeRolePolicyDocument": {pcsEC2Trust}}, 200, "CreateRoleResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"Compute"}}, 200, "AddRoleToInstanceProfileResponse")
	if _, err = read(original.Arn, &bound, decide); !errors.Is(err, errPCSProfileDependency) {
		t.Fatalf("same-name role adopted an old binding: %v", err)
	}
	replacement, err := read(original.Arn, nil, decide)
	if err != nil || replacement.RoleID == bound.RoleID || replacement.ProfileID != bound.ProfileID {
		t.Fatalf("new actual role lifetime not independently admitted: %v", err)
	}
	p.call("RemoveRoleFromInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"Compute"}}, 200, "RemoveRoleFromInstanceProfileResponse")
	p.call("DeleteInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}}, 200, "DeleteInstanceProfileResponse")
	p.call("CreateInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}}, 200, "CreateInstanceProfileResponse")
	p.call("AddRoleToInstanceProfile", "", url.Values{"InstanceProfileName": {"Compute"}, "RoleName": {"Compute"}}, 200, "AddRoleToInstanceProfileResponse")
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
			decide, err := p.gateway.Identities.DecisionSnapshotWithContext(context.Background(), core.Administrator)
			if err != nil {
				t.Fatal(err)
			}
			before := launchTemplateFrame(t, p.gateway.Store.Database())
			tx, err := p.gateway.Store.Database().BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = admitPCSInstanceProfile(context.Background(), tx, profile.Arn, nil, decide)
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
		return admitPCSInstanceProfile(context.Background(), tx, arn, nil, decide)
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
			_, err = admitPCSInstanceProfile(ctx, tx, profile.Arn, nil, decide)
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
			repaired, err := admitPCSInstanceProfile(t.Context(), tx, profile.Arn, nil, decide)
			tx.Rollback()
			if err != nil || repaired.ProfileID != profile.InstanceProfileID || repaired.RoleID != profile.Roles[0].RoleID {
				t.Fatalf("healthy current native read did not recover: %v", err)
			}
		})
	}
}
