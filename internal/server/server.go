package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codestarnotifications"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/healthappointments"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/simpledb"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/supportcases"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/legal"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura"
)

//go:embed web/* apidocs/*
var assets embed.FS

func New(path string) (http.Handler, func() error, error) {
	return NewWithCloudStorage(path, DefaultCloudStorageConfig())
}

// NewWithCloudStorage composes bounded providers; hosts must wrap NewAccess.
func NewWithCloudStorage(path string, cloudConfig CloudStorageConfig) (http.Handler, func() error, error) {
	return NewWithProviders(path, ProviderConfig{CloudStorage: cloudConfig})
}

// NewWithProviders is trusted composition; callers must still wrap NewAccess.
func NewWithProviders(path string, options ProviderConfig) (http.Handler, func() error, error) {
	return newWithProviders(path, options, nil)
}

func newWithProviders(path string, options ProviderConfig, prepareCognito func(*cognitoidp.Store) error) (http.Handler, func() error, error) {
	return newWithProviderProfile(path, options, prepareCognito, netip.AddrPort{})
}

func newWithProviderProfile(path string, options ProviderConfig, prepareCognito func(*cognitoidp.Store) error, ecrListener netip.AddrPort) (http.Handler, func() error, error) {
	sakuraScope, err := validatedSakuraScope(options.SakuraDisks)
	if err != nil {
		return nil, nil, err
	}
	if options.SakuraServerConsole && sakuraScope == nil {
		return nil, nil, errors.New("Sakura Server console requires an explicit Sakura scope")
	}
	if owned := options.ownedPostgres; owned != nil {
		if options.configureInstances != nil || options.closeInstances != nil {
			return nil, nil, errOwnedPostgresBattleConflict
		}
		if !options.RDSPrivatePostgresTopology {
			return nil, nil, errOwnedPostgresTopology
		}
		if err := owned.checkState(path); err != nil {
			return nil, nil, err
		}
	}
	cloudConfig := options.CloudStorage
	store, err := core.New(path)
	if err != nil {
		return nil, nil, err
	}
	var sakuraHandler http.Handler
	if sakuraScope != nil {
		sakuraHandler, err = sakura.NewProvider(store.Database(), *sakuraScope)
		if err != nil {
			_ = store.Close()
			return nil, nil, err
		}
	}
	s3, err := aws.NewS3Store(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	identities := core.NewIdentities(store)
	parameters, err := aws.NewParameterStoreWithKey(store.Database(), options.SSMKey)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	documents, err := aws.NewSSMDocumentStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	snsTopics, err := aws.NewSNSStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	queues, err := aws.NewSQSStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	keys, err := aws.NewKMSStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	secrets, err := aws.NewSecretStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	dynamodb, err := aws.NewDynamoDBStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	simpleDB, err := simpledb.NewStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	stacks, err := aws.NewStackStoreWithRoutes(store.Database(), options.AWSRoutes)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	if options.configureInstances != nil {
		if err = options.configureInstances(store.Database(), stacks); err != nil {
			_ = store.Close()
			return nil, nil, err
		}
	}
	lambdas, err := aws.NewLambdaStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	roles, err := aws.NewIAMRoleStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	if err := aws.InitIAMAccessKeySchema(store.Database()); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	apiGateway, err := aws.NewAPIGatewayStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	waf, err := aws.NewWAFStore(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	lambdaPermissions, err := aws.NewLambdaPermissionStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	metrics, err := cloudwatchmetrics.NewStore(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	cloudWatchLogs, err := aws.NewCloudWatchLogsStore(store.Database())
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	support, err := supportcases.New(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	codeCatalyst, err := codecatalyst.New(store.Database(), options.CodeCatalyst)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	claudePlatform, err := claudeplatform.New(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	route53, err := aws.NewRoute53Store(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	autoScalingPlans, err := aws.NewAutoScalingPlansStore(store.Database(), dynamodb)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	elb, err := aws.NewELBStore(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	cloudFront, err := aws.NewCloudFrontStore(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	catalogConfig := catalog.Config{DiscoveryImportObject: core.ReadObjectSnapshot, GlueObject: aws.LocalGlueObject, CleanRoomsS3: aws.LocalCleanRoomsS3, PersonalizeObject: aws.LocalPersonalizeObject, EntityResolutionObject: aws.LocalEntityResolutionObject, Regions: aws.Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: aws.SessionDecision(identities), AuthorizeTagged: aws.TaggedDecision(identities), AuthorizeSnapshot: identities.DecisionSnapshot}
	catalogConfig.QuickSightObject = core.ReadObjectSnapshot
	catalogConfig.RegistryPassword = aws.RegistryPassword
	catalogConfig.RekognitionObject = core.ReadObjectSnapshot
	cloudControl, err := aws.NewCloudControl(store.Database(), identities.DecisionSnapshot)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	options.AWSRoutes.ConfigureBuilds(&catalogConfig, options.BuildWorker, cloudWatchLogs)
	options.ContainerBuilds.Configure(&catalogConfig)
	if options.CodeRepositories != nil {
		catalogConfig.Repositories = options.CodeRepositories
	}
	catalogConfig.CloudControl = cloudControl.InvokeCloudControl
	organizationStore, err := organizations.New(store.Database(), catalogConfig.Account, options.OrganizationsMembers, identities.DecisionSnapshot)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	catalogConfig.Organizations = organizationStore.Invoke
	catalogConfig.DataExchangeS3 = aws.LocalDataExchangeS3
	catalogConfig.DataSyncS3 = aws.LocalDataSyncS3
	catalogConfig.CodePipelineS3 = options.AWSRoutes.CodePipelineS3()
	catalogConfig.PipelineEvents, err = options.AWSRoutes.ConfigurePipelineEvents(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	catalogConfig.ForecastS3 = aws.LocalForecastS3
	catalogConfig.GameLiftStreamsContent = aws.LocalGameLiftStreamsContent
	catalogConfig.MedicalImagingS3 = aws.LocalMedicalImagingS3
	catalogConfig.HealthLakeS3 = aws.LocalHealthLakeS3
	if options.FirehoseS3Delivery {
		catalogConfig.FirehoseS3 = aws.LocalFirehoseS3
	}
	applicationScaling, err := aws.NewApplicationScaling(store.Database(), autoScalingPlans, identities.DecisionSnapshot)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	catalogConfig.ApplicationScaling = applicationScaling.Invoke
	catalogConfig.Cloud9SessionUserID = aws.Cloud9SessionUserID
	if options.BedrockRuntime != nil {
		catalogConfig.BedrockModelIDs = options.BedrockRuntime.ModelIDs
		catalogConfig.QBusinessModel = options.BedrockRuntime.Mapped(catalog.QBusinessModelID)
	}
	catalogConfig.BudgetActionTargets = aws.LocalBudgetActionTargets
	catalogConfig.EventQueueSend = aws.LocalEventQueueSend
	catalogConfig.SocialEventPublish = aws.LocalSocialEventPublish
	catalogConfig.IncidentPublish = aws.LocalIncidentPublish(options.AWSRoutes)
	catalogConfig.EvaluateAlarms = metrics.EvaluateAlarmActions
	catalogConfig.SMSEvents = aws.LocalSMSEvents(options.AWSRoutes, cloudWatchLogs)
	catalogConfig.ContainerLog = aws.LocalContainerLog(options.AWSRoutes, cloudWatchLogs)
	catalogConfig.FirewallLog = aws.LocalFirewallLog(options.AWSRoutes, cloudWatchLogs)
	catalogConfig.ContainerPython = func(ctx context.Context) (catalog.ContainerRunner, error) { return lambdas.Python(ctx) }
	catalogConfig.SESDomainDNS = aws.LocalSESDomainDNS
	catalogConfig.PublicCNAME = aws.LocalPublicCNAME
	catalogConfig.KMSKey = aws.LocalKMSKey
	catalogConfig.KMSKeyOrAlias = aws.LocalKMSKeyOrAlias
	catalogConfig.CloudTrailEventHistory = true
	catalogConfig.ComprehendS3 = aws.LocalComprehendS3
	catalogConfig.ComprehendMedicalS3 = aws.LocalComprehendMedicalS3
	catalogConfig.SageMakerS3 = aws.LocalSageMakerS3
	catalogConfig.QBusinessS3 = aws.LocalQBusinessS3
	catalogConfig.BraketResult = aws.LocalBraketResult
	catalogConfig.AuroraSecret = aws.LocalAuroraSecret
	catalogConfig.SecureBrowserNetwork = aws.ValidateSecureBrowserNetwork
	catalogConfig.ShieldResource = aws.LocalShieldResource
	catalogConfig.LoadBalancerHealth = aws.LocalLoadBalancerHealth
	catalogConfig.FirewallManagerResources = aws.LocalFirewallManagerResources
	catalogConfig.StageFirewalls = aws.StageFirewalls{}
	catalogConfig.ZonalShiftResources = aws.LocalZonalShiftResources
	catalogConfig.ResourceExplorerInventory = aws.LocalResourceExplorerInventory
	catalogConfig.ValidatePCS = aws.ValidatePCSReferences
	catalogConfig.ServiceCatalogStacks = aws.ServiceCatalogStacks(stacks)
	catalogConfig.StackTemplate = aws.LocalStackTemplate(options.AWSRoutes)
	catalogConfig.EFSNetwork = aws.EFSNetwork
	catalogConfig.WorkSpacesReferences = aws.WorkSpacesReferences
	catalogConfig.M2Network = aws.M2Network
	catalogConfig.MainframeS3 = aws.LocalMainframeS3
	catalogConfig.EVSNetwork = aws.EVSNetwork{}
	catalogConfig.DeliverCURReport = aws.DeliverCURReport
	catalogConfig.B2BI = aws.LocalB2BIObjects()
	catalogConfig.Macie = aws.LocalMacieObjects()
	catalogConfig.MediaTailorOrigin = core.ReadObjectSnapshot
	catalogConfig.EMR = aws.LocalEMR()
	catalogConfig.DataPipelineRole = aws.DataPipelineRole
	catalogConfig.DataPipelineCopy = aws.DataPipelineCopy
	catalogConfig.GameLiftBuildObject = aws.LocalGameLiftBuildObject
	catalogConfig.OmicsObject = aws.OmicsObject
	catalogConfig.OmicsExport = aws.OmicsExport
	catalogConfig.OmicsRole = aws.OmicsRole
	catalogConfig.Flink = aws.LocalFlinkAccess
	catalogConfig.AppFlowTransfer = aws.AppFlowTransfer
	catalogConfig.AuditManagerS3 = aws.LocalB2BIObjects()
	catalogConfig.SignerS3 = aws.LocalSignerS3
	catalogConfig.DMS = aws.LocalDMS()
	catalogConfig.A2IOutput = aws.LocalA2IOutput
	catalogConfig.FleetWise = aws.LocalFleetWise
	catalogConfig.GrafanaRole = aws.LocalGrafanaRole
	catalogConfig.TransferObjects = aws.LocalTransferObjects
	catalogConfig.SecurityLake = aws.LocalSecurityLake
	catalogConfig.SupplyChainS3 = aws.LocalSupplyChainS3
	// The gateway that runs functions is composed after the catalog.
	var gateway *aws.Gateway
	catalogConfig.LatticeLambda = aws.LatticeLambda(func() *aws.Gateway { return gateway })
	catalogConfig.AppSyncLambda = aws.AppSyncLambda(func() *aws.Gateway { return gateway })
	catalogConfig.AgentCore = aws.AgentCoreRunner(func() *aws.Gateway { return gateway })
	catalogConfig.MWAA = aws.MWAARunner(func() *aws.Gateway { return gateway })
	catalogConfig.Scheduler = aws.SchedulerTargets(func() *aws.Gateway { return gateway })
	catalogConfig.DLMRole = aws.LocalDLMRole
	catalogConfig.MediaConvert = aws.LocalMediaConvert()
	catalogConfig.MediaLive = aws.LocalMediaLive()
	catalogConfig.Pipes = aws.LocalPipes(func() *aws.Gateway { return gateway })
	catalogConfig.IoTRules = aws.LocalIoTRules(options.AWSRoutes, func() *aws.Gateway { return gateway }, cloudWatchLogs)
	catalogConfig.RTBResponder = aws.RTBResponder(func() *aws.Gateway { return gateway })
	catalogConfig.EC2 = aws.EC2Network(func() *aws.Gateway { return gateway })
	catalogConfig.CostExplorerMicrosPerByteDay = options.CostExplorerMicrosPerByteDay
	catalogConfig.SavingsPlans = options.SavingsPlans
	catalogConfig.DevOpsGuru = options.DevOpsGuru
	catalogConfig.LaunchWizard = options.LaunchWizard
	catalogConfig.ControlCatalog = options.ControlCatalog
	catalogConfig.HealthEvents = options.HealthEvents
	catalogConfig.TrustedAdvisor = options.TrustedAdvisor
	catalogConfig.TrustedAdvisorFacts = aws.LocalTrustedAdvisorFacts
	catalogConfig.EC2RouteTables = aws.LocalEC2RouteTables
	catalogConfig.ComputeOptimizer = options.ComputeOptimizer
	catalogConfig.Artifact = options.Artifact
	catalogConfig.GroundStation = options.GroundStation
	catalogConfig.Interconnect = options.Interconnect
	catalogConfig.ElementalInference = options.ElementalInference
	catalogConfig.InspectorVulnerabilities = options.InspectorVulnerabilities
	catalogConfig.ContinuumPackages = options.ContinuumPackages
	catalogConfig.InspectorFunctions = aws.LocalInspectorFunctions
	catalogConfig.ChatbotWorkspaces = options.ChatbotWorkspaces
	catalogConfig.Ports = options.LocalPorts
	catalogConfig.StorageGatewayFiles = aws.LocalStorageGatewayFiles()
	catalogConfig.AppFabric = options.AppFabric
	catalogConfig.DiscoveryCloudMapService = options.DiscoveryCloudMapService
	catalogConfig.AppFabricS3 = aws.LocalB2BIObjects()
	if options.RDSPrivatePostgresTopology {
		catalogConfig.ValidateRDSPrivatePostgres = aws.ValidateRDSPrivatePostgresTopology
	}
	var catalogEngine *catalog.Engine
	var notifications *codestarnotifications.Store
	if options.ownedPostgres == nil {
		notifications, err = aws.NewNotificationRules(store.Database())
		if err != nil {
			_ = lambdas.Close()
			_ = store.Close()
			return nil, nil, err
		}
		catalogConfig.RecordCodeCommitRef = notifications.RecordRef
		catalogEngine, err = catalog.New(store.Database(), catalogConfig, catalog.Services())
		if err == nil {
			// An alarm that cannot be evaluated must not keep the simulator from
			// starting. The next request that evaluates it answers the error.
			if failure := metrics.StartIncidentsWith(catalogEngine.StartAlarmIncident); failure != nil {
				slog.Error("CloudWatch alarms were not evaluated at the start", "error", failure)
			}
		}
		if err != nil {
			_ = lambdas.Close()
			_ = store.Close()
			return nil, nil, err
		}
	}
	newCognitoStore := cognitoidp.NewStore
	if options.CognitoLocalFederationConfig {
		newCognitoStore = cognitoidp.NewStoreWithLocalFederationConfig
	}
	cognitoUserPools, err := newCognitoStore(store.Database())
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	if prepareCognito != nil {
		if err := prepareCognito(cognitoUserPools); err != nil {
			_ = lambdas.Close()
			_ = store.Close()
			return nil, nil, err
		}
	}
	gateway = &aws.Gateway{Notifications: notifications, CognitoUserPools: cognitoUserPools, CognitoResourceAccount: localCognitoAccount, SimpleDB: simpleDB, SimpleDBScope: simpledb.Scope{Account: "000000000000", Region: "us-east-1"}, AutoScalingPlans: autoScalingPlans, BedrockRuntime: options.BedrockRuntime, ELB: elb, CloudFront: cloudFront, Route53: route53, WAF: waf, SNS: snsTopics, CloudWatchLogs: cloudWatchLogs, FunctionLogs: aws.LocalFunctionLog(options.AWSRoutes, cloudWatchLogs), CloudWatchMetrics: metrics, Secrets: secrets, DynamoDB: dynamodb, KMS: keys, APIGateway: apiGateway, LambdaPermissions: lambdaPermissions, Store: store, S3: s3, Identities: identities, Parameters: parameters, Queues: queues, Stacks: stacks, Lambdas: lambdas, Roles: roles, Documents: documents}
	gateway.Support = support
	gateway.CodeCatalyst = codeCatalyst
	gateway.ClaudePlatform = claudePlatform
	if options.commandAPI != nil {
		gateway.Commands = options.commandAPI()
	}
	if terminal, ok := options.terminalSessions.(*terminalHandler); ok {
		gateway.Sessions = terminal.store
	}
	registry := provider.New("aws")
	if err := registry.Register("aws", gateway); err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	if sakuraHandler != nil {
		if err = registry.Register(sakura.ProviderName, sakuraHandler); err != nil {
			_ = lambdas.Close()
			_ = store.Close()
			return nil, nil, err
		}
	}
	batch, err := newGCPBatch(store.Database(), cloudConfig, lambdas.Python)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	dataflow, err := newGCPDataflow(store.Database(), cloudConfig)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	dataStudio, err := newGCPDataStudio(store.Database(), cloudConfig)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	universalLedger, err := newGCPUniversalLedger(store.Database(), cloudConfig)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	flow, err := newGCPFlow(store.Database(), cloudConfig, lambdas.Python)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	gcpCatalog, appEngine, licenses, firebase, messaging, err := registerCloudStorage(store.Database(), registry, cloudConfig, batch, dataflow, dataStudio, universalLedger, flow)
	if err != nil {
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	azureCatalog, err := registerAzureARM(store.Database(), registry, cloudConfig)
	if err != nil {
		_ = appEngine.Close()
		_ = lambdas.Close()
		_ = store.Close()
		return nil, nil, err
	}
	azureData, err := registerAzureData(store.Database(), registry, cloudConfig, azureCatalog)
	if err != nil {
		return nil, nil, errors.Join(err, appEngine.Close(), lambdas.Close(), store.Close())
	}
	rosaClusters, err := registerROSA(store.Database(), registry, options.ROSAOwner)
	if err != nil {
		return nil, nil, errors.Join(err, appEngine.Close(), lambdas.Close(), store.Close())
	}
	vmwareCloud, err := registerVMwareCloud(store.Database(), registry, options.VMwareCloudOwner)
	if err != nil {
		return nil, nil, errors.Join(err, appEngine.Close(), lambdas.Close(), store.Close())
	}
	// Select the real owned catalog only after the other fallible provider
	// initializers, while this gateway and its SQLite handle are still private.
	var closeOwnedPostgres func() error
	if owned := options.ownedPostgres; owned != nil {
		catalogEngine, closeOwnedPostgres, err = owned.open(store.Database(), catalogConfig)
		if err != nil {
			return nil, nil, errors.Join(err, appEngine.Close(), lambdas.Close(), store.Close())
		}
	}
	rePostBoard, err := catalogEngine.OpenRePostMembers(options.RePostMembers)
	var appointments *healthappointments.Store
	if err == nil {
		appointments, err = healthappointments.Open(store.Database())
	}
	if err != nil {
		// Workers have not yet started. Honor the same storage ownership fence as on shutdown.
		idle := make(chan struct{})
		close(idle)
		return nil, nil, errors.Join(err, closeProviderState(idle, closeOwnedPostgres, lambdas.Close, appEngine.Close, store.Close))
	}
	gateway.Catalog, gateway.CatalogOwns = catalogEngine, catalogEngine.Owns
	gateway.Audit = catalogEngine.AuditNative
	gateway.BindBuildWorker(options.BuildWorker, options.AWSRoutes)
	ecrSettings := standaloneECRSettings(catalogEngine, ecrListener)
	mux := http.NewServeMux()
	if ecrSettings != nil {
		mux.Handle(ecrTagMutabilityPath, ecrSettings)
	}
	if options.battleCapabilities != nil {
		mux.Handle("/_simulator/v1/battle-capabilities/", options.battleCapabilities)
	}
	if options.terminalSessions != nil {
		mux.Handle("/_simulator/v1/terminal-control", options.terminalSessions)
		mux.Handle("/_simulator/v1/terminal-channel/", options.terminalSessions)
		mux.Handle("/_simulator/v1/terminal-readiness", options.terminalSessions)
	}
	mux.Handle(cloudShellPath, options.cloudShell)
	mux.Handle(cloudShellChannelPath, options.cloudShell)
	memberQuestions := rePostMemberAPI(rePostBoard)
	healthPractice := healthAppointmentsAPI(appointments)
	decisions := connectDecisionsAPI(catalogEngine)
	mux.Handle("/_simulator/v1/ses/sink/", sesSinkInspection(catalogEngine))
	mux.Handle(chatbotSinkPrefix, chatbotSinkInspection(catalogEngine))
	mux.Handle(smsSinkPrefix, smsSinkInspection(catalogEngine))
	mux.Handle(incidentSinkPrefix, incidentSinkInspection(catalogEngine))
	mux.Handle(pushSinkPrefix, pushSinkInspection(catalogEngine))
	mux.Handle(socialSinkPrefix, socialSinkInspection(catalogEngine))
	mux.Handle("/_simulator/v1/events/", eventDeliveryInspection(catalogEngine))
	mux.Handle("/_simulator/v1/location/", locationEventInspection(catalogEngine))
	mux.Handle(budgetNoticesPath, budgetNotices(catalogEngine))
	mux.Handle(dlmSchedulePath, dlmSchedules(catalogEngine))
	mux.Handle(localPortsPath, localPorts(catalogEngine))
	mux.Handle(localPortsAuthorityPath, localPorts(catalogEngine))
	mux.Handle(storageGatewayActivationPath, storageGatewayActivation(catalogEngine))
	controls := operatorControls(catalogEngine)
	for path, control := range controls {
		mux.Handle(path, control)
	}
	mux.Handle(catalog.DiscoveryExportPath, discoveryExport(catalogEngine))
	mux.HandleFunc(catalog.ArtifactDocumentPattern, catalogEngine.ServeArtifactDocument)
	mux.HandleFunc("/_simulator/", serveLanding)
	mux.Handle("/_simulator/cloudfront/distributions/", gateway)
	mux.Handle(cognitoidp.PasswordIssuerPath, gateway)
	mux.Handle("/_simulator/licenses/", http.StripPrefix("/_simulator/licenses/", legal.Handler()))
	mux.Handle(provider.Prefix, registry)
	docs, _ := fs.Sub(assets, "apidocs")
	reference := newReferenceFiles(docs, map[string]map[string]func() any{
		"catalog": catalogEngine.Reference(), "gcp-catalog": gcpCatalog.Reference(), "azure-catalog": azureCatalog.Reference(),
		"azure-data": azureDataReference(azureData), "vmware-cloud": vmwareCloudReference(), "rosa": rosaReference(),
		"sakura-network": sakuraNetworkReference(sakuraScope),
	})
	mux.Handle("/_simulator/docs/", http.StripPrefix("/_simulator/docs/", http.FileServer(http.FS(reference))))
	registerAzureQueueReference(mux, cloudConfig)
	web, _ := fs.Sub(assets, "web")
	mux.Handle("/_simulator/console/", http.StripPrefix("/_simulator/console/", consoleAssetsHandler(web)))
	mux.HandleFunc("/_simulator/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","simulator":true}`))
	})
	mux.HandleFunc("/_simulator/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		if gateway.Commands != nil {
			w.Header().Set("X-Simulator-Command-Protocol", "tcs-command-v1")
		}
		if options.terminalSessions != nil {
			w.Header().Set("X-Simulator-Terminal-Protocol", "tcs1-websocket-v1")
		}
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		capabilities := addConsoleHandoffCapabilities(w, r, gateway.Commands != nil, options.cloudShell.available(), addSakuraCapabilities(map[string]any{"protocolVersion": "2026-11-03", "principal": r.Header.Get("X-Simulator-Principal"), "identitySelection": r.Header.Get("X-Simulator-Access-Role") != "participant", "simulatorVersion": "0.1.0", "providers": registry.Names(), "cloudStorage": cloudStorageCapabilities(cloudConfig), "gcpCatalog": gcpCatalogCapabilities(gcpCatalog, cloudConfig), "gcpAppEngine": gcpAppEngineCapabilities(appEngine, cloudConfig), "azureCatalog": azureCatalogCapabilities(azureCatalog), "persistence": func() string {
			if path == "" || path == ":memory:" {
				return "memory"
			}
			return "file"
		}(), "provider": "aws", "service": "s3", "services": map[string]any{"cognito-idp": cognitoUserPoolCapabilities(options.CognitoLocalFederationConfig, cognitoPasswordPresentation(w, r)), "ec2": map[string]any{"console": true, "operations": aws.EC2Operations(), "protocol": "Query/XML 2016-11-15", "readOnly": false, "instances": "read-only CloudFormation-owned discovery", "vpcLifecycle": "CreateVpc/DeleteVpc manage EC2-owned VPCs with IPv4 /16-/28 blocks and an optional IPv6 block; CloudFormation-owned VPCs are deleted with their stack", "vpcUnsupported": []string{"IPAM", "IPv6 packets", "dedicated tenancy", "gateway packet forwarding and public address assignment", "route replacement and gateway/main route table associations", "native SG attachment and packet enforcement", "native network ACL packet enforcement", "tag mutations of instances, main route tables and default network ACLs"}, "vpcTagMutationProfile": "single-native-vpc", "resourceLimit": 1000, "pagination": false, "filters": true, "describeSelectors": map[string][]string{"DescribeVpcs": {"VpcId.N", "Filter.N", "MaxResults", "NextToken"}, "DescribeSubnets": {"SubnetId.N", "Filter.N", "MaxResults", "NextToken"}, "DescribeSecurityGroups": {"GroupId.N", "vpc-id"}, "DescribeNetworkAcls": {"NetworkAclId.N", "vpc-id", "association.subnet-id"}, "DescribeInternetGateways": {"InternetGatewayId.N", "MaxResults", "NextToken"}, "DescribeRouteTables": {"RouteTableId.1", "association.subnet-id"}, "DescribeVolumes": {"VolumeId.N", "Filter.N", "MaxResults", "NextToken"}, "DescribeSnapshots": {"SnapshotId.N", "Owner.N", "Filter.N", "MaxResults", "NextToken"}}, "volumes": "volumes and snapshots with stored blocks (EBS direct APIs: ebs); no instance attaches a volume", "detachedConfigurationOnly": []string{"native security groups", "native network ACLs"}, "detachedSecurityGroupRuleProfile": "all-protocols-and-sources", "detachedSecurityGroupRulesPerDirection": 60, "runtimeState": "saved local state only; not live VM health", "sessionCredentials": false}, "autoscaling-plans": map[string]any{"operations": []string{"CreateScalingPlan", "DescribeScalingPlans", "DescribeScalingPlanResources", "UpdateScalingPlan", "DeleteScalingPlan"}, "protocol": "JSON 1.1 (X-Amz-Target AnyScaleScalingPlannerFrontendService.*)", "targets": []string{"dynamodb:table:ReadCapacityUnits", "dynamodb:table:WriteCapacityUnits"}, "targetBilling": "PROVISIONED", "planLimit": 100, "instructionsPerPlan": 50, "capacityEffect": "create/update bounds local table capacity to MinCapacity..MaxCapacity in one transaction; delete keeps capacity", "targetTracking": "stored; no metric-based scaling", "authorization": "autoscaling-plans:* on *; caller dynamodb:DescribeTable and dynamodb:UpdateTable on every target table", "applicationSourceDiscovery": false, "predictiveScaling": false, "forecastData": false, "console": true, "cloudFormation": false}, "bedrock-runtime": bedrockRuntimeCapabilities(options.BedrockRuntime), "elasticloadbalancing": elbCapabilities(), "cloudfront": aws.CloudFrontCapabilities(), "route53": map[string]any{"operations": []string{"CreateHostedZone", "GetHostedZone", "ListHostedZones", "DeleteHostedZone", "ChangeResourceRecordSets", "ListResourceRecordSets", "GetChange", "TestDNSAnswer"}, "protocol": "REST/XML 2013-04-01", "publicZonesOnly": true, "zoneLimit": 100, "recordSetsPerZone": 1000, "changesPerBatch": 100, "retainedChanges": 10000, "answers": "local saved state only; no external DNS", "privateZones": false, "console": false, "cloudFormation": false}, "sns": map[string]any{"operations": []string{"CreateTopic", "ListTopics", "DeleteTopic", "GetTopicAttributes", "SetTopicAttributes", "Subscribe", "GetSubscriptionAttributes", "Unsubscribe", "ListSubscriptions", "ListSubscriptionsByTopic", "Publish"}, "protocol": "Query/XML 2010-03-31", "topics": 1000, "subscriptions": 10000, "storedMessages": 10000, "storedMessageBytes": 64 << 20, "deliveryRows": 100000, "delivery": "atomic local SQS fanout and audit records; no outbound delivery", "sqsFanout": true, "sqsFanoutAuthorization": "caller sqs:SendMessage on every destination; SQS resource policies unsupported", "topicPolicy": "Standard topics: explicit CodeStar Notifications, End User Messaging Social or End User Messaging SMS service SNS:Publish on this ARN only", "console": true, "reference": "/_simulator/docs/sns-http-subscriptions.html", "fifoPublication": false, "deletion": "atomic topic/subscription/message/delivery cleanup"}, "catalog": catalogCapabilities(catalogEngine), "dynamodb": map[string]any{"operations": []string{"CreateTable", "ListTables", "DescribeTable", "DeleteTable", "PutItem", "GetItem", "DeleteItem"}, "itemBytes": 400 << 10, "tableLimit": 100, "itemsPerTable": 10000, "indexes": false, "conditions": "attribute_exists/attribute_not_exists of the partition key only"}, "secretsmanager": map[string]any{"operations": []string{"CreateSecret", "DescribeSecret", "UpdateSecret", "ListSecrets", "ListSecretVersionIds", "PutSecretValue", "GetSecretValue", "UpdateSecretVersionStage", "DeleteSecret"}, "protocol": "JSON 1.1 (X-Amz-Target secretsmanager.*)", "updateSecret": "Description only; empty clears; no value, KMS key, stage or rotation changes", "encryption": "none; dummy plaintext in private SQLite, not AWS KMS", "secretLimit": 100, "versionsPerSecret": 100, "valueBytes": 65536, "storedValueBytes": 64 << 20, "retiredARNLimit": 10000, "versionStages": []string{"AWSCURRENT", "AWSPREVIOUS"}, "deletion": "full ARN and ForceDeleteWithoutRecovery=true; immediate local removal", "unsupported": []string{"KMS encryption", "SecretBinary", "custom labels", "tags", "resource policies", "rotation", "replication", "recovery windows", "CloudFormation"}}, "s3": map[string]any{"operations": []string{"ListBuckets", "CreateBucket", "HeadBucket", "GetBucketLocation", "DeleteBucket", "ListObjects", "ListObjectsV2", "PutObject", "GetObject", "HeadObject", "CopyObject", "DeleteObject", "DeleteObjects", "GetBucketVersioning", "PutBucketVersioning", "ListObjectVersions", "GetPublicAccessBlock", "PutPublicAccessBlock", "DeletePublicAccessBlock", "GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging", "GetBucketDefaultStorageClass", "PutBucketDefaultStorageClass", "GetBucketLifecycleConfiguration", "PutBucketLifecycleConfiguration", "DeleteBucketLifecycle", "CreateMultipartUpload", "UploadPart", "ListParts", "ListMultipartUploads", "CompleteMultipartUpload", "AbortMultipartUpload"}}, "iam": map[string]any{"operations": []string{"CreateRole", "GetRole", "ListRoles", "DeleteRole", "PutRolePolicy", "GetRolePolicy", "DeleteRolePolicy", "ListRolePolicies", "PutRolePermissionsBoundary", "DeleteRolePermissionsBoundary", "UpdateAssumeRolePolicy", "CreatePolicy", "GetPolicy", "ListPolicies", "DeletePolicy", "CreatePolicyVersion", "GetPolicyVersion", "ListPolicyVersions", "SetDefaultPolicyVersion", "DeletePolicyVersion", "AttachRolePolicy", "DetachRolePolicy", "ListAttachedRolePolicies", "CreateInstanceProfile", "GetInstanceProfile", "ListInstanceProfiles", "DeleteInstanceProfile", "AddRoleToInstanceProfile", "RemoveRoleFromInstanceProfile", "ListInstanceProfilesForRole", "CreateUser", "ListUsers", "CreateAccessKey", "ListAccessKeys", "UpdateAccessKey"}, "accessKeyMetadata": true, "accessKeyAuthentication": false, "instanceProfiles": true, "instanceProfilePath": "/", "instanceProfileClaimsLimit": 1000, "rolesPerInstanceProfile": 1, "instanceProfileCredentials": options.InstanceAPI != nil, "instanceProfileCloudFormation": true, "instanceProfileConsole": false, "scope": "global", "rolePath": "/", "roleNamePattern": "[a-zA-Z0-9_-]{1,64}", "roleClaimsLimit": 1000, "inlinePoliciesPerRole": 10, "trustPolicyBytes": 32 << 10, "aggregatePolicyBytes": 32 << 10, "servicePrincipalTrust": true, "sts": false, "managedPolicies": true, "managedPolicyScope": "customer policies and the pinned read-only AWS builtins; ListPolicies requires explicit Scope=Local and excludes the builtins", "managedPolicyPath": "/", "managedPolicyClaimsLimit": 1000, "managedPoliciesPerRole": 20, "managedVersionsPerPolicy": 5, "managedDocumentBytes": 32 << 10, "managedCompactCharacters": 6144, "managedDefaultUpdate": "atomic pointer and all attached roles; inline and default managed union; explicit Deny wins", "awsManagedPolicies": true, "awsManagedPolicyCatalog": false, "awsManagedPolicyBuiltins": aws.ManagedPolicyPins(), "awsManagedPolicyRuntime": "permission documents only; no EC2, SSM agent, commands or sessions"}, "ssm": map[string]any{"runCommand": nativeCommandCapabilities(gateway.Commands != nil), "customInventory": nativeInventoryCapabilities(gateway.Commands != nil), "interactiveSession": nativeSessionCapabilities(gateway.Sessions != nil), "operations": []string{"PutParameter", "GetParameter", "GetParameters", "GetParametersByPath", "DescribeParameters", "DeleteParameter", "DeleteParameters", "CreateDocument", "GetDocument", "DescribeDocument", "ListDocuments", "ListDocumentVersions", "UpdateDocument", "DeleteDocument"}, "types": parameters.Types(), "tier": "Standard", "parameterLimit": 1000, "documentManagement": map[string]any{"operations": []string{"CreateDocument", "GetDocument", "DescribeDocument", "ListDocuments", "ListDocumentVersions", "UpdateDocument", "DeleteDocument"}, "definitionOnly": true, "execution": false, "documentType": "Command", "documentFormat": "JSON", "schemaVersion": "2.2", "documentLimit": 100, "versionsPerDocument": 100, "storedContentBytes": 8388608, "contentBytes": 65536, "requestBytes": 524288, "defaultVersion": "1; not editable", "unsupported": []string{"execution of stored document definitions", "inventory", "sessions through document management", "YAML", "TEXT", "attachments", "tags", "sharing", "associations", "parameters/interpolation", "CloudFormation", "console"}}}, "logs": map[string]any{"operations": []string{"CreateLogGroup", "DescribeLogGroups", "DeleteLogGroup", "CreateLogStream", "DeleteLogStream", "DescribeLogStreams", "PutRetentionPolicy", "DeleteRetentionPolicy", "PutLogEvents", "GetLogEvents"}, "protocol": "JSON1.1 Logs_20140328", "logGroupClass": "STANDARD", "sequenceTokenIgnored": true, "groupLimit": 100, "streamLimit": 1000, "eventLimit": 100000, "storedMessageBytes": 64 << 20, "batchBytes": 1048576, "batchEvents": 10000, "cursorTTLHours": 24, "automaticLambdaDelivery": true, "cloudFormation": true, "metrics": false, "alarms": false, "unsupported": []string{"tags", "KMS/encryption", "non-Standard classes", "resource policies/cross-account", "data protection/unmask", "Logs Insights"}}, "sqs": map[string]any{"operations": []string{"CreateQueue", "ListQueues", "GetQueueUrl", "DeleteQueue", "SendMessage", "ReceiveMessage", "DeleteMessage", "DeleteMessageBatch", "ChangeMessageVisibility", "GetQueueAttributes"}, "protocol": "JSON 1.0 (X-Amz-Target AmazonSQS.*)", "queueTypes": []string{"Standard"}, "queueLimit": 1000, "messageBytes": 262144, "defaultVisibilityTimeoutSeconds": 30, "deleteMessageBatchEntries": 10, "deleteMessageBatchIAMAction": "sqs:DeleteMessage", "deleteMessageBatchFailureMode": "per-entry receipt failures; atomic rollback on infrastructure failure", "unsupported": []string{"FIFO queues", "Query protocol", "RedriveAllowPolicy and message move tasks", "SSE/KMS settings", "SendMessageBatch", "ChangeMessageVisibilityBatch"}}, "kms": map[string]any{"operations": []string{"CreateKey", "DescribeKey", "ListKeys", "EnableKey", "DisableKey", "GetKeyPolicy", "Encrypt", "Decrypt", "CreateAlias", "ListAliases", "UpdateAlias", "DeleteAlias", "CreateGrant", "ListGrants", "RevokeGrant", "ScheduleKeyDeletion", "CancelKeyDeletion"}, "protocol": "JSON 1.1 (X-Amz-Target TrentService.*)", "keySpecs": []string{"SYMMETRIC_DEFAULT"}, "keyStates": []string{"Enabled", "Disabled", "PendingDeletion"}, "keyLimit": 1000, "requestBytes": 64 << 10, "plaintextBytes": 4096, "ciphertextBytes": 6144, "encryptionContextEntries": 100, "encryptionContextBytes": 8192, "descriptionCharacters": 8192, "ciphertextFormat": "local TCSIMKMS1; incompatible with AWS KMS", "keyMaterialStorage": "raw provider SQLite; not an HSM or at-rest encryption guarantee", "policy": "immutable default delegation through local identity policies", "aliasTypes": []string{"customer"}, "aliasLimit": 1000, "aliasesPerKey": 50, "aliasNameCharacters": 256, "aliasListDefault": 50, "aliasListMaximum": 100, "aliasCryptoIdentifiers": []string{"Encrypt", "Decrypt"}, "aliasTargets": "same-region/account concrete key UUID or ARN; Enabled/Disabled", "aliasPaging": "opaque persisted HMAC marker bound to region/filter/limit/revision; stale markers fail", "aliasConsistency": "immediate local SQLite; expiration removes remaining aliases targeting the key", "grantOperations": []string{"DescribeKey"}, "grantGrantee": "verified existing local IAM role generation", "unsupported": []string{"AWS-managed/predefined aliases", "alias-based policy conditions", "alias identifiers for DescribeKey/EnableKey/DisableKey/GetKeyPolicy", "RetireGrant and other grant operations or grantee types", "multi-Region key deletion and immediate operator deletion", "rotation", "custom key policies", "asymmetric/HMAC/data keys", "CloudFormation and other-service encryption integration"}}, "lambda": map[string]any{"operations": []string{"CreateFunction", "ListFunctions", "GetFunction", "GetFunctionConfiguration", "UpdateFunctionCode", "Invoke", "DeleteFunction", "AddPermission", "GetPolicy", "RemovePermission", "CreateFunctionUrlConfig", "GetFunctionUrlConfig", "DeleteFunctionUrlConfig"}, "functionUrl": map[string]any{"path": "/_lambda-url/{region}/{url-id}/{path}", "authTypes": []string{"NONE"}, "invokeModes": []string{"BUFFERED"}, "payloadFormat": "2.0"}, "runtime": "python3.12", "interpreter": "CPython 3.12.16/WASI", "memoryMiB": 128, "maxTimeoutSeconds": 60, "functionLimit": 100, "codeBytes": 256 << 10, "expandedCodeBytes": 1 << 20, "eventBytes": 256 << 10, "concurrentSandboxes": 2, "invokeLogTail": map[string]any{"request": "explicit synchronous LogType=Tail only", "maxBytes": 4096, "encoding": "base64 of raw bytes; UTF-8 may be split", "ordering": "stdout then stderr, not interleaved", "internalFrames": false, "cloudWatchDelivery": true, "persistence": false}, "executionRoleSDK": map[string]any{"ssm": []string{"GetParameter", "GetParameters"}, "s3": []string{"GetObject", "PutObject", "DeleteObject", "DeleteObjects", "ListObjectsV2"}, "region": "function region", "authority": "saved execution role", "arbitraryHTTP": false, "objectBodyBytes": 32 << 10, "nativeResponseBytes": 48 << 10, "messageBytes": 64 << 10, "maxCalls": 128, "aggregateBytes": 1 << 20}}, "apigateway": map[string]any{"operations": []string{"CreateRestApi", "GetRestApis", "GetRestApi", "DeleteRestApi", "GetResources", "CreateResource", "GetResource", "DeleteResource", "PutMethod", "GetMethod", "PutIntegration", "CreateDeployment", "GetDeployment", "CreateStage", "GetStage", "DeleteStage"}, "endpointTypes": []string{"REGIONAL"}, "authorizationTypes": []string{"NONE"}, "integrationTypes": []string{"AWS_PROXY"}, "apiLimit": 100, "resourcesPerAPI": 100, "deploymentsPerAPI": 100, "stagesPerAPI": 10, "integrationDeadlineSeconds": 29, "proxyEventBytes": 256 << 10, "browserAppHosting": false, "responseMode": "non-executing attachment", "cloudFormation": true}, "wafv2": map[string]any{"operations": []string{"CreateWebACL", "GetWebACL", "UpdateWebACL", "DeleteWebACL", "ListWebACLs", "AssociateWebACL", "DisassociateWebACL", "GetWebACLForResource", "ListResourcesForWebACL", "ListTagsForResource", "GetRateBasedStatementManagedKeys"}, "scope": "REGIONAL", "protectedResourceTypes": []string{"API_GATEWAY", "APPLICATION_LOAD_BALANCER"}, "statements": []string{"AndStatement", "ByteMatchStatement", "RateBasedStatement", "SqliMatchStatement"}, "rateAggregateKeyTypes": []string{"IP", "CONSTANT"}, "textTransformations": []string{"NONE", "URL_DECODE"}, "actions": []string{"Allow", "Block", "Count"}, "bodyInspectionBytes": 16384, "loadBalancerBodyInspectionBytes": 8192, "sqlInjectionDetector": "libinjection-go v0.3.5; not AWS detection parity", "sensitivityLevels": []string{"LOW"}, "tagMutations": false, "cloudWatchDelivery": false, "sampledRequests": false, "cloudFormation": true}, "cloudformation": map[string]any{"operations": []string{"CreateStack", "DescribeStacks", "DescribeStackEvents", "GetTemplate", "DeleteStack", "ValidateTemplate"}, "resourceTypes": []string{"AWS::CloudFront::VpcOrigin", "AWS::SSM::Parameter", "AWS::IAM::Role", "AWS::IAM::InstanceProfile", "AWS::IAM::ManagedPolicy", "AWS::S3::Bucket", "AWS::Lambda::Function", "AWS::ECS::TaskDefinition", "AWS::ApiGateway::RestApi", "AWS::ApiGateway::Resource", "AWS::ApiGateway::Method", "AWS::ApiGateway::Deployment", "AWS::ApiGateway::Stage", "AWS::Lambda::Permission", "AWS::Lambda::Url", "AWS::WAFv2::WebACL", "AWS::WAFv2::WebACLAssociation", "AWS::Logs::LogGroup", "AWS::ECR::Repository"}, "stackLimit": 100, "resourceLimitPerStack": 100}}, "operations": []string{"ListBuckets", "CreateBucket", "HeadBucket", "GetBucketLocation", "DeleteBucket", "ListObjects", "ListObjectsV2", "PutObject", "GetObject", "HeadObject", "CopyObject", "DeleteObject", "DeleteObjects", "GetBucketVersioning", "PutBucketVersioning", "ListObjectVersions", "GetPublicAccessBlock", "PutPublicAccessBlock", "DeletePublicAccessBlock", "GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging", "GetBucketDefaultStorageClass", "PutBucketDefaultStorageClass", "GetBucketLifecycleConfiguration", "PutBucketLifecycleConfiguration", "DeleteBucketLifecycle", "CreateMultipartUpload", "UploadPart", "ListParts", "ListMultipartUploads", "CompleteMultipartUpload", "AbortMultipartUpload"}, "regions": aws.Regions, "limits": map[string]int{"objectBytes": core.MaxObjectBytes, "storedBytes": core.MaxStoredBytes, "buckets": core.MaxBuckets, "objects": core.MaxObjects}, "state": "SQLite; ephemeral by default, persist with --state; one database per environment", "authentication": "CLI requires opaque local access tokens by default; participant tokens bind an exercise identity. Default exercise SDK wire uses dummy TCSIM credentials; native temporary assumed-role credentials require signature verification. server.New is an unauthenticated composition API; hosts must wrap NewAccess. One process/database/token authority per team.", "unsupported": []string{"general resource policies, ACLs, advanced conditions, user boundaries, SCPs, general sessions (bounded native role and opt-in interactive session subsets are separate; only bounded Lambda resource grants are supported: the SourceArn of a local service, and everyone for a function URL)", "presigned URLs", "virtual-host addressing", "AWS services outside the declared S3/SSM/SQS/Logs/Secrets Manager/DynamoDB/KMS/Lambda/CloudFormation/IAM/API Gateway subset and the reviewed services.catalog operations", "general STS and AWS federation; only the documented local AssumeRole subset is supported; arbitrary AWS-managed policies, user/group managed attachments, advanced trust policies", "legacy TenkaCloud world/deploy/grading protocol; grading stays in the host"}}, sakuraScope, options.SakuraServerConsole, sakuraOwnerConsoleVisible(r, sakuraScope)))
		addGCPDNSConsoleCapability(r, capabilities, cloudConfig)
		addGCPTraceCapability(r, capabilities, cloudConfig)
		addGCPErrorReportingCapability(r, capabilities, cloudConfig)
		addGCPSecurityCapabilities(r, capabilities, cloudConfig)
		addGCPProfilerCapability(r, capabilities, cloudConfig)
		addGCPBatchCapability(r, capabilities, cloudConfig)
		addGCPCloudSQLCapability(r, capabilities, cloudConfig)
		addGCPMediaCDNCapability(r, capabilities, cloudConfig)
		addGCPBigQueryCapability(r, capabilities, cloudConfig)
		addGCPBigtableCapability(r, capabilities, cloudConfig)
		addGCPDataflowCapability(r, capabilities, cloudConfig)
		addGCPDataStudioCapability(r, capabilities, cloudConfig, dataStudio)
		addGCPEarthEngineCapability(r, capabilities, cloudConfig)
		addGCPUniversalLedgerCapability(r, capabilities, cloudConfig, universalLedger)
		addGCPFlowCapabilities(r, capabilities, cloudConfig, flow)
		addGCPMessagingCapabilities(r, capabilities, cloudConfig, messaging)
		addLicenseManagerCapability(r, capabilities, cloudConfig, licenses)
		addTelcoCapability(r, capabilities, cloudConfig)
		addFirebaseStorageCapability(r, capabilities, cloudConfig, firebase)
		_, trustedConsoleActor := provider.ActorFromContext(r.Context())
		showTeamConsole := trustedConsoleActor && w.Header().Get("X-Simulator-Authentication") == "required" && consoleScopeFromRequest(r) == nil
		if showTeamConsole && healthappointments.Operator(r.Context()) {
			capabilities["services"].(map[string]any)["connect-health-appointments"] = map[string]any{
				"scope": "operator", "console": true, "reference": "/_simulator/docs/connect-health-appointments.html",
				"operations": []string{"ListDomains", "StartPractice", "GetPractice", "RecordInteraction", "EndPractice"},
				"protocol":   "Local JSON",
			}
		}
		if showTeamConsole && catalog.DecisionOperator(r.Context()) {
			capabilities["services"].(map[string]any)["connect-decisions"] = map[string]any{
				"scope": "operator", "console": true, "reference": "/_simulator/docs/connect-decisions.html",
				"operations": []string{"ListInstances", "ListInsights", "UpdateInsight"},
				"protocol":   "Local JSON",
			}
		}
		if showTeamConsole && rePostBoard.Mapped(r.Context()) {
			capabilities["services"].(map[string]any)["repostspace-member"] = map[string]any{
				"scope": "participant", "console": true, "reference": "/_simulator/docs/repostspace-member.html",
				"operations": []string{"ListMemberships", "ListQuestions", "AskQuestion", "DeleteQuestion"},
				"protocol":   "Local JSON",
			}
		}
		capabilities["services"].(map[string]any)["support"] = map[string]any{
			"operations": aws.SupportOperations(), "protocol": "AWS JSON 1.1", "region": "us-east-1",
			"scope": "team", "console": showTeamConsole, "reference": "/_simulator/docs/support.html", "attachmentBytes": supportcases.MaxFileBytes,
			"attachmentFilesPerSet": supportcases.MaxFilesPerSet,
		}
		actor, _ := provider.ActorFromContext(r.Context())
		capabilities["services"].(map[string]any)[codecatalyst.Service] = map[string]any{
			"operations": aws.CodeCatalystOperations(), "protocol": "REST-JSON", "scope": "team", "console": showTeamConsole && actor.CredentialRole == provider.CredentialOperator,
			"reference": "/_simulator/docs/codecatalyst.html", "workflowExecution": false, "authorization": "local operator",
		}
		capabilities["services"].(map[string]any)[claudeplatform.Service] = claudePlatformCapabilities(options.BedrockRuntime, showTeamConsole)
		addRoute53ConsoleCapability(w, r, capabilities)
		addEmulatorResourcesCapability(w, r, capabilities, options.AWSRoutes)
		if notifications != nil {
			addNotificationRuleConsoleCapability(w, r, capabilities)
		}
		addEC2NetworkReadbackCapabilities(w, r, capabilities)
		addEC2InstanceStackLaunchCapability(w, r, capabilities, options.instanceStackLaunchConfigured)
		capabilities["services"].(map[string]any)["cloudwatch"] = map[string]any{
			"protocol": "AWS Query/XML 2010-08-01", "operations": []string{"PutMetricData", "GetMetricStatistics", "PutMetricAlarm", "DescribeAlarms", "DeleteAlarms"},
			"storageResolutionSeconds": 60, "retentionDays": 15, "alarms": true, "console": true,
			"alarmProfile": "single completed UTC minute, explicit unit, opportunistic sample/write/read/startup evaluation", "alarmActions": false,
		}
		capabilities["services"].(map[string]any)["simpledb"] = map[string]any{
			"console": true, "region": gateway.SimpleDBScope.Region, "protocol": "Query/XML 2009-04-15",
			"operations":     []string{"CreateDomain", "ListDomains", "DeleteDomain", "DomainMetadata", "GetAttributes", "PutAttributes", "DeleteAttributes", "Select"},
			"conditionalPut": true,
		}
		addAzureQueueConsoleCapability(r, capabilities, cloudConfig)
		addAzureDataCapability(r, capabilities, cloudConfig, azureData)
		addROSACapability(r, capabilities, rosaClusters)
		addVMwareCloudCapability(r, capabilities, options.VMwareCloudOwner, vmwareCloud)
		if ecrSettings != nil && ecrSettings.admitted(r) {
			capabilities["services"].(map[string]any)["catalog"].(map[string]any)["ecrTagMutabilityProfile"] = ecrTagMutabilityProfile
		}
		_ = json.NewEncoder(w).Encode(capabilities)
	})
	mux.HandleFunc(catalogDescriptorsPath, catalogDescriptors(catalogEngine))
	mux.HandleFunc(gcpCatalogDescriptorsPath, gcpCatalogDescriptors(gcpCatalog))
	mux.HandleFunc(azureCatalogDescriptorsPath, azureCatalogDescriptors(azureCatalog))
	mux.Handle("/_simulator/v1/iam/", identityAPI(identities, roles))
	mux.HandleFunc("/_simulator/v1/lambda/", gateway.ServeLambdaSource)
	mux.Handle("/", registry)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-TenkaCloud-Simulator", "true")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; sandbox allow-scripts allow-same-origin allow-downloads allow-forms")
		if strings.HasPrefix(r.URL.Path, "/_simulator/docs/") {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; connect-src 'self'; worker-src blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, e := url.Parse(origin)
			if e != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
				http.Error(w, "Cross-origin requests are not allowed", 403)
				return
			}
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
			http.Error(w, "Cross-site requests are not allowed", 403)
			return
		}
		if region, ok := catalog.RegistryRegion(r.Host); ok {
			catalogEngine.ServeRegistry(w, r, region)
			return
		}
		if strings.HasPrefix(r.URL.Path, healthAppointmentPrefix) {
			healthPractice.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, decisionPrefix) {
			decisions.ServeHTTP(w, r)
			return
		}
		if rePostBoard != nil && strings.HasPrefix(r.URL.Path, rePostMemberPrefix) {
			memberQuestions.ServeHTTP(w, r)
			return
		}
		ecrSettingsRequest := ecrSettings != nil && r.URL.Path == ecrTagMutabilityPath
		if strings.HasPrefix(r.URL.Path, "/_simulator/v1/") && !ecrSettingsRequest && r.URL.Path != "/_simulator/v1/capabilities" && r.URL.Path != catalogDescriptorsPath && r.URL.Path != gcpCatalogDescriptorsPath && r.URL.Path != azureCatalogDescriptorsPath && r.URL.Path != budgetNoticesPath && r.URL.Path != dlmSchedulePath && r.URL.Path != localPortsPath && r.URL.Path != localPortsAuthorityPath && controls[r.URL.Path] == nil && r.URL.Path != storageGatewayActivationPath && !strings.HasPrefix(r.URL.Path, catalog.DiscoveryExportPath) && !strings.HasPrefix(r.URL.Path, "/_simulator/v1/ses/sink/") && !strings.HasPrefix(r.URL.Path, chatbotSinkPrefix) && !strings.HasPrefix(r.URL.Path, pushSinkPrefix) && !strings.HasPrefix(r.URL.Path, socialSinkPrefix) && !strings.HasPrefix(r.URL.Path, smsSinkPrefix) && !strings.HasPrefix(r.URL.Path, incidentSinkPrefix) && !strings.HasPrefix(r.URL.Path, "/_simulator/v1/events/") && !strings.HasPrefix(r.URL.Path, "/_simulator/v1/location/") && !strings.HasPrefix(r.URL.Path, "/_simulator/v1/iam/") && !strings.HasPrefix(r.URL.Path, "/_simulator/v1/lambda/") && !strings.HasPrefix(r.URL.Path, cloudShellPath) && !(options.battleCapabilities != nil && strings.HasPrefix(r.URL.Path, "/_simulator/v1/battle-capabilities/")) && !(options.terminalSessions != nil && (r.URL.Path == "/_simulator/v1/terminal-control" || r.URL.Path == "/_simulator/v1/terminal-readiness" || strings.HasPrefix(r.URL.Path, "/_simulator/v1/terminal-channel/"))) {
			http.NotFound(w, r)
			return
		}
		// A token for the Kubernetes API of a cluster reaches nothing else.
		if strings.HasPrefix(r.URL.Path, catalog.KubernetesPath) {
			catalogEngine.ServeKubernetes(w, r)
			return
		}
		if terminal, ok := options.terminalSessions.(*terminalHandler); ok && strings.HasPrefix(r.URL.Path, aws.DataChannelPath) {
			terminal.serveDataChannel(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/_simulator/") || strings.HasPrefix(r.URL.Path, provider.Prefix) {
			registry.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	// Health checks run only for health-enabled Lambda target groups in use by
	// a listener. Stop them, then abort any running guest, before closing state.
	healthContext, stopHealth := context.WithCancel(context.Background())
	organizationsDone := make(chan struct{})
	go func() { defer close(organizationsDone); organizationStore.Run(healthContext) }()
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		gateway.ELBHealthLoop(healthContext, time.Second)
	}()
	controlDone := make(chan struct{})
	go func() { defer close(controlDone); cloudControl.Run(healthContext) }()
	var firehoseDone chan struct{}
	if options.FirehoseS3Delivery {
		firehoseDone = make(chan struct{})
		go func() { defer close(firehoseDone); catalogEngine.RunFirehoseDelivery(healthContext) }()
	}
	stacksDone := make(chan struct{})
	go func() { defer close(stacksDone); gateway.RunCustomResources(healthContext) }()
	schedulesDone := make(chan struct{})
	go func() { defer close(schedulesDone); catalogEngine.RunSchedules(healthContext) }()
	pipelineSourcesDone := make(chan struct{})
	go func() { defer close(pipelineSourcesDone); catalogEngine.RunPipelineSources(healthContext) }()
	iotRulesDone := make(chan struct{})
	go func() { defer close(iotRulesDone); catalogEngine.RunIoTRules(healthContext) }()
	smsEventsDone := make(chan struct{})
	go func() { defer close(smsEventsDone); catalogEngine.RunSMSEvents(healthContext) }()
	awsBatchDone := make(chan struct{})
	go func() { defer close(awsBatchDone); catalogEngine.RunBatchJobs(healthContext) }()
	mainframeDone := make(chan struct{})
	go func() { defer close(mainframeDone); catalogEngine.RunMainframeJobs(healthContext) }()
	ecsTasksDone := make(chan struct{})
	go func() { defer close(ecsTasksDone); catalogEngine.RunECSTasks(healthContext) }()
	eksPodsDone := make(chan struct{})
	go func() { defer close(eksPodsDone); catalogEngine.RunEKSPods(healthContext) }()
	pcsJobsDone := make(chan struct{})
	go func() { defer close(pcsJobsDone); catalogEngine.RunPCSJobs(healthContext) }()
	mwaaDone := make(chan struct{})
	go func() { defer close(mwaaDone); catalogEngine.RunMWAA(healthContext) }()
	appRunnerDone := make(chan struct{})
	go func() { defer close(appRunnerDone); catalogEngine.RunAppRunnerDeployments(healthContext) }()
	lifecycleDone := make(chan struct{})
	go func() { defer close(lifecycleDone); catalogEngine.RunLifecyclePolicies(healthContext) }()
	s3LifecycleDone := make(chan struct{})
	go func() { defer close(s3LifecycleDone); gateway.S3.LifecycleLoop(healthContext, time.Minute) }()
	logsRetentionDone := make(chan struct{})
	go func() {
		defer close(logsRetentionDone)
		gateway.CloudWatchLogs.RetentionLoop(healthContext, time.Minute)
	}()
	sageMakerDone := make(chan struct{})
	go func() { defer close(sageMakerDone); catalogEngine.RunSageMaker(healthContext) }()
	discoveryDone := make(chan struct{})
	go func() { defer close(discoveryDone); catalogEngine.RunDiscoveryCollector(healthContext) }()
	portsDone := make(chan struct{})
	go func() { defer close(portsDone); catalogEngine.RunPorts(healthContext) }()
	mediaConvertDone := make(chan struct{})
	go func() { defer close(mediaConvertDone); catalogEngine.RunMediaConvert(healthContext) }()
	mediaLiveDone := make(chan struct{})
	go func() { defer close(mediaLiveDone); catalogEngine.RunMediaLive(healthContext) }()
	pipesDone := make(chan struct{})
	go func() {
		defer close(pipesDone)
		if catalogEngine != nil {
			catalogEngine.RunPipes(healthContext)
		}
	}()
	lakeDone := make(chan struct{})
	go func() { defer close(lakeDone); catalogEngine.RunSecurityLake(healthContext) }()
	networkSecurityDone := make(chan struct{})
	go func() { defer close(networkSecurityDone); catalogEngine.RunNetworkSecurityManager(healthContext) }()
	supplyChainDone := make(chan struct{})
	go func() { defer close(supplyChainDone); catalogEngine.RunSupplyChain(healthContext) }()
	scalingDone := make(chan struct{})
	go func() { defer close(scalingDone); applicationScaling.Run(healthContext) }()
	batchDone := make(chan struct{})
	go func() { defer close(batchDone); batch.Run(healthContext) }()
	dataflowDone := make(chan struct{})
	go func() { defer close(dataflowDone); dataflow.Run(healthContext) }()
	flowDone := make(chan struct{})
	go func() { defer close(flowDone); flow.run(healthContext) }()
	messagingDone := make(chan struct{})
	go func() { defer close(messagingDone); messaging.run(healthContext) }()
	var notificationsDone chan struct{}
	if notifications != nil {
		notificationsDone = make(chan struct{})
		go func() { defer close(notificationsDone); gateway.DeliverNotifications(healthContext) }()
	}
	var result http.Handler = handler
	if gateway.Commands != nil {
		result = &managedInventoryHandler{Handler: handler, commands: gateway.Commands}
	}
	return result, func() error {
		stopHealth()
		catalogEngine.CloseConnections()
		<-organizationsDone
		<-controlDone
		if firehoseDone != nil {
			<-firehoseDone
		}
		<-stacksDone
		<-schedulesDone
		<-iotRulesDone
		<-pipelineSourcesDone
		<-smsEventsDone
		<-awsBatchDone
		<-mainframeDone
		<-ecsTasksDone
		<-eksPodsDone
		<-pcsJobsDone
		<-mwaaDone
		<-appRunnerDone
		<-lifecycleDone
		<-s3LifecycleDone
		<-logsRetentionDone
		<-sageMakerDone
		<-discoveryDone
		<-portsDone
		<-mediaConvertDone
		<-mediaLiveDone
		<-pipesDone
		<-lakeDone
		<-networkSecurityDone
		<-supplyChainDone
		<-scalingDone
		<-batchDone
		<-dataflowDone
		<-flowDone
		<-messagingDone
		if notificationsDone != nil {
			<-notificationsDone
		}
		if options.closeInstances != nil {
			if err := options.closeInstances(); err != nil {
				<-healthDone
				return err
			}
		}
		return closeProviderState(healthDone, closeOwnedPostgres, lambdas.Close, appEngine.Close, store.Close)
	}, nil
}

// Uncertain PostgreSQL teardown retains SQLite and its ownership fence, but
// does not leave the independent Lambda and App Engine runtimes running.
func closeProviderState(healthDone <-chan struct{}, closeOwnedPostgres, closeLambda, closeAppEngine, closeStore func() error) error {
	var ownerErr error
	if closeOwnedPostgres != nil {
		ownerErr = closeOwnedPostgres()
	}
	runtimeErr := errors.Join(closeLambda(), closeAppEngine())
	<-healthDone
	if ownerErr != nil {
		return errors.Join(ownerErr, runtimeErr)
	}
	storeErr := closeStore()
	if runtimeErr != nil {
		return runtimeErr
	}
	return storeErr
}

// Only the authenticated Access wrapper advertises this local Console view.
// This is not an authorization grant: the unchanged native Route 53 handler
// still evaluates ListHostedZones and each selected zone operation separately.
func addNotificationRuleConsoleCapability(w http.ResponseWriter, r *http.Request, capabilities map[string]any) {
	_, trusted := provider.ActorFromContext(r.Context())
	capabilities["services"].(map[string]any)["codestar-notifications"] = map[string]any{
		"console":  w.Header().Get("X-Simulator-Authentication") == "required" && trusted && consoleScopeFromRequest(r) == nil,
		"protocol": "REST JSON", "operations": []string{"CreateNotificationRule", "DescribeNotificationRule", "ListNotificationRules", "UpdateNotificationRule", "DeleteNotificationRule"},
		"reference": "/_simulator/docs/codestar-notifications.html",
	}
}

func addRoute53ConsoleCapability(w http.ResponseWriter, r *http.Request, capabilities map[string]any) {
	if w.Header().Get("X-Simulator-Authentication") != "required" || consoleScopeFromRequest(r) != nil {
		return
	}
	if _, trusted := provider.ActorFromContext(r.Context()); !trusted {
		return
	}
	capabilities["services"].(map[string]any)["route53"].(map[string]any)["console"] = true
}

// Advertise network panes only in ordinary authenticated sessions.
// The native handler evaluates each EC2 action for the selected identity.
func addEC2NetworkReadbackCapabilities(w http.ResponseWriter, r *http.Request, capabilities map[string]any) {
	if w.Header().Get("X-Simulator-Authentication") != "required" || consoleScopeFromRequest(r) != nil {
		return
	}
	if _, trusted := provider.ActorFromContext(r.Context()); !trusted {
		return
	}
	ec2 := capabilities["services"].(map[string]any)["ec2"].(map[string]any)
	ec2["securityGroupReadback"] = "DescribeSecurityGroups"
	ec2["routeTableReadback"] = "DescribeRouteTables"
	ec2["routeTableLifecycle"] = []string{"DescribeRouteTables", "CreateRouteTable", "DeleteRouteTable"}
	ec2["routeTableAssociationLifecycle"] = []string{"DescribeRouteTables", "DescribeSubnets", "AssociateRouteTable", "DisassociateRouteTable"}
	ec2["routeTableAssociationReplacement"] = "ReplaceRouteTableAssociation"
	ec2["internetGatewayLifecycle"] = []string{"DescribeInternetGateways", "CreateInternetGateway", "DeleteInternetGateway", "AttachInternetGateway", "DetachInternetGateway"}
	ec2["internetGatewayPageLimit"] = aws.EC2InternetGatewayPageLimit
	ec2["defaultRouteLifecycle"] = []string{"DescribeRouteTables", "DescribeInternetGateways", "CreateRoute", "DeleteRoute"}
	ec2["ipv4RoutesPerTable"] = aws.EC2NativeIPv4RouteLimit
	ec2["subnetLifecycle"] = []string{"DescribeSubnets", "CreateSubnet", "DeleteSubnet", "ModifySubnetAttribute"}
	ec2["subnetTagMutationProfile"] = "single-native-subnet"
	ec2["internetGatewayTagMutationProfile"] = "single-native-internet-gateway"
	ec2["routeTableTagMutationProfile"] = "single-native-custom-route-table"
	ec2["securityGroupTagMutationProfile"] = "single-native-security-group"
	ec2["networkAclAssociationProfile"] = "single-native-ipv4-subnet-config-only"
}

// DNS is registered on every successfully composed instance at present.
// Discovery still requires the same trusted owner actor as the DNS engine and
// is unavailable for a scoped AWS console handoff. This grants no authority.
func addGCPDNSConsoleCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpDns"] = map[string]any{
		"console":    true,
		"api":        "dns.v1",
		"project":    cfg.GCPProject,
		"endpoint":   "/_simulator/providers/gcp/dns/v1/projects/" + cfg.GCPProject + "/managedZones",
		"operations": []string{"managedZones.list", "managedZones.create", "managedZones.get", "resourceRecordSets.list", "changes.create", "changes.list"},
	}
}

func addGCPTraceCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpTrace"] = map[string]any{
		"console":   true,
		"project":   cfg.GCPProject,
		"endpoint":  "/_simulator/providers/gcp/cloudtrace/v1",
		"methods":   []string{"patchTraces", "get", "list"},
		"views":     []string{"MINIMAL", "ROOTSPAN", "COMPLETE"},
		"reference": "/_simulator/docs/gcp-trace.html",
	}
}

// elbCapabilities describes the bounded Elastic Load Balancing v2 subset.
func elbCapabilities() map[string]any {
	return map[string]any{"operations": aws.ELBOperations, "protocol": "Query/XML 2015-12-01", "loadBalancerTypes": []string{"application", "network"}, "listenerProtocols": []string{"HTTP", "TCP"}, "targetTypes": []string{"lambda", "alb", "instance"}, "actions": []string{"forward", "fixed-response"}, "loadBalancerLimit": 50, "targetGroupLimit": 100, "listenersPerLoadBalancer": 10, "targetsPerTargetGroup": 1, "subnets": "2-3 native subnets (1-3 for a Network Load Balancer) in distinct Availability Zones with 1-5 explicit security groups (optional for a Network Load Balancer) in the same regional VPC; historical ALBs retain ID-only placement; a stack uses its own subnets and groups", "dataPlane": "/_elb/{region}/{name}/{port}/{path} behind host token authentication; responses are non-executing attachments", "healthChecks": "periodic local Lambda invocations, or requests to a local instance or to the Application Load Balancer behind a Network Load Balancer, for health-enabled target groups in use by a listener", "classicLoadBalancers": false, "tags": true, "console": true, "cloudFormation": true}
}
