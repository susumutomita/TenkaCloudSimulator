package aws

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func reInventoryDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "inventory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store.Database()
}

func reInventoryRead(t *testing.T, db *sql.DB) ([]catalog.InventoryResource, error) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return LocalResourceExplorerInventory(context.Background(), tx)
}

// Every native source reads its real table and reports the ARN, Resource
// Explorer type, Region and tags of each stored resource, and skips what is
// not an account resource of a listed type.
func TestLocalResourceExplorerInventoryReadsEveryNativeStore(t *testing.T) {
	db := reInventoryDB(t)
	if got, err := reInventoryRead(t, db); err != nil || len(got) != 0 {
		t.Fatalf("a database without native tables has no inventory: %v %v", got, err)
	}
	for _, open := range []func(*sql.DB) error{
		func(db *sql.DB) error { _, err := NewS3Store(db); return err },
		func(db *sql.DB) error { _, err := NewDynamoDBStore(db); return err },
		func(db *sql.DB) error { _, err := NewIAMRoleStore(db); return err },
		func(db *sql.DB) error { _, err := NewEC2NetworkStore(db); return err },
		func(db *sql.DB) error { _, err := NewLambdaStore(db); return err },
		func(db *sql.DB) error { _, err := NewSQSStore(db); return err },
		func(db *sql.DB) error { _, err := NewSNSStore(db); return err },
		func(db *sql.DB) error { _, err := NewKMSStore(db); return err },
		func(db *sql.DB) error { _, err := NewSecretStore(db); return err },
		func(db *sql.DB) error { _, err := NewCloudWatchLogsStore(db); return err },
		func(db *sql.DB) error { _, err := NewParameterStore(db); return err },
		func(db *sql.DB) error { _, err := NewSSMDocumentStore(db); return err },
		func(db *sql.DB) error { _, err := NewELBStore(db); return err },
		func(db *sql.DB) error { _, err := NewRoute53Store(db); return err },
		func(db *sql.DB) error { _, err := db.Exec(cfDistributionSchema); return err },
		func(db *sql.DB) error { _, err := NewAPIGatewayStore(db); return err },
		func(db *sql.DB) error { _, err := NewStackStore(db); return err },
		func(db *sql.DB) error { _, err := cognitoidp.NewStore(db); return err },
		func(db *sql.DB) error { _, err := cloudwatchmetrics.NewStore(db); return err },
		func(db *sql.DB) error { _, err := NewWAFStore(db); return err },
	} {
		if err := open(db); err != nil {
			t.Fatal(err)
		}
	}
	const alb = "arn:aws:elasticloadbalancing:us-west-2:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
	const nlb = "arn:aws:elasticloadbalancing:us-west-2:000000000000:loadbalancer/net/tcp/50dc6c495c0c9187"
	const tg = "arn:aws:elasticloadbalancing:us-west-2:000000000000:targetgroup/web/50dc6c495c0c9189"
	const stack = "arn:aws:cloudformation:us-east-1:000000000000:stack/app/0123456789abcdef"
	const secret = "arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf"
	const topic = "arn:aws:sns:us-east-1:000000000000:alerts"
	for _, statement := range []string{
		`INSERT INTO buckets VALUES('logs-bucket','eu-west-1','2026-12-13T00:00:00Z')`,
		`INSERT INTO aws_s3_tags VALUES('logs-bucket','[{"Key":"team","Value":"red"}]')`,
		`INSERT INTO aws_dynamodb_tables VALUES('us-east-1','orders','id1','{}','PAY_PER_REQUEST',0,0,1)`,
		`INSERT INTO aws_iam_roles VALUES('app-role','AROA1','{}','2026-12-13T00:00:00Z','',3600,0)`,
		`INSERT INTO aws_iam_roles VALUES('gone-role','AROA2','{}','2026-12-13T00:00:00Z','',3600,1)`,
		`INSERT INTO aws_iam_managed_policies VALUES('app-policy','ANPA1','/','','t','t',1,2,0)`,
		`INSERT INTO aws_iam_managed_policies VALUES('gone-policy','ANPA2','/','','t','t',1,2,1)`,
		`INSERT INTO aws_iam_instance_profiles VALUES('app-profile','AIPA1','t',0)`,
		`INSERT INTO aws_iam_instance_profiles VALUES('gone-profile','AIPA2','t',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','vpc-1','native','AWS::EC2::VPC','{"Tags":{"Name":"main"}}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','subnet-1','native','AWS::EC2::Subnet','{}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','sg-1','native','AWS::EC2::SecurityGroup','{}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','igw-1','native','AWS::EC2::InternetGateway','{}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','rtb-1','native','AWS::EC2::RouteTable','{}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','acl-1','native','AWS::EC2::NetworkAcl','{}',1)`,
		`INSERT INTO aws_ec2_network_resources VALUES('us-east-1','route-1','stack','AWS::EC2::Route','{}',1)`,
		`INSERT INTO aws_ebs_resources(id,kind,region,request,document) VALUES('vol-1','volume','us-east-1','','{"Tags":{"disk":"data"}}')`,
		`INSERT INTO aws_ebs_resources(id,kind,region,request,document) VALUES('snap-1','snapshot','us-east-1','','{}')`,
		`INSERT INTO aws_ebs_resources(id,kind,region,request,document) VALUES('snap-2','snapshot','us-east-1','','{"Bin":{"Exit":1}}')`,
		`INSERT INTO aws_lambda_functions VALUES('us-east-1','handler','{"Tags":{"app":"web"}}',0)`,
		`INSERT INTO aws_sqs_queues VALUES('us-east-1','jobs',1,30,0,345600)`,
		`INSERT INTO aws_sns_topics(region,name,arn,created) VALUES('us-east-1','alerts','` + topic + `',1)`,
		`INSERT INTO aws_kms_keys VALUES('us-east-1','1234abcd-12ab-34cd-56ef-1234567890ab','',1,'Enabled',zeroblob(32),0,'{}')`,
		`INSERT INTO aws_secret_arns VALUES('` + secret + `','us-east-1','db',1)`,
		`INSERT INTO aws_secrets VALUES('us-east-1','` + secret + `','db','',1,1)`,
		`INSERT INTO aws_logs_groups VALUES('us-east-1','/app/web','g',1)`,
		`INSERT INTO aws_ssm_parameters VALUES('us-east-1','/app/host','String','v','',1,1)`,
		`INSERT INTO aws_ssm_documents VALUES('us-east-1','RunThing',1)`,
		`INSERT INTO aws_elb_load_balancers VALUES('` + alb + `','us-west-2','web','{"Tags":{"Name":"site"}}')`,
		`INSERT INTO aws_elb_load_balancers VALUES('` + nlb + `','us-west-2','tcp','{}')`,
		`INSERT INTO aws_elb_target_groups VALUES('` + tg + `','us-west-2','web','{"Tags":{"Name":"app"}}',0,0)`,
		`INSERT INTO aws_route53_zones VALUES('Z1ABC','example.com.','ref','')`,
		`INSERT INTO aws_cloudfront_distributions VALUES('DABC','c','r','b','t','us-east-1','{}')`,
		`INSERT INTO aws_apigateway_apis VALUES('us-east-1','a1b2c3','{"Tags":{"stage":"dev"}}')`,
		`INSERT INTO aws_cfn_stacks VALUES('us-east-1','app','` + stack + `','{"Tags":{"owner":"ops"}}')`,
		`INSERT INTO aws_cognito_user_pools VALUES('000000000000','us-east-1','us-east-1_abc','pool',1)`,
		`INSERT INTO aws_cloudwatch_alarms VALUES('us-east-1','high-cpu','g','{}')`,
		`INSERT INTO aws_wafv2_acls VALUES('us-east-1','acl-id','web-acl','{}','lock')`,
		`INSERT INTO aws_wafv2_tags VALUES('us-east-1','acl-id','tier','edge')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	got, err := reInventoryRead(t, db)
	if err != nil {
		t.Fatal(err)
	}
	want := []catalog.InventoryResource{
		{ARN: "arn:aws:s3:::logs-bucket", ResourceType: "s3:bucket", Region: "eu-west-1", Tags: map[string]string{"team": "red"}},
		{ARN: "arn:aws:dynamodb:us-east-1:000000000000:table/orders", ResourceType: "dynamodb:table", Region: "us-east-1"},
		{ARN: "arn:aws:iam::000000000000:role/app-role", ResourceType: "iam:role"},
		{ARN: "arn:aws:iam::000000000000:policy/app-policy", ResourceType: "iam:policy"},
		{ARN: "arn:aws:iam::000000000000:instance-profile/app-profile", ResourceType: "iam:instance-profile"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:vpc/vpc-1", ResourceType: "ec2:vpc", Region: "us-east-1", Tags: map[string]string{"Name": "main"}},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:subnet/subnet-1", ResourceType: "ec2:subnet", Region: "us-east-1"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:security-group/sg-1", ResourceType: "ec2:security-group", Region: "us-east-1"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:internet-gateway/igw-1", ResourceType: "ec2:internet-gateway", Region: "us-east-1"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:route-table/rtb-1", ResourceType: "ec2:route-table", Region: "us-east-1"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:network-acl/acl-1", ResourceType: "ec2:network-acl", Region: "us-east-1"},
		{ARN: "arn:aws:ec2:us-east-1:000000000000:volume/vol-1", ResourceType: "ec2:volume", Region: "us-east-1", Tags: map[string]string{"disk": "data"}},
		{ARN: "arn:aws:ec2:us-east-1::snapshot/snap-1", ResourceType: "ec2:snapshot", Region: "us-east-1"},
		{ARN: "arn:aws:lambda:us-east-1:000000000000:function:handler", ResourceType: "lambda:function", Region: "us-east-1", Tags: map[string]string{"app": "web"}},
		{ARN: "arn:aws:sqs:us-east-1:000000000000:jobs", ResourceType: "sqs:queue", Region: "us-east-1"},
		{ARN: topic, ResourceType: "sns:topic", Region: "us-east-1"},
		{ARN: "arn:aws:kms:us-east-1:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab", ResourceType: "kms:key", Region: "us-east-1"},
		{ARN: secret, ResourceType: "secretsmanager:secret", Region: "us-east-1"},
		{ARN: "arn:aws:logs:us-east-1:000000000000:log-group:/app/web", ResourceType: "logs:log-group", Region: "us-east-1"},
		{ARN: "arn:aws:ssm:us-east-1:000000000000:parameter/app/host", ResourceType: "ssm:parameter", Region: "us-east-1"},
		{ARN: alb, ResourceType: "elasticloadbalancing:loadbalancer/app", Region: "us-west-2", Tags: map[string]string{"Name": "site"}},
		{ARN: nlb, ResourceType: "elasticloadbalancing:loadbalancer/net", Region: "us-west-2"},
		{ARN: tg, ResourceType: "elasticloadbalancing:targetgroup", Region: "us-west-2", Tags: map[string]string{"Name": "app"}},
		{ARN: "arn:aws:route53:::hostedzone/Z1ABC", ResourceType: "route53:hostedzone"},
		{ARN: "arn:aws:cloudfront::000000000000:distribution/DABC", ResourceType: "cloudfront:distribution"},
		{ARN: "arn:aws:apigateway:us-east-1::/restapis/a1b2c3", ResourceType: "apigateway:restapis", Region: "us-east-1", Tags: map[string]string{"stage": "dev"}},
		{ARN: stack, ResourceType: "cloudformation:stack", Region: "us-east-1", Tags: map[string]string{"owner": "ops"}},
		{ARN: "arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_abc", ResourceType: "cognito-idp:userpool", Region: "us-east-1"},
		{ARN: "arn:aws:cloudwatch:us-east-1:000000000000:alarm:high-cpu", ResourceType: "cloudwatch:alarm", Region: "us-east-1"},
		{ARN: "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/web-acl/acl-id", ResourceType: "wafv2:webacl", Region: "us-east-1", Tags: map[string]string{"tier": "edge"}},
		{ARN: "arn:aws:ssm:us-east-1:000000000000:document/RunThing", ResourceType: "ssm:document", Region: "us-east-1"},
	}
	byARN := map[string]catalog.InventoryResource{}
	for _, item := range got {
		if len(item.Tags) == 0 {
			item.Tags = nil
		}
		byARN[item.ARN] = item
	}
	if len(got) != len(want) {
		t.Fatalf("want %d resources, got %d: %v", len(want), len(got), got)
	}
	types := map[string]bool{}
	for _, w := range want {
		if !reflect.DeepEqual(byARN[w.ARN], w) {
			t.Errorf("%s: want %+v got %+v", w.ARN, w, byARN[w.ARN])
		}
		if !slices.Contains(catalog.ResourceExplorerNativeTypes, w.ResourceType) {
			t.Errorf("%s is not a declared native type", w.ResourceType)
		}
		types[w.ResourceType] = true
	}
	// Every declared native type has a source.
	for _, declared := range catalog.ResourceExplorerNativeTypes {
		if !types[declared] {
			t.Errorf("declared type %s has no tested source", declared)
		}
	}
}

// A corrupt stored document fails the read instead of answering without the
// resource or its tags.
func TestLocalResourceExplorerInventoryRefusesCorruptDocuments(t *testing.T) {
	for _, tc := range []struct{ open, statement string }{
		{"s3", `INSERT INTO aws_s3_tags VALUES('b','not json')`},
		{"ec2", `INSERT INTO aws_ec2_network_resources VALUES('us-east-1','vpc-1','native','AWS::EC2::VPC','not json',1)`},
		{"lambda", `INSERT INTO aws_lambda_functions VALUES('us-east-1','f','not json',0)`},
	} {
		t.Run(tc.open, func(t *testing.T) {
			db := reInventoryDB(t)
			var err error
			switch tc.open {
			case "s3":
				_, err = NewS3Store(db)
				if err == nil {
					_, err = db.Exec(`INSERT INTO buckets VALUES('b','us-east-1','t')`)
				}
			case "ec2":
				_, err = NewEC2NetworkStore(db)
			default:
				_, err = NewLambdaStore(db)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tc.statement); err != nil {
				t.Fatal(err)
			}
			if got, err := reInventoryRead(t, db); err == nil || !strings.Contains(err.Error(), "corrupt") {
				t.Fatalf("want a corruption error, got %v %v", got, err)
			}
		})
	}
}

// A damaged native table (a NULL where the store always writes text, or a
// missing column) fails the read instead of answering without its rows.
func TestLocalResourceExplorerInventoryFailsOnDamagedTables(t *testing.T) {
	for name, statements := range map[string][]string{
		"simple source":   {`CREATE TABLE aws_dynamodb_tables(region TEXT, name TEXT)`, `INSERT INTO aws_dynamodb_tables VALUES('us-east-1', NULL)`},
		"stored ARN":      {`CREATE TABLE aws_sns_topics(region TEXT, arn TEXT)`, `INSERT INTO aws_sns_topics VALUES('us-east-1', NULL)`},
		"document":        {`CREATE TABLE aws_lambda_functions(region TEXT, name TEXT, document TEXT)`, `INSERT INTO aws_lambda_functions VALUES('us-east-1', 'f', NULL)`},
		"S3 bucket":       {`CREATE TABLE aws_s3_tags(bucket TEXT, document TEXT)`, `INSERT INTO buckets VALUES('b', 'us-east-1', 't')`, `UPDATE buckets SET region=NULL`},
		"EC2 network":     {`CREATE TABLE aws_ec2_network_resources(region TEXT, id TEXT, kind TEXT, document TEXT)`, `INSERT INTO aws_ec2_network_resources VALUES('us-east-1', NULL, 'AWS::EC2::VPC', '{}')`},
		"WAF web ACL":     {`CREATE TABLE aws_wafv2_acls(region TEXT, id TEXT, name TEXT)`, `CREATE TABLE aws_wafv2_tags(region TEXT, acl_id TEXT, key TEXT, value TEXT)`, `INSERT INTO aws_wafv2_acls VALUES('us-east-1', 'id', NULL)`},
		"missing column":  {`CREATE TABLE aws_sqs_queues(name TEXT)`},
		"ARN of the pool": {`CREATE TABLE aws_cognito_user_pools(account TEXT, region TEXT, pool_id TEXT)`, `INSERT INTO aws_cognito_user_pools VALUES('000000000000', NULL, 'p')`},
	} {
		t.Run(name, func(t *testing.T) {
			db := reInventoryDB(t)
			if name == "S3 bucket" {
				// The core bucket table keeps region NOT NULL; rebuild it without the constraint.
				statements = append([]string{`PRAGMA foreign_keys=OFF`, `DROP TABLE objects`, `DROP TABLE buckets`, `CREATE TABLE buckets(name TEXT, region TEXT, created TEXT)`}, statements...)
			}
			for _, statement := range statements {
				if _, err := db.Exec(statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			if got, err := reInventoryRead(t, db); err == nil {
				t.Fatalf("a damaged table answered %v", got)
			}
		})
	}
}
