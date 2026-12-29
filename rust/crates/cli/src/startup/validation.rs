//! Standalone startup checks in simulator initialization order. Passing a
//! check does not activate a feature or opt it into the supported set.
use crate::{Options, duration_nanos};
use anyhow::{Error, Result, ensure};
use std::path::Path;
use tenka_sim_rules::startup as rules;

fn provided(opts: &Options, name: &str) -> bool {
    opts.get(name).is_some_and(|s| !s.is_empty())
}

pub(super) fn early(opts: &Options) -> Result<()> {
    ensure!(
        !opts.supplied("aws-route")
            || !(opts.supplied("aws-delegation-policy")
                || opts.get("print-aws-delegation") == Some("true")),
        "--aws-route cannot be combined with --aws-delegation-policy or --print-aws-delegation"
    );
    if provided(opts, "rds-owned-postgres-config") {
        ensure!(
            !provided(opts, "battle-runtime-config"),
            "--rds-owned-postgres-config cannot be combined with --battle-runtime-config"
        );
        ensure!(
            !opts.supplied("discovery-cloud-map-service"),
            "--rds-owned-postgres-config cannot be combined with --discovery-cloud-map-service: it serves no AWS catalog"
        );
    }
    Ok(())
}

fn implicit_routes(opts: &Options) -> bool {
    opts.supplied("aws-delegation-policy")
        || (provided(opts, "aws-emulator-dir") && !opts.supplied("aws-route"))
}

pub(super) fn runtime(opts: &Options) -> Result<()> {
    let explicit = |name: &str| opts.values(name).last().map(String::as_str);
    let unauthenticated = opts.get("unsafe-no-auth") == Some("true");
    rules::Bedrock {
        unauthenticated,
        backend: explicit("bedrock-runtime-backend"),
        url: explicit("bedrock-ollama-url"),
        helper: opts.supplied("bedrock-apple-helper"),
        apple_supported: cfg!(all(target_os = "macos", target_arch = "aarch64")),
        models: opts.values("bedrock-model"),
        claude: opts.values("claude-platform-model"),
        timeout_ns: explicit("bedrock-runtime-timeout").and_then(duration_nanos),
        concurrency: explicit("bedrock-runtime-concurrency")
            .map(str::parse)
            .transpose()?,
    }
    .validate()
    .map_err(Error::msg)?;

    let routes = opts.values("aws-route");
    rules::Routing {
        implicit: implicit_routes(opts),
        unauthenticated,
        remote: opts.get("allow-remote") == Some("true"),
        battle: provided(opts, "battle-runtime-config"),
        ephemeral: opts.get("state") == Some(":memory:"),
        sdk: provided(opts, "aws-sdk-dir"),
    }
    .validate(routes)
    .map_err(Error::msg)?;
    let dir = opts.get("aws-emulator-dir").unwrap_or_default();
    if !implicit_routes(opts) {
        let external = rules::routes(routes, SIGNING_NAMES).map_err(Error::msg)?;
        ensure!(
            dir.is_empty() || external,
            "--aws-emulator-dir requires an aws-emulator route"
        );
        ensure!(
            !external || !dir.is_empty(),
            "--aws-emulator-dir must be an absolute AWS Emulator port directory"
        );
    }
    if !dir.is_empty() {
        let path = Path::new(dir);
        ensure!(
            path.is_absolute()
                && path
                    .file_name()
                    .and_then(|v| v.to_str())
                    .is_some_and(rules::port),
            "--aws-emulator-dir must be an absolute AWS Emulator port directory"
        );
    }
    if let Some(path) = opts.get("aws-support-dir").filter(|s| !s.is_empty()) {
        ensure!(
            Path::new(path).is_absolute(),
            "--aws-support-dir must be an absolute path"
        );
        ensure!(
            !dir.is_empty(),
            "--aws-support-dir requires --aws-emulator-dir"
        );
    }
    if dir.is_empty() && !implicit_routes(opts) {
        ensure!(
            !opts.supplied("aws-lambda-layer"),
            "--aws-lambda-layer requires a policy that lets tenka provision AWS::Lambda::Function"
        );
        ensure!(
            !opts.supplied("hosted-zone"),
            "--hosted-zone requires Amazon Route 53 and CloudFormation in the AWS Emulator, and a policy that lets tenka provision a type"
        );
        ensure!(
            !opts.supplied("aws-saml-metadata-ca"),
            "--aws-saml-metadata-ca requires --aws-route cognito.federation=tenka or a policy that lets tenka expose cognito.federation"
        );
        if let Some(path) = opts.get("entra-directory").filter(|s| !s.is_empty()) {
            ensure!(
                Path::new(path).is_absolute(),
                "--entra-directory must be an absolute path"
            );
            ensure!(
                !routes.is_empty(),
                "--entra-directory requires --aws-emulator-dir"
            );
            ensure!(
                provided(opts, "build-engine"),
                "--entra-directory requires container builds or a policy that lets tenka provision AWS::Lambda::Function"
            );
        }
    }
    Ok(())
}

// Go splits host and port before validating optional services, and leaves
// port lookup to the listener. Never resolve a hostname for admission.
pub fn listen_host(address: &str) -> Result<&str> {
    let invalid = |reason: &str| {
        if address.is_empty() {
            Error::msg(reason.to_owned())
        } else {
            Error::msg(format!("address {address}: {reason}"))
        }
    };
    let missing = "missing port in address";
    let extra = "too many colons in address";
    let (host, port) = address.rsplit_once(':').ok_or_else(|| invalid(missing))?;
    let name = if let Some(bracketed) = address.strip_prefix('[') {
        let (name, suffix) = bracketed
            .split_once(']')
            .ok_or_else(|| invalid("missing ']' in address"))?;
        let suffix = suffix.strip_prefix(':').ok_or_else(|| invalid(missing))?;
        if suffix != port {
            return Err(invalid(extra));
        }
        name
    } else {
        if host.contains(':') {
            return Err(invalid(extra));
        }
        host
    };
    for bracket in ['[', ']'] {
        if name.contains(bracket) || port.contains(bracket) {
            return Err(invalid(&format!("unexpected '{bracket}' in address")));
        }
    }
    Ok(name)
}

pub(super) fn listener(opts: &Options, sakura_scope: bool) -> Result<()> {
    let host = listen_host(opts.get("listen").unwrap_or_default())?;
    let enabled = |name| opts.get(name) == Some("true");
    rules::Listener {
        remote: enabled("allow-remote"),
        unauthenticated: enabled("unsafe-no-auth"),
        show_token: enabled("show-token"),
        private_aws: provided(opts, "ssm-key-file") || provided(opts, "aws-sdk-dir"),
        cognito: enabled("cognito-local-federation-config"),
        sakura_scope,
        sakura_console: enabled("enable-sakura-server-console"),
        rds_topology: enabled("rds-private-postgres-topology"),
        battle: provided(opts, "battle-runtime-config"),
    }
    .validate(host)
    .map_err(Error::msg)
}

#[expect(
    clippy::disallowed_methods,
    reason = "native CLI validates local command metadata before starting containers"
)]
fn engine(path: &str) -> bool {
    Path::new(path).is_absolute() && Path::new(path).is_file()
}

fn engines(opts: &Options, local: bool) -> Result<()> {
    if let Some(path) = opts.get("build-engine").filter(|s| !s.is_empty()) {
        ensure!(
            engine(path),
            "--build-engine must be the absolute path of a Docker-compatible command"
        );
        ensure!(
            !local,
            "--build-engine requires CodeBuild builds in tenka, and IAM, STS and role sessions in the same AWS Emulator"
        );
    } else {
        ensure!(
            !opts.supplied("build-image")
                && !opts.supplied("build-host")
                && !provided(opts, "build-network")
                && opts.get("build-privileged") != Some("true"),
            "--build-image, --build-network, --build-host and --build-privileged require --build-engine"
        );
    }
    if let Some(path) = opts.get("aws-lambda-engine").filter(|s| !s.is_empty()) {
        ensure!(
            engine(path),
            "--aws-lambda-engine must be the absolute path of a Docker-compatible command"
        );
        ensure!(
            !local,
            "--aws-lambda-engine requires a policy that lets tenka provision AWS::Lambda::Function, and Amazon ECR and role sessions in the same AWS Emulator"
        );
    } else {
        ensure!(
            !provided(opts, "aws-lambda-agent-image") && !provided(opts, "aws-lambda-network"),
            "--aws-lambda-agent-image and --aws-lambda-network require --aws-lambda-engine"
        );
    }
    Ok(())
}

pub(super) fn workers(opts: &Options) -> Result<()> {
    let fd = |name: &str| opts.get(name).unwrap_or("0").parse::<i64>();
    let worker = fd("codebuild-worker-fd")?;
    let child = fd("codebuild-child-worker-fd")?;
    let clock = fd("battle-clock-proof-fd")?;
    let actions = opts.values("codebuild-allow-action");
    rules::worker_options(
        worker,
        child,
        opts.supplied("codebuild-history-env"),
        actions,
    )
    .map_err(Error::msg)?;
    let local = !implicit_routes(opts) && !provided(opts, "aws-emulator-dir");
    let native = |service: &str| {
        opts.values("aws-route")
            .iter()
            .any(|s| s == "*=tenka" || s.split_once('=') == Some((service, "tenka")))
    };
    if local {
        for action in actions {
            let service = action.split_once(':').unwrap_or_default().0;
            ensure!(
                matches!(service, "ssm" | "codebuild") && native(service),
                "no compatible route for {action}"
            );
        }
    }
    engines(opts, local)?;
    let battle = provided(opts, "battle-runtime-config");
    if worker != 0 {
        ensure!(
            (3..=1023).contains(&worker)
                && !battle
                && clock == 0
                && (!local || native("codebuild")),
            "isolated worker requires authenticated local CodeBuild and IAM routes"
        );
    }
    ensure!(
        !provided(opts, "rds-owned-postgres-config")
            || opts.get("rds-private-postgres-topology") == Some("true"),
        "--rds-owned-postgres-config requires --rds-private-postgres-topology"
    );
    ensure!(
        clock == 0 || (clock == 3 && battle),
        "invalid owned clock launch"
    );
    rules::members(opts.values("organizations-member")).map_err(Error::msg)
}

pub(super) fn projects(opts: &Options) -> Result<()> {
    rules::project(
        opts.get("gcp-project").unwrap_or_default(),
        opts.get("gcp-project-number").unwrap_or_default(),
    )
    .map_err(Error::msg)?;
    let products = opts.values("license-manager-product");
    if opts.get("enable-license-manager") == Some("true") && products.len() <= 15 {
        rules::products(products).map_err(Error::msg)?;
    }
    Ok(())
}

// Service model signing names from internal/aws/signing_names.go.
const SIGNING_NAMES: &str = "
access-analyzer account account-access acm acm-pca aco-automation agent-registry aidevops aiops airflow
airflow-serverless amplify amplifybackend amplifyuibuilder aoss apigateway app-integrations appconfig
appfabric appflow application-autoscaling application-cost-profiler application-signals applicationinsights
appmesh apprunner appstream appsync aps arc-region-switch arc-zonal-shift artifact athena auditmanager
autoscaling autoscaling-plans aws-external-anthropic
aws-marketplace awsssoportal b2bi backup backup-gateway backup-search batch
bcm-dashboards bcm-data-exports bcm-pricing-calculator bcm-recommended-actions bedrock bedrock-agentcore
billing billingconductor braket budgets cases cassandra ce chatbot chime cleanrooms cleanrooms-ml cloud9
cloudcontrolapi clouddirectory cloudformation cloudfront cloudfront-keyvaluestore cloudhsm cloudsearch
cloudtrail cloudtrail-data cloudwatch codeartifact codebuild codecatalyst codecommit codeconnections
codedeploy codeguru-profiler codeguru-reviewer codeguru-security codepipeline codestar-connections
codestar-notifications cognito-identity cognito-idp cognito-sync comprehend comprehendmedical
compute-optimizer config connect connect-campaigns controlcatalog controltower cost-optimization-hub cur
databrew dataexchange datapipeline datasync datazone dax deadline detective devicefarm devops-guru
directconnect discovery dlm dms docdb-elastic drs ds ds-data dsql dynamodb ebs ec2 ec2-instance-connect ecr
ecr-public ecs eks eks-auth elasticache elasticbeanstalk elasticfilesystem elasticloadbalancing
elasticmapreduce elemental-inference emr-containers emr-serverless end-user-messaging entityresolution es
events evs execute-api finspace finspace-api firehose fis fms forecast frauddetector freetier fsx gamelift
gameliftstreams geo geo-maps geo-places geo-routes glacier globalaccelerator glue grafana greengrass
groundstation guardduty health health-agent healthlake iam identitystore imagebuilder importexport inspector
inspector-scan inspector2 interconnect internetmonitor invoicing iot iot-jobs-data iotdata iotdeviceadvisor
iotfleetwise iotmanagedintegrations IoTSecuredTunneling iotsitewise iotthingsgraph iottwinmaker iotwireless
ivs ivschat kafka kafkaconnect kendra kendra-ranking kinesis kinesisanalytics kinesisvideo kms lakeformation
lambda launchwizard lex license-manager license-manager-linux-subscriptions license-manager-user-subscriptions
lightsail logs lookoutequipment m2 machinelearning macie2 managedblockchain managedblockchain-query
marketplacecommerceanalytics mediaconnect mediaconvert medialive mediapackage mediapackage-vod mediapackagev2
mediastore mediatailor medical-imaging memorydb mgh mgn migrationhub-orchestrator migrationhub-strategy
mobiletargeting monitoring mpa mq mturk-requester neptune-db neptune-graph network-firewall
network-security-manager networkflowmonitor networkmanager networkmonitor notifications notifications-contacts
nova-act oam observabilityadmin odb omics organizations osis outposts partnercentral partnercentral-account
partnercentral-benefits partnercentral-channel partnercentral-selling payment-cryptography pca-connector-ad
pca-connector-scep pcs personalize pi pipes polly pricing pricingplanmanager profile proton qapps qbusiness
quicksight ram rbin rds rds-data redshift redshift-data redshift-serverless refactor-spaces rekognition
repostspace resiliencehub resource-explorer-2 resource-groups rolesanywhere route53 route53-recovery-cluster
route53-recovery-control-config route53-recovery-readiness route53domains route53globalresolver
route53profiles route53resolver rtbfabric rum s3 s3-outposts s3files s3tables s3vectors sagemaker
sagemaker-geospatial savingsplans scheduler schemas scn sdb secretsmanager security-ir securityagent
securityhub securitylake serverlessrepo servicecatalog servicediscovery servicequotas ses shield signer signin
sms-voice snow-device-management snowball sns social-messaging sqs ssm ssm-contacts ssm-guiconnect
ssm-incidents ssm-quicksetup ssm-sap sso sso-oauth states storagegateway sts support supportapp supportauthz
sustainability swf synthetics tagging tax textract thinclient timestream timestream-influxdb tnb transcribe
transfer translate trustedadvisor uxc verifiedpermissions voiceid vpc-lattice waf waf-regional wafv2
wellarchitected wickr wisdom workdocs workmail workmailmessageflow workspaces workspaces-instances
workspaces-web xray
";

#[test]
fn signing_names_match_sdk_declarations() {
    let source = include_str!("../../../../../internal/aws/signing_names.go");
    let names = source
        .split_once("var signingNames = strings.Fields(`")
        .unwrap()
        .1
        .split_once('`')
        .unwrap()
        .0;
    assert_eq!(SIGNING_NAMES, names);
}

#[test]
fn listen_host_defers_port_resolution() {
    for (address, host) in [
        ("[::1]:http", "::1"),
        ("[127.0.0.1]:0", "127.0.0.1"),
        ("[::ffff:127.0.0.1]:0", "::ffff:127.0.0.1"),
        ("127.0.0.1:", "127.0.0.1"),
        (":0", ""),
    ] {
        assert_eq!(listen_host(address).unwrap(), host);
    }
    for (address, message) in [
        ("", "missing port in address"),
        ("[::1]", "address [::1]: missing port in address"),
        ("[::1:0", "address [::1:0: missing ']' in address"),
        ("::1:0", "address ::1:0: too many colons in address"),
        ("[::1]:0:0", "address [::1]:0:0: too many colons in address"),
        ("x[:0", "address x[:0: unexpected '[' in address"),
        ("x:0]", "address x:0]: unexpected ']' in address"),
    ] {
        assert_eq!(listen_host(address).unwrap_err().to_string(), message);
    }
}
