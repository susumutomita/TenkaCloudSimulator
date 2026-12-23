package provision

import (
	"maps"
	"slices"
	"strings"
)

// The lists in this file follow the permissions of the handlers in the schemas of
// AWS CloudFormation (CloudformationSchema.zip for us-east-1, of 2026-12-23) and,
// for functions with an image, the documentation of AWS Lambda. A property after
// a slash means that a type counts only if the resource has this property.
//
// A type that is missing here fails open: Tenka then takes a condition for
// decided although a request that it does not know can show another value. Nothing
// notices when AWS adds one. A type too many only leaves a condition undecided.

// senders are the types whose own service sends requests to another service in
// the name of the role, about resources that the template does not show. The key
// is the service that gets them. Keys of AWS KMS that a property names are not
// here, because foreignKey finds these.
var senders = map[string]string{
	"cloudwatch": `ARCZonalShift::ZonalAutoshiftConfiguration ApplicationAutoScaling::ScalableTarget AutoScaling::AutoScalingGroup
		AutoScalingPlans::ScalingPlan Cassandra::Keyspace Cassandra::Table Route53::HealthCheck/AlarmIdentifier
		StepFunctions::StateMachineAlias`,
	"cognito-identity": `APIPortal::Portal RUM::AppMonitor`,
	"cognito-idp": `APIPortal::Portal ElasticLoadBalancingV2::Listener/AuthenticateCognitoConfig
		ElasticLoadBalancingV2::ListenerRule/AuthenticateCognitoConfig SageMaker::Workforce SageMaker::Workteam
		VerifiedPermissions::IdentitySource`,
	"dynamodb": `AutoScalingPlans::ScalingPlan MSK::Channel RUM::AppMonitor ResilienceHub::App`,
	"ecr":      `ImageBuilder::ContainerRecipe ImageBuilder::DistributionConfiguration Lambda::Function/ImageUri`,
	"events":   `EventsV2::EventBus EventsV2::EventSource EventsV2::Subscriber SCN::Instance SecurityLake::DataLake`,
	"kms": `CustomerProfiles::Domain CustomerProfiles::SegmentDefinition EMRServerless::Application Proton::EnvironmentTemplate
		Proton::ServiceTemplate RedshiftServerless::Namespace`,
	"logs": `AmplifyGen3::App AmplifyGen3::Environment ApiGatewayV2::ApiGatewayManagedOverrides AppRunner::Service B2BI::Capability
		B2BI::Profile B2BI::Transformer CleanRooms::Membership CloudWatch::LogAlarm Connect::Instance Deadline::Fleet
		Deadline::Queue DevOpsGuru::LogAnomalyDetectionIntegration DynamoDB::Table/ImportSourceSpecification EC2::VerifiedAccessInstance
		ElastiCache::CacheCluster/LogDeliveryConfigurations ElastiCache::ReplicationGroup/LogDeliveryConfigurations
		FSx::FileCache GameLift::GameSessionQueue Lex::Bot M2::Deployment MSK::Channel MWAAServerless::Workflow
		RUM::AppMonitor VpcLattice::AccessLogSubscription XRay::TransactionSearchConfig`,
	"secretsmanager": `AgentRegistry::RegistryRecord AppFlow::ConnectorProfile AppFlow::Flow BedrockAgentCore::ApiKeyCredentialProvider
		BedrockAgentCore::BrowserCustom BedrockAgentCore::CodeInterpreterCustom BedrockAgentCore::Gateway
		BedrockAgentCore::GatewayTarget BedrockAgentCore::OAuth2CredentialProvider BedrockAgentCore::PaymentCredentialProvider
		BedrockAgentCore::PolicyEngine BedrockAgentCore::Runtime Cognito::UserPoolClient/PublishSecretsInAWSSecretsManager
		CredentialBroker::CredentialProvider DMS::Endpoint DataSync::LocationAzureBlob DataSync::LocationFSxONTAP
		DataSync::LocationFSxWindows DataSync::LocationHDFS DataSync::LocationObjectStorage DataSync::LocationSMB
		DocDB::DBCluster/ManageMasterUserPassword DocDBElastic::Cluster EC2::SqlHaStandbyDetectedInstance
		ECR::PullThroughCacheRule EVS::Environment ElasticLoadBalancingV2::TargetGroup Events::Connection
		EventsV2::EventSource FSx::ClusterPeer FSx::StorageVirtualMachine IoT::TopicRuleDestination LaunchWizard::Deployment
		LicenseManagerUserSubscriptions::LicenseServerEndpoint MSK::BatchScramSecret MediaTailor::SourceLocation
		ODB::AutonomousDatabase PCS::Cluster PCS::Queue RDS::DBCluster/ManageMasterUserPassword
		RDS::DBInstance/ManageMasterUserPassword Redshift::Cluster/ManageMasterPassword RedshiftServerless::Namespace
		SSMIncidents::ResponsePlan SecurityLake::SubscriberNotification Transfer::HostKey`,
	"sns": `Amplify::App Amplify::Branch DMS::EventSubscription DevOpsGuru::NotificationChannel EC2::RouteServer
		LaunchWizard::Deployment ResilienceHub::App ServiceCatalog::LaunchNotificationConstraint`,
	"sqs": `LaunchWizard::Deployment ResilienceHub::App SecurityLake::DataLake SecurityLake::Subscriber
		SecurityLake::SubscriberNotification`,
	"ssm": `AutoScaling::AutoScalingGroup DataZone::ProjectProfile EC2::KeyPair ImageBuilder::DistributionConfiguration LaunchWizard::Deployment SSMQuickSetup::ConfigurationManager
		SSMQuickSetup::LifecycleAutomation`,
}

// hiddenKeys are the types whose service reads a key of AWS KMS that no property
// of the resource names.
const hiddenKeys = `Bedrock::AutomatedReasoningPolicyVersion Cognito::UserPoolDomain Cognito::UserPoolReplica HealthAgent::Domain
	MSK::BatchScramSecret MSK::VpcConnection OpenSearchServerless::SecurityPolicy Route53::DNSSEC SCN::Instance SecurityLake::AwsLogSource`

// hiddenRoles are the types that can pass a role that no property names, such as
// one in a text, in a list of names and values or in another resource.
const hiddenRoles = `ApiGateway::RestApi/BodyS3Location Cognito::UserPoolReplica Config::ConformancePack
	Config::OrganizationConformancePack DataPipeline::Pipeline ECS::Daemon ElasticBeanstalk::ConfigurationTemplate
	ElasticBeanstalk::Environment Logs::AccountPolicy OSIS::Pipeline ObservabilityAdmin::TelemetryPipelines SSM::Document`

// listed reports whether a list has the type of a resource.
func listed(list, kind string, properties map[string]any) bool {
	return slices.ContainsFunc(strings.Fields(list), func(entry string) bool {
		name, property, _ := strings.Cut(entry, "/")
		return kind == "AWS::"+name && (property == "" || calls(properties, property))
	})
}

// asks returns the services that get requests from the service of a resource.
func asks(kind string, properties map[string]any) []string {
	var services []string
	for _, service := range slices.Sorted(maps.Keys(senders)) {
		if listed(senders[service], kind, properties) {
			services = append(services, service)
		}
	}
	return services
}
