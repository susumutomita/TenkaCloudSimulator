//go:build linux || darwin

package aws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// databaseStackTemplate adds a DB instance to the stack of customInstanceTemplate,
// whose instance runs the engine. Mode names the database user.
var databaseStackTemplate = strings.NewReplacer("  Node:\n", `  SubnetB:
    Type: AWS::EC2::Subnet
    Properties: {VpcId: !Ref Vpc, CidrBlock: 10.99.2.0/24, AvailabilityZone: us-east-1b}
  DbSg:
    Type: AWS::EC2::SecurityGroup
    Properties: {VpcId: !Ref Vpc, GroupDescription: database, SecurityGroupIngress: [{IpProtocol: tcp, FromPort: 5432, ToPort: 5432, SourceSecurityGroupId: !Ref Sg}]}
  DbSubnets:
    Type: AWS::RDS::DBSubnetGroup
    Properties: {DBSubnetGroupDescription: two zones, SubnetIds: [!Ref SubnetB, !Ref Subnet], Tags: [{Key: team, Value: blue}]}
  Database:
    Type: AWS::RDS::DBInstance
    DeletionPolicy: Delete
    UpdateReplacePolicy: Delete
    Properties:
      Engine: postgres
      DBInstanceClass: db.t3.micro
      AllocatedStorage: "20"
      StorageType: gp2
      MultiAZ: false
      DBName: app
      MasterUsername: operator
      MasterUserPassword: not-a-secret
      DBSubnetGroupName: !Ref DbSubnets
      VPCSecurityGroups: [!Ref DbSg]
      PubliclyAccessible: "false"
      BackupRetentionPeriod: 0
      DeletionProtection: false
      StorageEncrypted: true
      Tags: [{Key: team, Value: blue}]
  Node:
`, "CidrBlock: 10.99.1.0/24", "CidrBlock: 10.99.1.0/24, AvailabilityZone: us-east-1a", "Outputs:\n", `Outputs:
  Database: {Value: !Sub "${Database.Endpoint.Address}:${Database.Endpoint.Port}"}
  DatabaseHost: {Value: !GetAtt Database.Endpoint.Address}
`).Replace(customInstanceTemplate)

// databaseMachine is the metadata service of the machine of the stack, without a
// machine: a test sends the requests that the service in the image sends.
type databaseMachine struct {
	*testing.T
	service *ec2MetadataService
}

func (i *customInstance) machine() *databaseMachine {
	i.Helper()
	record, err := stackByID(i.Context(), i.g.Store.Database(), i.id)
	i.check(err)
	network, err := NewEC2NetworkStore(i.g.Store.Database())
	i.check(err)
	engine := newStackEngine(i.g.Store.Database(), network, *record, EC2PrivateSource{Address: netip.MustParseAddr("10.99.1.4"), Groups: []string{networkID(*record, "Sg")}})
	return &databaseMachine{i.T, &ec2MetadataService{ctx: i.Context(), tokens: map[string]time.Time{"t": time.Now().Add(time.Hour)}, engine: engine}}
}

func (m *databaseMachine) request(method, token, body string, status int) string {
	m.Helper()
	r := httptest.NewRequest(method, "http://169.254.169.254/_simulator/database", strings.NewReader(body))
	r.Header.Set("X-aws-ec2-metadata-token", token)
	w := httptest.NewRecorder()
	m.service.ServeHTTP(w, r)
	if w.Code != status {
		m.Fatalf("%s: want %d, got %d %s", method, status, w.Code, w.Body)
	}
	return w.Body.String()
}

func newDatabaseStack(t *testing.T, template string) (*customInstance, func(status int, action string, pairs ...string) string) {
	t.Helper()
	i := &customInstance{customStacks: newCustomStacks(t, ":memory:")}
	i.check(i.g.Stacks.ConfigureInstanceRuntime(i))
	i.id = i.createFrom(template, "both", "none", "60").ID
	engine, err := catalog.New(i.g.Store.Database(), catalog.Config{Regions: Regions, Account: stackRDSAccount, DefaultPrincipal: core.Administrator, Authorize: i.g.Identities.DecisionContext},
		slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "rds" }))
	i.check(err)
	return i, func(status int, action string, pairs ...string) string {
		t.Helper()
		form := url.Values{"Action": {action}, "Version": {"2014-10-31"}}
		for n := 0; n < len(pairs); n += 2 {
			form.Set(pairs[n], pairs[n+1])
		}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", strings.NewReader(form.Encode()))
		for name, value := range map[string]string{"Content-Type": "application/x-www-form-urlencoded", "X-Simulator-Service": "rds", "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": core.Administrator} {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: want %d, got %d %.600s", action, status, w.Code, w.Body)
		}
		return w.Body.String()
	}
}

// The DB instance of a stack is creating until the machine of the stack reports
// its engine. The settings go to that machine once, and only the stack ends it.
func TestStackDatabaseRunsInTheMachineOfItsStack(t *testing.T) {
	i, api := newDatabaseStack(t, databaseStackTemplate)
	created, err := stackByID(t.Context(), i.g.Store.Database(), i.id)
	i.check(err)
	name := networkID(*created, "Database")
	named := []string{"DBInstanceIdentifier", name}
	shows := func(parts ...string) {
		t.Helper()
		seen := api(200, "DescribeDBInstances", named...)
		for _, part := range parts {
			if !strings.Contains(seen, part) {
				t.Errorf("no %s in %s", part, seen)
			}
		}
		if strings.Contains(seen, "not-a-secret") || strings.Contains(seen, "Simulator") {
			t.Error("the API shows what only the machine may know", seen)
		}
	}
	shows("<DBInstanceStatus>creating<", "<AvailabilityZone>us-east-1b<")
	taken, err := compileStack("us-east-1", "second", strings.Replace(databaseStackTemplate, "Engine: postgres", "Engine: postgres\n      DBInstanceIdentifier: "+name, 1), map[string]string{"Mode": "none"}, "CAPABILITY_IAM")
	i.check(err)
	var refused ssmFailure
	if err = i.g.Stacks.Create(taken); !errors.As(err, &refused) || refused.code != "AlreadyExistsException" {
		t.Error("a second stack took the DB instance", err)
	}
	var endpoint string
	i.launch = func(context.Context) error {
		machine := i.machine()
		machine.request("GET", "other", "", 401)
		early, cancel := context.WithCancel(t.Context())
		cancel()
		dropped := httptest.NewRecorder()
		if machine.service.engine.serve(dropped, httptest.NewRequest("GET", "/", nil).WithContext(early)); dropped.Code != 500 {
			t.Error("a request that the machine gave up got", dropped.Code)
		}
		var settings struct {
			Address, Endpoint, Database, Username, Password string
			Port                                            int
			Reachable                                       bool
		}
		i.check(json.Unmarshal([]byte(machine.request("GET", "t", "", 200)), &settings))
		endpoint = settings.Endpoint
		if settings.Address != "10.99.2.6" || settings.Port != 5432 || !settings.Reachable || settings.Database != "app" || settings.Username != "operator" || settings.Password != "not-a-secret" {
			t.Errorf("%+v", settings)
		}
		machine.request("PUT", "t", "{", 400)
		machine.request("PUT", "t", `{"Version":"16.1"}`, 500)
		machine.request("DELETE", "t", "", 405)
		if machine.service.engine.wait(early, t.Context()) == nil || machine.service.engine.wait(t.Context(), early) == nil {
			t.Error("the launch did not wait for the engine")
		}
		machine.request("PUT", "t", `{"Version":"15.19"}`, 204)
		machine.request("GET", "t", "", 404)
		machine.request("PUT", "t", `{"Version":"15.19"}`, 404)
		return machine.service.engine.wait(t.Context(), t.Context())
	}
	saved := i.drive(stackRun{}, "SUCCESS")
	if want := name + "."; saved.Status != "CREATE_COMPLETE" || !strings.HasPrefix(endpoint, want) || !strings.HasSuffix(endpoint, ".us-east-1.rds.simulator.invalid") || saved.Outputs["Database"] != endpoint+":5432" || saved.Outputs["DatabaseHost"] != endpoint {
		t.Fatal(saved.Status, saved.StatusReason, endpoint, saved.Outputs)
	}
	shows("<DBInstanceStatus>available<", "<EngineVersion>15.19<", "<Address>"+endpoint+"<", "<Port>5432<", "<MasterUsername>operator<", "<Key>team<")
	if events := api(200, "DescribeEvents", "SourceIdentifier", name, "SourceType", "db-instance"); !strings.Contains(events, "DB instance created.") {
		t.Error(events)
	}
	for action, more := range map[string][]string{
		"StopDBInstance": nil, "StartDBInstance": nil, "RebootDBInstance": nil, "ModifyDBInstance": {"BackupRetentionPeriod", "1"}, "DeleteDBInstance": {"SkipFinalSnapshot", "true"},
		"CreateDBSnapshot": {"DBSnapshotIdentifier", "copy"},
	} {
		if refused := api(400, action, slices.Concat(named, more)...); !strings.Contains(refused, "<Code>InvalidDBInstanceState") || !strings.Contains(refused, "belongs to a CloudFormation stack") {
			t.Error(action, refused)
		}
	}
	// Another owner may take the name of the group after the API deleted it.
	group := networkID(saved, "DbSubnets")
	api(200, "DeleteDBSubnetGroup", "DBSubnetGroupName", group)
	api(200, "CreateDBSubnetGroup", "DBSubnetGroupName", group, "DBSubnetGroupDescription", "mine", "SubnetIds.SubnetIdentifier.1", "subnet-00000001", "SubnetIds.SubnetIdentifier.2", "subnet-00000002")
	i.check(i.g.Stacks.Delete("us-east-1", "both"))
	if saved = i.drive(stackRun{}, "SUCCESS"); saved.ID != "" {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	api(404, "DescribeDBInstances", named...)
	if kept := api(200, "DescribeDBSubnetGroups"); !strings.Contains(kept, "<DBSubnetGroupDescription>mine<") {
		t.Error("the stack deleted the group of another owner", kept)
	}
	if got := strings.Join(i.statuses(i.id, "Database"), ","); got != "CREATE_IN_PROGRESS,CREATE_COMPLETE,DELETE_IN_PROGRESS,DELETE_COMPLETE" {
		t.Error(got)
	}
}

// Without an engine the DB instance fails with the instance, and a security group
// that does not let the instance in leaves an engine that nothing reaches.
func TestStackDatabaseWithoutEngineOrRule(t *testing.T) {
	i, _ := newDatabaseStack(t, strings.Replace(databaseStackTemplate, "SourceSecurityGroupId: !Ref Sg}", "CidrIp: 10.99.2.0/24}", 1))
	i.launch = func(context.Context) error {
		if settings := i.machine().request("GET", "t", "", 200); !strings.Contains(settings, `"Reachable": false`) {
			t.Error(settings)
		}
		return errors.New("no engine")
	}
	if saved := i.drive(stackRun{}, "SUCCESS"); saved.Status != "ROLLBACK_COMPLETE" || len(saved.Resources) != 0 {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	if got := strings.Join(i.statuses(i.id, "Database"), ","); got != "CREATE_IN_PROGRESS,CREATE_FAILED The virtual machine of the stack reported no database engine.,DELETE_IN_PROGRESS,DELETE_COMPLETE" {
		t.Error(got)
	}
	plain := newCustomInstance(t)
	plain.machine().request("GET", "t", "", 404)
	// The launch does not wait for a machine that cannot get its settings.
	lost, _ := newDatabaseStack(t, databaseStackTemplate)
	machine := lost.machine()
	machine.service.engine.record.database().Properties["VPCSecurityGroups"] = []any{"sg-00000001"}
	machine.request("GET", "t", "", 500)
	machine.request("GET", "t", "", 404)
	if err := machine.service.engine.wait(t.Context(), t.Context()); err == nil || !strings.Contains(err.Error(), "settings of the database engine") {
		t.Error(err)
	}
}

func TestStackDatabaseAdmission(t *testing.T) {
	for want, change := range map[string][2]string{
		"needs DeletionPolicy: Delete":                    {"    DeletionPolicy: Delete\n", ""},
		"DeletionPolicy of Database supports only Delete": {"DeletionPolicy: Delete", "DeletionPolicy: Snapshot"},
		"supports only the engine postgres":               {"Engine: postgres", "Engine: mysql"},
		"runs PostgreSQL 15":                              {"Engine: postgres", "Engine: postgres\n      EngineVersion: '17.4'"},
		"Port must be from":                               {"Engine: postgres", "Engine: postgres\n      Port: 80"},
		"not be a reserved word":                          {"MasterUsername: operator", "MasterUsername: rdsadmin"},
		"DBName must be":                                  {"DBName: app", "DBName: template1"},
		"MasterUserPassword must be":                      {"not-a-secret", "with/slash"},
		"PubliclyAccessible: false":                       {`PubliclyAccessible: "false"`, "PubliclyAccessible: true"},
		"no standby":                                      {"MultiAZ: false", "MultiAZ: true"},
		"leave DeletionProtection out":                    {"DeletionProtection: false", "DeletionProtection: true"},
		"unsupported DB instance property":                {"StorageEncrypted: true", "ManageMasterUserPassword: true"},
		"unsupported DB subnet group property":            {"DBSubnetGroupDescription", "Description"},
		"requires DBSubnetGroupName":                      {"      DBSubnetGroupName: !Ref DbSubnets\n", ""},
		"BackupRetentionPeriod must be":                   {"BackupRetentionPeriod: 0", "BackupRetentionPeriod: 36"},
		"in the VPC of its instance":                      {"VPCSecurityGroups: [!Ref DbSg]", "VPCSecurityGroups: [sg-00000001]"},
		"one to five different security groups":           {"VPCSecurityGroups: [!Ref DbSg]", "VPCSecurityGroups: [!Ref DbSg, !Ref DbSg]"},
		"dynamic references are not supported":            {"not-a-secret", `'{{resolve:ssm-secure:password:1}}'`},
		"the DB instance that runs in it":                 {"Mode: chained", "Mode: !Ref Database"},
	} {
		body := strings.Replace(databaseStackTemplate, change[0], change[1], 1)
		if body == databaseStackTemplate {
			t.Fatal("nothing changed", want)
		}
		if _, err := compileStack("us-east-1", "refused", body, map[string]string{"Mode": "x"}, "CAPABILITY_IAM"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	const alone = `{"Resources":{"Db":{"Type":"AWS::RDS::DBInstance","DeletionPolicy":"Delete","Properties":{"Engine":"postgres","DBInstanceClass":"db.t3.micro","MasterUsername":"operator","MasterUserPassword":"not-a-secret","DBSubnetGroupName":"g","VPCSecurityGroups":["sg-00000001"],"PubliclyAccessible":false}}}}`
	if _, err := compileStack("us-east-1", "alone", alone, nil, ""); err == nil || !strings.Contains(err.Error(), "needs an AWS::EC2::Instance") {
		t.Error(err)
	}
	for want, change := range map[string][2]string{
		"at least two Availability Zones": {"AvailabilityZone: us-east-1b", "AvailabilityZone: us-east-1a"},
		"must be declared by the same":    {"SubnetIds: [!Ref SubnetB, !Ref Subnet]", "SubnetIds: [subnet-00000001, subnet-00000002]"},
		"does not exist in this Region":   {"DBSubnetGroupName: !Ref DbSubnets", "DBSubnetGroupName: other"},
	} {
		c := newCustomStacks(t, ":memory:")
		c.check(c.g.Stacks.ConfigureInstanceRuntime(&customInstance{customStacks: c}))
		record, err := compileStack("us-east-1", "refused", strings.Replace(databaseStackTemplate, change[0], change[1], 1), map[string]string{"Mode": "none"}, "CAPABILITY_IAM")
		c.check(err)
		var refused ssmFailure
		if err = c.g.Stacks.Create(record); !errors.As(err, &refused) || refused.code != "ValidationError" || !strings.Contains(refused.message, want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// EC2 takes ingress rules out of the groups of a stack and changes nothing else in
// them. The group of the stack's database is refused: its engine read the rules when
// the machine started.
func TestEC2RevokesIngressRulesOfAStackGroup(t *testing.T) {
	i, _ := newDatabaseStack(t, strings.Replace(databaseStackTemplate, "GroupDescription: web}", "GroupDescription: web, SecurityGroupIngress: [{IpProtocol: tcp, FromPort: 22, ToPort: 22, CidrIp: 0.0.0.0/0}, {IpProtocol: tcp, FromPort: 80, ToPort: 80, CidrIp: 0.0.0.0/0}, {IpProtocol: tcp, FromPort: 22, ToPort: 22, CidrIp: 0.0.0.0/0, Description: twice}, {IpProtocol: tcp, FromPort: 9090, ToPort: 9090, SourceSecurityGroupId: !Ref Peer}]}\n  Peer: {Type: AWS::EC2::SecurityGroup, Properties: {VpcId: !Ref Vpc, GroupDescription: peer}}", 1))
	i.launch = func(context.Context) error {
		m := i.machine()
		m.request("GET", "t", "", 200)
		m.request("PUT", "t", `{"Version":"15.19"}`, 204)
		return nil
	}
	saved := i.drive(stackRun{}, "SUCCESS")
	if saved.Status != "CREATE_COMPLETE" {
		t.Fatal(saved.Status, saved.StatusReason)
	}
	call, web, database := ec2CatalogCaller(t, i.g), networkID(saved, "Sg"), networkID(saved, "DbSg")
	fromPeer := []string{"IpPermissions.2.IpProtocol", "tcp", "IpPermissions.2.FromPort", "9090", "IpPermissions.2.ToPort", "9090", "IpPermissions.2.Groups.1.GroupId", networkID(saved, "Peer")}
	rule := func(group, port string, source ...string) []string {
		return append([]string{"GroupId", group, "IpPermissions.1.IpProtocol", "tcp", "IpPermissions.1.FromPort", port, "IpPermissions.1.ToPort", port}, source...)
	}
	anywhere := []string{"IpPermissions.1.IpRanges.1.CidrIp", "0.0.0.0/0"}
	ssh := rule(web, "22", anywhere...)
	rules := func() int {
		return strings.Count(call(core.Administrator, 200, "DescribeSecurityGroups", "GroupId.1", web), "<cidrIp>0.0.0.0/0</cidrIp>")
	}
	for _, refused := range []struct {
		code, action string
		status       int
		pairs        []string
	}{
		{"InvalidPermission.NotFound", "RevokeSecurityGroupIngress", 400, rule(web, "23", anywhere...)},
		{"InvalidSecurityGroupRuleId.NotFound", "RevokeSecurityGroupIngress", 400, []string{"GroupId", web, "SecurityGroupRuleId.1", "sgr-00000000000000001"}},
		{"UnsupportedOperation", "RevokeSecurityGroupIngress", 400, rule(database, "5432", "IpPermissions.1.Groups.1.GroupId", web)},
		{"UnsupportedOperation", "AuthorizeSecurityGroupIngress", 400, rule(web, "443", anywhere...)},
		{"DryRunOperation", "RevokeSecurityGroupIngress", 412, append([]string{"DryRun", "true"}, ssh...)},
	} {
		if answer := call(core.Administrator, refused.status, refused.action, refused.pairs...); !strings.Contains(answer, "<Code>"+refused.code+"</Code>") || rules() != 3 {
			t.Error(refused, answer)
		}
	}
	// Two permissions in one request, one of them twice in the template and one from
	// another group. The description of a rule does not select it.
	answer := call(core.Administrator, 200, "RevokeSecurityGroupIngress", slices.Concat(ssh, []string{"IpPermissions.1.IpRanges.1.Description", "全開放"}, fromPeer)...)
	if !strings.Contains(answer, "<return>true</return>") || !strings.Contains(answer, "<fromPort>22</fromPort>") || !strings.Contains(answer, "<fromPort>9090</fromPort>") || strings.Contains(answer, "<fromPort>80</fromPort>") || strings.Contains(answer, "<securityGroupRuleId>") || rules() != 1 ||
		strings.Contains(call(core.Administrator, 200, "DescribeSecurityGroups", "GroupId.1", web), "9090") {
		t.Error(rules(), answer)
	}
	if answer = call(core.Administrator, 400, "RevokeSecurityGroupIngress", ssh...); !strings.Contains(answer, "InvalidPermission.NotFound") {
		t.Error("the second time", answer)
	}
}
