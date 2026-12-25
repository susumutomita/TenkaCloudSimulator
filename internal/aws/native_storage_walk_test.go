package aws

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// nativeTargets are the JSON services with the prefix of their operations.
var nativeTargets = map[string]string{"kms": "TrentService", "secretsmanager": "secretsmanager", "ssm": "AmazonSSM", "logs": "Logs_20140328",
	"dynamodb": "DynamoDB_20120810", "wafv2": "AWSWAF_20190729", "sqs": "AmazonSQS", "autoscaling-plans": "AnyScaleScalingPlannerFrontendService"}

// nativeWalk sends requests to the native services over one database.
type nativeWalk struct {
	t       *testing.T
	db      *faultDB
	gateway *Gateway
	seen    map[string]string // what the answers gave to $names
	etag    string
}

func newNativeWalk(t *testing.T) *nativeWalk {
	db := newFaultDB(t)
	// The identities and the list of buckets have a store of their own: only the
	// services meet the faults.
	other, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := other.Create("walk-bucket", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{Store: other, Identities: core.NewIdentities(other)}
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	g.S3, err = NewS3Store(db.DB)
	must(err)
	must(g.S3.Create("walk-bucket", "us-east-1"))
	var created string
	must(db.QueryRow("SELECT created FROM buckets").Scan(&created))
	_, err = other.Database().Exec("UPDATE buckets SET created=?", created)
	must(err)
	g.Parameters, err = NewParameterStoreWithKey(db.DB, make([]byte, 32))
	must(err)
	g.Documents, err = NewSSMDocumentStore(db.DB)
	must(err)
	g.SNS, err = NewSNSStore(db.DB)
	must(err)
	g.Queues, err = NewSQSStore(db.DB)
	must(err)
	g.KMS, err = NewKMSStore(db.DB)
	must(err)
	g.Secrets, err = NewSecretStore(db.DB)
	must(err)
	g.DynamoDB, err = NewDynamoDBStore(db.DB)
	must(err)
	g.Stacks, err = NewStackStore(db.DB)
	must(err)
	g.Roles, err = NewIAMRoleStore(db.DB)
	must(err)
	must(InitIAMAccessKeySchema(db.DB))
	g.APIGateway, err = NewAPIGatewayStore(db.DB)
	must(err)
	g.WAF, err = NewWAFStore(db.DB)
	must(err)
	g.CloudWatchLogs, err = NewCloudWatchLogsStore(db.DB)
	must(err)
	g.Route53, err = NewRoute53Store(db.DB)
	must(err)
	g.AutoScalingPlans, err = NewAutoScalingPlansStore(db.DB, g.DynamoDB)
	must(err)
	g.ELB, err = NewELBStore(db.DB)
	must(err)
	g.CloudFront, err = NewCloudFrontStore(db.DB)
	must(err)
	g.Lambdas, err = NewLambdaStore(db.DB)
	must(err)
	t.Cleanup(func() { _ = g.Lambdas.Close() })
	g.LambdaPermissions, err = NewLambdaPermissionStore(db.DB)
	must(err)
	return &nativeWalk{t: t, db: db, gateway: g, seen: map[string]string{"account": "000000000000", "network": networkTemplate(t), "graph": apiStackTemplate, "profile": cfnProfileTemplate, "events": eventTemplate, "bucket": s3StackTemplate,
		"now": strconv.FormatInt(time.Now().UnixMilli(), 10)}}
}

// request makes the request of "service Operation input", where the input is
// JSON or the parameters of the Query protocol, or of "service METHOD path body".
// A body "copy of path" names the source of an S3 copy.
func (n *nativeWalk) request(text string) *http.Request {
	fill := func(text string) string {
		return regexp.MustCompile(`\$[a-z]+[0-9]?`).ReplaceAllStringFunc(text, func(name string) string {
			value, found := n.seen[name[1:]]
			if !found {
				n.t.Fatalf("nothing answered %s for %s", name, text)
			}
			return value
		})
	}
	service, rest, _ := strings.Cut(text, " ")
	operation, rest, _ := strings.Cut(rest, " ")
	method, path, body, headers := "POST", "/", fill(rest), map[string]string{"X-Simulator-Service": service, "X-Simulator-Region": "us-east-1"}
	if prefix, found := nativeTargets[service]; found {
		headers["X-Amz-Target"], headers["Content-Type"] = prefix+"."+operation, "application/x-amz-json-1.1"
		if service == "dynamodb" || service == "sqs" {
			headers["Content-Type"] = "application/x-amz-json-1.0"
		}
	} else if strings.ToUpper(operation) == operation {
		method = operation
		path, body, _ = strings.Cut(body, " ")
		if service == "cloudfront" && method != "GET" && method != "POST" {
			headers["If-Match"] = n.etag
		}
		if sum := md5.Sum([]byte(body)); service == "s3" && body != "" {
			headers["Content-MD5"] = base64.StdEncoding.EncodeToString(sum[:])
		}
		if source, copied := strings.CutPrefix(body, "copy of "); copied {
			body, headers["X-Amz-Copy-Source"] = "", source
			delete(headers, "Content-MD5")
		}
	} else {
		form := url.Values{"Action": {operation}, "Version": {map[string]string{"ec2": "2016-11-15", "iam": "2010-05-08", "sns": "2010-03-31",
			"elasticloadbalancing": "2015-12-01", "cloudformation": "2010-05-15"}[service]}}
		for _, pair := range strings.Fields(rest) {
			name, value, _ := strings.Cut(pair, "=")
			form.Set(name, fill(value))
		}
		body, headers["Content-Type"] = form.Encode(), "application/x-www-form-urlencoded"
	}
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	return r
}

// answer sends the request of "status request > name=member …".
func (n *nativeWalk) answer(line string) *httptest.ResponseRecorder {
	text, _, _ := strings.Cut(line, " > ")
	_, text, _ = strings.Cut(text, " ")
	w := httptest.NewRecorder()
	n.gateway.ServeHTTP(w, n.request(text))
	return w
}

// keep checks the status of an answer and keeps its named members.
func (n *nativeWalk) keep(line string, w *httptest.ResponseRecorder) {
	n.t.Helper()
	text, names, _ := strings.Cut(line, " > ")
	if !strings.HasPrefix(text, strconv.Itoa(w.Code)+" ") {
		n.t.Errorf("%s: %d %.600s", text, w.Code, w.Body.String())
		return
	}
	if tag := w.Header().Get("ETag"); tag != "" {
		n.etag = tag
	}
	for _, pair := range strings.Fields(names) {
		name, member, _ := strings.Cut(pair, "=")
		found := regexp.MustCompile(`\b` + member + `(?:>|":")([^<"]+)`).FindStringSubmatch(w.Body.String())
		if found == nil {
			n.t.Fatalf("%s: no %s in %.600s", text, member, w.Body.String())
		}
		n.seen[name] = found[1]
	}
}

// faults runs do with a fault at each of its storage operations in turn and
// takes back what it changed.
func (n *nativeWalk) faults(name string, do func()) {
	n.t.Helper()
	for at := int64(1); ; at++ {
		if err := n.db.hold(true); err != nil {
			n.t.Fatal(name, err)
		}
		n.db.arm(at)
		n.db.faults.rows.Store(true)
		do()
		done := !n.db.met()
		n.db.disarm()
		if err := n.db.hold(false); err != nil {
			n.t.Fatal(name, at, err)
		}
		if done {
			return
		}
	}
}

// send sends a request for each fault, and then once more to keep its answer. A
// fault must be answered as an internal error, unless it doesn't change the
// status at all.
func (n *nativeWalk) send(line string) {
	n.t.Helper()
	refused := map[int]string{}
	n.faults(line, func() {
		if w := n.answer(line); w.Code < 500 && !n.db.faults.lost.Load() && !strings.Contains(w.Body.String(), "Internal") {
			refused[w.Code] = w.Body.String()
		}
	})
	w := n.answer(line)
	n.keep(line, w)
	for status, body := range refused {
		if status != w.Code {
			n.t.Errorf("%s answers a storage fault with %d: %.300s", line, status, body)
		}
	}
}

// Every operation of the native services reports a storage fault as an internal
// error, wherever it happens, and never as a missing or refused resource.
func TestNativeOperationsReportEveryStorageFault(t *testing.T) {
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	const allow = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	const stack = `{"Resources":{"Name":{"Type":"AWS::SSM::Parameter","Properties":{"Name":"/walk/stack","Type":"String","Value":"one"}}}}`
	code := base64.StdEncoding.EncodeToString(elbZIP(t, "def handler(event, context):\n    return event\n"))
	function := `201 lambda POST /2015-03-31/functions {"FunctionName":"walk","Runtime":"python3.12","Role":"arn:aws:iam::$account:role/walk","Handler":"app.handler","Code":{"ZipFile":"` + code + `"}}`
	for name, lines := range map[string][]string{
		"ec2": {
			"200 iam CreateRole RoleName=walk AssumeRolePolicyDocument=" + lambdaServiceTrust, function,
			"200 ec2 CreateVpc CidrBlock=10.0.0.0/16 TagSpecification.1.ResourceType=vpc TagSpecification.1.Tag.1.Key=team TagSpecification.1.Tag.1.Value=red > vpc=vpcId",
			"200 ec2 DescribeVpcs",
			"200 ec2 ModifyVpcAttribute VpcId=$vpc EnableDnsHostnames.Value=true",
			"200 ec2 DescribeVpcAttribute VpcId=$vpc Attribute=enableDnsHostnames",
			"200 ec2 CreateSubnet VpcId=$vpc CidrBlock=10.0.1.0/24 AvailabilityZone=us-east-1a > subnet=subnetId",
			"200 ec2 ModifySubnetAttribute SubnetId=$subnet MapPublicIpOnLaunch.Value=true",
			"200 ec2 DescribeSubnets",
			"200 ec2 CreateInternetGateway > gateway=internetGatewayId",
			"200 ec2 AttachInternetGateway InternetGatewayId=$gateway VpcId=$vpc",
			"200 ec2 DescribeInternetGateways",
			"200 ec2 CreateRouteTable VpcId=$vpc > table=routeTableId",
			"200 ec2 CreateRouteTable VpcId=$vpc > other=routeTableId",
			"200 ec2 CreateRoute RouteTableId=$table DestinationCidrBlock=0.0.0.0/0 GatewayId=$gateway",
			"200 ec2 AssociateRouteTable RouteTableId=$table SubnetId=$subnet > association=associationId",
			"200 ec2 ReplaceRouteTableAssociation AssociationId=$association RouteTableId=$other > association=newAssociationId",
			"200 ec2 DescribeRouteTables",
			"200 ec2 DisassociateRouteTable AssociationId=$association",
			"200 ec2 DeleteRoute RouteTableId=$table DestinationCidrBlock=0.0.0.0/0",
			"200 ec2 AssociateRouteTable RouteTableId=$other GatewayId=$gateway > edge=associationId",
			"200 ec2 DisassociateRouteTable AssociationId=$edge",
			"200 ec2 CreateNetworkAcl VpcId=$vpc > acl=networkAclId",
			"200 ec2 CreateNetworkAclEntry NetworkAclId=$acl RuleNumber=100 Protocol=6 RuleAction=allow Egress=false CidrBlock=10.0.0.0/8 PortRange.From=80 PortRange.To=80",
			"200 ec2 ReplaceNetworkAclEntry NetworkAclId=$acl RuleNumber=100 Protocol=6 RuleAction=deny Egress=false CidrBlock=10.0.0.0/8 PortRange.From=80 PortRange.To=80",
			"200 ec2 DeleteNetworkAclEntry NetworkAclId=$acl RuleNumber=100 Egress=false",
			"200 ec2 DescribeNetworkAcls > bound=networkAclAssociationId",
			"200 ec2 ReplaceNetworkAclAssociation AssociationId=$bound NetworkAclId=$acl",
			"200 ec2 CreateSecurityGroup GroupName=walk GroupDescription=walk VpcId=$vpc > group=groupId",
			"200 ec2 AuthorizeSecurityGroupIngress GroupId=$group IpPermissions.1.IpProtocol=tcp IpPermissions.1.FromPort=80 IpPermissions.1.ToPort=80 IpPermissions.1.IpRanges.1.CidrIp=10.0.1.0/24",
			"200 ec2 AuthorizeSecurityGroupEgress GroupId=$group IpPermissions.1.IpProtocol=tcp IpPermissions.1.FromPort=443 IpPermissions.1.ToPort=443 IpPermissions.1.IpRanges.1.CidrIp=10.0.1.0/24",
			"200 ec2 DescribeSecurityGroups GroupId.1=$group",
			"200 ec2 RevokeSecurityGroupIngress GroupId=$group IpPermissions.1.IpProtocol=tcp IpPermissions.1.FromPort=80 IpPermissions.1.ToPort=80 IpPermissions.1.IpRanges.1.CidrIp=10.0.1.0/24",
			"200 ec2 RevokeSecurityGroupEgress GroupId=$group IpPermissions.1.IpProtocol=tcp IpPermissions.1.FromPort=443 IpPermissions.1.ToPort=443 IpPermissions.1.IpRanges.1.CidrIp=10.0.1.0/24",
			"200 ec2 CreateSubnet VpcId=$vpc CidrBlock=10.0.2.0/24 AvailabilityZone=us-east-1b > second=subnetId",
			"200 elasticloadbalancing CreateLoadBalancer Name=walk Scheme=internal Subnets.member.1=$subnet Subnets.member.2=$second SecurityGroups.member.1=$group > balancer=LoadBalancerArn",
			"200 elasticloadbalancing CreateTargetGroup Name=walk TargetType=lambda > target=TargetGroupArn", "200 elasticloadbalancing ModifyTargetGroup TargetGroupArn=$target HealthCheckEnabled=true",
			`201 lambda POST /2015-03-31/functions/walk/policy {"StatementId":"walk","Principal":"elasticloadbalancing.amazonaws.com","Action":"lambda:InvokeFunction","SourceArn":"$target"}`,
			"200 elasticloadbalancing RegisterTargets TargetGroupArn=$target Targets.member.1.Id=arn:aws:lambda:us-east-1:$account:function:walk",
			"200 elasticloadbalancing CreateListener LoadBalancerArn=$balancer Protocol=HTTP Port=80 DefaultActions.member.1.Type=forward DefaultActions.member.1.TargetGroupArn=$target > listener=ListenerArn",
			"200 elasticloadbalancing DescribeLoadBalancers", "200 elasticloadbalancing DescribeTargetGroups", "200 elasticloadbalancing DescribeListeners LoadBalancerArn=$balancer", "200 elasticloadbalancing DescribeTargetHealth TargetGroupArn=$target",
			"202 cloudfront POST /2020-05-31/vpc-origin " + cfCreateXML("<VpcOriginEndpointConfig><Name>walk</Name><Arn>$balancer</Arn><HTTPPort>80</HTTPPort><HTTPSPort>443</HTTPSPort><OriginProtocolPolicy>http-only</OriginProtocolPolicy></VpcOriginEndpointConfig>") + " > origin=Id",
			"200 cloudfront GET /2020-05-31/vpc-origin/$origin", "202 cloudfront DELETE /2020-05-31/vpc-origin/$origin",
			"200 elasticloadbalancing DeregisterTargets TargetGroupArn=$target Targets.member.1.Id=arn:aws:lambda:us-east-1:$account:function:walk",
			"200 elasticloadbalancing DeleteListener ListenerArn=$listener", "200 elasticloadbalancing DeleteTargetGroup TargetGroupArn=$target", "200 elasticloadbalancing DeleteLoadBalancer LoadBalancerArn=$balancer",
			"200 ec2 DeleteSubnet SubnetId=$second",
			"200 ec2 CreateVolume AvailabilityZone=us-east-1a Size=1 > volume=volumeId",
			"200 ec2 ModifyVolume VolumeId=$volume Size=2",
			"200 ec2 CreateSnapshot VolumeId=$volume > snapshot=snapshotId",
			"200 ec2 CopySnapshot SourceRegion=us-east-1 SourceSnapshotId=$snapshot > copy=snapshotId",
			"200 ec2 DescribeVolumes", "200 ec2 DescribeSnapshots", "200 ec2 DescribeInstances",
			"200 ec2 CreateTags ResourceId.1=$vpc Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$vpc Tag.1.Key=a",
			"200 ec2 CreateTags ResourceId.1=$volume Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$volume Tag.1.Key=a",
			"200 ec2 CreateTags ResourceId.1=$gateway Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$gateway Tag.1.Key=a",
			"200 ec2 CreateTags ResourceId.1=$table Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$table Tag.1.Key=a",
			"200 ec2 CreateTags ResourceId.1=$group Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$group Tag.1.Key=a",
			"200 ec2 CreateTags ResourceId.1=$subnet Tag.1.Key=a Tag.1.Value=b", "200 ec2 DeleteTags ResourceId.1=$subnet Tag.1.Key=a",
			"200 ec2 DeleteSnapshot SnapshotId=$copy", "200 ec2 DeleteSnapshot SnapshotId=$snapshot", "200 ec2 DeleteVolume VolumeId=$volume",
			"200 ec2 DeleteSecurityGroup GroupId=$group", "200 ec2 DeleteRouteTable RouteTableId=$table", "200 ec2 DeleteRouteTable RouteTableId=$other",
			"400 ec2 DeleteVpc VpcId=$vpc",
			"200 ec2 DetachInternetGateway InternetGatewayId=$gateway VpcId=$vpc", "200 ec2 DeleteInternetGateway InternetGatewayId=$gateway",
			"200 ec2 DeleteSubnet SubnetId=$subnet", "200 ec2 DeleteNetworkAcl NetworkAclId=$acl", "200 ec2 DeleteVpc VpcId=$vpc",
		},
		"iam": {
			"200 iam CreateRole RoleName=walk AssumeRolePolicyDocument=" + trust,
			"200 iam UpdateAssumeRolePolicy RoleName=walk PolicyDocument=" + trust,
			"200 iam PutRolePolicy RoleName=walk PolicyName=inline PolicyDocument=" + allow,
			"200 iam CreatePolicy PolicyName=walk PolicyDocument=" + allow + " > policy=Arn",
			"200 iam CreatePolicyVersion PolicyArn=$policy SetAsDefault=true PolicyDocument=" + allow,
			"200 iam SetDefaultPolicyVersion PolicyArn=$policy VersionId=v1",
			"200 iam AttachRolePolicy RoleName=walk PolicyArn=$policy",
			"200 iam CreateInstanceProfile InstanceProfileName=walk", "200 iam AddRoleToInstanceProfile InstanceProfileName=walk RoleName=walk",
			"200 iam GetRole RoleName=walk", "200 iam ListRoles", "200 iam GetRolePolicy RoleName=walk PolicyName=inline", "200 iam ListRolePolicies RoleName=walk",
			"200 iam GetPolicy PolicyArn=$policy", "200 iam GetPolicyVersion PolicyArn=$policy VersionId=v2", "200 iam ListPolicies Scope=Local", "200 iam ListPolicyVersions PolicyArn=$policy",
			"200 iam ListAttachedRolePolicies RoleName=walk", "200 iam GetInstanceProfile InstanceProfileName=walk", "200 iam ListInstanceProfiles", "200 iam ListInstanceProfilesForRole RoleName=walk",
			"409 iam DeleteRole RoleName=walk", "200 iam RemoveRoleFromInstanceProfile InstanceProfileName=walk RoleName=walk", "200 iam DeleteInstanceProfile InstanceProfileName=walk",
			"200 iam DetachRolePolicy RoleName=walk PolicyArn=$policy", "200 iam DeletePolicyVersion PolicyArn=$policy VersionId=v2", "200 iam DeletePolicy PolicyArn=$policy",
			"200 iam CreateUser UserName=walk", "200 iam CreateAccessKey UserName=walk > key=AccessKeyId", "200 iam ListUsers", "200 iam ListAccessKeys UserName=walk", "200 iam UpdateAccessKey UserName=walk AccessKeyId=$key Status=Inactive",
			"200 iam DeleteRolePolicy RoleName=walk PolicyName=inline", "200 iam DeleteRole RoleName=walk",
		},
		"messages": {
			`200 sqs CreateQueue {"QueueName":"walk"} > queue=QueueUrl`,
			`200 sns CreateTopic Name=walk > topic=TopicArn`, `200 sns SetTopicAttributes TopicArn=$topic AttributeName=Policy AttributeValue={"Version":"2012-10-17","Statement":` + snsPolicyStatement("arn:aws:sns:us-east-1:000000000000:walk", "Allow") + "}",
			`200 sns Subscribe TopicArn=$topic Protocol=sqs Endpoint=arn:aws:sqs:us-east-1:$account:walk > subscription=SubscriptionArn`,
			`200 sns GetTopicAttributes TopicArn=$topic`, `200 sns GetSubscriptionAttributes SubscriptionArn=$subscription`, `200 sns ListTopics`, `200 sns ListSubscriptions`, `200 sns ListSubscriptionsByTopic TopicArn=$topic`,
			`200 sns Publish TopicArn=$topic Message=one`,
			`200 sqs SendMessage {"QueueUrl":"$queue","MessageBody":"two"}`, `200 sqs GetQueueUrl {"QueueName":"walk"}`, `200 sqs ListQueues {}`, `200 sqs GetQueueAttributes {"QueueUrl":"$queue","AttributeNames":["All"]}`,
			`200 sqs ReceiveMessage {"QueueUrl":"$queue","VisibilityTimeout":3600} > receipt=ReceiptHandle`, `200 sqs ChangeMessageVisibility {"QueueUrl":"$queue","ReceiptHandle":"$receipt","VisibilityTimeout":60}`,
			`200 sqs DeleteMessage {"QueueUrl":"$queue","ReceiptHandle":"$receipt"}`,
			`200 sns Unsubscribe SubscriptionArn=$subscription`, `200 sns DeleteTopic TopicArn=$topic`, `200 sqs DeleteQueue {"QueueUrl":"$queue"}`,
		},
		"keys and secrets": {
			`200 kms CreateKey {"Description":"walk"} > key=KeyId`, `200 kms CreateAlias {"AliasName":"alias/walk","TargetKeyId":"$key"}`, `200 kms UpdateAlias {"AliasName":"alias/walk","TargetKeyId":"$key"}`,
			`200 kms DescribeKey {"KeyId":"$key"}`, `200 kms ListKeys {}`, `200 kms ListAliases {}`, `200 kms GetKeyPolicy {"KeyId":"$key","PolicyName":"default"}`,
			"200 iam CreateRole RoleName=walk AssumeRolePolicyDocument=" + strings.Replace(trust, `"Service":"ec2.amazonaws.com"`, `"AWS":"arn:aws:iam::000000000000:root"`, 1),
			`200 kms CreateGrant {"KeyId":"arn:aws:kms:us-east-1:$account:key/$key","GranteePrincipal":"arn:aws:iam::$account:role/walk","Operations":["DescribeKey"]} > grant=GrantId`, `200 kms ListGrants {"KeyId":"$key"}`, `200 kms RevokeGrant {"KeyId":"$key","GrantId":"$grant"}`,
			`200 kms Encrypt {"KeyId":"alias/walk","Plaintext":"` + base64.StdEncoding.EncodeToString([]byte("walk")) + `"} > cipher=CiphertextBlob`, `200 kms Decrypt {"CiphertextBlob":"$cipher"}`,
			`200 kms DisableKey {"KeyId":"$key"}`, `200 kms EnableKey {"KeyId":"$key"}`, `200 kms DeleteAlias {"AliasName":"alias/walk"}`, `200 kms ScheduleKeyDeletion {"KeyId":"$key","PendingWindowInDays":7}`, `200 kms CancelKeyDeletion {"KeyId":"$key"}`,
			`200 secretsmanager CreateSecret {"Name":"walk","SecretString":"one","ClientRequestToken":"00000000-0000-0000-0000-000000000001"} > first=VersionId secret=ARN`,
			`200 secretsmanager PutSecretValue {"SecretId":"walk","SecretString":"two","ClientRequestToken":"00000000-0000-0000-0000-000000000002"} > second=VersionId`, `200 secretsmanager UpdateSecret {"SecretId":"walk","Description":"walk"}`,
			`200 secretsmanager UpdateSecretVersionStage {"SecretId":"walk","VersionStage":"AWSCURRENT","MoveToVersionId":"$first","RemoveFromVersionId":"$second"}`,
			`200 secretsmanager GetSecretValue {"SecretId":"walk"}`, `200 secretsmanager DescribeSecret {"SecretId":"walk"}`, `200 secretsmanager ListSecrets {}`, `200 secretsmanager ListSecretVersionIds {"SecretId":"walk"}`,
			`200 secretsmanager DeleteSecret {"SecretId":"$secret","ForceDeleteWithoutRecovery":true}`,
			`200 ssm PutParameter {"Name":"/walk/one","Type":"SecureString","Value":"one"}`, `200 ssm PutParameter {"Name":"/walk/one","Type":"SecureString","Value":"two","Overwrite":true}`,
			`200 ssm GetParameter {"Name":"/walk/one","WithDecryption":true}`, `200 ssm GetParameters {"Names":["/walk/one"]}`, `200 ssm GetParametersByPath {"Path":"/walk"}`, `200 ssm DescribeParameters {}`,
			`200 ssm DeleteParameter {"Name":"/walk/one"}`, `200 ssm DeleteParameters {"Names":["/walk/two"]}`,
			`200 ssm CreateDocument {"Name":"walk","DocumentType":"Command","Content":"{\"schemaVersion\":\"2.2\",\"description\":\"walk\",\"mainSteps\":[{\"action\":\"aws:runShellScript\",\"name\":\"walk\",\"inputs\":{\"runCommand\":[\"true\"]}}]}"}`,
			`200 ssm DescribeDocument {"Name":"walk"}`, `200 ssm GetDocument {"Name":"walk"}`, `200 ssm ListDocuments {}`, `200 ssm DeleteDocument {"Name":"walk"}`,
		},
		"data": {
			`200 dynamodb CreateTable {"TableName":"walk","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"BillingMode":"PAY_PER_REQUEST"}`,
			`200 dynamodb PutItem {"TableName":"walk","Item":{"id":{"S":"one"},"n":{"N":"1"}}}`, `200 dynamodb GetItem {"TableName":"walk","Key":{"id":{"S":"one"}}}`, `200 dynamodb DescribeTable {"TableName":"walk"}`, `200 dynamodb ListTables {}`,
			`200 dynamodb DeleteItem {"TableName":"walk","Key":{"id":{"S":"one"}}}`, `200 dynamodb DeleteTable {"TableName":"walk"}`,
			`200 logs CreateLogGroup {"logGroupName":"walk"}`, `200 logs CreateLogStream {"logGroupName":"walk","logStreamName":"one"}`, `200 logs PutLogEvents {"logGroupName":"walk","logStreamName":"one","logEvents":[{"timestamp":$now,"message":"walk"}]}`,
			`200 logs GetLogEvents {"logGroupName":"walk","logStreamName":"one"}`, `200 logs DescribeLogGroups {}`, `200 logs DescribeLogStreams {"logGroupName":"walk"}`, `200 logs DeleteLogStream {"logGroupName":"walk","logStreamName":"one"}`, `200 logs DeleteLogGroup {"logGroupName":"walk"}`,
			`200 s3 PUT /walk-bucket/one text`, `200 s3 GET /walk-bucket/one`, `200 s3 HEAD /walk-bucket/one`, `200 s3 GET /walk-bucket?list-type=2`, `200 s3 GET /walk-bucket?versions`,
			`200 s3 PUT /walk-bucket?versioning <VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`, `200 s3 GET /walk-bucket?versioning`, `200 s3 PUT /walk-bucket/one again`,
			`200 s3 POST /walk-bucket/large?uploads > upload=UploadId`, `200 s3 PUT /walk-bucket/large?partNumber=1&uploadId=$upload part`, `200 s3 GET /walk-bucket/large?uploadId=$upload > part=ETag`, `200 s3 GET /walk-bucket?uploads`,
			`200 s3 POST /walk-bucket/large?uploadId=$upload <CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>$part</ETag></Part></CompleteMultipartUpload>`,
			`200 s3 PUT /walk-bucket/copy copy of /walk-bucket/one`, `200 s3 PUT /walk-bucket?tagging <Tagging><TagSet><Tag><Key>team</Key><Value>red</Value></Tag></TagSet></Tagging>`, `200 s3 GET /walk-bucket?tagging`, `204 s3 DELETE /walk-bucket?tagging`,
			`200 s3 PUT /walk-bucket?publicAccessBlock <PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls></PublicAccessBlockConfiguration>`, `200 s3 GET /walk-bucket?publicAccessBlock`, `204 s3 DELETE /walk-bucket?publicAccessBlock`,
			`200 s3 GET /`, `200 s3 HEAD /walk-bucket`, `200 s3 GET /walk-bucket?location`, `200 s3 GET /walk-bucket?default-storage-class`, `200 s3 GET /walk-bucket`,
			`204 s3 DELETE /walk-bucket/large`, `204 s3 DELETE /walk-bucket/one`,
		},
		"functions": {
			"200 iam CreateRole RoleName=walk AssumeRolePolicyDocument=" + lambdaServiceTrust,
			function,
			`200 lambda GET /2015-03-31/functions`, `200 lambda GET /2015-03-31/functions/walk/configuration`, `200 lambda PUT /2015-03-31/functions/walk/code {"ZipFile":"` + code + `"}`,
			`201 lambda POST /2015-03-31/functions/walk/policy {"StatementId":"walk","Principal":"apigateway.amazonaws.com","Action":"lambda:InvokeFunction","SourceArn":"arn:aws:execute-api:us-east-1:$account:0123456789/prod/POST/*"}`,
			`200 lambda GET /2015-03-31/functions/walk/policy`, `204 lambda DELETE /2015-03-31/functions/walk/policy/walk`, `204 lambda DELETE /2015-03-31/functions/walk`,
		},
		"names and edges": {
			"201 route53 POST /2013-04-01/hostedzone " + r53createXML("walk") + " > zone=Id",
			`200 route53 POST /2013-04-01$zone/rrset <ChangeResourceRecordSetsRequest xmlns="` + r53namespace + `"><ChangeBatch><Changes><Change><Action>UPSERT</Action><ResourceRecordSet><Name>www.example.test</Name><Type>A</Type><TTL>60</TTL><ResourceRecords><ResourceRecord><Value>192.0.2.1</Value></ResourceRecord></ResourceRecords></ResourceRecordSet></Change></Changes></ChangeBatch></ChangeResourceRecordSetsRequest> > change=Id`,
			`200 route53 GET /2013-04-01$change`, `200 route53 GET /2013-04-01/hostedzone`, `200 route53 GET /2013-04-01$zone`, `200 route53 GET /2013-04-01$zone/rrset`,
			`200 route53 POST /2013-04-01$zone/rrset <ChangeResourceRecordSetsRequest xmlns="` + r53namespace + `"><ChangeBatch><Changes><Change><Action>DELETE</Action><ResourceRecordSet><Name>www.example.test</Name><Type>A</Type><TTL>60</TTL><ResourceRecords><ResourceRecord><Value>192.0.2.1</Value></ResourceRecord></ResourceRecords></ResourceRecordSet></Change></Changes></ChangeBatch></ChangeResourceRecordSetsRequest>`,
			`200 route53 DELETE /2013-04-01$zone`,
			"201 cloudfront POST /2020-05-31/distribution " + cfDistConfig("walk", "walk-bucket", true, 60) + " > distribution=Id",
			"200 cloudfront GET /2020-05-31/distribution", "200 cloudfront GET /2020-05-31/distribution/$distribution/config", "200 cloudfront GET /2020-05-31/distribution/$distribution",
			"201 cloudfront POST /2020-05-31/distribution/$distribution/invalidation <InvalidationBatch xmlns=\"" + cloudFrontNS + "\"><Paths><Quantity>1</Quantity><Items><Path>/*</Path></Items></Paths><CallerReference>walk</CallerReference></InvalidationBatch> > invalidation=Id",
			"200 cloudfront GET /2020-05-31/distribution/$distribution/invalidation/$invalidation", "200 cloudfront GET /2020-05-31/distribution/$distribution",
			"200 cloudfront PUT /2020-05-31/distribution/$distribution/config " + cfDistConfig("walk", "walk-bucket", false, 60), "204 cloudfront DELETE /2020-05-31/distribution/$distribution",
			`201 apigateway POST /restapis {"name":"walk","endpointConfiguration":{"types":["REGIONAL"]}} > api=id root=rootResourceId`,
			`201 apigateway POST /restapis/$api/resources/$root {"pathPart":"walk"} > resource=id`,
			`201 apigateway PUT /restapis/$api/resources/$resource/methods/ANY {"authorizationType":"NONE"}`,
			`201 apigateway PUT /restapis/$api/resources/$resource/methods/ANY/integration {"type":"AWS_PROXY","httpMethod":"POST","uri":"arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:$account:function:walk/invocations"}`,
			`201 apigateway POST /restapis/$api/deployments {"description":"walk"} > deployment=id`, `201 apigateway POST /restapis/$api/stages {"stageName":"prod","deploymentId":"$deployment"}`,
			`200 apigateway GET /restapis`, `200 apigateway GET /restapis/$api`, `200 apigateway GET /restapis/$api/resources`, `200 apigateway GET /restapis/$api/resources/$resource`, `200 apigateway GET /restapis/$api/resources/$resource/methods/ANY`,
			`200 apigateway GET /restapis/$api/deployments/$deployment`, `200 apigateway GET /restapis/$api/stages/prod`, `202 apigateway DELETE /restapis/$api/stages/prod`, `202 apigateway DELETE /restapis/$api/resources/$resource`, `202 apigateway DELETE /restapis/$api`,
		},
		"stacks and targets": {
			"200 cloudformation ValidateTemplate TemplateBody=" + stack, "200 cloudformation CreateStack StackName=walk TemplateBody=" + stack + " > stack=StackId",
			"200 cloudformation DescribeStacks StackName=walk", "200 cloudformation DescribeStacks", "200 cloudformation DescribeStackEvents StackName=walk", "200 cloudformation DeleteStack StackName=walk",
			"200 cloudformation CreateStack StackName=network TemplateBody=$network Parameters.member.1.ParameterKey=NamePrefix Parameters.member.1.ParameterValue=tc-walk-team", "200 cloudformation DeleteStack StackName=network",
			"200 cloudformation CreateStack StackName=graph TemplateBody=$graph", "200 cloudformation DeleteStack StackName=graph",
			"200 cloudformation CreateStack StackName=profile Capabilities.member.1=CAPABILITY_NAMED_IAM TemplateBody=$profile", "200 cloudformation DeleteStack StackName=profile",
			"200 cloudformation CreateStack StackName=events TemplateBody=$events", "200 cloudformation DeleteStack StackName=events",
			"200 cloudformation CreateStack StackName=bucket TemplateBody=$bucket", "200 cloudformation DeleteStack StackName=bucket",
			"200 wafv2 CreateWebACL {\"Name\":\"walk\",\"Scope\":\"REGIONAL\",\"DefaultAction\":{\"Allow\":{}},\"Rules\":[],\"VisibilityConfig\":{\"SampledRequestsEnabled\":false,\"CloudWatchMetricsEnabled\":false,\"MetricName\":\"walk\"}} > acl=Id lock=LockToken arn=ARN",
			"200 wafv2 GetWebACL {\"Name\":\"walk\",\"Scope\":\"REGIONAL\",\"Id\":\"$acl\"}", "200 wafv2 ListWebACLs {\"Scope\":\"REGIONAL\"}", "200 wafv2 ListTagsForResource {\"ResourceARN\":\"$arn\"}", "200 wafv2 ListResourcesForWebACL {\"WebACLArn\":\"$arn\"}",
			"200 wafv2 UpdateWebACL {\"Name\":\"walk\",\"Scope\":\"REGIONAL\",\"Id\":\"$acl\",\"LockToken\":\"$lock\",\"DefaultAction\":{\"Block\":{}},\"Rules\":[],\"VisibilityConfig\":{\"SampledRequestsEnabled\":false,\"CloudWatchMetricsEnabled\":false,\"MetricName\":\"walk\"}} > lock=NextLockToken",
			"200 wafv2 DeleteWebACL {\"Name\":\"walk\",\"Scope\":\"REGIONAL\",\"Id\":\"$acl\",\"LockToken\":\"$lock\"}",
			`200 dynamodb CreateTable {"TableName":"walk","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"}],"ProvisionedThroughput":{"ReadCapacityUnits":2,"WriteCapacityUnits":2}}`,
			"200 autoscaling-plans CreateScalingPlan " + aspCreateJSON("walk", aspTags("walk"), aspInstructionJSON("walk", autoScalingReadDimension, 2, 8, "")),
			"200 autoscaling-plans DescribeScalingPlans {}", `200 autoscaling-plans DescribeScalingPlanResources {"ScalingPlanName":"walk","ScalingPlanVersion":1}`,
			`200 autoscaling-plans UpdateScalingPlan {"ScalingPlanName":"walk","ScalingPlanVersion":1,"ApplicationSource":` + aspTags("other") + `}`, `200 autoscaling-plans DeleteScalingPlan {"ScalingPlanName":"walk","ScalingPlanVersion":1}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newNativeWalk(t)
			for _, line := range lines {
				n.send(line)
			}
		})
	}
}

// What the other services ask these packages for in their own transactions
// fails with the storage error, never with a refusal and never without one.
func TestServiceAdaptersReportEveryStorageFault(t *testing.T) {
	const region = "us-east-1"
	n := newNativeWalk(t)
	do := func(line string) {
		t.Helper()
		n.keep(line, n.answer(line))
	}
	role := func(name, service string) {
		t.Helper()
		if _, err := n.gateway.Roles.Create(t.Context(), name, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"`+service+`.amazonaws.com"},"Action":"sts:AssumeRole"}]}`, "", 3600); err != nil {
			t.Fatal(name, err)
		}
		if err := n.gateway.Roles.PutPolicy(t.Context(), name, "all", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:*","sqs:*","logs:*"],"Resource":"*"}]}`); err != nil {
			t.Fatal(name, err)
		}
	}
	for _, service := range []string{"entityresolution", "cleanrooms", "personalize", "glue", "forecast", "codepipeline", "healthlake", "comprehend", "sagemaker", "datapipeline", "gamelift", "omics", "dms",
		"lambda", "ec2", "elasticmapreduce", "kinesisanalytics", "iotfleetwise", "grafana", "dlm", "mediaconvert", "firehose", "datasync", "medical-imaging", "bedrock-agentcore"} {
		role(service, service)
	}
	role("AWSPCS-walk", "ec2")
	for _, line := range []string{
		`200 s3 PUT /walk-bucket/in/one {"a":1}`, `200 s3 PUT /walk-bucket?versioning <VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`,
		"200 iam CreateInstanceProfile InstanceProfileName=AWSPCS-walk", "200 iam AddRoleToInstanceProfile InstanceProfileName=AWSPCS-walk RoleName=AWSPCS-walk",
		"200 iam CreateInstanceProfile InstanceProfileName=ec2", "200 iam AddRoleToInstanceProfile InstanceProfileName=ec2 RoleName=ec2",
		"200 ec2 CreateVpc CidrBlock=10.0.0.0/16 > vpc=vpcId", "200 ec2 CreateSubnet VpcId=$vpc CidrBlock=10.0.1.0/24 AvailabilityZone=us-east-1a > first=subnetId", "200 ec2 CreateSubnet VpcId=$vpc CidrBlock=10.0.2.0/24 AvailabilityZone=us-east-1b > second=subnetId",
		"200 ec2 CreateSecurityGroup GroupName=walk GroupDescription=walk VpcId=$vpc > group=groupId", "200 ec2 CreateRouteTable VpcId=$vpc", "200 ec2 CreateVolume AvailabilityZone=us-east-1a Size=1",
		"200 elasticloadbalancing CreateLoadBalancer Name=walk Scheme=internal Subnets.member.1=$first Subnets.member.2=$second SecurityGroups.member.1=$group > balancer=LoadBalancerArn",
		`200 secretsmanager CreateSecret {"Name":"walk","SecretString":"one","ClientRequestToken":"00000000-0000-0000-0000-000000000001"} > secret=ARN`, `200 kms CreateKey {} > key=KeyId`, `200 kms CreateAlias {"AliasName":"alias/walk","TargetKeyId":"$key"}`,
		`200 sqs CreateQueue {"QueueName":"walk"}`, `200 sns CreateTopic Name=walk`,
		`201 lambda POST /2015-03-31/functions {"FunctionName":"walk","Runtime":"python3.12","Role":"arn:aws:iam::$account:role/lambda","Handler":"app.handler","Code":{"ZipFile":"` + base64.StdEncoding.EncodeToString(elbZIP(t, "handler = None\n")) + `"}}`,
	} {
		do(line)
	}
	const arn, bucket, in, out = "arn:aws:iam::000000000000:role/", "walk-bucket", "in/one", "out/one"
	data := []byte(`{"a":1}`)
	subnets, groups := []string{n.seen["first"], n.seen["second"]}, []string{n.seen["group"]}
	allow := func(string, string) error { return nil }
	jobs := func(o *catalog.MedicalImagingObjects, role string) func(context.Context, *sql.Tx) error {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := o.Role(ctx, tx, arn+role); err != nil {
				return err
			}
			if err := o.Bucket(ctx, tx, bucket, region); err != nil {
				return err
			}
			if _, err := o.List(ctx, tx, bucket, "in/", 10); err != nil {
				return err
			}
			return o.Write(ctx, tx, bucket, out, "text/plain", data)
		}
	}
	documents := LocalB2BIObjects()
	internal := regexp.MustCompile("state operation failed|^inconsistent (detached )?native |^invalid persisted ")
	for name, adapter := range map[string]func(ctx context.Context, tx *sql.Tx) error{
		"zonal shift": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalZonalShiftResources(ctx, tx, region)
			return err
		},
		"inspector": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalInspectorFunctions(ctx, tx, region)
			return err
		},
		"resource explorer": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalResourceExplorerInventory(ctx, tx)
			return err
		},
		"trusted advisor": func(ctx context.Context, tx *sql.Tx) error { _, err := LocalTrustedAdvisorFacts(ctx, tx); return err },
		"route tables": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalEC2RouteTables(ctx, tx, region, n.seen["vpc"])
			return err
		},
		"entity resolution": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalEntityResolutionObject(ctx, tx, catalog.EntityResolutionObjectRequest{Region: region, Role: arn + "entityresolution", Bucket: bucket, Key: in, Max: 1 << 10}); err != nil {
				return err
			}
			_, err := LocalEntityResolutionObject(ctx, tx, catalog.EntityResolutionObjectRequest{Region: region, Role: arn + "entityresolution", Bucket: bucket, Key: "out/matches", Write: true, Data: data, Max: 1 << 10})
			return err
		},
		"clean rooms": func(ctx context.Context, tx *sql.Tx) error {
			for _, step := range [][2]string{{"list", "in/"}, {"get", in}, {"put", "out/joined"}} {
				request := catalog.CleanRoomsS3Request{Op: step[0], Region: region, Role: arn + "cleanrooms", Bucket: bucket, Key: step[1], Data: data, Max: 1 << 10}
				if step[0] == "put" {
					request.Role = ""
				}
				if _, err := LocalCleanRoomsS3(ctx, tx, request); err != nil {
					return err
				}
			}
			return nil
		},
		"personalize": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalPersonalizeObject(ctx, tx, catalog.PersonalizeObjectRequest{Region: region, Role: arn + "personalize", Bucket: bucket, Key: in, Max: 1 << 10})
			return err
		},
		"glue": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalGlueObject(ctx, tx, catalog.GlueObjectRequest{Region: region, Role: arn + "glue", Bucket: bucket, Key: in, Max: 1 << 10})
			return err
		},
		"forecast": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalForecastS3.Role(ctx, tx, arn+"forecast"); err != nil {
				return err
			}
			_, _, err := LocalForecastS3.Read(ctx, tx, bucket, in, 1<<10)
			return err
		},
		"datasync": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalDataSyncS3.Role(ctx, tx, arn+"datasync"); err != nil {
				return err
			}
			if err := LocalDataSyncS3.Bucket(ctx, tx, bucket); err != nil {
				return err
			}
			if _, err := LocalDataSyncS3.List(ctx, tx, bucket, "in/", 10); err != nil {
				return err
			}
			if _, _, err := LocalDataSyncS3.Read(ctx, tx, bucket, in); err != nil {
				return err
			}
			return LocalDataSyncS3.Write(ctx, tx, bucket, out, "text/plain", "STANDARD", data)
		},
		"codepipeline": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalCodePipelineS3.Role(ctx, tx, arn+"codepipeline"); err != nil {
				return err
			}
			if _, err := LocalCodePipelineS3.Versioned(ctx, tx, region, bucket); err != nil {
				return err
			}
			if _, err := LocalCodePipelineS3.Read(ctx, tx, region, bucket, in); err != nil {
				return err
			}
			return LocalCodePipelineS3.Write(ctx, tx, region, bucket, out, data)
		},
		"data exchange": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalDataExchangeS3.Read(ctx, tx, region, bucket, in); err != nil {
				return err
			}
			return LocalDataExchangeS3.Write(ctx, tx, region, bucket, out, data)
		},
		"healthlake": jobs(LocalHealthLakeS3, "healthlake"), "medical imaging": jobs(LocalMedicalImagingS3, "medical-imaging"),
		"comprehend": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalComprehendS3(ctx, tx, catalog.ComprehendS3Request{Region: region, Role: arn + "comprehend", Bucket: bucket, Key: "in/", MaxObjects: 10, MaxBytes: 1 << 10}); err != nil {
				return err
			}
			_, err := LocalComprehendS3(ctx, tx, catalog.ComprehendS3Request{Region: region, Role: arn + "comprehend", Bucket: bucket, Key: out, Write: true, Data: data, ContentType: "text/plain"})
			return err
		},
		"braket": func(ctx context.Context, tx *sql.Tx) error {
			return LocalBraketResult(ctx, tx, catalog.BraketResultRequest{Region: region, Bucket: bucket, Key: out, Data: data})
		},
		"aurora secret": func(ctx context.Context, tx *sql.Tx) error {
			_, _, err := LocalAuroraSecret(ctx, tx, region, n.seen["secret"])
			return err
		},
		"kms key": func(ctx context.Context, tx *sql.Tx) error {
			_, _, _, err := LocalKMSKeyOrAlias(ctx, tx, region, "alias/walk")
			return err
		},
		"balancer health": func(ctx context.Context, tx *sql.Tx) error {
			_, _, err := LocalLoadBalancerHealth(ctx, tx, n.seen["balancer"])
			return err
		},
		"shield": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalShieldResource(ctx, tx, "APPLICATION_LOAD_BALANCER", n.seen["balancer"])
			return err
		},
		"firewall manager": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalFirewallManagerResources(ctx, tx, "AWS::ElasticLoadBalancingV2::LoadBalancer", region)
			return err
		},
		"secure browser": func(ctx context.Context, tx *sql.Tx) error {
			return ValidateSecureBrowserNetwork(ctx, tx, catalog.SecureBrowserNetwork{Region: region, VPCID: n.seen["vpc"], SubnetIDs: subnets, SecurityGroupIDs: groups})
		},
		"parallel computing": func(ctx context.Context, tx *sql.Tx) error {
			return ValidatePCSReferences(ctx, tx, catalog.PCSReferences{Region: region, SubnetIDs: subnets, ClusterSubnetIDs: subnets[:1], SecurityGroupIDs: groups, InstanceProfileARN: "arn:aws:iam::000000000000:instance-profile/AWSPCS-walk"})
		},
		"efs": func(ctx context.Context, tx *sql.Tx) error {
			_, err := EFSNetwork(ctx, tx, catalog.EFSNetworkRequest{Region: region, SubnetID: subnets[0], SecurityGroupIDs: groups})
			return err
		},
		"workspaces": func(ctx context.Context, tx *sql.Tx) error {
			_, err := WorkSpacesReferences(ctx, tx, region, subnets)
			return err
		},
		"mainframe": func(ctx context.Context, tx *sql.Tx) error {
			_, err := M2Network(ctx, tx, region, subnets, groups)
			return err
		},
		"cost report": func(ctx context.Context, tx *sql.Tx) error {
			return DeliverCURReport(ctx, tx, catalog.CURDelivery{Name: "walk", Bucket: bucket, Prefix: "cur", BucketRegion: region, Compression: "GZIP", Versioning: "OVERWRITE_REPORT", TimeUnit: "DAILY", Account: "000000000000", DefinitionSeq: 1, At: time.Now().UTC(), Authorize: allow})
		},
		"documents": func(ctx context.Context, tx *sql.Tx) error {
			if err := documents.Bucket(ctx, tx, region, bucket); err != nil {
				return err
			}
			if _, err := documents.Read(ctx, tx, region, bucket, in, 1<<10); err != nil {
				return err
			}
			return documents.Write(ctx, tx, region, bucket, out, data)
		},
		"macie": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalMacieObjects().Buckets(ctx, tx, region); err != nil {
				return err
			}
			if _, err := LocalMacieObjects().Objects(ctx, tx, region, bucket); err != nil {
				return err
			}
			_, err := LocalMacieObjects().Read(ctx, tx, region, bucket, in, 1<<10)
			return err
		},
		"emr": func(ctx context.Context, tx *sql.Tx) error {
			roles, err := LocalEMR().Roles(ctx, tx, "elasticmapreduce", "ec2")
			if err != nil {
				return err
			}
			_, err = LocalEMR().Copy(ctx, tx, catalog.EMRCopy{Region: region, Roles: roles, SrcBucket: bucket, SrcPrefix: "in/", DstBucket: bucket, DstPrefix: "out/", MaxFiles: 10, MaxBytes: 1 << 10})
			return err
		},
		"data pipeline": func(ctx context.Context, tx *sql.Tx) error {
			role, err := DataPipelineRole(ctx, tx, "datapipeline")
			if err != nil {
				return err
			}
			_, err = DataPipelineCopy(ctx, tx, catalog.DataPipelineCopyRequest{Region: region, Role: role.Name, RoleID: role.ID, InputBucket: bucket, InputKey: in, OutputBucket: bucket, OutputKey: out, MaxBytes: 1 << 10})
			return err
		},
		"gamelift": func(ctx context.Context, tx *sql.Tx) error {
			return LocalGameLiftBuildObject(ctx, tx, catalog.GameLiftBuildObjectRequest{Region: region, Role: arn + "gamelift", Bucket: bucket, Key: in})
		},
		"gamelift streams": func(ctx context.Context, tx *sql.Tx) error {
			_, _, err := LocalGameLiftStreamsContent(ctx, tx, region, bucket, "in/")
			return err
		},
		"omics": func(ctx context.Context, tx *sql.Tx) error {
			request := catalog.OmicsObjectRequest{Region: region, RoleARN: arn + "omics", Bucket: bucket, Key: in, MaxBytes: 1 << 10}
			if err := OmicsRole(ctx, tx, request.RoleARN); err != nil {
				return err
			}
			if _, err := OmicsObject(ctx, tx, request); err != nil {
				return err
			}
			request.Key = out
			return OmicsExport(ctx, tx, request, data)
		},
		"appflow": func(ctx context.Context, tx *sql.Tx) error {
			_, err := AppFlowTransfer(ctx, tx, catalog.AppFlowCopy{Region: region, SourceBucket: bucket, SourcePrefix: "in", DestBucket: bucket, DestPrefix: "out", MaxObjects: 10, MaxBytes: 1 << 10, Allow: allow})
			return err
		},
		"signer": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalSignerS3.Read(ctx, tx, region, bucket, in, "null"); err != nil {
				return err
			}
			return LocalSignerS3.Write(ctx, tx, region, bucket, out, "text/plain", data)
		},
		"dms": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalDMS().Read(ctx, tx, catalog.DMSRead{Region: region, Role: arn + "dms", Bucket: bucket, Prefix: "in/", MaxObjects: 10, MaxBytes: 1 << 10}); err != nil {
				return err
			}
			return LocalDMS().Write(ctx, tx, catalog.DMSWrite{Region: region, Role: arn + "dms", Bucket: bucket, Key: out, Data: data})
		},
		"a2i": func(ctx context.Context, tx *sql.Tx) error {
			return LocalA2IOutput(ctx, tx, catalog.A2IOutput{Region: region, Role: arn + "sagemaker", Bucket: bucket, Key: out, Data: data})
		},
		"fleetwise": func(ctx context.Context, tx *sql.Tx) error {
			if _, err := LocalFleetWise.Role(ctx, tx, arn+"iotfleetwise"); err != nil {
				return err
			}
			return LocalFleetWise.Write(ctx, tx, region, bucket, out, "text/plain", data)
		},
		"grafana": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalGrafanaRole(ctx, tx, arn+"grafana")
			return err
		},
		"dlm": func(ctx context.Context, tx *sql.Tx) error { _, err := LocalDLMRole(ctx, tx, arn+"dlm"); return err },
		"media convert": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalMediaConvert().Role(ctx, tx, arn+"mediaconvert")
			return err
		},
		"flink": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalFlinkAccess.Code(ctx, tx, catalog.CodePackage{Region: region, Role: arn + "kinesisanalytics", Bucket: bucket, Key: in})
			return err
		},
		"firehose": func(ctx context.Context, tx *sql.Tx) error {
			destination, err := LocalFirehoseS3(ctx, tx, catalog.FirehoseDestination{Stream: "walk", Region: region, RoleARN: arn + "firehose", Bucket: bucket}, "out/firehose", nil)
			if err != nil {
				return err
			}
			_, err = LocalFirehoseS3(ctx, tx, destination, "out/firehose", &catalog.FirehoseOutput{Key: "out/firehose", Data: data})
			return err
		},
		"queue": func(ctx context.Context, tx *sql.Tx) error {
			_, err := LocalEventQueueSend(ctx, tx, region, "walk", "body")
			return err
		},
		"container log": func(ctx context.Context, tx *sql.Tx) error {
			return LocalContainerLog(&ServiceRoutes{}, n.gateway.CloudWatchLogs)(ctx, tx, catalog.ContainerLog{Region: region, Group: "walk", Stream: "one", Role: arn + "lambda", CreateGroup: true, ServiceOwned: true, Messages: []string{"walk"}})
		},
	} {
		run := func() error {
			tx, err := n.db.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := adapter(t.Context(), tx); err != nil {
				return err
			}
			return tx.Commit()
		}
		// Every run is taken back, also the last one, which meets no fault.
		n.faults(name, func() {
			switch err := run(); {
			case !n.db.met():
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
			case !n.db.faults.lost.Load() && !errors.Is(err, errInjectedStorage) && !internal.MatchString(fmt.Sprint(err)):
				t.Errorf("%s answers a storage fault with %v", name, err)
			}
		})
	}
}
