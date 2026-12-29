package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

// Authorizer evaluates the caller's local identity policy for one IAM action.
// It returns the simulator decision string, where only "allowed" permits.
type Authorizer func(ctx context.Context, principal, action, resource string) (string, error)

type CodeCommitRefChange struct {
	Region, RepositoryARN, RepositoryID, Branch, OldCommit, Commit string
}

// Config is trusted composition input supplied by the AWS provider.
type Config struct {
	// RegistryPassword makes the password of the image registry of a Region for
	// the caller of the request, and says when it ends. nil makes none.
	RegistryPassword func(ctx context.Context, region string) (string, time.Time, error)

	BuildRunner     BuildRunner
	BuildHistoryEnv map[string]bool
	CodeBuildSource BuildSourceReader
	BuildProject    BuildProjectReader
	CodeBuildLogs   BuildLogWriter
	// BuildContainers runs every build in a local container. nil runs none.
	BuildContainers *BuildContainers
	// DiscoveryImportObject reads an authorized, bounded S3 object from the transaction snapshot.
	DiscoveryImportObject func(context.Context, *sql.Tx, string, string, string, int) ([]byte, error)
	// DiscoveryCloudMapService is the ID of the existing Cloud Map HTTP service
	// that the exercise collector of Application Discovery Service watches. Empty
	// runs no collector.
	DiscoveryCloudMapService string

	// MediaTailorOrigin reads a complete same-Region object of at most max
	// bytes from the local S3 store for the MediaTailor playback data plane,
	// or returns sql.ErrNoRows.
	MediaTailorOrigin func(ctx context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error)

	// B2BI reads the input and writes the output of a B2B Data Interchange
	// transformer job inside the job's transaction.
	B2BI B2BIObjects
	// AuditManagerS3 reads manual evidence objects and writes assessment
	// reports in the native S3 store inside the request's transaction.
	AuditManagerS3 B2BIObjects
	// SignerS3 reads the source and writes the signed object of an AWS Signer job.
	SignerS3 SignerObjects

	// Macie reads the native S3 store for Amazon Macie classification jobs
	// and the bucket inventory.
	Macie MacieObjects

	Organizations func(context.Context, string, string, string, map[string]any) (map[string]any, string, error)

	CloudControl func(context.Context, string, string, string, map[string]any) (map[string]any, string, error)
	FirehoseS3   FirehoseSink
	// DataExchangeS3 is the trusted local S3 bridge for Data Exchange jobs.
	DataExchangeS3 *DataExchangeObjects
	// CodePipelineS3 is the trusted local IAM and S3 bridge for pipeline actions.
	CodePipelineS3 *CodePipelineObjects
	// Repositories reads the repositories of AWS CodeConnections connections.
	// nil leaves every connection PENDING.
	Repositories CodeRepositories
	// PipelineEvents delivers the events of pipelines; nil sends none.
	PipelineEvents PipelineEvents
	// GlueObject reads or writes one local S3 object for a Glue job run with
	// the job's IAM role, inside the caller's transaction. Refusals the run
	// reports as FAILED are *GlueObjectError.
	GlueObject func(context.Context, *sql.Tx, GlueObjectRequest) ([]byte, error)
	// EntityResolutionObject lists, reads or writes local S3 objects for an
	// Entity Resolution matching job with the workflow's IAM role, inside the
	// caller's transaction. Refusals the job reports as FAILED are
	// *EntityResolutionObjectError.
	EntityResolutionObject func(context.Context, *sql.Tx, EntityResolutionObjectRequest) (EntityResolutionObjectResult, error)
	// PersonalizeObject reads one local S3 object for an Amazon Personalize
	// dataset import job with the job's IAM service role, inside the caller's
	// transaction. Refusals the job reports as CREATE FAILED are
	// *PersonalizeObjectError.
	PersonalizeObject func(context.Context, *sql.Tx, PersonalizeObjectRequest) ([]byte, error)
	// DataSyncS3 is the trusted local S3 and IAM bridge for DataSync executions.
	DataSyncS3 *DataSyncObjects
	// ForecastS3 is the trusted local IAM and S3 bridge for Forecast dataset imports.
	ForecastS3 *ForecastObjects
	// GameLiftStreamsContent finds a GameLift Streams application's
	// executable in the local S3 store inside the create transaction.
	GameLiftStreamsContent GameLiftStreamsContent
	// MedicalImagingS3 is the trusted local S3 and IAM bridge for HealthImaging import jobs.
	MedicalImagingS3 *MedicalImagingObjects
	// HealthLakeS3 is the same bridge for HealthLake import and export jobs.
	HealthLakeS3 *MedicalImagingObjects
	// EventQueueSend writes one EventBridge delivery into a Standard SQS queue
	// of the simulator account inside the caller's transaction and returns the
	// message ID. A queue that cannot take the message is an *EventDeliveryFailure.
	EventQueueSend func(ctx context.Context, tx *sql.Tx, region, queue, body string) (string, error)
	// Scheduler lets EventBridge Scheduler assume execution roles and invoke
	// the native targets. nil refuses creating and updating schedules.
	Scheduler *SchedulerTargets
	// DLMRole returns what the execution role of a lifecycle policy allows. A
	// role that cannot be used is a *DLMRefusal. nil runs no policy.
	DLMRole func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// MediaConvert lets transcoding jobs use local roles and objects. Without
	// it a job is never started and stays SUBMITTED.
	MediaConvert MediaConvertIO
	// MediaLive lets running channels use local roles and objects. Without it
	// a started channel stays STARTING.
	MediaLive MediaLiveIO
	// SocialEventPublish publishes one AWS End User Messaging Social event on a
	// Standard SNS topic whose policy allows the service to publish, inside the
	// caller's transaction, and returns the SNS message ID. A topic that cannot
	// take the event is an *EventDeliveryFailure.
	SocialEventPublish func(ctx context.Context, tx *sql.Tx, topicARN, event string) (string, error)
	// IncidentPublish does the same for the updates of an Incident Manager
	// incident on the topics of its chat channel and notification targets.
	IncidentPublish func(ctx context.Context, tx *sql.Tx, topicARN, message string) (string, error)
	// EvaluateAlarms evaluates the CloudWatch alarms that start incidents, before
	// the incidents are listed.
	EvaluateAlarms func(ctx context.Context) error
	// SMSEvents connects the event destinations of AWS End User Messaging SMS
	// to the native topics and log groups.
	SMSEvents SMSEventTargets
	// ContainerPython is the interpreter that runs AWS Batch jobs, Amazon ECS
	// tasks and AWS App Runner services; without it they wait.
	ContainerPython func(context.Context) (ContainerRunner, error)
	// ContainerLog performs a step in the log stream of a job, task or service in the
	// caller's transaction. A refusal is an *EventDeliveryFailure. nil means that
	// CloudWatch Logs is not served here.
	ContainerLog func(context.Context, *sql.Tx, ContainerLog) error
	// FirewallLog writes the alerts of an AWS Network Firewall firewall to a
	// stream of a native log group in the caller's transaction, and creates the
	// stream. Without messages it only checks that the group exists. A refusal is
	// an *EventDeliveryFailure. nil means that CloudWatch Logs is not served here.
	FirewallLog func(ctx context.Context, tx *sql.Tx, region, group, stream string, messages []string) error
	// IoTRules lets the actions of AWS IoT rules use the native targets. nil
	// runs no rule.
	IoTRules *IoTRuleTargets
	// Pipes connects EventBridge Pipes to the native queues, topics, functions
	// and roles. nil refuses every pipe.
	Pipes              *PipesServices
	ApplicationScaling func(context.Context, string, string, string, map[string]any) (map[string]any, string, error)
	// Cloud9SessionUserID resolves only an issued same-team session for a live
	// local IAM role generation in the environment transaction.
	Cloud9SessionUserID          func(context.Context, *sql.Tx, string) (string, error)
	CostExplorerMicrosPerByteDay int64
	// SavingsPlans holds the operator-supplied synthetic offerings and rates. nil means none.
	SavingsPlans *SavingsPlansCatalog
	// DevOpsGuru holds the operator-supplied synthetic insights. nil means none.
	DevOpsGuru *DevOpsGuruInsights
	// LaunchWizard holds the operator-supplied local workload definitions. nil means none.
	LaunchWizard *LaunchWizardCatalog
	// ControlCatalog holds the operator-supplied synthetic Control Catalog controls. nil means none.
	ControlCatalog *ControlCatalog
	// HealthEvents holds the operator-supplied synthetic AWS Health events. nil means none.
	HealthEvents *HealthEventsCatalog
	// TrustedAdvisor holds the operator-supplied synthetic checks, recommendations and resources. nil means none.
	TrustedAdvisor *TrustedAdvisorData
	// TrustedAdvisorFacts reads, inside the caller's transaction, the native
	// security groups and buckets that the evaluated Trusted Advisor checks
	// cover. nil serves no evaluated check.
	TrustedAdvisorFacts func(context.Context, *sql.Tx) (TrustedAdvisorFacts, error)
	// EC2RouteTables reads, inside the caller's transaction, the route tables of
	// a VPC, which the native EC2 store holds. nil answers no route question.
	EC2RouteTables func(ctx context.Context, tx *sql.Tx, region, vpc string) ([]EC2RouteTable, error)
	// ComputeOptimizer holds the operator-supplied synthetic recommendations. nil means none.
	ComputeOptimizer *ComputeOptimizerFixture
	// AppFabric holds the operator-supplied synthetic application tenants and
	// their audit records. nil means none.
	AppFabric *AppFabricTenants
	// AppFabricS3 writes delivered audit logs into the native S3 store inside
	// the request's transaction.
	AppFabricS3 B2BIObjects
	// Artifact holds the operator-supplied synthetic reports and customer agreements. nil means none.
	Artifact *ArtifactCatalog
	// GroundStation holds the operator-supplied synthetic satellites and ground stations. nil means none.
	GroundStation *GroundStationData
	// ContinuumPackages holds the operator-supplied package information of AWS Continuum. nil means none.
	ContinuumPackages *ContinuumPackages
	// Interconnect holds the operator-supplied synthetic AWS Interconnect environments. nil means none.
	Interconnect *InterconnectEnvironments
	// ElementalInference holds the operator-supplied synthetic games. nil means none.
	ElementalInference *ElementalInferenceGames
	// InspectorVulnerabilities holds the operator-supplied vulnerability file. nil finds nothing.
	InspectorVulnerabilities *InspectorVulnerabilities
	// InspectorFunctions reads, inside the caller's transaction, the functions
	// of one Region of the native Lambda store.
	InspectorFunctions func(ctx context.Context, tx *sql.Tx, region string) ([]InspectorFunction, error)
	// ChatbotWorkspaces holds the operator-declared synthetic Slack workspaces and Microsoft Teams teams.
	ChatbotWorkspaces ChatbotWorkspaces
	// DeliverCURReport writes the native S3 usage report in the definition transaction.
	DeliverCURReport    func(context.Context, *sql.Tx, CURDelivery) error
	BudgetActionTargets func(context.Context, *sql.Tx, string, string, string) (BudgetTargetIdentity, error)
	// RecordCodeCommitRef records a real branch change before the Git commit.
	RecordCodeCommitRef func(context.Context, *sql.Tx, CodeCommitRefChange) error
	// BedrockModelIDs reads the immutable, operator-owned mapping keys. It performs no inference.
	BedrockModelIDs func() []string
	// QBusinessModel generates text with the local model that the operator mapped
	// to QBusinessModelID. nil refuses Amazon Q Business conversations.
	QBusinessModel   func(context.Context, http.ResponseWriter, inference.Request) (inference.Result, error)
	Regions          []string
	Account          string
	DefaultPrincipal string
	Authorize        Authorizer
	// AuthorizeTagged is Authorize for a resource whose tags are known, so that a
	// policy can have conditions on them. Without it, such a condition grants nothing.
	AuthorizeTagged func(ctx context.Context, principal, action, resource string, tags map[string]string) (string, error)
	// AuthorizeSnapshot returns one evaluator for an operation with several
	// dependent IAM checks. Every membership page requests a fresh evaluator.
	AuthorizeSnapshot func(context.Context, string) (func(action, resource string) string, error)
	Now               func() time.Time
	// SESDomainDNS reads the local public zone and its three CNAME proofs in the identity transaction.
	SESDomainDNS func(context.Context, *sql.Tx, string, []string) (string, bool, error)
	// PublicCNAME returns the target of the CNAME record that the public hosted
	// zones of the simulator hold for a name, or "" when they hold none.
	PublicCNAME func(ctx context.Context, tx *sql.Tx, name string) (string, error)
	// StorageGatewayFiles is the trusted local IAM and S3 bridge of NFS file
	// shares. Without it no share opens a port.
	StorageGatewayFiles *StorageGatewayFiles
	// Ports is the trusted composition of the TCP ports on 127.0.0.1; nil opens none.
	Ports *LocalPorts
	// AuroraSecret reads a Secrets Manager secret for the RDS Data API.
	AuroraSecret AuroraSecret
	// KMSKey resolves a customer managed key by key ID or key ARN in the native
	// KMS service inside the caller's transaction: its ARN, whether it exists in
	// this account and Region, and whether it is enabled.
	// ShieldResource reports whether a CloudFront distribution, Route 53 hosted
	// zone or Application Load Balancer named by ARN exists in the native store.
	ShieldResource func(ctx context.Context, tx *sql.Tx, kind, arn string) (bool, error)
	// LoadBalancerHealth reports what the native target health checks last
	// recorded for an Application Load Balancer. observed is false for one that
	// was never checked or is not in the native store.
	LoadBalancerHealth func(ctx context.Context, tx *sql.Tx, arn string) (healthy, observed bool, err error)
	// FirewallManagerResources lists the ARNs of the native load balancers of a
	// Region, or of the native CloudFront distributions, that a Firewall
	// Manager policy of that resource type covers.
	FirewallManagerResources func(ctx context.Context, tx *sql.Tx, resourceType, region string) ([]string, error)
	// StageFirewalls gives Network Security Manager the API Gateway stages and
	// their web ACLs. Without it nothing is in the scope of a deployment.
	StageFirewalls StageFirewalls
	// ZonalShiftResources lists, in Seq order, the native load balancers of a
	// Region that have Availability Zones. Without it no resource is managed
	// for zonal shifts.
	ZonalShiftResources func(ctx context.Context, tx *sql.Tx, region string) ([]ZonalResource, error)
	KMSKey              func(ctx context.Context, tx *sql.Tx, region, key string) (arn string, exists, enabled bool, err error)
	// KMSKeyOrAlias is KMSKey that also resolves a customer alias.
	KMSKeyOrAlias func(ctx context.Context, tx *sql.Tx, region, key string) (arn string, exists, enabled bool, err error)
	// AppFlowTransfer copies S3 objects for an on-demand AppFlow run inside the caller's transaction.
	AppFlowTransfer func(context.Context, *sql.Tx, AppFlowCopy) (AppFlowCopied, error)

	// ResourceExplorerInventory lists, inside the caller's read transaction,
	// the resources held by native stores outside the catalog (S3, DynamoDB,
	// IAM, EC2 network, Lambda and others) that Resource Explorer reports. Each
	// type it returns must be one of ResourceExplorerNativeTypes.
	ResourceExplorerInventory func(ctx context.Context, tx *sql.Tx) ([]InventoryResource, error)
	// ValidateRDSPrivatePostgres is optional trusted native EC2 composition.
	// Run only for authorized, explicitly private standalone PostgreSQL writes.
	ValidateRDSPrivatePostgres func(context.Context, *sql.Tx, RDSPrivatePostgresRefs) error
	// EMR is trusted native IAM and S3 composition for EMR clusters and S3DistCp steps.
	EMR *EMRBridge
	// ValidatePCS checks the subnets, security groups and instance profile of a
	// PCS write in the native EC2 and IAM stores, inside the writing transaction.
	ValidatePCS func(context.Context, *sql.Tx, PCSReferences) error
	// M2Network resolves the subnets and security groups of an AWS Mainframe
	// Modernization runtime environment in the native EC2 store, inside the
	// creating transaction, and returns their VPC.
	M2Network func(ctx context.Context, tx *sql.Tx, region string, subnets, groups []string) (string, error)
	// MainframeS3 reads batch sources and data sets, and writes exported ones.
	MainframeS3 MainframeObjects
	// EVSNetwork makes the VLAN subnets of an Amazon EVS environment.
	EVSNetwork EVSNetwork
	// DataPipelineRole resolves a local native IAM role that trusts
	// datapipeline.amazonaws.com. A *DataPipelineProblem reports why it cannot serve.
	DataPipelineRole func(context.Context, *sql.Tx, string) (DataPipelineRole, error)
	// DataPipelineCopy copies one bounded local S3 object under the pipeline
	// role's permissions inside the caller's transaction.
	DataPipelineCopy func(context.Context, *sql.Tx, DataPipelineCopyRequest) (DataPipelineCopyResult, error)
	// CloudTrailEventHistory makes the engine store one CloudTrail management
	// event for every catalog request it executes, when AWS CloudTrail is bound.
	CloudTrailEventHistory bool
	// ServiceCatalogStacks creates and deletes the local CloudFormation
	// stacks of AWS Service Catalog provisioned products. nil refuses them.
	ServiceCatalogStacks *ServiceCatalogStacks
	// StackTemplate reports why the local CloudFormation refuses the
	// declarations of a template, or nil when CreateStack would go on to its
	// parameters and properties. nil when another backend serves CloudFormation:
	// it cannot read a TemplateUrl of the Serverless Application Repository.
	StackTemplate func(body string) error
	// EFSNetwork resolves the native EC2 subnet and security groups of an
	// EFS mount target, or a subnet of a CloudHSM cluster, inside the caller's
	// transaction. Refusals are *EFSNetworkProblem.
	EFSNetwork func(context.Context, *sql.Tx, EFSNetworkRequest) (EFSSubnet, error)
	// ComprehendS3 reads or writes local S3 objects for Amazon Comprehend
	// training and analysis with the request's data access role, inside the
	// caller's transaction. Refusals are *ComprehendS3Error.
	ComprehendS3 func(context.Context, *sql.Tx, ComprehendS3Request) ([]ComprehendS3Object, error)
	// ComprehendMedicalS3 is the same access for PHI detection jobs of Amazon
	// Comprehend Medical. nil ends them as FAILED.
	ComprehendMedicalS3 func(context.Context, *sql.Tx, ComprehendS3Request) ([]ComprehendS3Object, error)
	// SageMakerS3 is the same access for training jobs and endpoints of Amazon
	// SageMaker AI with their execution role. nil refuses both.
	SageMakerS3 func(context.Context, *sql.Tx, ComprehendS3Request) ([]ComprehendS3Object, error)
	// QBusinessS3 is the same access for the documents and data sources of
	// Amazon Q Business. nil refuses both.
	QBusinessS3 func(context.Context, *sql.Tx, ComprehendS3Request) ([]ComprehendS3Object, error)
	// DMS is the trusted native IAM and S3 composition that runs a Database
	// Migration Service full load between two local S3 endpoints.
	DMS *DMSBridge
	// CleanRoomsS3 makes one Glue or S3 access of a protected query inside the
	// caller's transaction. A *CleanRoomsS3Error fails the query.
	CleanRoomsS3 func(context.Context, *sql.Tx, CleanRoomsS3Request) ([]CleanRoomsS3Object, error)
	// BraketResult writes one Amazon Braket quantum task result file into the
	// local S3 store inside the caller's transaction. Refusals are *BraketResultError.
	BraketResult func(context.Context, *sql.Tx, BraketResultRequest) error
	// A2IOutput writes one Augmented AI output.json to local S3 with the flow
	// definition's role, inside the caller's transaction. Refusals are *A2IProblem.
	A2IOutput func(context.Context, *sql.Tx, A2IOutput) error
	// FleetWise is the trusted local IAM and S3 composition that AWS IoT
	// FleetWise campaigns deliver collected telemetry with.
	FleetWise *FleetWiseDestinations
	// SecurityLake is the trusted local S3, IAM and SQS composition that
	// Amazon Security Lake keeps records and subscriber access in.
	SecurityLake *SecurityLakeResources
	// SupplyChainS3 is the Amazon S3 access of AWS Supply Chain. nil means that
	// no flow or import can read or write a file.
	SupplyChainS3 *SupplyChainObjects
	// TransferObjects opens the local S3 objects of a Transfer Family user
	// inside the caller's transaction. A refusal is a *TransferRefusal. Without
	// it no SFTP server opens a port.
	TransferObjects func(ctx context.Context, tx *sql.Tx, user TransferUser) (TransferObjects, error)
	// GrafanaRole returns what the IAM role of an Amazon Managed Grafana
	// workspace allows, inside the caller's transaction. nil draws no panel.
	GrafanaRole func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// GameLiftBuildObject checks, inside the caller's transaction, that Amazon
	// GameLift Servers can read a build zip file in the local S3 store with
	// the build's IAM role. A refusal is a *GameLiftBuildObjectError.
	GameLiftBuildObject func(context.Context, *sql.Tx, GameLiftBuildObjectRequest) error
	// WorkSpacesReferences reads the native IAM role workspaces_DefaultRole
	// and the EC2 subnets of a WorkSpaces directory registration inside the
	// writing transaction. CreateMicrosoftAD reads its subnets with it too.
	WorkSpacesReferences WorkSpacesReferences
	// SecureBrowserNetwork checks the VPC, subnets and security groups of a
	// WorkSpaces Secure Browser network settings write in the native EC2 store,
	// inside the writing transaction.
	SecureBrowserNetwork func(context.Context, *sql.Tx, SecureBrowserNetwork) error
	// OmicsObject reads one bounded local S3 object with the permissions of a
	// HealthOmics import role inside the caller's transaction.
	OmicsObject func(context.Context, *sql.Tx, OmicsObjectRequest) ([]byte, error)
	// OmicsExport writes one local S3 object with the permissions of a
	// HealthOmics export role inside the caller's transaction. A refusal is an
	// *ObjectRefusal.
	OmicsExport func(context.Context, *sql.Tx, OmicsObjectRequest, []byte) error
	// OmicsRole checks inside the caller's transaction that a role exists and
	// trusts HealthOmics. A refusal is an *OmicsProblem.
	OmicsRole func(context.Context, *sql.Tx, string) error
	// Flink is the trusted native IAM and S3 composition of Managed Service for
	// Apache Flink applications.
	Flink *FlinkAccess
	// QuickSightObject reads one bounded object of the native S3 store in the
	// caller's transaction for a Quick Sight SPICE ingestion.
	QuickSightObject func(context.Context, *sql.Tx, string, string, string, int) ([]byte, error)
	// RekognitionObject reads one bounded object of the native S3 store for an
	// Amazon Rekognition request, whose caller the engine has authorized. A
	// missing object or one in another Region is sql.ErrNoRows.
	RekognitionObject func(ctx context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error)
	// LatticeLambda is the trusted native Lambda composition of VPC Lattice
	// LAMBDA target groups. nil refuses to register a target.
	LatticeLambda *LatticeLambda
	// AppSyncLambda is the trusted native Lambda composition of AWS AppSync
	// direct Lambda resolvers. nil refuses a query of an API with resolvers.
	AppSyncLambda *AppSyncLambda
	// AgentCore is the trusted native composition that runs the agent code of
	// Amazon Bedrock AgentCore. nil deploys no code and refuses invocations.
	AgentCore *AgentCoreRunner
	// MWAA is the trusted native composition that reads the DAG folders of
	// Amazon MWAA and runs their tasks. nil leaves environments CREATING.
	MWAA *MWAARunner
	// RTBResponder delivers one RTB Fabric bid request to the endpoint of a
	// responder gateway and writes its answer. When it wrote nothing it returns
	// the status and the reason: 408 when the responder missed the limit and 503
	// when the request could not be delivered. nil delivers none.
	RTBResponder func(w http.ResponseWriter, r *http.Request, f RTBForward) (int, string)
	// EC2 is the native VPC and load balancer composition of the EC2 kinds that
	// the catalog serves. nil refuses the ones that need it.
	EC2 *EC2Network
}

// binding joins one reviewed specification with its official model.
type binding struct {
	spec   *Service
	model  *Model
	ops    map[string]*Op
	routes []route
}

// Engine serves every reviewed catalog service from one provider database.
type Engine struct {
	// macieAnalyzed, when set by a test, runs between the analysis of a Macie
	// classification job and the transaction that stores it.
	macieAnalyzed func()
	// macieMatching, when set by a test, runs while a Macie classification
	// job is matched, after the analysis has ended its read transaction.
	macieMatching func()
	cfg           Config
	store         *store
	bindings      []*binding
	fetches       cpFetches
	byTarget      map[string]*binding
	bySigning     map[string][]*binding
	// byQuery maps the signing name of each Query protocol service.
	byQuery          map[string]*binding
	quotaHistoryKey  [32]byte
	kinesisCursorKey [32]byte
	cePageKey        [32]byte
	waPageKey        [32]byte
	bkPageKey        [32]byte
	smPageKey        [32]byte
	rsdPageKey       [32]byte
	spCatalog        *SavingsPlansCatalog
	spDigest         string
	lwCatalog        *LaunchWizardCatalog
	lwDigest         string
	health           *healthState
	taData           *TrustedAdvisorData
	taDigest         string
	artifact         *ArtifactCatalog
	agcRuns          sync.Map            // the *agcRun of every agent request running now
	acHook           func(stage string)  // test seam: runs between an AppConfig read and its write transaction
	ownedPrivateRDS  privateRDSLifecycle // installed only by trusted native composition
	// reOnce guards the Resource Explorer inventory description derived from
	// the bound specifications.
	reOnce  sync.Once
	reKinds map[[2]string]reKind
	reTypes []reTypeEntry
	// batchGuest, ecsGuest, eksGuest and pcsGuest are the AWS Batch job, the
	// Amazon ECS task, the Amazon EKS Pod and the AWS PCS job that have the
	// interpreter or wait for it.
	batchGuest, ecsGuest, eksGuest, pcsGuest containerSlot
	// m2Guest is the batch job of AWS Mainframe Modernization that runs.
	m2Guest containerSlot
	// mwaaGuest is the DAG task that Amazon MWAA runs or waits to run.
	mwaaGuest containerSlot
	// ecsWake tells RunECSTasks that RunTask accepted a task, and eksWake tells
	// RunEKSPods that a Fargate profile has a new Pod.
	ecsWake, eksWake chan struct{}
	// appRunnerRequests has a place for each request to App Runner services that
	// may be in memory at once.
	appRunnerRequests chan struct{}
	// notifications is set when AWS User Notifications is served, so actual
	// service events are matched against its event rules.
	notifications bool
	// cloudTrailEvents is set when AWS CloudTrail is bound and the composition
	// asks for its event history: every executed catalog request then stores one event.
	cloudTrailEvents bool
	// cloudTrailStored counts, per Region, the events stored since the last
	// pruning; a Region without an entry has stored none in this process.
	cloudTrailMu     sync.Mutex
	cloudTrailStored map[string]int
	mqtt             iotBroker
	docdb            docdbShared
	nfs              nfsServer
	mediaPackage     mpIngesting
	// ampRuling has the one place for a request that evaluates Prometheus rule
	// groups.
	ampRuling chan struct{}
	// omicsJobs has a place for each HealthOmics read set job that may hold
	// files in memory at once.
	omicsJobs chan struct{}
	// largeBodies has a place for each request whose body exceeds the ordinary
	// catalog bound.
	largeBodies chan struct{}
	// rekDecoding has the one place for an Amazon Rekognition image whose pixels
	// are in memory.
	rekDecoding chan struct{}
	// scnReading has the one place for a supply chain import whose file is in
	// memory. Flows need none: they run one after another.
	scnReading chan struct{}
}

// New validates every reviewed specification against its embedded official
// model before serving. An inconsistent specification fails composition.
func New(db *sql.DB, cfg Config, services []*Service) (*Engine, error) {
	if cfg.Authorize == nil || len(cfg.Regions) == 0 || cfg.Account == "" || cfg.DefaultPrincipal == "" {
		return nil, errors.New("the AWS catalog requires regions, an account, a default principal and an authorizer")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.CostExplorerMicrosPerByteDay < 0 || cfg.CostExplorerMicrosPerByteDay > 1_000_000 {
		return nil, errors.New("the local Cost Explorer rate must be 0–1000000 micro-USD per byte per observed day")
	}
	s, err := newStoreAt(db, cfg.Now())
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(services, func(s *Service) bool { return s != nil && s.Model == "account" }) {
		if err := initStandaloneAccount(db, cfg.Account); err != nil {
			return nil, err
		}
	}
	e := &Engine{cfg: cfg, store: s, byTarget: map[string]*binding{}, bySigning: map[string][]*binding{}, byQuery: map[string]*binding{}, omicsJobs: make(chan struct{}, omicsJobsAtOnce), ecsWake: make(chan struct{}, 1), eksWake: make(chan struct{}, 1), rekDecoding: make(chan struct{}, 1), scnReading: make(chan struct{}, 1), ampRuling: make(chan struct{}, 1), largeBodies: make(chan struct{}, largeBodiesAtOnce), appRunnerRequests: make(chan struct{}, appRunnerRequestsAtOnce)}
	if _, err := db.Exec(portSchema + ";" + redisSchema + ";" + docdbSchema); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, spec := range services {
		if spec != nil && spec.Model == "cloudtrail" {
			if err := initCloudTrailEvents(db); err != nil {
				return nil, err
			}
			e.cloudTrailEvents = cfg.CloudTrailEventHistory
		}
		if spec == fsx {
			if _, err := db.Exec(fsxFilesSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "budgets" {
			if _, err := db.Exec(budgetSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == mtModel {
			if _, err := db.Exec(mtSessionSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == mpModel {
			if _, err := db.Exec(mpStreamSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "pcs" {
			if _, err := db.Exec(pcsJobSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "b2bi" {
			if _, err := db.Exec(b2biJobSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "imagebuilder" {
			if _, err := db.Exec(ibBuildSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "managedblockchain" {
			if _, err := db.Exec(mbSchema + mbProposalSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == cdModel {
			if _, err := db.Exec(cdSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "cleanrooms" {
			if _, err := db.Exec(crSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == iwModel {
			if _, err := db.Exec(iwSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "events" {
			if _, err := db.Exec(eventsSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == pipesModel {
			if _, err := db.Exec(pipesSchema); err != nil {
				return nil, err
			}
		}
		if spec == continuum {
			if _, err := db.Exec(continuumSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "dlm" {
			if _, err := db.Exec(dlmSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == sageMakerModel {
			if _, err := db.Exec(sageMakerSchema); err != nil {
				return nil, err
			}
		}
		if spec == mediaConvert {
			if _, err := db.Exec(mediaConvertSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "scheduler" {
			if _, err := db.Exec(schedulerSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "emr" {
			if _, err := db.Exec(emrSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "guardduty" {
			if _, err := db.Exec(guardDutySchema + guardDutyEventSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "cloudsearch" {
			if _, err := db.Exec(cloudSearchSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && (spec.Model == "opensearch" || spec.Model == aossModel) {
			if _, err := db.Exec(openSearchSchema); err != nil {
				return nil, err
			}
			if err := openSearchResume(db); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "firehose" {
			if _, err := db.Exec(firehoseSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "dataexchange" {
			if _, err := db.Exec(dataExchangeSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "sesv2" {
			if _, err := db.Exec(sesIdentitySchema + "; " + sesSinkSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == smsModel {
			if _, err := db.Exec(smsVoiceSchema + smsEventsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "ce" && cfg.CostExplorerMicrosPerByteDay > 0 {
			if err := e.initCostExplorer(); err != nil {
				return nil, err
			}
		}
		if seen[spec.Model] {
			return nil, fmt.Errorf("catalog service %s is registered twice", spec.Model)
		}
		seen[spec.Model] = true
		if spec.Model == "billingconductor" {
			if _, err := db.Exec(conductorPricingSchema + conductorGroupsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "polly" {
			if err := initPolly(db, cfg.Now()); err != nil {
				return nil, err
			}
		}
		if spec.Model == "lexv2-models" || spec.Model == "lexv2-runtime" {
			if _, err := db.Exec(lexSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == rekModel {
			if _, err := db.Exec(rekognitionSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "cloud9" {
			if _, err := db.Exec(cloud9MembershipSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "detective" {
			if _, err := db.Exec(detectiveSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "keyspaces" {
			if _, err := db.Exec(keyspacesRowSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "grafana" {
			if _, err := db.Exec(grafanaSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "codeguruprofiler" {
			if _, err := db.Exec(cgpSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == dfModel {
			if _, err := db.Exec(deviceFarmUploadSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == dlModel {
			if _, err := db.Exec(dlSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == reModel {
			if _, err := db.Exec(reDefaultsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "chatbot" {
			if err := chatbotSinkMigrate(db); err != nil {
				return nil, err
			}
			if _, err := db.Exec(chatbotSinkSchema + ";" + chatbotAssociationSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == gaModel {
			if _, err := db.Exec(gaSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == cwanModel {
			if _, err := db.Exec(cwanSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == flinkModel {
			if err := flinkPrepare(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == codeBuildModel {
			if _, err := db.Exec(codeBuildSchema); err != nil {
				return nil, err
			}
			if err := cbAbandon(db, cfg.Now().UnixMilli()); err != nil {
				return nil, err
			}
		}
		if spec.Model == "codepipeline" {
			if _, err := db.Exec(codePipelineSchema); err != nil {
				return nil, err
			}
			if _, err := db.Exec(cpSourceSchema); err != nil {
				return nil, err
			}
			if err := cpMigrate(db); err != nil {
				return nil, err
			}
			for _, statement := range cpEventTriggers(cfg.PipelineEvents != nil) {
				if _, err := db.Exec(statement); err != nil {
					return nil, err
				}
			}
		}
		if spec.Model == codeBuildModel {
			if _, err := db.Exec(codeBuildSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "quicksight" {
			if _, err := db.Exec(qsSchema + qsAssetSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == arcConfigModel || spec.Model == arcClusterModel {
			if _, err := db.Exec(arcSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == arcZonalModel {
			if _, err := db.Exec(arcZonalSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "acm-pca" {
			if _, err := db.Exec(pcaSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "servicecatalog" {
			if _, err := db.Exec(scSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "acm" {
			if _, err := db.Exec(acmSchema + acmTestAuthoritySchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == pcModel || spec.Model == pcDataModel {
			if err := initPaymentCryptography(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == "glue" {
			if _, err := db.Exec(glueJobRunSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "mwaa" {
			if _, err := db.Exec(mwaaSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == comprehendModel {
			if _, err := db.Exec(comprehendSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "signer" {
			if _, err := db.Exec(signerSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "transfer" {
			if _, err := db.Exec(transferSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "apprunner" {
			if _, err := db.Exec(appRunnerSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == personalizeModel || spec.Model == personalizeRuntimeModel {
			if _, err := db.Exec(personalizeSchemaSQL); err != nil {
				return nil, err
			}
		}
		if spec.Model == "ram" {
			if err := e.initRAM(); err != nil {
				return nil, err
			}
		}
		if spec.Model == erModel {
			if _, err := db.Exec(erSchemaSQL); err != nil {
				return nil, err
			}
			if _, err := db.Exec(erJobSQL); err != nil {
				return nil, err
			}
		}
		if spec.Model == ecrModel {
			if err := InitECRStorage(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == "amp" {
			if err := e.initManagedPrometheus(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "backup" {
			if err := e.initBackup(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "resiliencehub" {
			if _, err := db.Exec(rhSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "macie2" {
			if _, err := db.Exec(macieSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == fwModel {
			if err := e.initFleetWise(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "fis" || spec.Model == "kinesis" {
			if _, err := db.Exec(fisSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "location" {
			if _, err := db.Exec(locationSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "iot" || spec.Model == "iot-jobs-data" {
			if err := e.initIoTJobs(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "forecast" || spec.Model == "forecastquery" {
			if _, err := db.Exec(forecastImportSchema + ";" + forecastBaselineSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "pinpoint" {
			if _, err := db.Exec(pushSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == rsdModel {
			if err := e.initRedshiftData(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "iot" {
			if _, err := db.Exec(iotCertSchema + iotDefenderSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "iot" || spec.Model == "iot-data" || spec.Model == iwModel {
			if _, err := db.Exec(iotRulesSchema); err != nil {
				return nil, err
			}
		}
		if spec != nil && spec.Model == "iot-data" {
			if _, err := db.Exec(iotRetainedSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "appstream" {
			if _, err := db.Exec(appStreamSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "qbusiness" {
			if err := qbPrepare(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == ggModel {
			if err := e.initGreengrass(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "m2" {
			if _, err := db.Exec(m2Schema + ";" + m2BatchSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "wellarchitected" {
			if err := e.initWellArchitected(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "workspaces" {
			if err := e.initWorkSpaces(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "savingsplans" {
			if err := e.initSavingsPlans(); err != nil {
				return nil, err
			}
		}
		if spec.Model == lwModel {
			if err := e.initLaunchWizard(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "controltower" {
			if _, err := db.Exec(ctSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "health" {
			if err := e.initHealth(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "trustedadvisor" {
			if err := e.initTrustedAdvisor(); err != nil {
				return nil, err
			}
		}
		if spec.Model == coModel {
			if err := e.initComputeOptimizer(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "appflow" {
			if err := e.initAppFlow(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "artifact" {
			if err := e.initArtifact(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "verifiedpermissions" {
			if _, err := db.Exec(vpSchemaSQL); err != nil {
				return nil, err
			}
		}
		if spec.Model == "notifications" {
			if _, err := db.Exec(notificationsSchema); err != nil {
				return nil, err
			}
			e.notifications = true
		}
		if spec.Model == "appconfig" {
			if err := e.initAppConfig(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "codecommit" {
			if _, err := db.Exec(gitSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "xray" {
			if err := e.initXRay(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "codeartifact" {
			if _, err := db.Exec(caSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "elasticbeanstalk" {
			if _, err := db.Exec(beanstalkSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "securityhub" {
			if _, err := db.Exec(securityHubSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "appsync" {
			if _, err := db.Exec(appSyncSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "shield" {
			if _, err := db.Exec(shieldSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "fms" {
			// A Shield Advanced policy reads the Shield Advanced subscription.
			if _, err := db.Exec(fmsSchema + shieldSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "serverlessrepo" {
			if err := sarMigrate(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == "iotsitewise" {
			if _, err := db.Exec(siteWiseSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "mq" {
			if _, err := db.Exec(mqSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "lightsail" {
			if err := e.lightsailInit(); err != nil {
				return nil, err
			}
		}
		if spec.Model == sgwModel {
			if err := e.storageGatewayInit(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "license-manager" {
			if _, err := db.Exec(lmSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == dsModel {
			if _, err := db.Exec(dataSyncSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "connect" {
			if _, err := db.Exec(connectContactSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == glModel {
			if _, err := db.Exec(gameLiftComputeSchema + gameLiftSessionSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == tnbModel {
			if err := e.tnbInit(); err != nil {
				return nil, err
			}
		}
		if spec.Model == omicsModel {
			if _, err := db.Exec(omicsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == ec2Model {
			if err := InitEC2Routes(db); err != nil {
				return nil, err
			}
			if err := e.adoptSecurityGroupRules(); err != nil {
				return nil, err
			}
		}
		if spec.Model == ebsModel || spec.Model == "dlm" {
			if err := InitEBSStorage(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == "dlm" {
			if err := e.dlmAdopt(); err != nil {
				return nil, err
			}
		}
		if spec.Model == "glacier" {
			if _, err := db.Exec(glacierSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "athena" {
			if _, err := db.Exec(athenaSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "swf" {
			if _, err := db.Exec(swfSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == chimeMeetingsModel {
			if _, err := db.Exec(chimeMeetingsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == chimeMessagingModel || spec.Model == "chime-sdk-identity" {
			if _, err := db.Exec(chimeMessagingSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == mpcModel || spec.Model == mpaModel || spec.Model == mpeModel {
			if _, err := db.Exec(marketplaceCatalogSchema + ";" + marketplaceAgreementSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == medicalModel {
			if err := medicalPrepare(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == miModel {
			if _, err := db.Exec(miSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == healthLakeModel {
			if _, err := db.Exec(healthLakeSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "bedrock-agentcore-control" || spec.Model == agcDataModel {
			if _, err := db.Exec(agcSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == evsModel {
			if _, err := db.Exec(evsSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == wsiModel {
			if _, err := db.Exec(wsiSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "socialmessaging" {
			if err := e.initSocialMessaging(db); err != nil {
				return nil, err
			}
		}
		if spec.Model == "codedeploy" {
			if _, err := db.Exec(codeDeploySchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == efsModel {
			if _, err := db.Exec(efsSchema + efsFileSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == dzModel {
			if _, err := db.Exec(dzSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == ssoModel {
			if _, err := db.Exec(ssoSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == configModel {
			if _, err := db.Exec(configSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == nsmModel {
			if _, err := db.Exec(nsmSchema); err != nil {
				return nil, err
			}
			if cfg.StageFirewalls != nil {
				if _, err := db.Exec(cfg.StageFirewalls.Schema()); err != nil {
					return nil, err
				}
			}
		}
		if spec.Model == "securitylake" {
			if err := e.initSecurityLake(); err != nil {
				return nil, err
			}
		}
		if spec.Model == daModel {
			if _, err := db.Exec(daSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == saModel {
			if _, err := db.Exec(saSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == scnModel {
			if _, err := db.Exec(scnSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == ngModel {
			if _, err := db.Exec(ngSchema); err != nil {
				return nil, err
			}
		}
		if spec.Model == "kendra" {
			if _, err := db.Exec(kendraSchema); err != nil {
				return nil, err
			}
		}
		b, err := bind(spec)
		if err != nil {
			return nil, err
		}
		if err := e.add(b); err != nil {
			return nil, err
		}
	}
	if seen["mgh"] || seen["discovery"] {
		if _, err := db.Exec(migrationInventorySchema); err != nil {
			return nil, err
		}
		if err := e.initDiscoveryCollector(db); err != nil {
			return nil, err
		}
	}
	if seen["timestream-write"] || seen["timestream-query"] {
		if _, err := db.Exec(timeRecordSchema); err != nil {
			return nil, err
		}
	}
	if seen[amModel] {
		if err := e.initAuditManager(); err != nil {
			return nil, err
		}
	}
	if seen["servicediscovery"] {
		if _, err := db.Exec(cloudMapSchema); err != nil {
			return nil, err
		}
	}
	if seen["datapipeline"] {
		if _, err := db.Exec(dataPipelineSchema); err != nil {
			return nil, err
		}
	}
	if seen[interconnectModel] {
		if err := cfg.Interconnect.served(cfg.Regions); err != nil {
			return nil, err
		}
	}
	if seen[devopsGuruModel] {
		if _, err := db.Exec(dgSchema); err != nil {
			return nil, err
		}
		if cfg.DevOpsGuru != nil {
			for _, region := range cfg.DevOpsGuru.Regions() {
				if !slices.Contains(cfg.Regions, region) {
					return nil, fmt.Errorf("DevOps Guru insights file names Region %s, which the simulator does not serve", region)
				}
			}
		}
	}
	if seen["dms"] {
		if _, err := db.Exec(dmsSchema); err != nil {
			return nil, err
		}
	}
	if seen[a2iModel] {
		if _, err := db.Exec(a2iSchema); err != nil {
			return nil, err
		}
	}
	if seen["eks"] {
		if _, err := db.Exec(eksSchema + eksKubernetesSchema); err != nil {
			return nil, err
		}
	}
	if seen["rds"] || seen["rds-data"] {
		if _, err := db.Exec(auroraSQLSchema + rdsEventSchema); err != nil {
			return nil, err
		}
	}
	if seen["medialive"] {
		if err := mediaLivePrepare(db); err != nil {
			return nil, err
		}
	}
	if seen["dsql"] {
		if _, err := db.Exec(dsqlSchema); err != nil {
			return nil, err
		}
	}
	if seen["kinesis"] {
		if err := e.openKinesisRecords(); err != nil {
			return nil, err
		}
	}
	if seen["service-quotas"] {
		if err := e.initQuotaRequestHistory(); err != nil {
			return nil, err
		}
	}
	if err := e.completeHandshakes(); err != nil {
		return nil, err
	}
	sort.Slice(e.bindings, func(i, j int) bool { return e.bindings[i].spec.Model < e.bindings[j].spec.Model })
	if len(e.bySigning["kinesisvideo"]) != 0 {
		if err := e.openKinesisMedia(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// addTarget binds the operations of a JSON service to one X-Amz-Target prefix.
func (e *Engine) addTarget(b *binding, prefix string) error {
	// Timestream's ingest and query clients share the signed JSON prefix.
	// Resolve each operation against its own official model. DescribeEndpoints
	// is common to both models and returns this process's one listener.
	if e.byTarget[prefix] == nil {
		e.byTarget[prefix] = b
	}
	for operation := range b.model.Routes {
		key := prefix + "." + operation
		if previous := e.byTarget[key]; previous != nil {
			if prefix == "Timestream_20181101" {
				if previous.ops[operation] == nil && b.ops[operation] != nil {
					e.byTarget[key] = b
					continue
				}
				if b.ops[operation] == nil || operation == "DescribeEndpoints" {
					continue
				}
			}
			return fmt.Errorf("catalog has duplicate official JSON target %s", key)
		}
		e.byTarget[key] = b
	}
	return nil
}

func (e *Engine) add(b *binding) error {
	switch b.model.Metadata.Protocol {
	case "json":
		full := b.model.Metadata.TargetPrefix
		prefixes := []string{full}
		// The AWS CLI and boto3 send a prefix with a namespace in full. The SDKs
		// for JavaScript and Go send only its last part, and AWS answers both.
		if short := full[strings.LastIndex(full, ".")+1:]; short != full {
			prefixes = append(prefixes, short)
		}
		for _, prefix := range prefixes {
			if err := e.addTarget(b, prefix); err != nil {
				return err
			}
		}
		if b.spec.Model == "codeconnections" {
			if err := e.addCodeStar(b); err != nil {
				return err
			}
		}
	case "rest-json":
		name := b.signingName()
		if e.byQuery[name] != nil {
			return fmt.Errorf("catalog service %s shares signing name %s with a Query service", b.spec.Model, name)
		}
		e.bySigning[name] = append(e.bySigning[name], b)
	case "query":
		name := b.signingName()
		if e.byQuery[name] != nil || len(e.bySigning[name]) > 0 {
			return fmt.Errorf("catalog service %s shares signing name %s with another service", b.spec.Model, name)
		}
		if err := queryCompatible(b.model); err != nil {
			return fmt.Errorf("catalog service %s: %w", b.spec.Model, err)
		}
		e.byQuery[name] = b
	default:
		return fmt.Errorf("catalog service %s uses unsupported protocol %s", b.spec.Model, b.model.Metadata.Protocol)
	}
	e.bindings = append(e.bindings, b)
	return nil
}

func (b *binding) signingName() string {
	if b.model.Metadata.SigningName != "" {
		return b.model.Metadata.SigningName
	}
	return b.model.Metadata.EndpointPrefix
}

func bind(spec *Service) (*binding, error) {
	model, err := loadModel(spec.Model)
	if err == nil && spec.Model == "managedblockchain" {
		relaxManagedBlockchainARNPattern(model)
	}
	if err == nil && spec.Model == mpcModel {
		relaxMarketplaceCatalogPatterns(model)
	}
	if err == nil && spec.Model == "appsync" {
		relaxAppSyncTemplatePattern(model)
	}
	if err == nil && spec.Model == "forecast" {
		relaxForecastPatterns(model)
	}
	if err == nil && (spec.Model == "ivs" || spec.Model == "ivs-realtime" || spec.Model == "ivschat") {
		relaxIVSResourceARN(model)
	}
	if err == nil && model.Metadata.Protocol == ec2Model {
		ec2Query(model)
	}
	if err == nil && spec == codeGuruReviewer {
		relaxCodeGuruReviewARN(model)
	}
	if err != nil {
		return nil, err
	}
	return bindModel(spec, model)
}

// bindModel checks one specification against an already validated model.
func bindModel(spec *Service, model *Model) (*binding, error) {
	b := &binding{spec: spec, model: model, ops: map[string]*Op{}}
	if spec.Title == "" || spec.IAMPrefix == "" || len(spec.Issues) == 0 {
		return nil, fmt.Errorf("catalog service %s lacks a title, IAM prefix or Issue", spec.Model)
	}
	kinds := map[string]bool{}
	for _, res := range spec.Resources {
		if kinds[res.Kind] || model.Shapes[res.Shape] == nil || model.shape(res.Shape).Type != "structure" {
			return nil, fmt.Errorf("catalog %s resource %s has a duplicate kind or missing official shape", spec.Model, res.Kind)
		}
		if res.Summary != "" && model.Shapes[res.Summary] == nil {
			return nil, fmt.Errorf("catalog %s resource %s summary shape is missing", spec.Model, res.Kind)
		}
		for _, ref := range res.references() {
			if spec.resource(ref.kind) == nil {
				return nil, fmt.Errorf("catalog %s resource %s references unknown kind %s", spec.Model, res.Kind, ref.kind)
			}
		}
		if res.ParentService != "" && (res.Parent == "" || spec.Preflight == nil) {
			return nil, fmt.Errorf("catalog %s resource %s has a parent in %s that no Preflight resolves", spec.Model, res.Kind, res.ParentService)
		}
		if res.Parent != "" && res.ParentService == "" && spec.resource(res.Parent) == nil || res.AlsoParent != "" && (res.Parent == "" || spec.resource(res.AlsoParent) == nil) {
			return nil, fmt.Errorf("catalog %s resource %s has an unknown parent", spec.Model, res.Kind)
		}
		if !strings.HasPrefix(res.ARN, "arn:{partition}:") || res.ARNMember == "" && res.NameMember == "" && res.IDMember == "" {
			return nil, fmt.Errorf("catalog %s resource %s has no ARN template or identity member", spec.Model, res.Kind)
		}
		if res.Supplied != nil && res.IDMember == "" {
			return nil, fmt.Errorf("catalog %s resource %s is supplied without an identifier member", spec.Model, res.Kind)
		}
		if _, _, _, err := idGenerator(res.ID); err != nil {
			return nil, fmt.Errorf("catalog %s resource %s: %w", spec.Model, res.Kind, err)
		}
		if err := bindStorage(model, res); err != nil {
			return nil, fmt.Errorf("catalog %s resource %s: %w", spec.Model, res.Kind, err)
		}
		kinds[res.Kind] = true
	}
	for i := range spec.Ops {
		op := &spec.Ops[i]
		official := model.Operations[op.Name]
		if official == nil {
			return nil, fmt.Errorf("catalog %s operation %s is not in the embedded official subset", spec.Model, op.Name)
		}
		if b.ops[op.Name] != nil {
			return nil, fmt.Errorf("catalog %s operation %s is bound twice", spec.Model, op.Name)
		}
		switch op.Kind {
		case Create, Read, List, Update, Delete, Put:
			// A native service-wide handler can own an operation without a catalog resource.
			if spec.resource(op.Resource) == nil && (op.Handle == nil || op.Resource != "") {
				return nil, fmt.Errorf("catalog %s operation %s names an unknown resource", spec.Model, op.Name)
			}
			if res := spec.resource(op.Resource); res != nil && res.Supplied != nil && op.Kind != Read && op.Kind != List {
				return nil, fmt.Errorf("catalog %s operation %s would change records the operator supplies", spec.Model, op.Name)
			}
		case Query:
			if op.Handle == nil || op.Resource != "" {
				return nil, fmt.Errorf("catalog %s query %s requires a service-owned evaluator", spec.Model, op.Name)
			}
		case Native:
			if op.Handle == nil || op.Resource != "" {
				return nil, fmt.Errorf("catalog %s operation %s needs a service-owned native handler", spec.Model, op.Name)
			}
		case Tag, Untag, ListTags:
		default:
			return nil, fmt.Errorf("catalog %s operation %s has an unknown kind", spec.Model, op.Name)
		}
		input := model.Shapes[official.Input]
		for _, member := range append([]string{strings.Split(op.Lookup, ".")[0], strings.Split(op.Through, ".")[0], op.Parent, op.Ancestor}, op.LookupAlt...) {
			if member != "" && (input == nil || input.Members[member].Shape == "") {
				return nil, fmt.Errorf("catalog %s operation %s names missing input member %s", spec.Model, op.Name, member)
			}
		}
		for _, path := range op.PassRoles {
			if input == nil || input.Members[strings.TrimRight(strings.Split(path, ".")[0], "[]")].Shape == "" {
				return nil, fmt.Errorf("catalog %s operation %s passes roles from missing input member %s", spec.Model, op.Name, path)
			}
		}
		singleton := spec.resource(op.Resource) != nil && spec.resource(op.Resource).Singleton
		if (op.Kind == Read || op.Kind == Update || op.Kind == Delete || op.Kind == Put || op.Kind == Tag || op.Kind == Untag || op.Kind == ListTags) && op.Lookup == "" && !singleton {
			return nil, fmt.Errorf("catalog %s operation %s needs an identifying input member", spec.Model, op.Name)
		}
		if (op.EveryRegion || op.Order != "") && op.Kind != List || op.AuthorizeEach != nil && op.AuthorizeResource != nil {
			return nil, fmt.Errorf("catalog %s operation %s declares options that exclude each other", spec.Model, op.Name)
		}
		if op.Record != nil && (op.Handle != nil || singleton || op.Kind != Create && op.Kind != Update && op.Kind != Delete) {
			return nil, fmt.Errorf("catalog %s operation %s records a change that the catalog does not write", spec.Model, op.Name)
		}
		for _, member := range op.Match {
			if input == nil || input.Members[member].Shape == "" || op.Kind != Read && op.Kind != Update && op.Kind != Delete {
				return nil, fmt.Errorf("catalog %s operation %s matches missing input member %s", spec.Model, op.Name, member)
			}
		}
		if op.Answer != nil && (op.Handle != nil || op.Kind != Update) && (op.Element == "" || op.Kind != List) {
			return nil, fmt.Errorf("catalog %s operation %s answers an update or a list that the catalog does not make", spec.Model, op.Name)
		}
		if op.Guard != nil && (op.Handle != nil || singleton || op.Kind != Read && op.Kind != Update && op.Kind != Delete) {
			return nil, fmt.Errorf("catalog %s operation %s guards a resource it does not look up", spec.Model, op.Name)
		}
		if err := bindToken(spec, op, input); err != nil {
			return nil, fmt.Errorf("catalog %s operation %s: %w", spec.Model, op.Name, err)
		}
		if op.Replaces || op.Clears != nil || op.Reads != nil {
			unknown := func(member string) bool { return !slices.Contains(op.Fields, member) }
			if op.Kind != Update || len(op.Fields) == 0 || (op.Replaces || op.Clears != nil) && op.Handle != nil || slices.ContainsFunc(op.Clears, unknown) {
				return nil, fmt.Errorf("catalog %s operation %s replaces members that the catalog does not update", spec.Model, op.Name)
			}
			if member := b.unread(op, spec.resource(op.Resource)); member != "" {
				return nil, fmt.Errorf("catalog %s operation %s edits %s, which its resource does not report", spec.Model, op.Name, member)
			}
		}
		if op.BodyLimit != 0 {
			payload := ""
			if input != nil {
				payload = input.Members[input.Payload].Shape
			}
			if op.BodyLimit < 0 || !carriesBlob(model, input) && (payload == "" || model.shape(payload).Type != "blob" || !model.shape(payload).Streaming) {
				return nil, fmt.Errorf("catalog %s operation %s bounds a body that is not a streaming blob payload", spec.Model, op.Name)
			}
		}
		if op.HasMore != "" && (model.Shapes[official.Output] == nil || model.shape(official.Output).Members[op.HasMore].Shape == "") {
			return nil, fmt.Errorf("catalog %s operation %s reports more pages in a missing output member", spec.Model, op.Name)
		}
		if op.Total != "" && (op.Kind != List || model.Shapes[official.Output] == nil || model.shape(official.Output).Members[op.Total].Shape == "") {
			return nil, fmt.Errorf("catalog %s operation %s reports a total in a missing output member", spec.Model, op.Name)
		}
		if op.Failures != "" && (model.Shapes[official.Output] == nil || model.shape(official.Output).Members[op.Failures].Shape == "" || op.Names == "") {
			return nil, fmt.Errorf("catalog %s operation %s reports failures in a missing output member", spec.Model, op.Name)
		}
		res := spec.resource(op.Resource)
		child := res != nil && res.Parent != ""
		switch {
		case child && op.Parent == "" && op.Through == "" && !op.EveryParent,
			!child && (op.Through != "" || op.EveryParent),
			op.Through != "" && (op.Parent != "" || op.EveryParent),
			op.EveryParent && (op.Kind == Create || op.Kind == Put || op.Kind != List && op.Parent != ""):
			return nil, fmt.Errorf("catalog %s operation %s needs the parent identifier member, a member that leads to the parent, or to reach every parent", spec.Model, op.Name)
		}
		if op.Element != "" && (op.Kind != List && op.Kind != Create && op.Kind != Update && op.Kind != Delete || model.Shapes[op.Element] == nil) {
			return nil, fmt.Errorf("catalog %s operation %s lists a missing element shape", spec.Model, op.Name)
		}
		if op.KindBy != "" || op.Kinds != nil {
			member := &Shape{}
			if input != nil && slices.Contains(input.Required, op.KindBy) {
				member = model.shape(input.Members[op.KindBy].Shape)
			}
			known := len(member.Enum) == len(op.Kinds)
			for _, value := range member.Enum {
				known = known && spec.resource(op.Kinds[value]) != nil
			}
			if !known || !slices.Contains(slices.Collect(maps.Values(op.Kinds)), op.Resource) {
				return nil, fmt.Errorf("catalog %s operation %s does not give every value of a required member a kind", spec.Model, op.Name)
			}
		}
		if op.Replay && (op.Kind != Update || singleton || idempotencyMember(model.shape(official.Input)) == "") {
			return nil, fmt.Errorf("catalog %s operation %s has no client token to replay", spec.Model, op.Name)
		}
		for _, member := range op.Offer {
			if op.Kind == List && op.Filters[member] != "" {
				continue
			}
			if op.Kind != Delete || !slices.Contains(op.Accept, member) || res == nil {
				return nil, fmt.Errorf("catalog %s operation %s offers %s, which is neither an accepted member of a deletion nor a filter of a list", spec.Model, op.Name, member)
			}
			if own := model.shape(res.Shape).Members[member]; own.Shape == "" || own.wire(member) != member {
				return nil, fmt.Errorf("catalog %s operation %s offers %s, which its resource does not report by that name", spec.Model, op.Name, member)
			}
		}
		if err := bindChildren(spec, model, op, input); err != nil {
			return nil, err
		}
		if op.Ancestor != "" {
			res := spec.resource(op.Resource)
			if res == nil || res.Parent == "" || spec.resource(res.Parent) == nil || spec.resource(res.Parent).Parent == "" {
				return nil, fmt.Errorf("catalog %s operation %s names an ancestor member without a grandparent resource", spec.Model, op.Name)
			}
		}
		if op.Kind == Create && op.Handle == nil && res != nil && res.ParentMember != "" && res.Generate[res.ParentMember] == nil {
			// The member that names the parent only finds it; a create stores what
			// Generate gives.
			for _, name := range []string{res.Shape, res.Summary} {
				if shape := model.Shapes[name]; shape != nil && slices.Contains(shape.Required, res.ParentMember) {
					return nil, fmt.Errorf("catalog %s operation %s does not store %s, which every %s has", spec.Model, op.Name, res.ParentMember, name)
				}
			}
		}
		if op.AuthorizeParent {
			res := spec.resource(op.Resource)
			if (op.Kind != Read && op.Kind != Put && op.Kind != Create && op.Kind != Update && op.Kind != Delete && op.Kind != List) || res == nil || op.Parent == "" ||
				res.Parent == "" || spec.resource(res.Parent) == nil {
				return nil, fmt.Errorf("catalog %s operation %s needs a modeled parent for parent-ARN authorization", spec.Model, op.Name)
			}
		}
		b.ops[op.Name] = op
	}
	for _, res := range spec.Resources {
		if _, err := b.edit(res); err != nil {
			return nil, err
		}
	}
	for _, question := range spec.Questions {
		if b.ops[question.Op] == nil {
			return nil, fmt.Errorf("catalog %s question %s names an unbound operation", spec.Model, question.Path)
		}
	}
	for name := range model.Operations {
		if b.ops[name] == nil {
			return nil, fmt.Errorf("catalog %s embeds operation %s without a reviewed binding", spec.Model, name)
		}
	}
	if model.EC2 {
		if err := ec2Bound(spec, model); err != nil {
			return nil, fmt.Errorf("catalog %s: %w", spec.Model, err)
		}
	}
	if model.Metadata.Protocol == "rest-json" {
		names := make([]string, 0, len(model.Routes))
		for name := range model.Routes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			b.routes = append(b.routes, parseRoute(name, model.Routes[name].HTTP))
		}
	}
	return b, nil
}

// Owns reports whether the request addresses a catalog service: a JSON
// protocol target prefix, or a REST or Query signing scope owned by the
// catalog. Query services are claimed only by their own signing scope (or,
// for unsigned requests, X-Simulator-Service), so a form POST signed for, or
// unsigned and hinted at, a native Query service such as IAM, STS, SNS, ELB
// or CloudFormation is never claimed. Contradictory selectors are decided
// by the signing scope: Owns claims an rds-signed request that also names
// another service in X-Simulator-Service, or uses a method other than POST,
// and RDS refuses it with an error. Handlers the gateway consults before
// the catalog (for example SNS, STS and ELB by X-Simulator-Service) still
// take such a request first. Either way no extra authority is granted.
func (e *Engine) Owns(r *http.Request) bool {
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		cut := strings.LastIndex(target, ".")
		if cut < 1 {
			return false
		}
		_, owned := e.byTarget[target[:cut]]
		return owned
	}
	service := restService(r)
	_, owned := e.bySigning[service]
	// EC2 is native: its handler checks a request first and hands over the
	// operations that the catalog implements.
	if query := e.byQuery[service]; owned || query != nil && !query.model.EC2 || e.healthLakeFHIR(r) != nil || aossEndpoint(r) || e.dfUploadBinding(r) != nil || e.mpStreamBinding(r) != nil || e.pcsSlurmBinding(r) != nil || e.appRunnerTraffic(r) != nil || e.mqttBinding(r) != nil {
		return true
	}
	b, _ := e.question(r)
	return b != nil || e.cborBinding(r) != nil
}

// restService names the REST service of a request: the SigV4 credential
// scope for SDKs, or X-Simulator-Service for unsigned first-party console
// and API-reference requests. The header is routing only, never authority.
func restService(r *http.Request) string {
	if service := credentialService(r); service != "" {
		return service
	}
	if r.Header.Get("Authorization") != "" {
		return ""
	}
	return r.Header.Get("X-Simulator-Service")
}

// credentialService extracts the SigV4 credential-scope service name.
func credentialService(r *http.Request) string {
	_, credential, ok := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	if !ok {
		return ""
	}
	credential, _, _ = strings.Cut(credential, ",")
	parts := strings.Split(strings.TrimSpace(credential), "/")
	if len(parts) != 5 {
		return ""
	}
	return parts[3]
}

// ServeHTTP decodes, authorizes, executes and encodes one catalog request.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e.serveKinesisVideoMedia(w, r) || e.serveCloudSearchDomain(w, r) || e.serveOpenSearchDomain(w, r) || e.serveOpenSearchCollection(w, r) || e.serveManagedPrometheus(w, r) || e.serveLatticeTraffic(w, r) || e.serveQuestion(w, r) || e.serveMediaTailorPlayback(w, r) || e.serveAppSyncQuery(w, r) || e.serveAppRunnerRequest(w, r) || e.serveEFSFiles(w, r) || e.serveGrafanaPanel(w, r) || e.serveHealthLake(w, r) || e.serveRTBTraffic(w, r) || e.serveDeviceFarmUpload(w, r) || e.serveMediaPackageStream(w, r) || e.serveSlurm(w, r) || e.serveMQTT(w, r) {
		return
	}
	if e.refuseCBOR(w, r) {
		return
	}
	if b := e.queryBinding(r); b != nil {
		e.serveQuery(w, r, b)
		return
	}
	b, op, labels, failure := e.resolve(r)
	if failure != nil {
		var model *Model
		if b != nil {
			model = b.model
		}
		writeError(w, model, failure.code, failure.status, failure.message)
		return
	}
	if b.spec.Model == "application-autoscaling" {
		if err := appScalingWireRequest(r); err != nil {
			e.fail(w, b, op, err)
			return
		}
	}
	region, err := e.region(r, b)
	if err != nil {
		e.fail(w, b, op, err)
		return
	}
	if op.BodyLimit > maxRequestBytes {
		defer e.placeLargeBody(r)()
	}
	body, err := readBody(w, r, op.BodyLimit)
	if err != nil {
		if b.spec.Model == "appconfig" && op.Name == "CreateHostedConfigurationVersion" {
			writeAppConfigTooLarge(w, b.model, r.ContentLength)
			return
		}
		e.fail(w, b, op, err)
		return
	}
	if b.spec.Model == "bedrock" && op.Resource == "foundationModel" && (r.URL.RawQuery != "" || len(body) != 0) {
		e.fail(w, b, op, invalid("Local foundation model catalog reads do not accept filters, query parameters or a body."))
		return
	}
	if (b.spec.Model == "cloudcontrol" || b.spec.Model == "application-autoscaling" || b.spec.Model == "resource-groups" && op.Name == "CreateGroup" || b.isResourceGroupQueryOperation(op.Name)) && !uniqueGroupJSON(body) {
		e.fail(w, b, op, invalid("Expected one JSON request without duplicate fields."))
		return
	}
	if b.spec.Model == "sesv2" && op.Name == "SendEmail" {
		if err := sesMessageWire(body); err != nil {
			e.fail(w, b, op, err)
			return
		}
	}
	official := b.model.Operations[op.Name]
	var raw map[string]any
	if len(body) > maxRequestBytes && carriesBlob(b.model, b.model.Shapes[official.Input]) && !boundedJSON(body) {
		err = invalid("Request structure exceeds the simulator's bounded nesting or size.")
	} else if b.model.Metadata.Protocol == "json" {
		raw, err = decodeJSONObject(body)
	} else {
		raw, err = restInput(b.model, official, r, labels, body)
	}
	if err != nil {
		e.fail(w, b, op, err)
		return
	}
	e.run(w, r, b, op, region, raw)
}

// run validates a decoded raw input tree against the official input shape,
// then authorizes, executes and encodes one operation in any protocol.
func (e *Engine) run(w http.ResponseWriter, r *http.Request, b *binding, op *Op, region string, raw map[string]any) {
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	w, audited := e.audited(w, r, b, op, region, principal)
	defer audited()
	region = b.spec.scope(op.Resource, region)
	if b.spec.Model == "service-quotas" {
		if err := validateQuotaJSON(raw); err != nil {
			e.fail(w, b, op, err)
			return
		}
	}
	official := b.model.Operations[op.Name]
	input := map[string]any{}
	if official.Input != "" {
		d := &decoder{model: b.model}
		if b.spec.Model == "codecommit" && op.Handle != nil {
			d.requiredErrors = gitRequiredErrors
		}
		if b.model.EC2 {
			d.requiredErrors = map[string]string{}
			for _, member := range b.model.shape(official.Input).Required {
				d.requiredErrors[member] = "MissingParameter"
			}
		}
		decoded, err := d.decode(official.Input, raw, official.Input, 0)
		if err != nil && b.spec.Model == "cloudtrail" && op.Name == "LookupEvents" {
			err = cloudTrailLookupFault(raw, err)
		}
		if err != nil && b.spec.Model == medicalModel {
			err = medicalTextFault(raw, err)
		}
		if err != nil {
			e.fail(w, b, op, err)
			return
		}
		input = decoded.(map[string]any)
	} else if len(raw) > 0 {
		e.fail(w, b, op, invalid("This operation accepts no input members."))
		return
	}
	q := &request{e: e, b: b, op: op, official: official, region: region, callerRegion: callerRegion(r), principal: principal, input: input, ctx: r.Context(), tls: r.TLS != nil, host: r.Host, w: w, header: r.Header}
	run := q.execute
	if b.model.EC2 {
		run = q.ec2Execute
	}
	output, err := run()
	if err == nil && q.useErr != nil {
		err = q.useErr
	}
	if b.spec.Model == latticeModel {
		if err != nil {
			err = q.latticeFault(err)
		} else {
			err = q.latticeOutput(output)
		}
	}
	if err != nil {
		if b.spec.Model == "billingconductor" && q.writeConductorFault(err) {
			return
		}
		e.fail(w, b, op, err)
		return
	}
	writeOutput(w, b.model, official, output)
}

type resolution struct {
	code, message string
	status        int
}

func (e *Engine) resolve(r *http.Request) (*binding, *Op, map[string]string, *resolution) {
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		cut := strings.LastIndex(target, ".")
		b := e.byTarget[target]
		if b == nil {
			b = e.byTarget[target[:cut]]
		}
		name := target[cut+1:]
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			return b, nil, nil, &resolution{"SerializationException", "Use POST on the regional root for JSON protocol operations.", 400}
		}
		if _, official := b.model.Routes[name]; !official {
			return b, nil, nil, &resolution{"UnknownOperationException", "Unknown operation " + name + ".", 400}
		}
		op := b.ops[name]
		if op == nil {
			return b, nil, nil, &resolution{"UnknownOperationException", "The simulator does not implement " + b.spec.Title + " " + name + ".", 501}
		}
		return b, op, nil, nil
	}
	candidates := e.bySigning[restService(r)]
	escaped := splitEscapedPath(r)
	query := r.URL.Query()
	var best *binding
	var bestRoute route
	var bestLabels map[string]string
	for _, b := range candidates {
		for _, rt := range b.routes {
			labels, ok := rt.match(r.Method, escaped, query)
			if ivsForeignTag(b.spec.Model, labels["resourceArn"]) {
				continue
			}
			if ok && (best == nil || rt.literals > bestRoute.literals) {
				best, bestRoute, bestLabels = b, rt, labels
			}
		}
	}
	if best == nil {
		if len(candidates) == 0 {
			return nil, nil, nil, &resolution{"UnknownOperationException", "No catalog service owns this request.", 404}
		}
		return candidates[0], nil, nil, &resolution{"UnknownOperationException", "No official operation matches this method and path.", 404}
	}
	op := best.ops[bestRoute.op]
	if op == nil {
		return best, nil, nil, &resolution{"UnknownOperationException", "The simulator does not implement " + best.spec.Title + " " + bestRoute.op + ".", 501}
	}
	return best, op, bestLabels, nil
}

func (e *Engine) region(r *http.Request, b *binding) (string, error) {
	if a := r.Header.Get("Authorization"); a != "" {
		_, credential, ok := strings.Cut(a, "Credential=")
		key, _, _ := strings.Cut(credential, "/")
		if !ok || !strings.HasPrefix(key, "TCSIM") {
			return "", &fault{kind: "denied", message: "Use unsigned requests or dummy TCSIM credentials."}
		}
	}
	if r.Header.Get("X-Amz-Security-Token") != "" {
		return "", invalid("Session tokens are not supported.")
	}
	region := r.Header.Get("X-Simulator-Region")
	_, credential, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	credential, _, _ = strings.Cut(credential, ",")
	if parts := strings.Split(strings.TrimSpace(credential), "/"); len(parts) == 5 {
		if region != "" && region != parts[2] {
			return "", invalid("Region header and credential scope disagree.")
		}
		region = parts[2]
	}
	if region == "" {
		region = "us-east-1"
	}
	for _, supported := range e.cfg.Regions {
		if region == supported {
			if b.spec.Global {
				if b.spec.Model == "savingsplans" && region != "us-east-1" {
					return "", invalid("The Savings Plans endpoint is in us-east-1.")
				}
				// AWS runs every Global Accelerator API operation in US West (Oregon) only.
				if b.spec.Model == gaModel && region != gaRegion {
					return "", invalid("All Global Accelerator API operations run in US West (Oregon) us-west-2.")
				}
				if b.spec.Model == "health" && region != "us-east-1" && region != "us-east-2" {
					return "", invalid("The AWS Health endpoints sign for us-east-1 (active) and us-east-2 (passive).")
				}
				if b.spec.Model == "trustedadvisor" && !slices.Contains(taEndpoints, region) {
					return "", invalid("The Trusted Advisor API has no endpoint in %s.", region)
				}
				_, name, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
				if op := b.ops[name]; b.spec.Model == "ce" && op != nil && op.Kind == Query && region != "us-east-1" {
					return "", invalid("The Cost Explorer query endpoint is in us-east-1.")
				}
				return globalScope, nil
			}
			if b.spec.Model == mpcModel && region != mpcRegion {
				return "", invalid("The AWS Marketplace Catalog API endpoint is in us-east-1.")
			}
			if b.spec.Model == dfModel && region != dfRegion {
				return "", dfRegionError(region)
			}
			if b.spec.Model == chimeMeetingsModel && !chimeMeetingControlRegions[region] {
				return "", invalid("Amazon Chime SDK meetings has no endpoint in %s.", region)
			}
			if b.spec.Model == chimeMessagingModel && !chimeMessagingRegions[region] {
				return "", invalid("Amazon Chime SDK messaging has no endpoint in %s.", region)
			}
			if b.spec.Model == continuumModel && !continuumRegions[region] {
				return "", invalid("The preview of AWS Continuum for software supply chain is not available in %s.", region)
			}
			if b.spec.Model == wickrModel && !wickrRegions[region] {
				return "", invalid("AWS Wickr has no endpoint in %s.", region)
			}
			if b.spec.Model == medicalModel && !medicalRegions[region] {
				return "", invalid("Amazon Comprehend Medical has no endpoint in %s.", region)
			}
			if b.spec.Model == novaActModel && region != novaActRegion {
				return "", invalid("Amazon Nova Act has no endpoint in %s.", region)
			}
			if b.spec.Model == connectHealthModel && !connectHealthRegions[region] {
				return "", invalid("Amazon Connect Health has no endpoint in %s.", region)
			}
			if b.spec.Model == eiModel && eiRegions[region] == 0 {
				return "", invalid("AWS Elemental Inference has no endpoint in %s.", region)
			}
			if b.spec.Model == miModel && !miRegions[region] {
				return "", invalid("AWS HealthImaging has no endpoint in %s.", region)
			}
			if b.spec.Model == daModel && !daRegions[region] {
				return "", invalid("AWS DevOps Agent has no endpoint in %s.", region)
			}
			if b.spec.Model == thinClientModel && !thinClientRegions[region] {
				// Older databases may contain environments in Regions without
				// endpoints. Allow only reads and cleanup of those environments.
				if (r.Method == http.MethodGet || r.Method == http.MethodDelete) && r.ContentLength == 0 && strings.HasPrefix(r.URL.Path, "/environments") {
					return region, nil
				}
				return "", invalid("Amazon WorkSpaces Thin Client has no endpoint in %s.", region)
			}
			return region, nil
		}
	}
	return "", invalid("Unsupported simulator region.")
}

func (b *binding) usesModeledForbidden(name string) bool {
	official := b.model.Operations[name]
	return (b.spec.Model == "resource-groups" || b.spec.Model == "kafka" || b.spec.Model == "mq" || b.spec.Model == chimeMeetingsModel || b.spec.Model == chimeMessagingModel || b.spec.Model == "medialive" || b.spec.Model == mpModel || b.spec.Model == mpVODModel || b.spec.Model == "mediaconnect" || b.spec.Model == "pinpoint") && official != nil && slices.Contains(official.Errors, "ForbiddenException")
}

// denial is the code and status an identity policy refusal of op is answered
// with. The served reference documents denials with the same choice.
func (b *binding) denial(op *Op) (string, int) {
	name := ""
	if op != nil {
		name = op.Name
	}
	code, status := b.errorCode(name, "denied")
	if b.spec.Model == "cloud9" && strings.Contains(name, "Membership") {
		code, status = "ForbiddenException", http.StatusBadRequest
	}
	if b.spec.Model == "mgh" {
		code, status = "AccessDeniedException", http.StatusBadRequest
	}
	if b.spec.Model == "discovery" {
		code, status = "AuthorizationErrorException", http.StatusBadRequest
	}
	if b.spec.Model == cloudHSMModel {
		code, status = "CloudHsmAccessDeniedException", http.StatusBadRequest
	}
	// The six Kinesis record/shard APIs document AccessDeniedException as HTTP 400.
	if b.spec.Model == "kinesis" && op != nil && op.Kind == Native {
		code, status = "AccessDeniedException", http.StatusBadRequest
	}
	// Every SWF operation models OperationNotPermittedFault for a caller without
	// sufficient permissions. Use that fault; the API reference lists HTTP 400 for it.
	if b.spec.Model == "swf" {
		code, status = "OperationNotPermittedFault", http.StatusBadRequest
		if shape := b.model.Shapes[code]; shape != nil && shape.Error != nil && shape.Error.HTTPStatus != 0 {
			status = shape.Error.HTTPStatus
		}
	}
	// The Transfer Family API reference gives HTTP 400 to AccessDeniedException on
	// the operations that model it; the others use the common error type, 403.
	if b.transferDeniedAsBadRequest(name) {
		code, status = "AccessDeniedException", http.StatusBadRequest
	}
	if b.usesModeledForbidden(name) {
		code, status = "ForbiddenException", http.StatusForbidden
	}
	// The API references of these services give AccessDeniedException HTTP 400
	// on the operations that list it; the others answer the common error, 403.
	if slices.Contains([]string{"ecs", healthLakeModel, directoryModel}, b.spec.Model) && code == "AccessDeniedException" && b.model.Operations[name] != nil && slices.Contains(b.model.Operations[name].Errors, "AccessDeniedException") {
		status = http.StatusBadRequest
	}
	if b.liveAnalyticsBadRequest(name) {
		status = http.StatusBadRequest
	}
	return code, status
}

// liveAnalyticsBadRequest reports whether the LiveAnalytics API reference
// gives the named operation's modeled client exceptions HTTP 400.
func (b *binding) liveAnalyticsBadRequest(name string) bool {
	return b.spec.Model == "timestream-query" || b.spec.Model == "timestream-write" && (name == "WriteRecords" || name == "DescribeEndpoints")
}

func (b *binding) transferDeniedAsBadRequest(name string) bool {
	official := b.model.Operations[name]
	return b.spec.Model == "transfer" && official != nil && slices.Contains(official.Errors, "AccessDeniedException")
}

// fail maps a typed failure onto the operation's modeled exception. A nil
// operation (a Query request whose Action is not yet known) uses the
// protocol's common error for the failure family.
func (e *Engine) fail(w http.ResponseWriter, b *binding, op *Op, err error) {
	if errors.Is(err, ErrCodeCommitRefCapacity) {
		writeError(w, b.model, "ServiceUnavailable", http.StatusServiceUnavailable, err.Error())
		return
	}
	var rejected *timeRecordRejections
	if errors.As(err, &rejected) {
		rejected.write(w, b.model)
		return
	}
	var unavailable *pcsAvailabilityError
	if b.spec.Model == "pcs" && errors.As(err, &unavailable) {
		writePCSAvailabilityError(w, b.model, unavailable)
		return
	}

	var f *fault
	if !errors.As(err, &f) {
		f = &fault{kind: "internal", message: "Simulator catalog state operation failed."}
	}
	if b.model.EC2 {
		code, status := ec2Failure(f)
		writeError(w, b.model, code, status, f.message)
		return
	}
	if f.kind == "missing" && f.code != "" {
		// A documented common error that no modeled exception carries.
		writeErrorFields(w, b.model, f.code, http.StatusBadRequest, f.message, nil)
		return
	}
	if f.kind == "unimplemented" {
		// A documented choice of a member that selects a part of the service
		// that does not exist here, answered like an operation that does not.
		writeError(w, b.model, "UnknownOperationException", http.StatusNotImplemented, f.message)
		return
	}
	name := ""
	if op != nil {
		name = op.Name
	}
	code, status := b.errorCode(name, f.kind)
	if f.kind == "denied" {
		code, status = b.denial(op)
	}
	// The License Manager API reference documents ServerInternalException (HTTP 500) for internal failures.
	if b.spec.Model == "license-manager" && f.kind == "internal" {
		code, status = "ServerInternalException", http.StatusInternalServerError
	}
	if b.spec.Model == "budgets" && f.kind == "internal" && b.model.Operations[name] != nil && slices.Contains(b.model.Operations[name].Errors, "InternalErrorException") {
		code, status = "InternalErrorException", http.StatusInternalServerError
	}
	// The MediaPackage API references answer a resource quota with HTTP 429:
	// "Your account has exceeded the quota allotted for the resource".
	if (b.spec.Model == mpModel || b.spec.Model == mpVODModel) && f.kind == "limit" && f.code == "" {
		f.code = "TooManyRequestsException"
	}
	if official := b.model.Operations[name]; f.code != "" && official != nil {
		for _, name := range official.Errors {
			if name == f.code {
				code, status = name, b.status(name, f.kind)
			}
		}
	}
	// The LiveAnalytics API reference gives HTTP 400 to its modeled client
	// exceptions. Query also documents HTTP 400 for InternalServerException.
	if b.liveAnalyticsBadRequest(name) {
		if code != "InternalServerException" || b.spec.Model == "timestream-query" && name == "Query" {
			status = http.StatusBadRequest
		}
	}
	if b.spec.Model == "pcs" && writePCSModeledError(w, b.model, code, status, f.message, err) {
		return
	}
	var resource *arcResourceError
	if b.spec.Model == arcClusterModel && errors.As(err, &resource) {
		writeARCError(w, b.model, code, status, f.message, resource.extra)
		return
	}
	if b.spec.Model == "dsql" && writeDSQLError(w, b.model, code, status, f.message, err) {
		return
	}
	var invalidConfiguration *acInvalidConfiguration
	if b.spec.Model == "appconfig" && code == "BadRequestException" && errors.As(err, &invalidConfiguration) {
		writeAppConfigInvalid(w, b.model, status, invalidConfiguration)
		return
	}
	writeErrorFields(w, b.model, code, status, f.message, b.errorMembers(code, f))
}

// errorFamilies lists, in priority order, exact names or documented name
// fragments of modeled exceptions for each failure family.
var errorFamilies = map[string][]string{
	"validation":    {"ValidationException", "InvalidParameterException", "InvalidParameterValueException", "InvalidParametersException", "InvalidInputException", "InvalidRequestException", "BadRequestException", "InvalidArgumentException", "InvalidParameterCombinationException", "ClientException", "BadRequest", "InvalidInput", "ArgumentException", "InvalidGatewayRequestException", "InvalidParameterValues", "ValidationError"},
	"unsupported":   {"ValidationException", "InvalidParameterException", "InvalidParameterValueException", "InvalidParametersException", "InvalidInputException", "InvalidRequestException", "BadRequestException", "InvalidArgumentException", "ClientException", "BadRequest", "InvalidInput", "ArgumentException", "InvalidGatewayRequestException", "InvalidParameterValues", "ValidationError"},
	"notfound":      {"ResourceNotFoundException", "NotFoundException", "NotFound", "NoSuch", "DoesNotExist", "UnknownResource"},
	"conflict":      {"ResourceAlreadyExistsException", "AlreadyExistsException", "AlreadyExists", "NameExists", "Duplicate", "NameInUse", "ResourceInUseException"},
	"dependents":    {"NotEmpty", "ResourceInUseException", "InUse", "DependencyViolation"},
	"limit":         {"ServiceQuotaExceededException", "LimitExceededException", "QuotaExceeded", "LimitExceeded"},
	"tags":          {"TooManyTagsException", "TagsLimitExceededException", "TagLimitExceededException", "TooManyTags", "TagLimit", "TagsLimit", "LimitExceededException"},
	"mismatch":      {"IdempotentParameterMismatchException", "IdempotentParameterMismatch", "IncompatibleParameterError", "Idempotency"},
	"stale":         {"InvalidTokenException", "VersionMismatchException", "ConcurrentModificationException", "InvalidRevisionException", "PreconditionFailed", "VersionConflict"},
	"denied":        {"AccessDeniedException", "ForbiddenError"},
	"internal":      {"InternalServerException", "InternalFailure", "InternalServiceError", "InternalServerError", "ServiceException", "ServerException"},
	"serialization": {"SerializationException"},
	"token":         {"InvalidNextTokenException", "InvalidNextToken", "InvalidToken", "InvalidPaginationToken", "InvalidPaginationTokenException", "ValidationException", "InvalidParameterException", "InvalidParameterValueException", "InvalidInputException", "InvalidRequestException", "BadRequestException"},
}

// genericFamilies are tried only after every specific candidate failed.
var genericFamilies = map[string][]string{
	"conflict": {"ConflictException", "Conflict"}, "dependents": {"ConflictException", "Conflict"},
	"mismatch": {"ConflictException"}, "stale": {"ConflictException", "Conflict"},
}

// fallbackToValidation lists families whose unmodeled failures use the
// operation's own validation exception rather than an invented name.
var fallbackToValidation = map[string]bool{"stale": true, "conflict": true, "dependents": true, "mismatch": true, "token": true, "notfound": true, "limit": true, "tags": true}

var familyDefaults = map[string][2]any{
	"validation": {"ValidationException", 400}, "unsupported": {"ValidationException", 400},
	"notfound": {"ResourceNotFoundException", 404}, "conflict": {"ConflictException", 409},
	"dependents": {"ConflictException", 409},
	"limit":      {"LimitExceededException", 400}, "tags": {"LimitExceededException", 400},
	"mismatch": {"IdempotentParameterMismatchException", 400},
	"stale":    {"ConflictException", 409},
	"denied":   {"AccessDeniedException", 403}, "internal": {"InternalFailure", 500},
	"serialization": {"SerializationException", 400},
	"token":         {"ValidationException", 400},
}

// queryDefaults are the AWS common Query protocol errors used when the
// operation models no exception for a failure family.
var queryDefaults = map[string][2]any{
	"validation": {"InvalidParameterValue", 400}, "unsupported": {"InvalidParameterValue", 400},
	"token": {"InvalidParameterValue", 400}, "notfound": {"InvalidParameterValue", 400},
	"conflict": {"InvalidParameterValue", 400}, "dependents": {"InvalidParameterValue", 400},
	"limit": {"InvalidParameterValue", 400}, "tags": {"InvalidParameterValue", 400},
	"mismatch": {"InvalidParameterValue", 400}, "stale": {"InvalidParameterValue", 400}, "denied": {"AccessDenied", 403},
	"internal": {"InternalFailure", 500}, "serialization": {"MalformedQueryString", 400},
}

// unrelatedFragment reports modeled exceptions that only look like a family
// member: errors about dependent keys, tag counts or request throttling.
func unrelatedFragment(name, kind string) bool {
	lower := strings.ToLower(name)
	if kind == "denied" || strings.HasPrefix(lower, "kms") || strings.HasPrefix(lower, "encryptionkey") {
		return true
	}
	if kind != "tags" && strings.Contains(lower, "tag") {
		return true
	}
	return strings.Contains(lower, "request") && kind != "validation" && kind != "unsupported" && kind != "token" || strings.Contains(lower, "throttl")
}

// errorCode chooses the modeled exception of this operation for a failure
// family: every exact candidate first, then documented name fragments.
func (b *binding) errorCode(opName, kind string) (string, int) {
	if official := b.model.Operations[opName]; official != nil {
		modeled := official.Errors
		if len(modeled) == 0 && b.spec.Model == saModel {
			modeled = saErrors
		}
		for _, candidates := range [][]string{errorFamilies[kind], genericFamilies[kind]} {
			if name, ok := pick(modeled, candidates, kind); ok {
				return name, b.status(name, kind)
			}
		}
		if fallbackToValidation[kind] {
			if name, ok := pick(modeled, errorFamilies["validation"], "validation"); ok {
				return name, b.status(name, "validation")
			}
		}
	}
	if b.model.Metadata.Protocol == "query" {
		return queryDefaults[kind][0].(string), queryDefaults[kind][1].(int)
	}
	// The tag operations of Connect Health list no error, and its model has no
	// LimitExceededException.
	if kind == "tags" && b.spec.Model == connectHealthModel {
		kind = "validation"
	}
	code := familyDefaults[kind][0].(string)
	return code, b.status(code, kind)
}

// pick prefers any exact candidate, then documented name fragments.
func pick(errors, candidates []string, kind string) (string, bool) {
	for _, candidate := range candidates {
		for _, name := range errors {
			if name == candidate {
				return name, true
			}
		}
	}
	for _, candidate := range candidates {
		for _, name := range errors {
			if !unrelatedFragment(name, kind) && strings.Contains(name, candidate) {
				return name, true
			}
		}
	}
	return "", false
}

func (b *binding) status(code, kind string) int {
	if b.spec.Model == "firehose" && code == "ServiceUnavailableException" {
		return http.StatusInternalServerError
	}
	// The AWS Backup API reference documents every modeled client exception
	// as HTTP 400. ServiceUnavailableException (HTTP 500) is never chosen: an
	// internal failure answers the internal family.
	if b.spec.Model == "backup" && kind != "denied" && kind != "internal" {
		return http.StatusBadRequest
	}
	// The WorkSpaces Instances API reference gives each exception its status.
	if status, ok := wsiStatus[code]; ok && b.spec.Model == wsiModel {
		return status
	}
	if code == "AccessDeniedException" && accessDeniedIsBadRequest(b.spec.Model) {
		return http.StatusBadRequest
	}
	// The Compute Optimizer API reference documents OptInRequiredException as HTTP 403.
	if b.spec.Model == coModel && code == "OptInRequiredException" {
		return http.StatusForbidden
	}
	// The Cloud Control API documents this named exception as HTTP 500.
	if b.spec.Model == "cloudcontrol" && code == "ConcurrentModificationException" {
		return http.StatusInternalServerError
	}
	if shape := b.model.Shapes[code]; shape != nil && shape.Error != nil && shape.Error.HTTPStatus != 0 {
		return shape.Error.HTTPStatus
	}
	if b.model.Metadata.Protocol == "json" && kind != "denied" && kind != "internal" {
		return 400
	}
	return familyDefaults[kind][1].(int)
}

// accessDeniedIsBadRequest reports the models whose API references document
// AccessDeniedException as HTTP 400. Their JSON models name the exception
// without recording its HTTP status. The Recovery Cluster reference documents
// every modeled client error as HTTP 400. The engine answers a denial of these
// models with 400 through status, and the served reference (openapi.go) takes
// its denial status from status too, so the two cannot differ.
func accessDeniedIsBadRequest(model string) bool {
	switch model {
	// The IAM Identity Center, Amazon Rekognition and Incident Manager Contacts
	// API references document AccessDeniedException as HTTP 400 in the Errors
	// section of every operation.
	case "service-quotas", "organizations", "lightsail", pcModel, "license-manager", arcClusterModel, smsModel, gaModel, odbModel, "workspaces", "kendra", fraudService, "keyspaces", fwModel, ssoModel, rekModel, contactsModel:
		return true
	}
	return false
}

// carriesBlob tells whether a JSON request has a blob among its members, as the
// image of Amazon Rekognition or the document of AWS Security Agent.
func carriesBlob(model *Model, input *Shape) bool {
	if input == nil || input.Payload != "" || model.Metadata.Protocol != "json" && model.Metadata.Protocol != "rest-json" {
		return false
	}
	return holdsBlob(model, input, 0)
}

func holdsBlob(model *Model, shape *Shape, depth int) bool {
	for _, member := range shape.Members {
		nested := model.shape(member.Shape)
		if nested.Type == "blob" || depth < 4 && holdsBlob(model, nested, depth+1) {
			return true
		}
	}
	return false
}

// bindStorage checks the concurrency token and the members kept beside
// the official resource shape.
func bindStorage(model *Model, res *Resource) error {
	shape := model.shape(res.Shape)
	for _, ref := range res.references() {
		if !res.storable(shape, strings.TrimRight(strings.Split(ref.path, ".")[0], "[]")) {
			return fmt.Errorf("reference %s is not a stored member", ref.path)
		}
	}
	for _, member := range res.Beside {
		if _, ok := shape.Members[member]; ok || member == "" {
			return fmt.Errorf("beside member %q is empty or already in the resource shape", member)
		}
	}
	if res.Token == "" && res.TokenID != "" {
		return errors.New("a token generator needs a token member")
	}
	if res.Token != "" && res.TokenID != "counter" {
		generator := res.TokenID
		if generator == "" {
			generator = "uuid"
		}
		if _, _, _, err := idGenerator(generator); err != nil || generator == "name" {
			return fmt.Errorf("token generator %q is not an identifier generator", res.TokenID)
		}
	}
	return nil
}

// bindToken checks that an operation's token member exists and that its
// resource keeps a token to compare.
func bindToken(spec *Service, op *Op, input *Shape) error {
	if op.Token == "" {
		return nil
	}
	res := spec.resource(op.Resource)
	if op.Kind != Update && op.Kind != Delete && op.Kind != Put || res == nil || res.Token == "" {
		return errors.New("a token member needs an update, put or delete of a resource with a token")
	}
	if input == nil || input.Members[op.Token].Shape == "" {
		return fmt.Errorf("token member %s is not an input member", op.Token)
	}
	return nil
}
