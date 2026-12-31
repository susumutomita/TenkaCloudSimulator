package server

import (
	"database/sql"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/coderepo"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/apprun"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/iaas"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/objectstorage"
	"net"
	"net/http"
)

// ProviderConfig preserves the existing cloud storage configuration and enables
// Sakura IaaS metadata only with an explicit nonnil, fully specified scope.
type ProviderConfig struct {
	SSMKey      []byte
	BuildWorker *aws.BuildWorker
	// ContainerBuilds runs every CodeBuild build in a local container; nil means none.
	ContainerBuilds *aws.ContainerBuilds
	// CodeRepositories reads the repositories of connections to a Git provider;
	// nil means none.
	CodeRepositories     *coderepo.Repositories
	AWSRoutes            *aws.ServiceRoutes
	OrganizationsMembers []string
	// RePostMembers enables the local participant question board only for mapped users.
	RePostMembers []string

	// CostExplorerMicrosPerByteDay enables locally priced S3 observations on native CUR delivery.
	CostExplorerMicrosPerByteDay int64

	// SavingsPlans is the validated operator-supplied synthetic offerings file; nil means none.
	SavingsPlans *catalog.SavingsPlansCatalog
	// CodeCatalyst imports existing spaces and workflow metadata once.
	CodeCatalyst *codecatalyst.Fixture
	// Artifact is the validated operator-supplied synthetic Artifact documents file; nil means none.
	Artifact *catalog.ArtifactCatalog
	// GroundStation is the validated operator-supplied synthetic satellites and ground stations file; nil means none.
	GroundStation *catalog.GroundStationData
	// Interconnect is the validated operator-supplied synthetic AWS Interconnect environments file; nil means none.
	Interconnect *catalog.InterconnectEnvironments
	// ElementalInference is the validated operator-supplied synthetic games file of AWS Elemental Inference; nil means none.
	ElementalInference *catalog.ElementalInferenceGames
	// InspectorVulnerabilities is the validated operator-supplied vulnerability file of Amazon Inspector scans; nil means none.
	InspectorVulnerabilities *catalog.InspectorVulnerabilities
	// ContinuumPackages is the validated operator-supplied package information file of AWS Continuum; nil means none.
	ContinuumPackages *catalog.ContinuumPackages
	// AppFabric is the validated operator-supplied synthetic application tenants file; nil means none.
	AppFabric *catalog.AppFabricTenants
	// DevOpsGuru is the validated operator-supplied synthetic insights file; nil means none.
	DevOpsGuru *catalog.DevOpsGuruInsights

	// LaunchWizard is the validated operator-supplied workload definitions file; nil means none.
	LaunchWizard *catalog.LaunchWizardCatalog
	// ControlCatalog is the validated operator-supplied synthetic Control Catalog file; nil means none.
	ControlCatalog *catalog.ControlCatalog
	// HealthEvents is the validated operator-supplied synthetic AWS Health events file; nil means none.
	HealthEvents *catalog.HealthEventsCatalog
	// TrustedAdvisor is the validated operator-supplied synthetic data file; nil means none.
	TrustedAdvisor *catalog.TrustedAdvisorData
	// ComputeOptimizer is the validated operator-supplied synthetic recommendations file; nil means none.
	ComputeOptimizer *catalog.ComputeOptimizerFixture
	// ChatbotWorkspaces is the validated operator-declared synthetic Slack workspaces and Microsoft Teams teams file.
	ChatbotWorkspaces catalog.ChatbotWorkspaces

	// DiscoveryCloudMapService is the ID of the Cloud Map HTTP service that the
	// Application Discovery exercise collector watches; empty runs none.
	DiscoveryCloudMapService string

	// LocalPorts opens TCP ports on 127.0.0.1 for the protocols that are not
	// HTTP, once its owner admits the identities; nil opens none.
	LocalPorts *catalog.LocalPorts

	// InstanceAPI gives virtual machines the credentials of their role and the
	// AWS API, once its owner admits them; nil gives neither.
	InstanceAPI *aws.InstanceAPI

	FirehoseS3Delivery bool
	configureInstances func(*sql.DB, *aws.StackStore) error
	closeInstances     func() error
	battleCapabilities http.Handler
	terminalSessions   http.Handler
	cloudShell         *cloudShellHandler
	commandAPI         func() *aws.SSMCommandAPI
	CloudStorage       CloudStorageConfig
	SakuraDisks        *sakura.Config
	ROSAOwner          string // Explicit owner of local ROSA settings. Empty disables the provider.
	// VMwareCloudOwner is the exercise identity that owns the organization of
	// VMware Cloud on AWS; empty leaves the provider out.
	VMwareCloudOwner string
	// SakuraServerConsole is an opt-in read-only presentation switch. Only bind authenticated numeric loopback when enabled.
	SakuraServerConsole bool
	// CognitoLocalFederationConfig admits only direct, signed loopback
	// configuration. It does not enable a sign-in surface.
	CognitoLocalFederationConfig bool
	// RDSPrivatePostgresTopology enables native private-network validation of
	// qualifying RDS metadata writes, not database execution or a listener.
	RDSPrivatePostgresTopology bool
	ownedPostgres              *ownedPostgresOperator
	// BedrockRuntime is the trusted, operator-built local inference adapter.
	// nil keeps Bedrock Runtime inference disabled with explicit errors. The
	// caller owns it and closes it; closing the composition does not.
	BedrockRuntime *aws.BedrockRuntime

	// Private presentation-only discovery from the trusted Battle constructor.
	instanceStackLaunchConfigured func() (string, bool)
}

func DefaultProviderConfig() ProviderConfig {
	return ProviderConfig{CloudStorage: DefaultCloudStorageConfig()}
}
func validatedSakuraScope(scope *sakura.Config) (*sakura.Config, error) {
	if scope == nil {
		return nil, nil
	}
	copy := *scope
	if err := sakura.ValidateConfig(copy); err != nil {
		return nil, err
	}
	return &copy, nil
}
func addSakuraCapabilities(base map[string]any, scope *sakura.Config, serverConsole, ownerConsole bool) map[string]any {
	if scope == nil {
		return base
	}
	base["sakura"] = map[string]any{
		"service": "IaaS Disk configuration", "apiVersion": "1.1",
		"endpoint":             "/_simulator/providers/sakura/cloud/zone/" + scope.Zone + "/api/cloud/1.1/disk",
		"operations":           []string{"GET /disk", "POST /disk", "GET /disk/{id}", "PUT /disk/{id}", "DELETE /disk/{id}"},
		"authorization":        "Explicit local configured owner through authenticated typed context; not Sakura IAM",
		"storage":              "SQLite configuration metadata only; no block device or VM",
		"availabilityReported": false, "console": true, "sdkVerified": false,
		"limits":      map[string]any{"activeDisks": 100, "sizeMB": 20480, "planID": 4, "connection": "virtio", "requestBytes": 65536, "queryBytes": 8192},
		"unsupported": []string{"VM/boot/block I/O", "copies/snapshots/archives", "encryption/KMS", "placement except neutral empty markers", "disk resize/config/monitor", "Sakura IAM/real credentials", "SDK verification"},
	}
	// A separate read surface lets a Server view discover the native endpoint
	// without treating the legacy Sakura Disk capability as a Server contract.
	base["sakuraServer"] = map[string]any{
		"service":              "IaaS Server configuration",
		"apiVersion":           "1.1",
		"zone":                 scope.Zone,
		"endpoint":             "/_simulator/providers/sakura/cloud/zone/" + scope.Zone + "/api/cloud/1.1/server",
		"operations":           []string{"GET /server", "GET /server/{id}"},
		"authorization":        "Explicit local configured owner through authenticated typed context; fixed local Basic marker is not authentication",
		"storage":              "SQLite configuration metadata only; no VM",
		"availabilityReported": false,
		"console":              serverConsole && ownerConsole,
		"sdkVerified":          false,
	}
	base["sakuraNetwork"] = map[string]any{
		"service": "IaaS network and shared resource configuration", "apiVersion": "1.1", "zone": scope.Zone,
		"endpoint":      sakuraNetworkEndpoint(scope),
		"console":       ownerConsole,
		"resources":     []string{"switch", "interface", "packetfilter", "bridge", "note", "icon", "sshkey"},
		"authorization": "Explicit local configured owner through authenticated typed context; not Sakura IAM",
		"storage":       "SQLite configuration metadata only; no packet, filter or script runs",
		"unsupported":   []string{"traffic and monitoring", "routers and global addresses", "appliances", "archives and ISO images", "SSH key generation"},
	}
	base["sakuraDirectory"] = map[string]any{
		"service": "IaaS regions, zones and configuration plans", "apiVersion": "1.1", "zone": scope.Zone,
		"endpoint":             "/_simulator/providers/sakura/cloud/zone/" + scope.Zone + "/api/cloud/1.1",
		"operations":           iaas.DirectoryOperations(),
		"authorization":        "Configured local owner only",
		"availabilityReported": false,
	}
	base["sakuraObjectStorage"] = map[string]any{
		"service":       "Object Storage",
		"endpoint":      "/_simulator/providers/sakura" + objectstorage.ManagementPath,
		"dataEndpoints": objectstorage.DataPaths("/_simulator/providers/sakura"),
		"authorization": "The configured owner, and an access key of the simulator for the data API; not Sakura IAM",
		"storage":       "SQLite rows of at most 64 MiB in all; no real storage site",
		"console":       ownerConsole,
	}
	base["sakuraAppRun"] = map[string]any{
		"service":       "AppRun (shared) configuration",
		"endpoint":      "/_simulator/providers/sakura" + apprun.Path,
		"authorization": "The configured owner; not Sakura IAM",
		"storage":       "SQLite configuration only; no container runs and no public URL answers",
		"console":       true,
	}
	return base
}

func sakuraNetworkEndpoint(scope *sakura.Config) string {
	return provider.Prefix + sakura.ProviderName + "/cloud/zone/" + scope.Zone + "/api/cloud/1.1"
}

func sakuraNetworkReference(scope *sakura.Config) map[string]func() any {
	if scope == nil {
		return nil
	}
	return map[string]func() any{
		"index.json":   func() any { return []map[string]string{{"title": "Sakura Cloud networking", "model": "network"}} },
		"network.json": func() any { return iaas.NetworkReference(sakuraNetworkEndpoint(scope)) },
	}
}

// sakuraOwnerConsoleVisible never authenticates, routes or authorizes data.
// Require the ordinary authenticated typed Actor; HTTP headers are not proof.
func sakuraOwnerConsoleVisible(r *http.Request, scope *sakura.Config) bool {
	if scope == nil || consoleScopeFromRequest(r) != nil {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return false
	}
	actor, ok := provider.ActorFromContext(r.Context())
	return ok && actor.ExerciseIdentity == scope.Owner
}
