package aws

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A program can call a service by its name in AWS, although AWS_ENDPOINT_URL
// names this simulator: an SDK that ignores the variable does, and so does a
// program that removes it for its own children. In the container of a function,
// these names lead here, so that such a request does not reach AWS.

// The names are those that the AWS SDK for Python uses by default. A name with
// "=" belongs to a service that has another name in a signature. Amazon S3 is not
// among them: the name of a bucket can be any, and others have public files there.
const (
	// Below the domain of a Region.
	regionalHosts = `
a2i-runtime.sagemaker=sagemaker abuse access-analyzer account acm acm-pca aco-automation admin.wickr=wickr
agreement-marketplace=aws-marketplace aiops airflow amplify amplifybackend amplifyuibuilder
analytics-omics=omics aoss api-fulfill.dataexchange=dataexchange api.airflow=airflow api.detective=detective
api.ecr=ecr api.ecr-public=ecr-public api.iotdeviceadvisor=iotdeviceadvisor api.iotsitewise=iotsitewise
api.iottwinmaker=iottwinmaker api.iotwireless=iotwireless api.mediatailor=mediatailor api.pricing=pricing
api.sagemaker=sagemaker api.thinclient=thinclient api.tunneling.iot=IoTSecuredTunneling apigateway
app-integrations appconfig appconfigdata=appconfig appfabric appflow application-autoscaling
application-cost-profiler applicationinsights appmesh apprunner appstream2=appstream appsync aps
arc-zonal-shift artifact athena auditmanager autoscaling autoscaling-plans b2bi backup backup-gateway batch
bedrock bedrock-agent=bedrock bedrock-agent-runtime=bedrock bedrock-agentcore
bedrock-agentcore-control=bedrock-agentcore bedrock-data-automation=bedrock
bedrock-data-automation-runtime=bedrock bedrock-runtime=bedrock billingconductor braket cases cassandra
catalog.marketplace=aws-marketplace ce chatbot chime cleanrooms cleanrooms-ml cloud9 cloudcontrolapi
clouddirectory cloudformation cloudfront-keyvaluestore cloudhsm cloudhsmv2=cloudhsm cloudsearch
cloudsearchdomain=cloudsearch cloudtrail cloudtrail-data codeartifact codebuild codecommit codeconnections
codedeploy codeguru-profiler codeguru-reviewer codeguru-security codepipeline codestar-connections
codestar-notifications cognito-identity cognito-idp cognito-sync comprehend comprehendmedical
compute-optimizer config connect connect-campaigns contact-lens=connect control-storage-omics=omics
controlcatalog controlplane.payment-cryptography=payment-cryptography controltower cost-optimization-hub
cp.geofencing.geo=geo cp.maps.geo=geo cp.metadata.geo=geo cp.places.geo=geo cp.routes.geo=geo
cp.tracking.geo=geo cur data-ats.iot=iotdata data-lakeformation=lakeformation
data-servicediscovery=servicediscovery data-signer=signer data.iotsitewise=iotsitewise
data.iottwinmaker=iottwinmaker data.jobs.iot=iot-jobs-data data.mediastore=mediastore data.qapps=qapps
databrew dataexchange datapipeline dataplane.payment-cryptography=payment-cryptography dataplane.rum=rum
datasync datatransformation.healthlake=healthlake dax deadline deployment-marketplace=aws-marketplace
devicefarm devops-guru directconnect discovery dlm dms docdb-elastic drs ds ds-data dynamodb ebs ec2
ec2-instance-connect ecs edge.sagemaker=sagemaker eks elasticache elasticbeanstalk elasticfilesystem
elasticloadbalancing elasticmapreduce elemental-inference email=ses emr-containers emr-serverless
end-user-messaging entitlement.marketplace=aws-marketplace entityresolution env.airflow=airflow es events
eventsv2=events evs execute-api featurestore-runtime.sagemaker=sagemaker firehose fis fms forecast
forecastquery=forecast frauddetector fsx gamelift gateway-runtime.sagemaker=sagemaker geo geofencing.geo=geo
glacier globalaccelerator glue grafana greengrass groundstation guardduty health healthlake iam-toolbox=iam
identity-chime=chime identitystore imagebuilder inferencerouter-runtime.sagemaker=sagemaker
ingest.timestream=timestream inspector inspector-scan inspector2 internetmonitor iot iotfleetwise iotsitewise
iotthingsgraph iottwinmaker ivs ivschat ivsrealtime=ivs kafka kafkaconnect kendra kinesis kinesisanalytics
kinesisvideo kms lakeformation lambda launchwizard license-manager license-manager-linux-subscriptions
license-manager-user-subscriptions lightsail logs lookoutequipment m2 machinelearning macie2 mail-manager=ses
managedblockchain managedblockchain-query management.deadline=deadline maps.geo=geo,geo-maps
marketplacecommerceanalytics media-pipelines-chime=chime mediaconnect mediaconvert medialive mediapackage
mediapackage-vod mediapackagev2 mediastore medical-imaging meetings-chime=chime memory-db=memorydb
messaging-chime=chime metadata.geo=geo metering.marketplace=aws-marketplace metrics.sagemaker=sagemaker mgh
mgn migrationhub-config=mgh migrationhub-orchestrator migrationhub-strategy models-v2-lex=lex models.lex=lex
monitor.iotsitewise=iotsitewise monitoring mq mturk-requester neptune-db neptune-graph network-firewall
networkmonitor nova-act oam observabilityadmin odb oidc=sso-oauth omics ops.airflow=airflow organizations osis
outposts participant.connect=execute-api pca-connector-ad pca-connector-scep pcs personalize
personalize-events=personalize personalize-runtime=personalize pi pinpoint=mobiletargeting pipes
places.geo=geo,geo-places polly portal.sso=awsssoportal profile proton query-lakeformation=lakeformation
query.timestream=timestream quicksight ram rbin rds rds-data redshift redshift-data redshift-serverless
refactor-spaces rekognition reporting-marketplace=aws-marketplace repostspace resiliencehub
resource-explorer-2 resource-groups rolesanywhere route53-recovery-cluster route53-recovery-readiness
route53domains route53profiles route53resolver routes.geo=geo,geo-routes rtbfabric rum
runtime-medical-imaging=medical-imaging runtime-v2-lex=lex runtime.lex=lex runtime.sagemaker=sagemaker
s3-outposts s3tables sagemaker-geospatial scheduler scheduling.deadline=deadline schemas scn sdb
secretsmanager securityhub securitylake serverlessrepo servicecatalog
servicecatalog-appregistry=servicecatalog servicediscovery servicequotas shield signer sms-voice
sms-voice.pinpoint=sms-voice snow-device-management snowball sns social-messaging sqs ssm ssm-contacts
ssm-guiconnect ssm-incidents ssm-quicksetup ssm-sap sso states storage-omics=omics storagegateway
stream-logs=logs streaming-logs=logs streams.dynamodb=dynamodb sts support supportapp swf sync-states=states
synthetics tagging tags-omics=omics tax textract thinclient timestream-influxdb tracking.geo=geo transcribe
transfer translate trustedadvisor verification.signer=signer verifiedpermissions voice-chime=chime voiceid
vpc-lattice waf-regional wafv2 wellarchitected wisdom workdocs workflows-omics=omics workmail
workmailmessageflow workspaces workspaces-web xray
`
	// Below the domain of a Region that has IPv6, too.
	regionalAPIHosts = `
account-access account-access-runtime=account-access agent-discovery agent-registry
agent-registry-control=agent-registry aidevops airflow-serverless amplifygen3
api.iotmanagedintegrations=iotmanagedintegrations apiportal application-signals appmonetization
arc-region-switch assurance backup-external backup-search bcm-dashboards bcm-data-exports
bcm-pricing-calculator bcm-recommended-actions billing cassandra-streams=cassandra cloudextensions
cloudwatch-omni=cloudwatch coda-access context continuum cp.aidevops=aidevops credentialbroker
credentialbroker-control=credentialbroker data-continuum=continuum datazone
discovery-marketplace=aws-marketplace dp.aidevops=aidevops dsql eks-auth elb-proxy=elasticloadbalancing
freetier gameliftstreams health-agent interconnect invoicing job-runtime.sagemaker=sagemaker kendra-ranking
mpa network-security-manager networkflowmonitor notifications notifications-contacts osm
partnercentral-account partnercentral-analytics=partnercentral partnercentral-benefits
partnercentral-marketing partnercentral-selling payments pricingplanmanager qbusiness route53globalresolver
runtime.health-agent=health-agent s3files s3vectors security-ir securityagent startups
streaming.health-agent=health-agent supportauthz training-session-runtime.sagemaker=sagemaker uxc
workspaces-instances
`
	// With the account of a resource before the name.
	accountHosts = `control-kinesis=kinesis data-kinesis=kinesis ddb=dynamodb`
	// The same for all Regions, with the Region of the signature.
	globalHosts = `
account.us-east-1.amazonaws.com=account@us-east-1 artifact.us-east-1.amazonaws.com=artifact@us-east-1
bcm-dashboards.us-east-1.api.aws=bcm-dashboards@us-east-1
bcm-data-exports.us-east-1.api.aws=bcm-data-exports@us-east-1
bcm-pricing-calculator.us-east-1.api.aws=bcm-pricing-calculator@us-east-1
bcm-recommended-actions.us-east-1.api.aws=bcm-recommended-actions@us-east-1
billing.us-east-1.api.aws=billing@us-east-1
billingconductor.us-east-1.amazonaws.com=billingconductor@us-east-1 budgets.amazonaws.com=budgets@us-east-1
ce.us-east-1.amazonaws.com=ce@us-east-1 chime.us-east-1.amazonaws.com=chime@us-east-1
cloudfront.amazonaws.com=cloudfront@us-east-1 coda.global.api.aws=coda@us-east-1
freetier.us-east-1.api.aws=freetier@us-east-1 iam.amazonaws.com=iam@us-east-1
importexport.amazonaws.com=IngestionService@us-east-1 invoicing.us-east-1.api.aws=invoicing@us-east-1
networkmanager.us-west-2.amazonaws.com=networkmanager@us-west-2
notifications-contacts.us-east-1.api.aws=notifications-contacts@us-east-1
organizations.us-east-1.amazonaws.com=organizations@us-east-1
partnercentral-channel.global.api.aws=partnercentral-channel@us-east-1
payments.us-east-1.api.aws=payments@us-east-1
pricingplanmanager.us-east-1.api.aws=pricingplanmanager@us-east-1
route53-recovery-control-config.us-west-2.amazonaws.com=route53-recovery-control-config@us-west-2
route53.amazonaws.com=route53@us-east-1 savingsplans.amazonaws.com=savingsplans@us-east-1
sdb.amazonaws.com=sdb@us-east-1 shield.us-east-1.amazonaws.com=shield@us-east-1
sts.amazonaws.com=sts@us-east-1 support.us-east-1.amazonaws.com=support@us-east-1
sustainability.global.api.aws=sustainability@us-east-1 tax.us-east-1.amazonaws.com=tax@us-east-1
waf.amazonaws.com=waf@us-east-1
`
)

// serviceScope is what a signature tells about the service.
type serviceScope struct{ service, region string }

// serviceHosts are the names of the services of AWS that a container finds here,
// with the signatures that belong to each.
func serviceHosts(region, account string) map[string][]serviceScope {
	hosts := map[string][]serviceScope{}
	add := func(list, before, after string) {
		for _, entry := range strings.Fields(list) {
			name, services, other := strings.Cut(entry, "=")
			if !other {
				services = name
			}
			services, signed, global := strings.Cut(services, "@")
			if !global {
				signed = region
			}
			host := before + name + after
			for service := range strings.SplitSeq(services, ",") {
				if scope := (serviceScope{service, signed}); !slices.Contains(hosts[host], scope) {
					hosts[host] = append(hosts[host], scope)
				}
			}
		}
	}
	add(regionalHosts, "", "."+region+".amazonaws.com")
	add(regionalAPIHosts, "", "."+region+".api.aws")
	add(accountHosts, account+".", "."+region+".amazonaws.com")
	add(globalHosts, "", "")
	return hosts
}

// serviceCertificate certifies these names. One entry is enough for all names of
// the same domain.
func serviceCertificate(hosts map[string][]serviceScope) (authority string, secure *tls.Config, err error) {
	zones := map[string]bool{}
	for name := range hosts {
		zones["*"+name[strings.Index(name, "."):]] = true
	}
	authority, certificate, err := hostCertificate(slices.Sorted(maps.Keys(zones)), time.Now())
	return authority, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}, err
}

// named answers the requests of a role for these names. A role signs the name
// with its request. The AWS Emulator can know the service by the name, and Tenka
// knows it by the signature, so both must tell the same.
func (r *ServiceRoutes) named(hosts map[string][]serviceScope) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		scopes := hosts[strings.TrimSuffix(request.Host, ":443")]
		if scopes == nil {
			http.Error(w, "unknown service", http.StatusMisdirectedRequest)
			return
		}
		if !r.signForHTTP1(w, request) || !r.forwardRole(w, request, scopes) {
			cfnError(w, ssmFailure{"AccessDenied", "Invalid local role request."})
		}
	})
}

var statedHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// signForHTTP1 signs a request again if a role has signed it in the form for
// HTTP/2. The AWS Emulator speaks only HTTP/1.1. It reports whether the request
// can go on.
func (r *ServiceRoutes) signForHTTP1(w http.ResponseWriter, request *http.Request) bool {
	sig, _ := parseScopedSignature(request, r, true) // forwardRole looks at the error.
	names := strings.Split(sig.headers, ";")
	place := slices.Index(names, hostOverHTTP2)
	if place < 0 || request.ProtoMajor != 2 {
		return true
	}
	names[place] = "host"
	slices.Sort(names)
	again := sig
	again.headers = strings.Join(names, ";")
	grant, live := r.roles.find(sig.key, request.Header.Get("X-Amz-Security-Token"), time.Now())
	// A stream in both directions has no hash of its content. Its body does not end
	// before the answer.
	stated := request.Header.Get("X-Amz-Content-Sha256")
	if !live || !signsItsHeaders(request, again) || stated != "" && !statedHash.MatchString(stated) {
		return false
	}
	allowTime(w, sig.service)
	limit := relayedLimit(sig.service)
	body, err := io.ReadAll(io.LimitReader(request.Body, limit+1))
	if err != nil || int64(len(body)) > limit || !grant.verify(request, sig, body, time.Now()) {
		return false
	}
	request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	path, query, _ := canonicalTarget(sig.service, request.URL)
	mac := signatureMAC(again, grant.secret, request.Header.Get("X-Amz-Date"), request.Method, path, query, signedHeaderBlock(request, names), payloadHash(body))
	request.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", sig.key, again.scope, again.headers, mac))
	return true
}
