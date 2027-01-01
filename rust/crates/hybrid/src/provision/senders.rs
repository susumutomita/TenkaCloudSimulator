//! Services that ask another service in the name of a role. The lists follow the
//! permissions of the handlers in the schemas of AWS CloudFormation
//! (CloudformationSchema.zip for us-east-1, of 2026-12-23) and, for functions with an
//! image, the documentation of AWS Lambda. A property after a slash means that a type
//! counts only if the resource has this property.
//!
//! A type that is missing here fails open: Tenka then takes a condition for decided
//! although a request that it does not know can show another value. Nothing notices when
//! AWS adds one. A type too many only leaves a condition undecided.
use super::value::members_call;
use tenka_sim_rules::cfn::Object;

/// The types whose own service sends requests to another service in the name of the
/// role, about resources that the template does not show. The first text is the service
/// that gets them. Keys of AWS KMS that a property names are not here, because
/// `foreign_key` finds these.
const SENDERS: [(&str, &str); 12] = [
    (
        "cloudwatch",
        "ARCZonalShift::ZonalAutoshiftConfiguration \
         ApplicationAutoScaling::ScalableTarget AutoScaling::AutoScalingGroup \
         AutoScalingPlans::ScalingPlan Cassandra::Keyspace Cassandra::Table \
         Route53::HealthCheck/AlarmIdentifier StepFunctions::StateMachineAlias",
    ),
    ("cognito-identity", "APIPortal::Portal RUM::AppMonitor"),
    (
        "cognito-idp",
        "APIPortal::Portal ElasticLoadBalancingV2::Listener/AuthenticateCognitoConfig \
         ElasticLoadBalancingV2::ListenerRule/AuthenticateCognitoConfig \
         SageMaker::Workforce SageMaker::Workteam VerifiedPermissions::IdentitySource",
    ),
    (
        "dynamodb",
        "AutoScalingPlans::ScalingPlan MSK::Channel RUM::AppMonitor ResilienceHub::App",
    ),
    (
        "ecr",
        "ImageBuilder::ContainerRecipe ImageBuilder::DistributionConfiguration \
         Lambda::Function/ImageUri",
    ),
    (
        "events",
        "EventsV2::EventBus EventsV2::EventSource EventsV2::Subscriber SCN::Instance \
         SecurityLake::DataLake",
    ),
    (
        "kms",
        "CustomerProfiles::Domain CustomerProfiles::SegmentDefinition \
         EMRServerless::Application Proton::EnvironmentTemplate Proton::ServiceTemplate \
         RedshiftServerless::Namespace",
    ),
    (
        "logs",
        "AmplifyGen3::App AmplifyGen3::Environment \
         ApiGatewayV2::ApiGatewayManagedOverrides AppRunner::Service B2BI::Capability \
         B2BI::Profile B2BI::Transformer CleanRooms::Membership CloudWatch::LogAlarm \
         Connect::Instance Deadline::Fleet Deadline::Queue \
         DevOpsGuru::LogAnomalyDetectionIntegration \
         DynamoDB::Table/ImportSourceSpecification EC2::VerifiedAccessInstance \
         ElastiCache::CacheCluster/LogDeliveryConfigurations \
         ElastiCache::ReplicationGroup/LogDeliveryConfigurations FSx::FileCache \
         GameLift::GameSessionQueue Lex::Bot M2::Deployment MSK::Channel \
         MWAAServerless::Workflow RUM::AppMonitor VpcLattice::AccessLogSubscription \
         XRay::TransactionSearchConfig",
    ),
    (
        "secretsmanager",
        "AgentRegistry::RegistryRecord AppFlow::ConnectorProfile AppFlow::Flow \
         BedrockAgentCore::ApiKeyCredentialProvider BedrockAgentCore::BrowserCustom \
         BedrockAgentCore::CodeInterpreterCustom BedrockAgentCore::Gateway \
         BedrockAgentCore::GatewayTarget BedrockAgentCore::OAuth2CredentialProvider \
         BedrockAgentCore::PaymentCredentialProvider BedrockAgentCore::PolicyEngine \
         BedrockAgentCore::Runtime \
         Cognito::UserPoolClient/PublishSecretsInAWSSecretsManager \
         CredentialBroker::CredentialProvider DMS::Endpoint DataSync::LocationAzureBlob \
         DataSync::LocationFSxONTAP DataSync::LocationFSxWindows DataSync::LocationHDFS \
         DataSync::LocationObjectStorage DataSync::LocationSMB \
         DocDB::DBCluster/ManageMasterUserPassword DocDBElastic::Cluster \
         EC2::SqlHaStandbyDetectedInstance ECR::PullThroughCacheRule EVS::Environment \
         ElasticLoadBalancingV2::TargetGroup Events::Connection EventsV2::EventSource \
         FSx::ClusterPeer FSx::StorageVirtualMachine IoT::TopicRuleDestination \
         LaunchWizard::Deployment LicenseManagerUserSubscriptions::LicenseServerEndpoint \
         MSK::BatchScramSecret MediaTailor::SourceLocation ODB::AutonomousDatabase \
         PCS::Cluster PCS::Queue RDS::DBCluster/ManageMasterUserPassword \
         RDS::DBInstance/ManageMasterUserPassword Redshift::Cluster/ManageMasterPassword \
         RedshiftServerless::Namespace SSMIncidents::ResponsePlan \
         SecurityLake::SubscriberNotification Transfer::HostKey",
    ),
    (
        "sns",
        "Amplify::App Amplify::Branch DMS::EventSubscription \
         DevOpsGuru::NotificationChannel EC2::RouteServer LaunchWizard::Deployment \
         ResilienceHub::App ServiceCatalog::LaunchNotificationConstraint",
    ),
    (
        "sqs",
        "LaunchWizard::Deployment ResilienceHub::App SecurityLake::DataLake \
         SecurityLake::Subscriber SecurityLake::SubscriberNotification",
    ),
    (
        "ssm",
        "AutoScaling::AutoScalingGroup DataZone::ProjectProfile EC2::KeyPair \
         ImageBuilder::DistributionConfiguration LaunchWizard::Deployment \
         SSMQuickSetup::ConfigurationManager SSMQuickSetup::LifecycleAutomation",
    ),
];

/// The types whose service reads a key of AWS KMS that no property of the resource
/// names.
pub(super) const HIDDEN_KEYS: &str = "Bedrock::AutomatedReasoningPolicyVersion Cognito::UserPoolDomain \
     Cognito::UserPoolReplica HealthAgent::Domain MSK::BatchScramSecret \
     MSK::VpcConnection OpenSearchServerless::SecurityPolicy Route53::DNSSEC \
     SCN::Instance SecurityLake::AwsLogSource";

/// The types that can pass a role that no property names, such as one in a text, in a
/// list of names and values or in another resource.
pub(super) const HIDDEN_ROLES: &str = "ApiGateway::RestApi/BodyS3Location Cognito::UserPoolReplica Config::ConformancePack \
     Config::OrganizationConformancePack DataPipeline::Pipeline ECS::Daemon \
     ElasticBeanstalk::ConfigurationTemplate ElasticBeanstalk::Environment \
     Logs::AccountPolicy OSIS::Pipeline ObservabilityAdmin::TelemetryPipelines \
     SSM::Document";

/// Whether a list has the type of a resource.
pub(super) fn listed(list: &str, kind: &str, properties: &Object) -> bool {
    let Some(kind) = kind.strip_prefix("AWS::") else {
        return false;
    };
    list.split_ascii_whitespace().any(|entry| {
        let (name, property) = entry.split_once('/').unwrap_or((entry, ""));
        kind == name && (property.is_empty() || members_call(properties, property))
    })
}

/// The services that get requests from the service of a resource.
pub(super) fn asks(kind: &str, properties: &Object) -> Vec<String> {
    let senders = SENDERS.iter();
    senders
        .filter(|(_, types)| listed(types, kind, properties))
        .map(|(service, _)| (*service).to_owned())
        .collect()
}
