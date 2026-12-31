package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/coderepo"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/delegation"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/datastudio"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/universalledger"
	"github.com/susumutomita/TenkaCloudSimulator/internal/rosa"
	"github.com/susumutomita/TenkaCloudSimulator/internal/server"
	"github.com/susumutomita/TenkaCloudSimulator/internal/vmwarecloud"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestprocess"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/probeclock"
)

func main() {
	// On Darwin a guest child runs under a private supervisor: this executable
	// re-entered by guestprocess. That mode never reaches the simulator below.
	guestprocess.RunSupervisorIfRequested()
	keepFilesPrivate()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil && err != flag.ErrHelp {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string, output io.Writer) (result error) {
	if len(args) != 0 && args[0] == "github-app" {
		return runGitHubApp(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == localSSOCommand {
		return runLocalSSO(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == localSAMLSetupCommand {
		return runLocalSAMLSetup(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == "entra-saml" {
		return runEntraSAML(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == "entra-graph" {
		return runEntraGraph(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == entraFixtureCommand {
		return runEntraVerificationFixture(ctx, args[1:], output)
	}
	if len(args) != 0 && args[0] == ec2NativeMainRepairCommand {
		return runEC2NativeMainRepair(ctx, args[1:], output)
	}
	flags := flag.NewFlagSet("simulator", flag.ContinueOnError)
	flags.SetOutput(output)
	listen := flags.String("listen", "127.0.0.1:4566", "HTTP listen address (console: /_simulator/console/)")
	profileDir := flags.String("aws-sdk-dir", "", "Create a temporary HTTPS loopback AWS SDK profile in a new private directory")
	ssmKeyFile := flags.String("ssm-key-file", "", "Enable Standard SecureString with a private local key file (created once, retain with state)")
	var routeFlags []string
	flags.Func("aws-route", "Route signed AWS SDK requests (service=tenka or service=aws-emulator, repeatable)", func(v string) error { routeFlags = append(routeFlags, v); return nil })
	delegationFile := ""
	flags.Func("aws-delegation-policy", "Cedar policy file that names the local owner of each AWS service, operation and optional route (replaces --aws-route and the default policy for --aws-emulator-dir)", func(v string) error {
		if v == "" || delegationFile != "" {
			return errors.New("expected one policy file")
		}
		delegationFile = v
		return nil
	})
	var layerArchives []string
	flags.Func("aws-lambda-layer", "Local zip file for a Lambda layer version the AWS Emulator lacks and --aws-support-dir cannot prepare (layer version ARN=path, repeatable; requires a policy that lets tenka provision AWS::Lambda::Function)", func(v string) error { layerArchives = append(layerArchives, v); return nil })
	var functionHosts []string
	flags.Func("aws-lambda-host", "Host that Lambda functions in the AWS Emulator may reach over HTTPS (host name=direct sends requests to the real host, host name=https://127.0.0.1:<port> to a local one; *=direct stands for every other public host; repeatable; requires a policy that lets tenka provision AWS::Lambda::Function)", func(v string) error { functionHosts = append(functionHosts, v); return nil })
	functionHostCA := flags.String("aws-lambda-host-ca", "", "PEM file with the CA certificates of the local addresses in --aws-lambda-host")
	var metadataCAs []string
	flags.Func("aws-saml-metadata-ca", "CA file that certifies the MetadataURL of a SAML provider on a numeric loopback address; it may appear after the start (repeatable; requires --aws-route cognito.federation=tenka or a policy that lets tenka expose cognito.federation)", func(v string) error { metadataCAs = append(metadataCAs, v); return nil })
	var provisionTypes []string
	printDelegation := flags.Bool("print-aws-delegation", false, "Print the owners resolved from --aws-delegation-policy, or from the default policy without one, and exit")
	printServices := flags.Bool("print-aws-catalog-services", false, "Print docs/aws-catalog-services.md, the table of the AWS catalog services and their implemented operations, and exit")
	disableFolding := flags.Bool("disable-stack-folding", false, "Leave constant expressions in large CloudFormation templates for AWS Emulator")
	emulatorDir := flags.String("aws-emulator-dir", "", "AWS Emulator private local port directory; without --aws-route and --aws-delegation-policy a default policy names the owners")
	supportDir := flags.String("aws-support-dir", "", "Private directory, kept from start to start, in which the simulator prepares what the AWS Emulator needs: public Lambda layers and container images from public packages, and the Systems Manager parameters and the Shield Advanced subscription that the operator sets (requires --aws-emulator-dir)")
	entraDir := flags.String("entra-directory", "", "Directory of a local Entra (entra-graph serve --directory): functions and container builds reach it as graph.microsoft.com and login.microsoftonline.com; it may appear after the start")
	childFD := flags.Int("codebuild-child-worker-fd", 0, "Second inherited worker socket for one level of IAM-authorized child builds")
	workerFD := flags.Int("codebuild-worker-fd", 0, "Inherited local stream socket for an isolated Node.js 24 worker on the native CodeBuild route")
	actions := make(aws.BuildActions)
	flags.Func("codebuild-allow-action", "Bounded SDK action available to the isolated worker, subject to its project role (repeatable)", actions.Allow)
	historyEnv := make(map[string]bool)
	flags.Func("codebuild-history-env", "Include a non-secret plaintext identifier override in build history (repeatable)", func(name string) error {
		if len(historyEnv) >= 16 || historyEnv[name] || !catalog.BuildApplicationVariable(name) {
			return errors.New("expected up to 16 distinct non-reserved CodeBuild identifier names")
		}
		historyEnv[name] = true
		return nil
	})
	buildOptions := registerBuildFlags(flags)
	var codeConnections []string
	flags.Func("code-connection", "Complete the handshake of the AWS CodeConnections connections to GitHub with one name (name=https://<host>[,<file with an access token>], repeatable; http for a loopback address only); pipelines and builds then read the repositories below this address with the git command", func(v string) error {
		codeConnections = append(codeConnections, v)
		return nil
	})
	var hostedZones []string
	flags.Func("hosted-zone", "Give the local account a public hosted zone of Amazon Route 53 with an ID that templates and requests already name (<hosted zone ID>=<domain name>, repeatable; requires --aws-emulator-dir)", func(v string) error {
		hostedZones = append(hostedZones, v)
		return nil
	})
	functionOptions := registerFunctionFlags(flags)
	clockFD := flags.Int("battle-clock-proof-fd", 0, "Managed Linux launcher private clock pipe (only 3)")
	battleRuntime := flags.String("battle-runtime-config", "", "Explicit private pinned Battle runtime configuration for Linux or macOS on amd64/arm64 (does not qualify Host clocks)")
	var rePostMembers []string
	flags.Func("repostspace-member", "Bind a participant=accessor-id to the local re:Post Private question board (repeatable)", func(v string) error { rePostMembers = append(rePostMembers, v); return nil })
	var orgMembers []string
	flags.Func("organizations-member", "Bind member email=exercise-principal for local Organizations reads (repeatable)", func(v string) error { orgMembers = append(orgMembers, v); return nil })
	statePath := flags.String("state", ":memory:", "SQLite state path; default is ephemeral memory")
	cognitoConfig := flags.Bool("cognito-local-federation-config", false, "Explicit signed local-only Cognito IdP and public client configuration (no sign-in)")
	firehoseDelivery := flags.Bool("firehose-s3-delivery", false, "Enable buffered DirectPut delivery to verified local S3 destinations")
	rdsTopology := flags.Bool("rds-private-postgres-topology", false, "Validate explicitly private standalone PostgreSQL metadata against native EC2 (does not enable a database by itself)")
	rdsOwned := flags.String("rds-owned-postgres-config", "", "Optional pinned private PostgreSQL provider configuration (Linux/amd64; incompatible with Battle; no endpoint)")
	remote := flags.Bool("allow-remote", false, "Allow binding beyond loopback; use only in an isolated trusted network")
	tokenFile := flags.String("token-file", "simulator-token", "Private local operator access-token file (created with mode 0600)")
	unsafe := flags.Bool("unsafe-no-auth", false, "Development-only: disable access tokens on numeric loopback")
	showToken := flags.Bool("show-token", false, "Display the operator token only on an interactive terminal with CI unset")
	billingRate := flags.Int64("ce-s3-microusd-per-byte-day", 0, "Synthetic micro-USD per observed local S3 byte per UTC day (1-1000000; 0 disables Cost Explorer observations)")
	devOpsGuruFile := flags.String("devopsguru-insights-file", "", "Operator-supplied JSON file of synthetic Amazon DevOps Guru insights, recommendations and events (not DevOps Guru analysis); without it the simulator has no insights")
	healthEventsFile := flags.String("health-events-file", "", "Operator-supplied JSON file of synthetic AWS Health events, event types and affected entities (not AWS events); without it the simulator has no events")
	trustedAdvisorFile := flags.String("trustedadvisor-data-file", "", "Operator-supplied JSON file of synthetic Trusted Advisor checks, recommendations and resources (not AWS findings), served beside the checks the simulator evaluates over its own resources")
	savingsPlansFile := flags.String("savingsplans-offerings-file", "", "Operator-supplied JSON file of synthetic Savings Plans offerings, rates and hourly usage (not AWS prices or bills); without it the simulator has no offerings and no utilization")
	launchWizardFile := flags.String("launchwizard-workloads-file", "", "Operator-supplied JSON file of local Launch Wizard workload definitions (not AWS content); without it the simulator has no workloads")
	controlCatalogFile := flags.String("controlcatalog-controls-file", "", "Operator-supplied JSON file of synthetic AWS Control Catalog controls (not AWS control definitions); without it the simulator has no controls")
	computeOptimizerFile := flags.String("compute-optimizer-recommendations-file", "", "Operator-supplied JSON file of synthetic Compute Optimizer EC2 instance recommendations and utilization samples (not AWS findings); without it the simulator has no recommendations")
	codeCatalystFile := flags.String("codecatalyst-fixture", "", "Import existing CodeCatalyst spaces, projects and workflow metadata once per team database from local JSON")
	artifactFile := flags.String("artifact-documents-file", "", "Operator-supplied JSON file of synthetic AWS Artifact reports, their documents and customer agreements (not AWS documents); without it the simulator has none")
	groundStationFile := flags.String("ground-station-data-file", "", "Operator-supplied JSON file of synthetic AWS Ground Station satellites and ground stations (no antenna or satellite exists); without it the simulator has none")
	interconnectFile := flags.String("interconnect-environments-file", "", "Operator-supplied JSON file of synthetic AWS Interconnect environments (not AWS or partner locations; no partner is contacted); without it the simulator has none")
	inferenceGamesFile := flags.String("elemental-inference-fixtures-file", "", "Operator-supplied JSON file of synthetic sports games for AWS Elemental Inference (not data of a sports provider); without it a search finds no game")
	inspectorFile := flags.String("inspector-vulnerability-file", "", "Operator-supplied JSON file of vulnerabilities and affected Python package versions that Amazon Inspector compares with the simulator's Lambda functions (not the AWS vulnerability database); without it nothing is found")
	continuumFile := flags.String("continuum-package-file", "", "Operator-supplied JSON file of vulnerabilities, their ratings and affected packages for AWS Continuum package decisions (not data of AWS or CISA); without it no package has any information")
	chatbotWorkspacesFile := flags.String("chatbot-workspaces-file", "", "Operator-supplied JSON file of synthetic Slack workspaces and Microsoft Teams teams for AWS Chatbot channel configurations (nothing is contacted); without it none is authorized")
	appFabricFile := flags.String("appfabric-tenants-file", "", "Operator-supplied JSON file of synthetic application tenants and their audit records for AWS AppFabric (not data of a real application); without it no app authorization can be connected")
	discoveryService := ""
	flags.Func("discovery-cloud-map-service", "ID of one existing AWS Cloud Map HTTP service in us-east-1 of this state database; its registered instances are what the Application Discovery Service exercise collector collects (not the AWS Discovery Agent); without it no collector runs", func(v string) error {
		if v == "" || discoveryService != "" {
			return errors.New("expected one Cloud Map service ID")
		}
		discoveryService = v
		return nil
	})
	defaults := server.DefaultCloudStorageConfig()
	gcpProject := flags.String("gcp-project", defaults.GCPProject, "Configured Google Cloud project ID for this local database")
	gcpNumber := flags.String("gcp-project-number", defaults.GCPProjectNumber, "Configured Google Cloud project number for this local database")
	telcoEnable := flags.Bool("enable-telco-automation", false, "Enable local Google Cloud Telco Automation blueprint review for the configured project")
	lmEnable := flags.Bool("enable-license-manager", false, "Persistently enroll this local project in License Manager")
	var lmProducts []string
	flags.Func("license-manager-product", "Enroll an additional local product ID with --enable-license-manager", func(id string) error { lmProducts = append(lmProducts, id); return nil })
	firebaseStorage := flags.Bool("enable-firebase-storage", false, "Persistently register this local project for Cloud Storage for Firebase, so that its owner can link existing Cloud Storage buckets")
	dataStudioFile := flags.String("data-studio-assets-file", "", "Operator-supplied JSON file of one Data Studio user and synthetic reports and data sources (not real assets); assets that the database does not have yet are added, and without a file it keeps those it has")
	ledgerKeyFile := flags.String("universal-ledger-operator-key-file", "", "PEM file with the public P-256 key of the first platform operator; creates the local Universal Ledger of this database (no network of Google), which later starts keep without the flag")
	cloudOwner := flags.String("cloud-storage-owner", "simulator-admin", "Trusted exercise owner of the local GCP project and Azure account (not an AWS IAM grant)")
	rosaOwner := flags.String("rosa-owner", "", "Local owner of ROSA cluster settings. No OpenShift provisioning. Disabled when empty.")
	vmwareOwner := flags.String("vmware-cloud-owner", "", "Exercise identity that owns the local VMware Cloud on AWS organization (configuration only: no vSphere runs); empty leaves the provider out")
	sakuraOptions, err := registerSakuraFlags(flags)
	if err != nil {
		return err
	}
	bedrockOptions, err := registerBedrockFlags(flags)
	if err != nil {
		return err
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if *printServices {
		return catalog.WriteServiceTable(output)
	}
	if err := checkHandedOver(); err != nil {
		return err
	}
	if len(routeFlags) != 0 && (delegationFile != "" || *printDelegation) {
		return errors.New("--aws-route cannot be combined with --aws-delegation-policy or --print-aws-delegation")
	}
	if delegationFile != "" || *printDelegation || *emulatorDir != "" && len(routeFlags) == 0 {
		var policy *delegation.Policy
		if delegationFile != "" {
			policy, err = aws.LoadDelegation(delegationFile)
		} else {
			policy, err = aws.DefaultDelegation(*profileDir != "" && *statePath == ":memory:")
		}
		if err != nil {
			return err
		}
		if routeFlags, err = aws.DelegationRoutes(policy); err != nil {
			return err
		}
		if provisionTypes, err = aws.DelegationTypes(policy); err != nil {
			return err
		}
		if *printDelegation {
			if err := aws.CheckServiceRoutes(routeFlags); err != nil {
				return err
			}
			return aws.WriteDelegation(output, policy)
		}
	}
	completed := false
	if delegationFile == "" && len(provisionTypes) == 0 && *emulatorDir != "" && *profileDir != "" && *statePath == ":memory:" {
		if routeFlags, provisionTypes, completed, err = aws.CompleteRoutes(routeFlags, true); err != nil {
			return err
		}
	}
	if *rdsOwned != "" && *battleRuntime != "" {
		return errors.New("--rds-owned-postgres-config cannot be combined with --battle-runtime-config")
	}
	if *rdsOwned != "" && discoveryService != "" {
		return errors.New("--rds-owned-postgres-config cannot be combined with --discovery-cloud-map-service: it serves no AWS catalog")
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(*cloudOwner) {
		return fmt.Errorf("--cloud-storage-owner must contain 1–64 ASCII letters, digits, underscores or hyphens")
	}
	if *rosaOwner != "" && (*unsafe || !rosa.ValidOwner(*rosaOwner)) {
		return errors.New("--rosa-owner requires authentication and 1–64 ASCII letters, digits, underscores or hyphens")
	}
	if *vmwareOwner != "" && (*unsafe || !vmwarecloud.ValidOwner(*vmwareOwner)) {
		return errors.New("--vmware-cloud-owner must contain 1–64 ASCII letters, digits, underscores or hyphens, and needs authentication")
	}
	cloudConfig := defaults
	cloudConfig.GCPProject = *gcpProject
	cloudConfig.GCPProjectNumber = *gcpNumber
	cloudConfig.EnableLicenseManager = *lmEnable
	cloudConfig.EnableTelcoAutomation = *telcoEnable
	cloudConfig.LicenseProducts = lmProducts
	cloudConfig.EnableFirebaseStorage = *firebaseStorage
	if *dataStudioFile != "" {
		if cloudConfig.DataStudioAssets, err = datastudio.LoadAssets(*dataStudioFile); err != nil {
			return err
		}
	}
	if *ledgerKeyFile != "" {
		if cloudConfig.UniversalLedgerKey, err = universalledger.LoadOperatorKey(*ledgerKeyFile); err != nil {
			return err
		}
	}
	cloudConfig.GCPOwner = *cloudOwner
	cloudConfig.AzureOwner = *cloudOwner
	cloudConfig.Stop = ctx // Its end begins the shutdown below, which waits for open requests.
	sakuraScope, err := validateSakuraFlags(*sakuraOptions, *unsafe)
	if err != nil {
		return err
	}
	bedrockRuntime, err := validateBedrockFlags(*bedrockOptions, *unsafe)
	if err != nil {
		return err
	}
	if bedrockRuntime != nil {
		defer bedrockRuntime.Close()
	}
	var devOpsGuru *catalog.DevOpsGuruInsights
	if *devOpsGuruFile != "" {
		if devOpsGuru, err = catalog.LoadDevOpsGuruInsights(*devOpsGuruFile); err != nil {
			return err
		}
	}
	var healthEvents *catalog.HealthEventsCatalog
	if *healthEventsFile != "" {
		if healthEvents, err = catalog.LoadHealthEventsCatalog(*healthEventsFile); err != nil {
			return err
		}
		if err = healthEvents.RequireRegions(aws.Regions); err != nil {
			return err
		}
	}
	var savingsPlans *catalog.SavingsPlansCatalog
	if *savingsPlansFile != "" {
		if savingsPlans, err = catalog.LoadSavingsPlansCatalog(*savingsPlansFile); err != nil {
			return err
		}
	}
	if (len(routeFlags) > 0 || *emulatorDir != "") && (*unsafe || *remote || *battleRuntime != "") {
		return fmt.Errorf("AWS service routing requires authenticated standalone loopback")
	}
	for _, route := range routeFlags {
		if route == "cloudfront.viewers=aws-emulator" && (*profileDir == "" || *statePath != ":memory:") {
			return errors.New("local CloudFront viewers require an ephemeral simulator with --aws-sdk-dir")
		}
		if route == "cloudformation.resources=tenka" && *statePath != ":memory:" {
			return fmt.Errorf("delegated CloudFormation extensions require an ephemeral simulator")
		}
	}
	routes, err := aws.NewServiceRoutes(routeFlags, *emulatorDir)
	if err != nil {
		return err
	}
	chosen := companion{emulatorDir: *emulatorDir, profileDir: *profileDir, buildable: routes.BuildsInContainers(), runnable: routes.HasFunctionImages(), worker: *workerFD != 0,
		support: supportDir, entra: entraDir, builds: buildOptions, functions: functionOptions, hosts: &functionHosts}
	flags.Visit(func(f *flag.Flag) { chosen.privilege = chosen.privilege || f.Name == "build-privileged" })
	if completed {
		chosen.choose(ctx, output)
		if slices.Contains(functionHosts, "*=direct") {
			routes.LetBrowserOut()
		}
		routes.KeepStaticAddresses()
		routes.ReportProgress(output)
		routes.LinkInvitedUsers(func(l cognitoidp.Link) {
			fmt.Fprintf(output, "The user pool %s now links the sign-in of the provider %s to the invited user %s. In AWS, an administrator does this with AdminLinkProviderForUser.\n", l.Pool, l.Provider, l.User)
		})
	}
	if *supportDir != "" {
		if *profileDir == "" && (buildOptions.Engine != "" || functionOptions.Engine != "") {
			// Say so before an image takes minutes to build.
			return errors.New("--build-engine and --aws-lambda-engine require --aws-sdk-dir")
		}
		support, err := aws.OpenSupport(*supportDir)
		if err != nil {
			return err
		}
		defer support.Close()
		if completed {
			if err := support.Accompany(); err != nil {
				return err
			}
			fmt.Fprintln(output, "The local account has a Shield Advanced subscription, for stacks that require one.")
		}
		if err := routes.UseSupport(support); err != nil {
			return err
		}
		buildOptions.Build = support.BuildImages(ctx, output)
		functionOptions.Build = buildOptions.Build
	}
	if routes != nil {
		defer routes.Close() // before the support directory
	}
	if err := routes.ConfigureProvisioning(provisionTypes, layerArchives); err != nil {
		return err
	}
	if *disableFolding {
		routes.DisableStackFolding()
	}
	if err := routes.UseHostedZones(hostedZones); err != nil {
		return err
	}
	if err := routes.SelectFunctionHosts(functionHosts, *functionHostCA); err != nil {
		return err
	}
	if err := routes.ConfigureFederation(metadataCAs); err != nil {
		return err
	}
	if *entraDir != "" {
		if err := routes.UseEntraDirectory(*entraDir, buildOptions.Engine != ""); err != nil {
			return err
		}
	}
	if directory, private := chosen.neighbourhood(); completed && private {
		routes.UseNeighbours(directory)
	}
	if err := routes.RestorePools(); err != nil {
		return err
	}
	var launchWizard *catalog.LaunchWizardCatalog
	if *launchWizardFile != "" {
		if launchWizard, err = catalog.LoadLaunchWizardCatalog(*launchWizardFile); err != nil {
			return err
		}
	}
	var controlCatalog *catalog.ControlCatalog
	if *controlCatalogFile != "" {
		if controlCatalog, err = catalog.LoadControlCatalog(*controlCatalogFile); err != nil {
			return err
		}
	}
	var trustedAdvisor *catalog.TrustedAdvisorData
	if *trustedAdvisorFile != "" {
		if trustedAdvisor, err = catalog.LoadTrustedAdvisorData(*trustedAdvisorFile); err != nil {
			return err
		}
	}
	var computeOptimizer *catalog.ComputeOptimizerFixture
	if *computeOptimizerFile != "" {
		if computeOptimizer, err = catalog.LoadComputeOptimizerFixture(*computeOptimizerFile); err != nil {
			return err
		}
	}
	var codeCatalyst *codecatalyst.Fixture
	if *codeCatalystFile != "" {
		if codeCatalyst, err = aws.LoadCodeCatalystFixture(*codeCatalystFile); err != nil {
			return err
		}
	}
	var artifactDocuments *catalog.ArtifactCatalog
	if *artifactFile != "" {
		if artifactDocuments, err = catalog.LoadArtifactCatalog(*artifactFile); err != nil {
			return err
		}
	}
	var groundStation *catalog.GroundStationData
	if *groundStationFile != "" {
		if groundStation, err = catalog.LoadGroundStationData(*groundStationFile); err != nil {
			return err
		}
	}
	var interconnectEnvironments *catalog.InterconnectEnvironments
	if *interconnectFile != "" {
		if interconnectEnvironments, err = catalog.LoadInterconnectEnvironments(*interconnectFile); err != nil {
			return err
		}
	}
	var inferenceGames *catalog.ElementalInferenceGames
	if *inferenceGamesFile != "" {
		if inferenceGames, err = catalog.LoadElementalInferenceGames(*inferenceGamesFile); err != nil {
			return err
		}
	}
	var inspectorVulnerabilities *catalog.InspectorVulnerabilities
	if *inspectorFile != "" {
		if inspectorVulnerabilities, err = catalog.LoadInspectorVulnerabilities(*inspectorFile); err != nil {
			return err
		}
	}
	var continuumPackages *catalog.ContinuumPackages
	if *continuumFile != "" {
		if continuumPackages, err = catalog.LoadContinuumPackages(*continuumFile); err != nil {
			return err
		}
	}
	var chatbotWorkspaces catalog.ChatbotWorkspaces
	if *chatbotWorkspacesFile != "" {
		if chatbotWorkspaces, err = catalog.LoadChatbotWorkspaces(*chatbotWorkspacesFile); err != nil {
			return err
		}
	}
	var appFabric *catalog.AppFabricTenants
	if *appFabricFile != "" {
		if appFabric, err = catalog.LoadAppFabricTenants(*appFabricFile); err != nil {
			return err
		}
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if (*ssmKeyFile != "" || *profileDir != "") && (*remote || *unsafe || host != "127.0.0.1" || *battleRuntime != "" || *showToken) {
		return errors.New("private AWS SDK and SSM options require authenticated standalone 127.0.0.1 without token display")
	}
	if *cognitoConfig && (*remote || *unsafe || ip == nil || !ip.IsLoopback()) {
		return errors.New("--cognito-local-federation-config requires authenticated numeric loopback")
	}
	if err := validateSakuraServerConsole(sakuraOptions.serverConsole, sakuraScope, *unsafe, *remote, ip); err != nil {
		return err
	}
	if !*remote && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("non-loopback binding requires --allow-remote; use a trusted authenticated host proxy")
	}
	if *unsafe && *showToken {
		return fmt.Errorf("--show-token requires authentication; it cannot be combined with --unsafe-no-auth")
	}
	if *unsafe && *remote {
		return fmt.Errorf("--unsafe-no-auth cannot be combined with --allow-remote")
	}
	if *rdsTopology && (*unsafe || *remote) {
		return fmt.Errorf("--rds-private-postgres-topology requires authenticated numeric loopback")
	}
	if *battleRuntime != "" && (*unsafe || *remote) {
		return fmt.Errorf("Battle runtime requires authenticated numeric loopback")
	}
	if *battleRuntime != "" {
		if err := validateBattlePlatform(); err != nil {
			return err
		}
	}
	options := server.ProviderConfig{AWSRoutes: routes, OrganizationsMembers: orgMembers, RePostMembers: rePostMembers, CostExplorerMicrosPerByteDay: *billingRate, SavingsPlans: savingsPlans, DevOpsGuru: devOpsGuru, AppFabric: appFabric, CodeCatalyst: codeCatalyst, Artifact: artifactDocuments, GroundStation: groundStation, ComputeOptimizer: computeOptimizer, TrustedAdvisor: trustedAdvisor, HealthEvents: healthEvents, LaunchWizard: launchWizard, ControlCatalog: controlCatalog, FirehoseS3Delivery: *firehoseDelivery, CloudStorage: cloudConfig, SakuraDisks: sakuraScope, SakuraServerConsole: sakuraOptions.serverConsole,
		BedrockRuntime: bedrockRuntime, RDSPrivatePostgresTopology: *rdsTopology,
		CognitoLocalFederationConfig: *cognitoConfig}
	options.ChatbotWorkspaces = chatbotWorkspaces
	options.InspectorVulnerabilities = inspectorVulnerabilities
	options.ContinuumPackages = continuumPackages
	options.Interconnect = interconnectEnvironments
	options.ElementalInference = inferenceGames
	options.ROSAOwner = *rosaOwner
	options.VMwareCloudOwner = *vmwareOwner
	options.DiscoveryCloudMapService = discoveryService
	if *ssmKeyFile != "" {
		options.SSMKey, err = loadSSMKey(*ssmKeyFile, *tokenFile, *statePath)
		if err != nil {
			return err
		}
	}
	if *childFD != 0 && (*childFD < 3 || *childFD > 1023 || *childFD == *workerFD) {
		return errors.New("child builds require a distinct inherited worker socket")
	}
	if *workerFD == 0 && (len(historyEnv) != 0 || len(actions) != 0 || *childFD != 0) {
		return errors.New("CodeBuild worker options require an isolated worker")
	}
	if err := routes.CheckBuildActions(actions, *childFD != 0); err != nil {
		return err
	}
	containers, err := aws.NewContainerBuilds(*buildOptions, routes)
	if err != nil {
		return err
	}
	if containers != nil && (*workerFD != 0 || *profileDir == "") {
		return errors.New("--build-engine requires --aws-sdk-dir and replaces --codebuild-worker-fd")
	}
	options.ContainerBuilds = containers
	if options.CodeRepositories, err = coderepo.New(codeConnections); err != nil {
		return err
	}
	functions, err := aws.NewFunctionContainers(*functionOptions, routes)
	if err != nil {
		return err
	}
	if functions != nil && *profileDir == "" {
		return errors.New("--aws-lambda-engine requires --aws-sdk-dir")
	}
	if *workerFD != 0 {
		if *workerFD < 3 || *workerFD > 1023 || *remote || *unsafe || *battleRuntime != "" || *clockFD != 0 || routes.CodeBuildSource() == nil {
			return errors.New("isolated worker requires authenticated local CodeBuild and IAM routes")
		}
		file := os.NewFile(uintptr(*workerFD), "codebuild-worker")
		if file == nil {
			return errors.New("unavailable CodeBuild worker descriptor")
		}
		worker, e := aws.NewBuildWorker(file)
		_ = file.Close()
		if e != nil {
			return e
		}
		defer worker.Close()
		if *childFD != 0 {
			childFile := os.NewFile(uintptr(*childFD), "codebuild-child-worker")
			if childFile == nil {
				return errors.New("unavailable CodeBuild child worker descriptor")
			}
			child, err := aws.NewBuildWorker(childFile)
			_ = childFile.Close()
			if err != nil {
				return err
			}
			defer child.Close()
			worker.SetChild(child)
		}
		worker.Actions, worker.HistoryEnv = actions, historyEnv
		options.BuildWorker = worker
	}
	options, err = configureOwnedPostgres(options, *rdsOwned, *statePath, ip, *unsafe, *remote)
	if err != nil {
		return err
	}
	var ownedClock *probeclock.Clock
	if *clockFD != 0 {
		if *clockFD != 3 || *battleRuntime == "" || *remote || *unsafe {
			return errors.New("invalid owned clock launch")
		}
		// The pinned executable descriptor is not a guest capability. Close it before
		// bootstrap or any provider can create a guest child.
		if err := probeclock.CloseInheritedExecutable(); err != nil {
			return errors.New("owned executable descriptor close uncertain")
		}
		ownedClock, err = probeclock.BootstrapInherited()
		if err != nil {
			return err
		}
	}
	// A lost reader of the output or the log must not end the server before it
	// removes the private SDK profile.
	defer reportBrokenPipes()()
	l, err := listenApart(*listen, *emulatorDir != "")
	if err != nil {
		return err
	}
	var handler http.Handler
	var closeState func() error
	if *battleRuntime != "" {
		options.InstanceAPI = new(aws.InstanceAPI)
		handler, closeState, err = newBattleServer(ctx, *battleRuntime, "http://"+l.Addr().String(), *statePath, options, ownedClock)
	} else if !*unsafe && !*remote {
		if options.LocalPorts, err = catalog.NewLocalPorts(); err != nil {
			_ = l.Close()
			return err
		}
		handler, closeState, err = server.NewAuthenticatedStandaloneOnListener(*statePath, options, l.Addr())
	} else {
		handler, closeState, err = server.NewWithProviders(*statePath, options)
	}
	if err != nil {
		_ = l.Close()
		return err
	}
	defer func() { result = errors.Join(result, closeState()) }()
	defer containers.Close()
	defer functions.Close()
	scheme := "http"
	var start strings.Builder
	if computeOptimizer != nil {
		fmt.Fprintln(&start, computeOptimizer.Summary())
	}
	if appFabric != nil {
		fmt.Fprintln(&start, appFabric.Summary())
	}
	if !*unsafe {
		token, err := operatorToken(*tokenFile)
		if err != nil {
			_ = l.Close()
			return err
		}
		access, err := server.NewAccessWithRoutes(handler, token, *remote, routes)
		if err != nil {
			_ = l.Close()
			return err
		}
		access.VMwareCloud = *vmwareOwner != ""
		handler = access
		options.LocalPorts.Admit(access.PortIdentities())
		access.ServeInstances(options.InstanceAPI)
		routes.ServeOwned(handler, token)
		if *profileDir != "" {
			wrapped, cleanup, err := localSDKListener(l, *profileDir, token, routes)
			if err != nil {
				_ = l.Close()
				return err
			}
			defer func() { result = errors.Join(result, cleanup()) }()
			l = wrapped
			scheme = "https"
			if err := attachContainers(containers, functions, l.Addr().String(), *profileDir); err != nil {
				_ = l.Close()
				return err
			}
		}
		fmt.Fprintf(&start, "Operator token file: %s (never share with participants)\n", *tokenFile)
		if *showToken && interactiveTokenOutput(output) {
			fmt.Fprintf(&start, "Operator access token: %s\n", token)
		} else {
			fmt.Fprintln(&start, "Sign in using the operator token saved in that file.")
		}
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	if bedrockRuntime != nil {
		// Cancel bounded local generations as soon as shutdown begins.
		srv.RegisterOnShutdown(bedrockRuntime.Close)
	}
	fmt.Fprintf(&start, "TenkaCloud Simulator · independent local simulation\nConsole %s://%s/_simulator/console/\nAWS simulation endpoint %s://%s\n", scheme, l.Addr(), scheme, l.Addr())
	if bedrockRuntime != nil {
		if n := len(bedrockRuntime.ModelIDs()); n > 0 {
			fmt.Fprintf(&start, "Bedrock Runtime: local %s backend, %d mapped model(s); no cloud or synthetic fallback\n", bedrockRuntime.BackendName(), n)
		}
		if n := len(bedrockRuntime.ClaudeModelIDs()); n > 0 {
			fmt.Fprintf(&start, "Claude Platform on AWS: a local %s model, not Claude, answers for %d mapped model ID(s)\n", bedrockRuntime.BackendName(), n)
		}
	}
	// The listener already accepts connections; they wait for Serve.
	if _, err := io.WriteString(output, start.String()); err != nil {
		return errors.Join(fmt.Errorf("could not print the console and endpoint addresses: %w", err), l.Close())
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	select {
	case err := <-done:
		if err != http.ErrServerClosed {
			return err
		}
		return nil
	case <-ctx.Done():
		// Shutdown waits up to six seconds for a connection that has sent no
		// request yet, such as a spare one of a browser. That is not an error.
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func operatorToken(path string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		data := make([]byte, 32)
		_, _ = rand.Read(data)
		token := hex.EncodeToString(data)
		file, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return "", e
		}
		_, e = file.WriteString(token + "\n")
		closeErr := file.Close()
		if e != nil {
			return "", e
		}
		return token, closeErr
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 512 || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("token file must be a regular private file (0600) of at most 512 bytes")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 || len(token) > 256 {
		return "", fmt.Errorf("invalid operator token file length")
	}
	return token, nil
}
