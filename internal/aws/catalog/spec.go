package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"
)

// Kind is the reviewed semantic role of one implemented official operation.
type Kind string

const (
	// Native binds a service-owned finite operation with no generic catalog resource.
	Native   Kind = "native"
	Create   Kind = "create"
	Read     Kind = "read"
	List     Kind = "list"
	Update   Kind = "update"
	Delete   Kind = "delete"
	Tag      Kind = "tag"
	Untag    Kind = "untag"
	ListTags Kind = "list-tags"
	// Query evaluates a service-owned report without creating a resource.
	Query Kind = "query"
	// Put creates the identified resource or replaces its supplied members.
	Put Kind = "put"
)

// Op binds one official operation to a reviewed semantic role.
//
// Lookup names the input member that identifies the resource (an ARN, name or
// identifier as permitted by the official pattern). Fields limits which input
// members an Update may change. Filters maps list-request members to stored
// resource members, or dotted paths into them, compared for equality.
// In an EC2 model, whose Describe requests hold every filter in one Filters
// member, the keys of Filters are the filter names instead.
// ListValue selects the stored member rendered when the official list output
// is a list of strings.
type Op struct {
	Name string
	// Handle implements a service-owned operation against its own state.
	// Such operations are advertised separately from generic resource CRUD.
	Handle func(*request) (map[string]any, error)
	// Merged runs on the merged stored document of an update before it is
	// committed, with the members the request supplied. It may normalize the
	// document (for example drop settings a transition makes inapplicable)
	// and refuses invalid combinations a Check on the request cannot see.
	Merged func(document, supplied map[string]any) error
	// CheckReplacement validates read-only views of the old and new stored
	// documents in the update transaction before writing an existing row.
	CheckReplacement func(previous, next map[string]any) error
	// Patch runs after an update replaced the members it supplied. It receives
	// a copy of the document as it was stored and the new document, and merges
	// nested members the request did not mention back into the new one.
	Patch func(previous, document map[string]any) error
	// Guard refuses a caller IAM already authorized, by permissions another
	// service keeps on the resource. It runs on the row a Read, Update or
	// Delete resolved, before anything about it is disclosed or changed and
	// outside a transaction, so it may also store what is due until then.
	Guard func(q *request, target row, parent *row) error
	// Action is the documented IAM action when it differs from the
	// operation name (for example budgets:ModifyBudget for CreateBudget).
	Action    string
	Kind      Kind
	Resource  string
	Lookup    string
	Parent    string
	Fields    []string
	Filters   map[string]string
	ListValue string

	// AuthorizeParent binds a child Read, Put, Create, Update, Delete or List to its
	// resolved parent's ARN. The child ARN remains an internal storage
	// identity, not an IAM target.
	AuthorizeParent bool
	// Ancestor names the input member that identifies the parent's own
	// parent (for a destination under an ingestion, the app bundle). The
	// resolved parent must belong to it, or the request fails as not found,
	// so a child can never be reached through another ancestor. The ARN
	// template may then use {grandparent}.
	Ancestor string
	// AuthorizeChain also authorizes the ARN of every ancestor (the parent and
	// the Ancestor row) before the target, so an explicit deny on a bundle also
	// stops its children, as the service authorization reference lists both
	// resource types for such operations.
	AuthorizeChain bool
	// Record runs in the transaction of a create, update or delete, after its
	// checks and just before the row is written. It performs the effect of the
	// change on other local state, stores service-owned rows about it (for
	// example its operation) and may set members of the document. An error
	// undoes all of it.
	Record func(q *request, tx *sql.Tx, r *row) error
	// CheckUpdate validates the authorized row's matching generation against
	// the replacement in the update transaction and can read related rows.
	CheckUpdate func(tx querier, previous, next row) error
	// ListRequiresWildcard marks a list action whose IAM resource must be "*".
	ListRequiresWildcard bool
	// EveryParent reaches the children of every parent in the Region, for an
	// official operation on child resources whose request names no parent: a
	// List answers with all of them, or names a parent only as a filter
	// (Parent), and a Read, Update or Delete identifies one by its ARN alone.
	EveryParent bool
	// Through names, as a dotted path, the input member that identifies a
	// resource of the operation's own kind whose parent is also the parent of
	// the operation, for an official operation on a child resource that names no
	// parent: the resource itself (DeleteVolume VolumeId) or, for a create, one
	// beside the new resource (the parent volume of CreateVolume).
	Through string
	// Keep reports whether a list request selects a stored document, for a
	// filter Filters cannot express. Accept names the members it reads.
	Keep func(input, document map[string]any) bool
	// Order is the order of creation in which a List answers by default, as the
	// reference documents it: Ascending or Descending. Without it a list
	// ascends. The members SortBy, as CreationTime only, and SortOrder, sortOrder
	// or Order, where the operation has them, need it.
	Order string
	// Element is the official list element of a List, or the official output
	// structure of a Create, Update or Delete, that describes the resource in a
	// shape other than the Shape and Summary of the resource.
	Element string
	// KindBy names a required enumerated input member that tells the kind of the
	// resource, for an official operation on several kinds whose names are apart
	// (CreateSecurityPolicy type). Kinds gives the kind of each of its values and
	// Resource is one of them.
	KindBy string
	Kinds  map[string]string
	// Replay records the client token of an Update and answers a repeated
	// request with the resource, before its concurrency token is compared.
	Replay bool
	// Children creates child resources from a list member of a create request.
	Children *Children
	// Described publishes a native Read or List handler in the console descriptors,
	// which otherwise leave out every operation that has a Handle. The
	// handler must serve the official list shape and its own token member.
	Described bool
	// AuthorizeResource names the IAM resource a create is authorized against
	// when the service authorization reference gives it a resource other than
	// the new resource's own ARN. It receives that ARN and returns the target.
	AuthorizeResource func(q *request, own string) string
	// PassRoles lists the input members, as paths written like the keys of
	// Resource.Refs, that hold role ARNs the caller hands to the service. The
	// caller must be allowed iam:PassRole on each of them.
	PassRoles []string
	// NotePassRoles is PassRoles for an operation that existed before its
	// service used the role: the request needs no new permission, and
	// request.passed tells Record which roles the caller may pass.
	NotePassRoles []string
	// AuthorizeEach returns, in place of AuthorizeResource, every ARN the
	// request must be allowed on, for an operation whose reference entry
	// lists more than one resource type.
	AuthorizeEach func(q *request) []string
	// EveryRegion makes a List answer with the resources of every Region, for
	// a relation of a Global kind that reaches regional resources.
	EveryRegion bool
	// Touch lists stored members set to the current time by this operation.
	Touch []string
	// Set assigns fixed values to stored members after a successful mutation,
	// for documented state transitions such as an immediately completed stop.
	Set map[string]any
	// From names a structure input member whose members describe the
	// resource (for example DatabaseInput); they are stored like top-level
	// members.
	From string
	// Replaces marks an update that replaces the resource, as the official
	// operation does: each of the Fields that the request leaves out returns to
	// the value of a new resource, or is removed. The descriptor says so, and the
	// console then sends every value that it read. Only the generic update does
	// this, so the operation has no Handle.
	Replaces bool
	// Clears lists the Fields for which alone that holds: the official update
	// keeps the others when the request leaves them out.
	Clears []string
	// Reads names, for the input members of an update that the official read
	// returns under another name, that name. It holds at every depth.
	Reads map[string]string
	// Accept lists input members whose official effect is already implied by
	// the bounded model (for example force on a resource without children).
	Accept []string
	// Offer lists the accepted input members that decide what a deletion does
	// (for example whether it takes a final backup). The console asks for them
	// when it deletes a resource that has a member of the same name. For a list
	// it names the member that the console asks for first, because the service
	// refuses the list without one of several.
	Offer []string
	// Fixed names input members a client must always send with these values,
	// because the bounded model serves only that selection (for example
	// Bedrock ListInferenceProfiles typeEquals APPLICATION). Descriptors
	// publish them so first-party clients send the same request as SDKs.
	Fixed map[string]any
	// Names is a list input member of identifiers that must all exist, or a
	// string member naming one; the list operation then returns exactly
	// those resources in request order.
	Names string
	// Check validates semantic constraints the official shape cannot express.
	Check func(input map[string]any) error
	// Failures names the output list that reports identifiers of Names that do
	// not exist, instead of failing the whole request; FailureItem builds
	// each element, replacing "$name" with the missing identifier. Without
	// FailureItem the list holds the missing identifiers themselves.
	Failures    string
	FailureItem map[string]any
	// LookupAlt lists alternative identifying members (for example a name
	// or an ARN); the first one supplied identifies the resource. Lookup may
	// also be a dotted path into a structure member.
	LookupAlt []string
	// IdempotentDelete makes deleting a missing resource succeed, as the
	// official operation documents.
	IdempotentDelete bool
	// CheckDelete validates the authorized row's matching generation and can
	// read related rows in the same delete transaction.
	CheckDelete func(querier, row) error
	// CheckInUse refuses deleting a row that live rows of the service still
	// use. It runs in the delete transaction with the request's engine clock.
	CheckInUse func(*request, querier, row) error
	// Total names a numeric output member that reports how many resources
	// match the list request, across all pages.
	Total string
	// HasMore names a boolean output member that reports a further page.
	HasMore string
	// Token names the input member of an update, put or delete that carries
	// the resource's Token. When supplied it must equal the stored token,
	// or the request fails as stale and changes nothing; the official shape
	// decides whether it is required.
	Token string
	// Hide lists update members that the published edit form does not offer,
	// because the operation always refuses them (Check still does), because
	// one needs an accepted member that the form cannot set, or because it is
	// an action, such as StartDeliveryStreamEncryption, and no edit.
	Hide []string
	// Edit marks the update that the console sends to change the resource: one
	// of several that offer members, or one that offers none and that a page of
	// its own sends, such as DeregisterJobDefinition.
	Edit bool
	// By restricts the lookup to the stored "name" or "id" only, for an
	// operation whose official lookup member is exactly that one value. A tag
	// operation with "id" takes a resource identifier instead of an ARN; the
	// prefix of the identifier generator tells the kind.
	By string
	// DefaultPage is the page size of a list request that sends no limit
	// member, for an operation whose official documentation states a default
	// below the catalog's own 100.
	DefaultPage int
	// Match lists input members that, when supplied, must equal the stored
	// member of the same name, or the resource is not found (for example a
	// Type sent beside the name).
	Match []string
	// Answer returns the output members of an update that reports the change
	// instead of the resource (the attachment that EC2 AttachVpnGateway makes),
	// or the members of one Element of a list. It gets the row as stored; the
	// engine projects the members.
	Answer func(q *request, r row) map[string]any
	// BodyLimit replaces the catalog request bound, in bytes, for an operation
	// whose official input payload is a streaming blob (for example an
	// archive upload) or whose JSON request carries a blob in a structure (the
	// image of Amazon Rekognition, the document of AWS Security Agent), not in
	// a list or a map. Zero keeps the catalog bound.
	BodyLimit int64
}

// clears reports whether an update without the member removes its value.
func (op *Op) clears(member string) bool { return op.Replaces || slices.Contains(op.Clears, member) }

// Failure returns a semantic validation error with a modeled exception code
// for use in Check hooks. The code is used only when the operation models it.
func Failure(code, message string) error {
	return &fault{kind: "validation", code: code, message: message}
}

// ControlError is a refusal of an operator-only simulator control, which is
// not an AWS API; Status is the HTTP status the control answers with.
type ControlError struct {
	Status  int
	Message string
}

func (e *ControlError) Error() string { return e.Message }

func controlRefusal(status int, format string, args ...any) error {
	return &ControlError{Status: status, Message: fmt.Sprintf(format, args...)}
}

// dryRunAnswer is the documented answer to a dry run whose checks returned
// err: UnauthorizedOperation for a denied caller, any other refusal as it is,
// and DryRunOperation when the request would have been accepted.
func dryRunAnswer(err error) error {
	var refusal *fault
	if errors.As(err, &refusal) && refusal.kind == "denied" {
		return &fault{kind: "missing", code: "UnauthorizedOperation", message: "The caller lacks permission for this dry run."}
	}
	if err != nil {
		return err
	}
	return &fault{kind: "missing", code: "DryRunOperation", message: "The request would have been accepted; nothing was changed."}
}

// Shareable is an entry of the shareable resources in the AWS RAM user guide.
type Shareable struct {
	// Type is the name of the resource type in AWS RAM, such as ec2:TransitGateway.
	Type string
	// Action is the IAM action, with the prefix of its service, that AWS asks of a
	// caller who adds such a resource to a share, besides the ram: action.
	Action string
	// AnyResource authorizes Action on "*", because the service authorization
	// reference gives it no resource type. Without it, that is the shared resource.
	AnyResource bool
}

// Resource describes one resource kind owned by a service specification.
type Resource struct {
	Kind string
	// Shape is the official structure that holds the resource description.
	Shape string
	// Summary is the official list element shape when it differs from Shape.
	Summary string
	// ARN is a template with {partition}, {region}, {account}, {id}, {name}
	// and {parent} placeholders. Global resources omit {region} content.
	// {member:X} and {lower:X} insert the request's string member X as
	// given or lowercased (for example a type that names the ARN path), and
	// * when the request does not carry it.
	ARN string
	// ARNMember, NameMember and IDMember name stored members holding identity.
	ARNMember  string
	NameMember string
	IDMember   string
	// ID selects the identifier generator: uuid, name, digits:<n>, or
	// alnum, hex or base32 (a-z and 2-7) as alnum:<n>[:<prefix>].
	ID string
	// IDPrefix starts the generated identifier when the prefix depends on what
	// the request names.
	IDPrefix func(q *request) string
	// Unique enforces name uniqueness within the region (and parent).
	Unique bool
	// Limit bounds live resources of this kind per region and parent. LimitCode
	// is the documented error code of that quota, for a model that lists no
	// errors to choose one from.
	Limit     int
	LimitCode string
	// Parent names the parent resource kind; ParentMember is the stored
	// member holding the parent's identifier.
	Parent       string
	ParentMember string
	// ParentService names the service that declares Parent, when that is not
	// the resource's own: a user of AWS Directory Service Data belongs to a
	// directory of AWS Directory Service. The Preflight of the resource's
	// service authorizes and resolves such a parent into request.owner, and
	// the descriptors publish the name so that clients list the parents there.
	ParentService string
	// AlsoParent names a second kind whose resources can be the parent, for
	// children that one operation set serves under both (the links of
	// requester and responder gateways). The identifiers of the two kinds must
	// not collide.
	AlsoParent string
	// Generate assigns stored members at creation. Values starting with $
	// are generators: $arn, $id, $name, $now, $account, $region, $parentArn,
	// $parentId, $parentName. Other values are stored literally.
	Generate map[string]any
	// InitDocument derives creation metadata from the completed initial document.
	InitDocument func(document map[string]any)
	// Aliases maps create/update input members onto differently named
	// stored members of the official resource shape.
	Aliases map[string]string
	// ProjectResponse adjusts the shallow copy used to encode a resource.
	// It must copy any nested values it changes; stored state is read-only here.
	ProjectResponse func(document map[string]any)
	// At derives what the passage of time has made of a stored document. Every
	// read, list, filter and update of the resource sees the document as it is
	// at the engine clock, so no operation can answer from an outdated state.
	At func(document map[string]any, now time.Time)
	// Supplied returns the documents of a resource that AWS owns and no
	// operation creates: the records of the file the operator named at
	// start-up, or a fixed list the specification cites. The kind has no stored
	// rows, and only reads and lists bind to it. A document with the member
	// suppliedRegion exists only in that Region.
	Supplied func(cfg *Config) []map[string]any
	// Unsearched says why AWS Resource Explorer cannot return this kind although
	// its ARN is an official resource ARN format: its records are not rows of
	// aws_catalog_resources. Every other kind with such an ARN is searched.
	Unsearched string
	// Shareable describes how AWS RAM shares resources of this kind with any
	// account. A resource share holds only kinds that have it; the kind is
	// regional and its ARN ends in the ID.
	Shareable *Shareable
	// Gone reports that the resource of a stored row no longer exists, for a
	// kind whose rows outlive their resource (a deletion that finishes later
	// than its request). Resource Explorer and the shared tag operations then
	// treat the row as missing. It must not change the row.
	Gone func(q *request, db querier, r row) (bool, error)
	// BuiltIn names the resources of this kind that every Region has without a
	// create, such as the default schedule group. They are stored like any
	// other; the kind has no parent and its operations must not delete them.
	BuiltIn []string
	// Cascade deletes children with this resource; otherwise deletion with
	// live children is refused.
	Cascade bool
	// Refs maps stored members holding ARNs to the resource kind they must
	// reference; creation and update fail when the referenced one is missing.
	// A key may be a dotted path into structures, with [] after a segment
	// for each element of a list (Policy.RuleGroupReferences[].ResourceArn,
	// DatasetArns[]).
	Refs map[string]string
	// RefIDs is Refs for members that hold the target's identifier instead of
	// its ARN. The target lives in the Region of the request, or in the
	// partition-wide scope when its kind is Global.
	RefIDs map[string]string
	// CheckRef checks service-specific compatibility with the resolved reference
	// before a write and again in the transaction that commits the reference.
	// It may copy fixed members of the target into the document.
	CheckRef func(region, account string, document map[string]any, target row) error
	// Missing is the error code that names a missing resource of this kind, for
	// a model that lists no errors to choose one from. Every EC2 kind has one.
	Missing string
	// InUse refuses deleting this resource while a Refs or RefIDs member of another
	// live resource of the service names it; the value is the official
	// exception code reported (the dependents family when the operation
	// does not model it).
	InUse string
	// InUseMessage optionally supplies a static public refusal instead of
	// including the names of related resources in the dependency error.
	InUseMessage string
	// Global marks a partition-wide kind of a service whose other kinds are
	// regional (Direct Connect gateways): every Region reads and changes the
	// same resources, and their ARNs omit the region.
	Global bool
	// Singleton resources have exactly one instance per region (account
	// settings). Reads without a stored instance return the Generate
	// defaults; Put and Update store it.
	Singleton bool
	// Token names the stored member holding an optimistic concurrency
	// token (for example UpdateToken or Version). It is generated at
	// creation and replaced after every successful update or put; TokenID
	// selects the generator: an identifier generator (uuid when empty) or
	// counter, an integer that starts at 1 and grows by one per change.
	Token   string
	TokenID string
	// CheckCreate validates a new resource against related rows in the
	// transaction that inserts it. It runs after authorization and after a
	// replayed client token has been answered, so a replay never re-checks.
	CheckCreate func(tx querier, r row) error
	// Same reports that a create request describes a stored resource of the
	// Region. The create then answers with that resource and stores nothing, as
	// EC2 documents for CreateCustomerGateway and CreateVpnConnection.
	Same func(stored, wanted map[string]any) bool
	// IdentityOnly resolves a lookup identifier by ARN or ID only, so a
	// resource name that looks like another resource's ID cannot capture it.
	IdentityOnly bool
	// TagOnCreate names the IAM action (without the service prefix) that a
	// create request carrying tags must also be allowed to perform on the
	// new resource, for example TagResource.
	TagOnCreate string
	// CreateAction and DeleteAction name the IAM actions (without the service
	// prefix) that creating and deleting the parent must also be allowed to
	// perform on each child of this kind, for a kind that Children creates
	// and that only the deletion of its parent removes.
	CreateAction string
	DeleteAction string
	// Beside lists input members stored with the resource outside its
	// official shape (for example a FirewallPolicy body beside the
	// FirewallPolicyResponse metadata); an output returns one in its
	// top-level member of the same name.
	Beside []string
}

// globalScope is the storage region of Global services and Global kinds.
const globalScope = "aws-global"

// scope is the storage region of a kind for a request resolved to region.
func (s *Service) scope(kind, region string) string {
	if res := s.resource(kind); res != nil && res.Global {
		return globalScope
	}
	return region
}

func (r *Resource) liveLimit() int {
	if r.Limit == 0 {
		return defaultKindLimit
	}
	return r.Limit
}

// Service is a reviewed bounded specification of one official AWS service.
type Service struct {
	// Model is the botocore service name of the embedded official model.
	Model string
	// Title is the official full service name shown in the console.
	Title string
	// IAMPrefix is the service authorization prefix of IAM actions.
	IAMPrefix string
	// Issues lists repository Issues whose initial bounded scope this serves.
	Issues []int
	// Global services have one partition-wide scope and region-less ARNs.
	Global    bool
	Resources []*Resource
	Ops       []Op
	// Preflight runs before every operation of the service, after the
	// operation's Check and before anything is stored. A step that reads what
	// the caller may not know authorizes the operation first.
	Preflight func(*request) error
	// Questions are local paths that answer what the service would do.
	Questions []Question
	// Ports lists the endpoints of the service that accept clients now over a
	// protocol other than HTTP. Damaged rows are left out; an error means that
	// the store could not be read.
	Ports func(*Engine, *binding) ([]portTarget, error)
	// AccountMembers are input members that name the owning account (for
	// example registryId or CatalogId); when supplied they must equal it.
	AccountMembers []string
	// NeverTaken names members ("Shape.member") that the simulator refuses in
	// every request. Clients offer the other members of the shape instead.
	NeverTaken []string
	// Bounds documents explicit differences and unsupported behavior.
	Bounds []string
}

// Question is a GET path of this simulator that computes, from stored
// configuration, what the service would do with traffic it never sees. AWS has
// no such operation, so the answer says that nothing was moved.
type Question struct {
	// Path is outside every AWS API, such as /_globalaccelerator/route.
	Path string
	// Op is the bound operation whose permission and errors the question uses.
	// Answer authorizes every further operation whose data it discloses.
	Op string
	// Required and Optional name the query parameters. Each has one value.
	Required, Optional []string
	Answer             func(*request, url.Values) (any, error)
}

func (s *Service) resource(kind string) *Resource {
	for _, r := range s.Resources {
		if r.Kind == kind {
			return r
		}
	}
	return nil
}

// Number reads a numeric member as a request decodes it (int64, float64)
// or as a stored document holds it (json.Number), so Check and Merged
// hooks compare request and stored values alike.
func Number(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	}
	return 0, false
}
