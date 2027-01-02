//! A program can call a service by its name in AWS, although AWS_ENDPOINT_URL names
//! this simulator: an SDK that ignores the variable does, and so does a program that
//! removes it for its own children. In the container of a function, these names lead
//! here, so that such a request does not reach AWS.
//!
//! The names are those that the AWS SDK for Python uses by default. A name with "="
//! belongs to a service that has another name in a signature. Amazon S3 is not among
//! them: the name of a bucket can be any, and others have public files there.
use crate::{
    Input,
    forward::{
        Forwarding,
        role::{Scope, denied},
    },
    sign::header,
};
use anyhow::{Result, anyhow};
use http::StatusCode;
use http_body_util::BodyExt;
use hyper::{Request, body::Incoming};
use openssl::ssl::SslAcceptor;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::Arc,
};
use tenka_sim_workload::{
    certificate,
    service::{self, Handler, full, host},
};
use time::OffsetDateTime;

/// Below the domain of a Region.
const REGIONAL: &str = "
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
";

/// Below the domain of a Region that has IPv6, too.
const REGIONAL_API: &str = "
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
";

/// With the account of a resource before the name.
const OF_ACCOUNT: &str = "control-kinesis=kinesis data-kinesis=kinesis ddb=dynamodb";

/// The same for all Regions, with the Region of the signature.
const GLOBAL: &str = "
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
";

/// The names of the services of AWS that a container finds here, with the signatures
/// that belong to each.
pub type Sites = BTreeMap<String, Vec<Scope>>;

pub fn sites(region: &str, account: &str) -> Sites {
    let mut sites = Sites::new();
    let mut add = |list: &'static str, before: &str, after: &str| {
        for entry in list.split_ascii_whitespace() {
            let (name, services) = entry.split_once('=').unwrap_or((entry, entry));
            let (services, signed) = services.split_once('@').unwrap_or((services, region));
            let scopes = sites.entry(format!("{before}{name}{after}")).or_default();
            for service in services.split(',') {
                let scope = (service, signed.to_owned());
                if !scopes.contains(&scope) {
                    scopes.push(scope);
                }
            }
        }
    };
    add(REGIONAL, "", &format!(".{region}.amazonaws.com"));
    add(REGIONAL_API, "", &format!(".{region}.api.aws"));
    let account = format!("{account}.");
    add(OF_ACCOUNT, &account, &format!(".{region}.amazonaws.com"));
    add(GLOBAL, "", "");
    sites
}

/// Certifies these names. One entry is enough for all names of the same domain.
pub fn certify(sites: &Sites) -> Result<(String, SslAcceptor)> {
    let zones = sites.keys().filter_map(|name| name.split_once('.'));
    let zones: BTreeSet<_> = zones.map(|(_, zone)| format!("*.{zone}")).collect();
    let zones: Vec<_> = zones.into_iter().collect();
    let now = OffsetDateTime::now_utc().unix_timestamp_nanos();
    certificate::create(&zones, now)
        .map_err(|_| anyhow!("cannot certify the names of the services"))
}

/// Answers the requests of a role for these names. A role signs the name with its
/// request. The emulator can know the service by the name, and Tenka knows it by the
/// signature, so both must tell the same.
pub struct Named {
    pub sites: Sites,
    pub forwarding: Arc<Forwarding>,
}

impl Named {
    async fn answer(&self, request: Request<Incoming>) -> crate::Reply {
        let name = host(&request);
        let Some(scopes) = self.sites.get(name.strip_suffix(":443").unwrap_or(name)) else {
            return crate::failure::plain(StatusCode::MISDIRECTED_REQUEST, "unknown service");
        };
        // A stream in both directions does not end before its answer.
        if header(request.headers(), "x-amz-content-sha256").ends_with("-EVENTS") {
            return denied();
        }
        let limit = self
            .forwarding
            .bounds(request.headers())
            .map_or(BODY, |(limit, _)| limit);
        let (head, mut body) = request.into_parts();
        let mut data = Vec::new();
        while data.len() < limit
            && let Some(frame) = body.frame().await
        {
            let Ok(frame) = frame else { return denied() };
            if let Ok(part) = frame.into_data() {
                data.extend_from_slice(&part);
            }
        }
        let request = Input::from_parts(head, data);
        let (forwarding, scopes) = (self.forwarding.clone(), scopes.clone());
        let answer = move || forwarding.role(&request, Some(&scopes));
        let answer = tokio::task::spawn_blocking(answer).await;
        answer.unwrap_or_else(|_| denied())
    }
}

/// The limit for a service that the emulator does not serve.
const BODY: usize = (16 << 20) + 1;

impl Handler for Named {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> service::Reply<'a> {
        Box::pin(async move { self.answer(request).await.map(full) })
    }
}

#[test]
fn a_name_has_the_signatures_of_its_service() {
    let sites = sites("eu-west-1", "000000000000");
    let of = |name: &str| sites.get(name).cloned().unwrap_or_default();
    let here = |names: &[&'static str]| -> Vec<Scope> {
        names
            .iter()
            .map(|name| (*name, "eu-west-1".into()))
            .collect()
    };
    assert_eq!(
        of("maps.geo.eu-west-1.amazonaws.com"),
        here(&["geo", "geo-maps"])
    );
    assert_eq!(of("api.ecr.eu-west-1.amazonaws.com"), here(&["ecr"]));
    assert_eq!(
        of("000000000000.ddb.eu-west-1.amazonaws.com"),
        here(&["dynamodb"])
    );
    assert_eq!(of("iam.amazonaws.com"), [("iam", "us-east-1".to_owned())]);
    assert_eq!(of("s3.eu-west-1.amazonaws.com"), []);
}
