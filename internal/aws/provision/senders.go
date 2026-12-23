package provision

import (
	"maps"
	"slices"
	"strings"
)

// senders are the types whose own service sends requests to another service in
// the name of the role, about resources that the template does not show. The key
// is the service that gets them. A property after the slash means that it does so
// only if a resource has this property. The list follows the permissions that
// the resource types of AWS CloudFormation ask for (as of 2026-12-23). It leaves
// out keys of AWS KMS that a property names, because foreignKey finds these.
var senders = map[string]string{
	"cloudwatch": `ARCZonalShift::ZonalAutoshiftConfiguration ApplicationAutoScaling::ScalableTarget AutoScaling::AutoScalingGroup
		AutoScalingPlans::ScalingPlan Cassandra::Keyspace Cassandra::Table Route53::HealthCheck
		StepFunctions::StateMachineAlias`,
	"cognito-identity": `APIPortal::Portal RUM::AppMonitor`,
	"cognito-idp": `APIPortal::Portal ElasticLoadBalancingV2::Listener/AuthenticateCognitoConfig
		ElasticLoadBalancingV2::ListenerRule/AuthenticateCognitoConfig SageMaker::Workforce SageMaker::Workteam
		VerifiedPermissions::IdentitySource`,
	"dynamodb": `AutoScalingPlans::ScalingPlan MSK::Channel ResilienceHub::App`,
	"ecr":      `ImageBuilder::ContainerRecipe ImageBuilder::DistributionConfiguration Lambda::Function/ImageUri`,
	"events":   `EventsV2::EventBus EventsV2::EventSource EventsV2::Subscriber SCN::Instance SecurityLake::DataLake`,
	"kms": `CustomerProfiles::Domain CustomerProfiles::SegmentDefinition EMRServerless::Application Proton::EnvironmentTemplate
		Proton::ServiceTemplate RedshiftServerless::Namespace`,
	"logs": `AmplifyGen3::App AmplifyGen3::Environment ApiGatewayV2::ApiGatewayManagedOverrides AppRunner::Service B2BI::Capability
		B2BI::Profile B2BI::Transformer CleanRooms::Membership CloudWatch::LogAlarm Connect::Instance Deadline::Fleet
		Deadline::Queue DynamoDB::Table/ImportSourceSpecification EC2::VerifiedAccessInstance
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
	"ssm": `AutoScaling::AutoScalingGroup EC2::KeyPair LaunchWizard::Deployment SSMQuickSetup::ConfigurationManager
		SSMQuickSetup::LifecycleAutomation`,
}

// asks returns the services that get such requests for a resource.
func asks(kind string, properties map[string]any) []string {
	var services []string
	for _, service := range slices.Sorted(maps.Keys(senders)) {
		if slices.ContainsFunc(strings.Fields(senders[service]), func(sender string) bool {
			name, property, _ := strings.Cut(sender, "/")
			return kind == "AWS::"+name && (property == "" || calls(properties, property))
		}) {
			services = append(services, service)
		}
	}
	return services
}
