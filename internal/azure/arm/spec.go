package arm

import (
	"database/sql"
	"regexp"
)

// Kind is the reviewed role of one official ARM operation.
type Kind string

const (
	Put    Kind = "put"
	Get    Kind = "get"
	Head   Kind = "head"
	Patch  Kind = "patch"
	Delete Kind = "delete"
	List   Kind = "list"
	// Available checks a name for a new resource of the type.
	Available Kind = "available"
)

// Binding binds one official operation to a reviewed role on a resource type.
type Binding struct {
	Operation string
	Kind      Kind
	Type      string
	// Query lists the official optional query parameters this binding
	// honours. Any other supplied query parameter is refused.
	Query []string
	// Through makes a List return the resources of Type that refer to the
	// addressed resource with the Ref of this path.
	Through string
}

// initially is a value of Generate for a new resource. An update without the
// member keeps the stored value, such as a SKU that cannot be taken back.
type initially struct{ value any }

// Handler serves one official operation that is not the life cycle of a stored
// resource type, such as an action or a collection of records.
type Handler struct {
	Operation string
	// Action is the RBAC-style action name shown in errors.
	Action string
	// Query lists the official optional query parameters it honours.
	Query []string
	// MaxBody replaces the usual request size limit. A body with its own limit
	// carries user programs, so it may also hold more JSON nodes.
	MaxBody int
	Serve   func(*request) (int, any, error)
}

// Protocol serves an address that ARM's documented protocol for long-running
// operations uses but the specification does not list as an operation.
type Protocol struct {
	Path string
	// Like names the bound operation whose parameters and action it shares.
	Like  string
	Serve func(*request) (int, any, error)
}

// Ref declares that a request field names another catalog resource by ARM ID.
// Paths use dots; "[]" crosses arrays and "{}" selects map keys, for example
// "properties.networkSecurityGroup.id" or "identity.userAssignedIdentities.{}".
type Ref struct {
	Path string
	Type string // full type, for example "Microsoft.Network/networkSecurityGroups"
	// Or lists other full types that the reference can name.
	Or []string
	// InUse is the error code returned when deleting a referenced target;
	// "" means the reference does not block deletion (as for identities).
	InUse string
	// Cascade deletes the referring resource together with its target.
	Cascade bool
	// Exclusive is the error code returned when another resource, or another
	// element of the same document, already refers to the target.
	Exclusive string
	// Dedicated is the error code returned when a resource of another type
	// uses the target: nothing else can be in the subnet of some services.
	Dedicated string
	// Bare says that the official definition would accept a whole resource, of
	// which only the id has a meaning; other members are refused.
	Bare bool
}

func (r *Ref) types() []string { return append([]string{r.Type}, r.Or...) }

// Change is the semantic context of one validated write, evaluated inside its
// write transaction. Hooks may refuse it or assign server-generated fields.
type Change struct {
	Request   map[string]any   // the members that the caller sent
	Document  map[string]any   // the resource document about to be stored
	Previous  map[string]any   // the stored document on update, nil on create
	Parent    map[string]any   // the parent resource document, nil at group scope
	Siblings  []map[string]any // other resources of the same type and parent
	Children  map[string][]map[string]any
	Tenant    string
	Name      string
	Locations []string
	// Resource returns the catalog resource with an ARM ID, nil if there is none.
	Resource func(id string) (map[string]any, error)
	// Referrers returns the other resources of a full type that refer to an ID.
	Referrers func(id, resourceType string) ([]map[string]any, error)
	// Users returns the other resources of a full type that refer to a child of
	// an ID.
	Users func(id, resourceType string) ([]map[string]any, error)
	// Used reports whether another resource needs this one, as in Ref.InUse.
	Used func() (bool, error)

	taken map[any]string // who has each static private address, see addressFree
}

// ResourceType is one reviewed ARM resource type.
type ResourceType struct {
	// Name is the type path below the namespace, such as "vaults" or
	// "virtualNetworks/subnets"; "resourceGroups" in Microsoft.Resources
	// is the subscription-scoped resource group type.
	Name string
	// Title is the English display name used by the console.
	Title string
	// NamePattern is the documented Azure naming rule of the resource name.
	NamePattern *regexp.Regexp
	// NameRule checks what NamePattern cannot express.
	NameRule func(name string) error
	// GlobalName refuses a second resource of this type with the same name
	// anywhere in the environment, as DNS-scoped Azure names are.
	GlobalName bool
	// Limit bounds live resources of this type per parent.
	Limit int
	// Generate assigns server fields at dotted paths: "$uuid" (kept across
	// updates), "$tenant", "$now" (each write), "$created" (kept), "$kept"
	// (the value from the creation, absent without one), initially values or
	// literals.
	Generate map[string]any
	// Unsupported lists request fields the simulator refuses because they
	// need behaviour, data planes or resources it does not provide.
	Unsupported map[string]string
	// Secrets lists request fields that would carry secret values; they are
	// refused and never stored.
	Secrets []string
	Refs    []Ref
	// Check validates semantic rules the definitions cannot express.
	Check func(*Change) error
	// Form lists dotted request fields the console create form offers.
	Form []string
	// Defaults prefills console form fields ("$tenant" or literals). The form
	// sends those that are no field of it as they are.
	Defaults map[string]any
	// NoForm says that a create request needs elements for which a form of single
	// fields has no place, so the console names the API instead.
	NoForm bool
	// Global says that the only location of the type is "global".
	Global bool
	// Set names a collection that several types of one parent form, such as
	// the record sets of a DNS zone. They share Limit, and an official
	// operation can list all of them.
	Set string
	// Holds is the error code returned when deleting the parent while a
	// resource of this type exists; "" deletes it with the parent.
	Holds string
	// Within is the array of the parent document that holds the resources of
	// this type, such as "properties.backendAddressPools" of a load balancer.
	// They are parts of the parent: a write to one is a write to the parent.
	Within string
	// DataPlane says that the resources exist together with those of a data
	// plane, which Engine.Attach or Engine.Keep supplies.
	DataPlane bool
	// First lists the children that Azure creates together with the resource.
	First []FirstChild
	// Created runs after the resource is created, in its transaction, for
	// what exists elsewhere because of it.
	Created func(q *request, tx *sql.Tx, document map[string]any) error
	// Derived sets members that follow from other state, such as the number
	// of record sets of a zone, whenever a document is returned. They are not
	// stored.
	Derived map[string]Derive
}

// FirstChild is a child resource with its request body.
type FirstChild struct {
	Type string // the type path below the namespace
	Name string
	Body func() map[string]any
	// Fixed says that the child exists as long as its parent.
	Fixed bool
}

// Derive computes one member of the resource with the key.
type Derive func(q *request, db querier, key string) (any, error)

// Provider is a reviewed bounded specification of one resource provider
// namespace at one stable api-version.
type Provider struct {
	Namespace  string
	APIVersion string
	// Model names the embedded subset when a namespace has more than one,
	// because its products follow different api-versions; default Namespace.
	Model    string
	Title    string
	Issues   []int
	Types    []*ResourceType
	Bindings []Binding
	Handlers []Handler
	Protocol []Protocol
	Bounds   []string
}

func (p *Provider) model() string {
	if p.Model != "" {
		return p.Model
	}
	return p.Namespace
}

// admits applies the documented naming rules to a new resource.
func (t *ResourceType) admits(name string) error {
	if t.NamePattern != nil && !t.NamePattern.MatchString(name) {
		return fail(400, "InvalidResourceName", "Resource name '%s' is invalid. It must match %s.", name, t.NamePattern.String())
	}
	if t.NameRule != nil {
		return t.NameRule(name)
	}
	return nil
}
