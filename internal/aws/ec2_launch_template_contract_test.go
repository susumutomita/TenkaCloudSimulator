package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func ltContractCreate(t *testing.T, f ec2VPCFixture, name, group, token string) ec2LaunchTemplateWire {
	t.Helper()
	form := url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {name}, "LaunchTemplateData.SecurityGroupId.1": {group}}
	if token != "" {
		form.Set("ClientToken", token)
	}
	body := f.expect(f.call("", "us-east-1", nil, form), 200, "")
	var out struct {
		Template ec2LaunchTemplateWire `xml:"launchTemplate"`
	}
	if err := xml.Unmarshal([]byte(body), &out); err != nil || !ec2LaunchTemplateID.MatchString(out.Template.ID) {
		t.Fatalf("native launch-template create: %v", err)
	}
	return out.Template
}

func ltContractList(t *testing.T, f ec2VPCFixture, fields url.Values) []ec2LaunchTemplateWire {
	t.Helper()
	if fields == nil {
		fields = url.Values{}
	}
	fields.Set("Action", "DescribeLaunchTemplates")
	body := f.expect(f.call("", "us-east-1", nil, fields), 200, "")
	var out struct {
		Templates []ec2LaunchTemplateWire `xml:"launchTemplates>item"`
	}
	if err := xml.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Templates
}

func TestEC2LaunchTemplateActualSelectorsAndStrictQueries(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	alpha := ltContractCreate(t, f, "alpha-template", group, "")
	beta := ltContractCreate(t, f, "beta-template", group, "")
	ltContractCreate(t, peer, "alpha-template", peerGroup, "")
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	for _, selector := range []url.Values{{"LaunchTemplateId.1": {beta.ID}}, {"LaunchTemplateName.1": {beta.Name}}} {
		rows := ltContractList(t, f, selector)
		if len(rows) != 1 || rows[0] != beta {
			t.Fatal("exact selector returned another physical template")
		}
	}
	for _, version := range []string{"1", "$Default", "$Latest"} {
		body := f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplateVersions"}, "LaunchTemplateName": {alpha.Name}, "LaunchTemplateVersion.1": {version}}), 200, "")
		var out struct {
			Versions []ec2LaunchTemplateVersionWire `xml:"launchTemplateVersionSet>item"`
		}
		if err := xml.Unmarshal([]byte(body), &out); err != nil || len(out.Versions) != 1 || out.Versions[0].ID != alpha.ID || out.Versions[0].Number != 1 || !out.Versions[0].Default || !reflect.DeepEqual(out.Versions[0].Groups, []string{group}) {
			t.Fatalf("actual immutable version selector failed: %v", err)
		}
	}
	cases := []struct {
		name, action, code string
		fields             url.Values
	}{
		{"short name", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"ab"}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"duplicate token", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "ClientToken": {"one", "two"}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"long token", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "ClientToken": {strings.Repeat("t", 129)}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"token control", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "ClientToken": {"bad\nvalue"}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"long description", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "VersionDescription": {strings.Repeat("d", 256)}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"description control", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "VersionDescription": {"bad\x00value"}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"duplicate SG", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "LaunchTemplateData.SecurityGroupId.1": {group}, "LaunchTemplateData.SecurityGroupId.2": {group}}},
		{"sparse SG", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "LaunchTemplateData.SecurityGroupId.2": {group}}},
		{"noncanonical index", "CreateLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateName": {"strict-query"}, "LaunchTemplateData.SecurityGroupId.01": {group}}},
		{"dry run", "CreateLaunchTemplate", "UnsupportedOperation", url.Values{"LaunchTemplateName": {"strict-query"}, "DryRun": {"true"}, "LaunchTemplateData.SecurityGroupId.1": {group}}},
		{"mixed selectors", "DescribeLaunchTemplates", "InvalidParameterValue", url.Values{"LaunchTemplateId.1": {alpha.ID}, "LaunchTemplateName.1": {alpha.Name}}},
		{"malformed ID", "DescribeLaunchTemplates", "InvalidLaunchTemplateId.Malformed", url.Values{"LaunchTemplateId.1": {"lt-not-an-id"}}},
		{"duplicate names", "DescribeLaunchTemplates", "InvalidParameterValue", url.Values{"LaunchTemplateName.1": {alpha.Name}, "LaunchTemplateName.2": {alpha.Name}}},
		{"sparse selector", "DescribeLaunchTemplates", "InvalidParameterValue", url.Values{"LaunchTemplateId.2": {alpha.ID}}},
		{"unsupported pagination", "DescribeLaunchTemplates", "UnsupportedOperation", url.Values{"MaxResults": {"5"}}},
		{"unsupported filters", "DescribeLaunchTemplates", "UnsupportedOperation", url.Values{"Filter.1.Name": {"launch-template-name"}, "Filter.1.Value.1": {alpha.Name}}},
		{"missing version target", "DescribeLaunchTemplateVersions", "InvalidParameterValue", url.Values{}},
		{"ambiguous version target", "DescribeLaunchTemplateVersions", "InvalidParameterValue", url.Values{"LaunchTemplateId": {alpha.ID}, "LaunchTemplateName": {alpha.Name}}},
		{"unsupported version", "DescribeLaunchTemplateVersions", "InvalidParameterValue", url.Values{"LaunchTemplateId": {alpha.ID}, "LaunchTemplateVersion.1": {"2"}}},
		{"multiple versions", "DescribeLaunchTemplateVersions", "UnsupportedOperation", url.Values{"LaunchTemplateId": {alpha.ID}, "LaunchTemplateVersion.1": {"1"}, "LaunchTemplateVersion.2": {"$Latest"}}},
		{"unsupported version range", "DescribeLaunchTemplateVersions", "UnsupportedOperation", url.Values{"LaunchTemplateId": {alpha.ID}, "MinVersion": {"1"}}},
		{"missing deletion target", "DeleteLaunchTemplate", "InvalidParameterValue", url.Values{}},
		{"ambiguous deletion target", "DeleteLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateId": {alpha.ID}, "LaunchTemplateName": {alpha.Name}}},
		{"duplicate deletion ID", "DeleteLaunchTemplate", "InvalidParameterValue", url.Values{"LaunchTemplateId": {alpha.ID, alpha.ID}}},
	}
	for _, trial := range cases {
		t.Run(trial.name, func(t *testing.T) {
			trial.fields.Set("Action", trial.action)
			f.expect(f.call("", "us-east-1", nil, trial.fields), 400, trial.code)
		})
	}
	// Instance-scoped exercise handoff must not inherit operator mutation rights.
	scoped := context.WithValue(context.Background(), consoleInstanceBoundaryKey{}, consoleInstanceBoundary{region: "us-east-1"})
	for _, form := range []url.Values{
		{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"scoped-refusal"}, "LaunchTemplateData.SecurityGroupId.1": {group}},
		{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {alpha.ID}},
	} {
		f.expect(f.call("", "us-east-1", scoped, form), 403, "UnauthorizedOperation")
	}
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("read/refusal/instance handoff changed owner or peer frame")
	}
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateName": {beta.Name}}), 200, "")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplateVersions"}, "LaunchTemplateName": {beta.Name}}), 400, "InvalidLaunchTemplateName.NotFoundException")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {alpha.ID}}), 200, "")
	if rows := ltContractList(t, f, nil); len(rows) != 0 {
		t.Fatal("native cleanup left an active template")
	}
}

func TestEC2LaunchTemplateConcurrentTokenAndName(t *testing.T) {
	for _, sameToken := range []bool{true, false} {
		t.Run(fmt.Sprintf("same-token=%t", sameToken), func(t *testing.T) {
			f := newEC2VPCFixture(t)
			peer := newEC2VPCFixture(t)
			group := launchTemplateNativeSeed(t, f)
			peerGroup := launchTemplateNativeSeed(t, peer)
			ltContractCreate(t, peer, "peer-template", peerGroup, "")
			other := launchTemplateFrame(t, peer.store.Database())
			ready := make(chan struct{})
			responses := make(chan *httptest.ResponseRecorder, 2)
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					token := "shared-token"
					if !sameToken {
						token = fmt.Sprintf("separate-token-%d", i)
					}
					form := url.Values{"Action": {"CreateLaunchTemplate"}, "Version": {"2016-11-15"}, "LaunchTemplateName": {"race-template"}, "ClientToken": {token}, "LaunchTemplateData.SecurityGroupId.1": {group}}
					<-ready
					responses <- f.call("", "us-east-1", nil, form)
				}(i)
			}
			close(ready)
			wg.Wait()
			close(responses)
			successful := []ec2LaunchTemplateWire{}
			refused := 0
			for response := range responses {
				if response.Code == 200 {
					var result struct {
						Template ec2LaunchTemplateWire `xml:"launchTemplate"`
					}
					if err := xml.Unmarshal(response.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					successful = append(successful, result.Template)
				} else {
					f.expect(response, 400, "InvalidLaunchTemplateName.AlreadyExistsException")
					refused++
				}
			}
			want := 1
			if sameToken {
				want = 2
			}
			if len(successful) != want || refused != 2-want {
				t.Fatalf("unexpected concurrent outcomes: success=%d refused=%d", len(successful), refused)
			}
			if sameToken && successful[0] != successful[1] {
				t.Fatal("same-token concurrent requests returned different immutable receipts")
			}
			rows := ltContractList(t, f, nil)
			if len(rows) != 1 || rows[0] != successful[0] {
				t.Fatal("concurrent creates duplicated or discarded actual stored identity")
			}
			var receipts int
			if err := f.store.Database().QueryRow(`SELECT count(*) FROM aws_ec2_launch_template_tokens`).Scan(&receipts); err != nil || receipts != 1 {
				t.Fatalf("concurrent native receipt rows=%d err=%v", receipts, err)
			}
			if launchTemplateFrame(t, peer.store.Database()) != other {
				t.Fatal("concurrent requests changed independent peer")
			}
		})
	}
}

func TestEC2LaunchTemplateActiveQuotaRefusalAndRepair(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	ltContractCreate(t, peer, "same-team-name", peerGroup, "")
	var first ec2LaunchTemplateWire
	for i := 0; i < 20; i++ {
		created := ltContractCreate(t, f, fmt.Sprintf("slot-%03d", i), group, "")
		if i == 0 {
			first = created
		}
	}
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	form := url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"capacity-retry"}, "ClientToken": {"capacity-token"}, "LaunchTemplateData.SecurityGroupId.1": {group}}
	f.expect(f.call("", "us-east-1", nil, form), 400, "ResourceLimitExceeded")
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("quota refusal left a partial resource/token or changed peer")
	}
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {first.ID}}), 200, "")
	body := f.expect(f.call("", "us-east-1", nil, form), 200, "")
	if !strings.Contains(body, "<launchTemplateName>capacity-retry</launchTemplateName>") {
		t.Fatal("repaired capacity did not create requested record")
	}
	if rows := ltContractList(t, f, nil); len(rows) != 20 {
		t.Fatalf("native active quota repair count=%d", len(rows))
	}
	if launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("capacity repair changed peer")
	}
}

func TestEC2LaunchTemplateStoreAndSnapshotOutage(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	created := ltContractCreate(t, f, "owned-template", group, "")
	ltContractCreate(t, peer, "owned-template", peerGroup, "")
	other := launchTemplateFrame(t, peer.store.Database())
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateLaunchTemplate","Resource":"*"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.g.Identities.Set("learner", policy); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.Database().Exec(`ALTER TABLE identity_policies RENAME TO unavailable_identities`); err != nil {
		t.Fatal(err)
	}
	before := launchTemplateFrame(t, f.store.Database())
	form := url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"snapshot-repair"}, "LaunchTemplateData.SecurityGroupId.1": {group}}
	f.expect(f.call("learner", "us-east-1", nil, form), 500, "InternalError")
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("unavailable snapshot changed owner/peer state")
	}
	if _, err = f.store.Database().Exec(`ALTER TABLE unavailable_identities RENAME TO identity_policies`); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("learner", "us-east-1", nil, form), 200, "")
	if _, err = f.store.Database().Exec(`ALTER TABLE aws_ec2_launch_templates RENAME TO unavailable_templates`); err != nil {
		t.Fatal(err)
	}
	before = launchTemplateFrame(t, f.store.Database())
	for _, query := range []url.Values{
		{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"store-repair"}, "LaunchTemplateData.SecurityGroupId.1": {group}},
		{"Action": {"DescribeLaunchTemplates"}},
		{"Action": {"DescribeLaunchTemplateVersions"}, "LaunchTemplateId": {created.ID}},
		{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {created.ID}},
	} {
		f.expect(f.call("", "us-east-1", nil, query), 500, "InternalError")
	}
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("store outage changed owner/peer state")
	}
	if _, err = f.store.Database().Exec(`ALTER TABLE unavailable_templates RENAME TO aws_ec2_launch_templates`); err != nil {
		t.Fatal(err)
	}
	ltContractCreate(t, f, "store-repair", group, "")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {created.ID}}), 200, "")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplates"}, "LaunchTemplateId.1": {created.ID}}), 400, "InvalidLaunchTemplateId.NotFound")
	if launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("healthy native store repair changed peer")
	}
}

func TestEC2LaunchTemplateRetainedIdentityQuotaDoesNotResurrect(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	ltContractCreate(t, peer, "retained-peer", peerGroup, "")
	var first ec2LaunchTemplateWire
	for i := 0; i < 1000; i++ {
		created := ltContractCreate(t, f, fmt.Sprintf("retired-%04d", i), group, fmt.Sprintf("receipt-%04d", i))
		if i == 0 {
			first = created
		}
		f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {created.ID}}), 200, "")
	}
	if rows := ltContractList(t, f, nil); len(rows) != 0 {
		t.Fatal("retirement quota setup left an active template")
	}
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	overflow := url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"retained-overflow"}, "ClientToken": {"new-overflow-token"}, "LaunchTemplateData.SecurityGroupId.1": {group}}
	f.expect(f.call("", "us-east-1", nil, overflow), 400, "ResourceLimitExceeded")
	replay := f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"retired-0000"}, "ClientToken": {"receipt-0000"}, "LaunchTemplateData.SecurityGroupId.1": {group}}), 200, "")
	var receipt struct {
		Template ec2LaunchTemplateWire `xml:"launchTemplate"`
	}
	if err := xml.Unmarshal([]byte(replay), &receipt); err != nil || receipt.Template != first {
		t.Fatalf("at-cap retained replay changed physical receipt: %v", err)
	}
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplates"}, "LaunchTemplateId.1": {first.ID}}), 400, "InvalidLaunchTemplateId.NotFound")
	var retained, receipts int
	if err := f.store.Database().QueryRow(`SELECT count(*) FROM aws_ec2_launch_templates`).Scan(&retained); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Database().QueryRow(`SELECT count(*) FROM aws_ec2_launch_template_tokens`).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if retained != 1000 || receipts != 1000 {
		t.Fatalf("retained native identities/receipts=%d/%d", retained, receipts)
	}
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("at-cap refusal or historical replay changed owner/peer state")
	}
}

func TestEC2LaunchTemplateReceiptStoreOutage(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	ltContractCreate(t, peer, "receipt-peer", peerGroup, "peer-token")
	if _, err := f.store.Database().Exec(`ALTER TABLE aws_ec2_launch_template_tokens RENAME TO unavailable_receipts`); err != nil {
		t.Fatal(err)
	}
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	form := url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"receipt-store-repair"}, "ClientToken": {"same-retry-token"}, "LaunchTemplateData.SecurityGroupId.1": {group}}
	f.expect(f.call("", "us-east-1", nil, form), 500, "InternalError")
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("receipt store error minted native state or changed peer")
	}
	if _, err := f.store.Database().Exec(`ALTER TABLE unavailable_receipts RENAME TO aws_ec2_launch_template_tokens`); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("", "us-east-1", nil, form), 200, "")
	rows := ltContractList(t, f, nil)
	if len(rows) != 1 || rows[0].Name != "receipt-store-repair" {
		t.Fatal("actual receipt-store repair did not persist requested template")
	}
	if launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("receipt-store repair changed peer")
	}
}

// Constructor faults are component evidence, separately from native Query.
func TestEC2LaunchTemplateSchemaRollbackAndClosedStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "constructor.sqlite")
	owner, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, peer)
	ltContractCreate(t, peer, "constructor-peer", group, "")
	if _, err = owner.Database().Exec(`CREATE TABLE aws_ec2_launch_template_names(marker TEXT NOT NULL); INSERT INTO aws_ec2_launch_template_names VALUES('owned constructor sentinel')`); err != nil {
		t.Fatal(err)
	}
	before, other := launchTemplateFrame(t, owner.Database()), launchTemplateFrame(t, peer.store.Database())
	if err = initEC2LaunchTemplates(owner.Database()); err == nil {
		t.Fatal("invalid schema initialized a usable launch-template store")
	}
	if launchTemplateFrame(t, owner.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("constructor failure left partial schema/data or changed peer")
	}
	if _, err = owner.Database().Exec(`DROP TABLE aws_ec2_launch_template_names`); err != nil {
		t.Fatal(err)
	}
	if err = initEC2LaunchTemplates(owner.Database()); err != nil {
		t.Fatal(err)
	}
	stacks, err := NewStackStore(owner.Database())
	if err != nil {
		t.Fatal(err)
	}
	f := ec2VPCFixture{t, &Gateway{Stacks: stacks, Identities: core.NewIdentities(owner)}, stacks, owner}
	nativeGroup := launchTemplateNativeSeed(t, f)
	created := ltContractCreate(t, f, "constructor-repaired", nativeGroup, "constructor-token")
	committed := launchTemplateFrame(t, owner.Database())
	closedDB := owner.Database()
	if err = owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err = initEC2LaunchTemplates(closedDB); err == nil {
		t.Fatal("closed database yielded usable schema initialization")
	}
	owner, err = core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	stacks, err = NewStackStore(owner.Database())
	if err != nil {
		t.Fatal(err)
	}
	f = ec2VPCFixture{t, &Gateway{Stacks: stacks, Identities: core.NewIdentities(owner)}, stacks, owner}
	rows := ltContractList(t, f, url.Values{"LaunchTemplateId.1": {created.ID}})
	if len(rows) != 1 || rows[0] != created {
		t.Fatal("closed-constructor failure damaged committed native identity")
	}
	if launchTemplateFrame(t, owner.Database()) != committed || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("reopened healthy constructor changed committed native state or peer")
	}
}

func TestEC2LaunchTemplateStoredIdentityAndVersionDamageRefuseAndRepair(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	created := ltContractCreate(t, f, "stored-integrity", group, "integrity-token")
	foreign := ltContractCreate(t, peer, "stored-integrity", peerGroup, "")
	other := launchTemplateFrame(t, peer.store.Database())
	var original string
	if err := f.store.Database().QueryRow(`SELECT document FROM aws_ec2_launch_templates WHERE region='us-east-1' AND id=?`, created.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		change func(map[string]any)
	}{
		{"foreign physical ID", func(d map[string]any) { d["id"] = foreign.ID }},
		{"stored name mismatch", func(d map[string]any) { d["name"] = "different-name" }},
		{"lost creator", func(d map[string]any) { d["creator"] = "" }},
		{"invalid creation time", func(d map[string]any) { d["created"] = "not-a-time" }},
		{"zero creation time", func(d map[string]any) { d["created"] = "0001-01-01T00:00:00Z" }},
		{"duplicate saved SG", func(d map[string]any) { d["securityGroups"] = []string{group, group} }},
		{"malformed saved SG", func(d map[string]any) { d["securityGroups"] = []string{"sg-malformed"} }},
	}
	for _, trial := range cases {
		t.Run(trial.name, func(t *testing.T) {
			var document map[string]any
			if err := json.Unmarshal([]byte(original), &document); err != nil {
				t.Fatal(err)
			}
			trial.change(document)
			raw, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.store.Database().Exec(`UPDATE aws_ec2_launch_templates SET document=? WHERE region='us-east-1' AND id=?`, string(raw), created.ID); err != nil {
				t.Fatal(err)
			}
			damaged := launchTemplateFrame(t, f.store.Database())
			f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplateVersions"}, "LaunchTemplateId": {created.ID}}), 500, "InternalError")
			if launchTemplateFrame(t, f.store.Database()) != damaged || launchTemplateFrame(t, peer.store.Database()) != other {
				t.Fatal("damaged native record read changed owner or peer")
			}
			if _, err = f.store.Database().Exec(`UPDATE aws_ec2_launch_templates SET document=? WHERE region='us-east-1' AND id=?`, original, created.ID); err != nil {
				t.Fatal(err)
			}
			rows := ltContractList(t, f, url.Values{"LaunchTemplateName.1": {created.Name}})
			if len(rows) != 1 || rows[0] != created {
				t.Fatal("actual immutable record repair was not observed")
			}
		})
	}
}

func TestEC2LaunchTemplateRejectsMixedVPCAndStackOwnedGroups(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	ltContractCreate(t, peer, "scope-peer", peerGroup, "")
	second := f.create("", url.Values{"CidrBlock": {"10.92.0.0/16"}})
	body := f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"CreateSecurityGroup"}, "VpcId": {second.ID}, "GroupName": {"another-vpc"}, "GroupDescription": {"Another owned VPC"}}), 200, "")
	var nativeGroup struct {
		ID string `xml:"groupId"`
	}
	if err := xml.Unmarshal([]byte(body), &nativeGroup); err != nil || nativeGroup.ID == "" {
		t.Fatalf("actual second VPC group: %v", err)
	}
	callStack := func(action string, fields url.Values) string {
		t.Helper()
		fields.Set("Action", action)
		fields.Set("Version", "2010-05-15")
		request := httptest.NewRequest("POST", "/", strings.NewReader(fields.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("X-Simulator-Service", "cloudformation")
		request.Header.Set("X-Simulator-Region", "us-east-1")
		response := httptest.NewRecorder()
		f.g.ServeHTTP(response, request)
		return f.expect(response, 200, "")
	}
	template := `{"Resources":{"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.93.0.0/16"}},"Group":{"Type":"AWS::EC2::SecurityGroup","Properties":{"VpcId":{"Ref":"Vpc"},"GroupDescription":"Stack owned group"}}},"Outputs":{"Group":{"Value":{"Ref":"Group"}}}}`
	callStack("CreateStack", url.Values{"StackName": {"template-owner"}, "TemplateBody": {template}})
	body = callStack("DescribeStacks", url.Values{"StackName": {"template-owner"}})
	var stack struct {
		Outputs []struct {
			Key   string `xml:"OutputKey"`
			Value string `xml:"OutputValue"`
		} `xml:"DescribeStacksResult>Stacks>member>Outputs>member"`
	}
	if err := xml.Unmarshal([]byte(body), &stack); err != nil || len(stack.Outputs) != 1 || stack.Outputs[0].Key != "Group" || stack.Outputs[0].Value == "" {
		t.Fatalf("actual stack-owned group reference: %v %s", err, body)
	}
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"mixed-vpcs"}, "LaunchTemplateData.SecurityGroupId.1": {group}, "LaunchTemplateData.SecurityGroupId.2": {nativeGroup.ID}}), 400, "InvalidParameterValue")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"CreateLaunchTemplate"}, "LaunchTemplateName": {"stack-reference"}, "LaunchTemplateData.SecurityGroupId.1": {stack.Outputs[0].Value}}), 400, "UnsupportedOperation")
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("invalid VPC/owner group reference changed native or stack/peer state")
	}
	callStack("DeleteStack", url.Values{"StackName": {"template-owner"}})
	repaired := ltContractCreate(t, f, "native-scope-repair", group, "")
	if repaired.ID == "" || len(ltContractList(t, f, nil)) != 1 {
		t.Fatal("actual valid native scope retry did not create exactly one template")
	}
	if launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("native scope repair changed peer")
	}
}

func TestEC2LaunchTemplateRetirementLostRowRollsBack(t *testing.T) {
	f := newEC2VPCFixture(t)
	peer := newEC2VPCFixture(t)
	group := launchTemplateNativeSeed(t, f)
	peerGroup := launchTemplateNativeSeed(t, peer)
	created := ltContractCreate(t, f, "retirement-ledger", group, "")
	ltContractCreate(t, peer, "retirement-ledger", peerGroup, "")
	before, other := launchTemplateFrame(t, f.store.Database()), launchTemplateFrame(t, peer.store.Database())
	if _, err := f.store.Database().Exec(`CREATE TRIGGER lose_retired_identity AFTER UPDATE ON aws_ec2_launch_templates BEGIN DELETE FROM aws_ec2_launch_templates WHERE region=NEW.region AND id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	remove := url.Values{"Action": {"DeleteLaunchTemplate"}, "LaunchTemplateId": {created.ID}}
	f.expect(f.call("", "us-east-1", nil, remove), 500, "InternalError")
	if launchTemplateFrame(t, f.store.Database()) != before || launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("lost retirement row was acknowledged or changed peer")
	}
	if _, err := f.store.Database().Exec(`DROP TRIGGER lose_retired_identity`); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("", "us-east-1", nil, remove), 200, "")
	f.expect(f.call("", "us-east-1", nil, url.Values{"Action": {"DescribeLaunchTemplates"}, "LaunchTemplateId.1": {created.ID}}), 400, "InvalidLaunchTemplateId.NotFound")
	if launchTemplateFrame(t, peer.store.Database()) != other {
		t.Fatal("healthy actual retirement changed peer")
	}
}
