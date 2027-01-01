//! The reviewed definitions: which official operations are served, in which
//! role, and what the official specification does not say about a type.
use super::{
    model::{Model, Operation, Parameter, Schema},
    value::same,
};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::{LazyLock, OnceLock},
};
use tenka_sim_rules::policy::lower;

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq)]
#[serde(rename_all = "lowercase")]
pub(super) enum Kind {
    Put,
    Get,
    Head,
    Patch,
    Delete,
    List,
    /// Check a name for a new resource of the type.
    Available,
    /// An operation that is not the life cycle of a stored type.
    #[serde(skip)]
    Handler,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Binding {
    operation: String,
    kind: Kind,
    #[serde(rename = "Type")]
    target: String,
    #[serde(default)]
    query: Vec<String>,
    /// A list returns the resources of the type that refer to the addressed
    /// resource with the reference of this path.
    #[serde(default)]
    through: String,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Handler {
    operation: String,
    /// The action in an authorization error.
    action: String,
    #[serde(default)]
    query: Vec<String>,
    /// A body with a limit of its own carries programs, so it may also hold
    /// more JSON values.
    #[serde(default)]
    max_body: usize,
}

/// An address of ARM's protocol for long-running operations that the official
/// specification does not list.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Protocol {
    path: String,
    /// The operation whose parameters and action it shares.
    like: String,
}

/// A member of a resource that names another resource by its ID. The path
/// crosses arrays with `[]`, and `{}` stands for the keys of a map.
#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Reference {
    pub path: String,
    #[serde(rename = "Type")]
    kind: String,
    or: Vec<String>,
    /// The error of deleting a target that is in use. Empty for a reference
    /// that does not keep its target.
    pub in_use: String,
    /// The referring resource is deleted together with its target.
    pub cascade: bool,
    /// The error of a second reference to the same target.
    pub exclusive: String,
    /// The error when a resource of another type uses the target, too.
    pub dedicated: String,
    /// Only the ID has a meaning, although the definition accepts more.
    pub bare: bool,
}

impl Reference {
    pub fn types(&self) -> impl Iterator<Item = &str> {
        std::iter::once(&self.kind)
            .chain(&self.or)
            .map(String::as_str)
    }

    pub fn first_type(&self) -> &str {
        &self.kind
    }
}

/// A child that Azure creates together with the resource.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct First {
    #[serde(rename = "Type")]
    pub kind: String,
    pub name: String,
    pub body: Value,
    /// The child exists as long as its parent.
    #[serde(default)]
    pub fixed: bool,
}

#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct TypeSpec {
    /// The type path below the namespace, such as `virtualNetworks/subnets`.
    pub name: String,
    pub title: String,
    name_pattern: String,
    /// No second resource of the type can have the name, as in DNS.
    pub global_name: bool,
    /// The most resources for one parent.
    pub limit: i64,
    /// Server fields: `$uuid` (kept), `$tenant`, `$now` (each write),
    /// `$created` (kept), `$kept`, a value, or a value of a new resource in
    /// `$initially`.
    pub generate: BTreeMap<String, Value>,
    /// Members that are refused, each with its reason.
    pub unsupported: BTreeMap<String, String>,
    pub secrets: Vec<String>,
    pub refs: Vec<Reference>,
    pub form: Vec<String>,
    pub defaults: Map<String, Value>,
    pub no_form: bool,
    /// The only location is `global`.
    pub global: bool,
    /// The collection that several types of one parent form. They share the
    /// limit, and an operation can list all of them.
    pub set: String,
    /// The error of deleting the parent while such a child exists. Empty if
    /// the child goes away with it.
    pub holds: String,
    /// The array of the parent document that holds the resources.
    pub within: String,
    /// The resources exist together with those of a data plane.
    pub data_plane: bool,
    pub first: Vec<First>,
    /// Members that follow from other state and are not stored.
    pub derived: Vec<String>,
    pub hooks: Vec<String>,
    #[serde(skip)]
    compiled: OnceLock<Regex>,
}

impl TypeSpec {
    pub fn hooked(&self, name: &str) -> bool {
        self.hooks.iter().any(|h| h == name)
    }

    pub fn name_pattern(&self) -> &str {
        &self.name_pattern
    }

    pub fn names(&self, name: &str) -> bool {
        self.name_pattern.is_empty()
            || self
                .compiled
                .get_or_init(|| Regex::new(&self.name_pattern).expect("reviewed name pattern"))
                .is_match(name)
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct ProviderSpec {
    namespace: String,
    #[serde(rename = "APIVersion")]
    version: String,
    /// The model of a namespace whose products follow different versions.
    #[serde(default)]
    model: String,
    title: String,
    issues: Vec<i64>,
    // Retain required spec metadata when deserializing; it is not used by the runtime.
    #[serde(rename = "Bounds")]
    _bounds: Vec<String>,
    types: Vec<TypeSpec>,
    bindings: Vec<Binding>,
    #[serde(default)]
    handlers: Vec<Handler>,
    #[serde(default)]
    protocol: Vec<Protocol>,
}

pub(super) struct Provider {
    pub namespace: String,
    pub version: String,
    pub key: &'static str,
    pub title: String,
    pub issues: Vec<i64>,
    pub model: Model,
    /// The served operations in the order of the specification.
    pub operations: BTreeSet<String>,
    pub types: Vec<&'static Type>,
}

pub(super) struct Type {
    pub provider: &'static str,
    pub spec: TypeSpec,
    /// The canonical type, such as `Microsoft.Network/virtualNetworks/subnets`.
    pub full: String,
    /// The type in lower case.
    pub key: String,
    /// The type of resource groups.
    pub group: bool,
    parent: Option<String>,
    children: Vec<String>,
    /// The definition of a request and of an answer.
    pub request: String,
    pub response: String,
    /// The ETag is compared with condition headers, so the one of a request
    /// body is never stored.
    pub versioned: bool,
}

impl Type {
    pub fn parent(&self) -> Option<&'static Type> {
        find_type(self.parent.as_deref()?)
    }

    pub fn children(&self) -> impl Iterator<Item = &'static Type> + '_ {
        self.children.iter().filter_map(|key| find_type(key))
    }

    /// This type after all of the types that contain it, outermost first.
    pub fn chain(&'static self) -> Vec<&'static Type> {
        let mut out = self.parent().map(Type::chain).unwrap_or_default();
        out.push(self);
        out
    }

    /// The last segment of the type path.
    pub fn leaf(&self) -> &str {
        leaf(&self.spec.name)
    }

    pub fn provider(&self) -> &'static Provider {
        ENGINE
            .providers
            .iter()
            .find(|p| p.key == self.provider)
            .expect("the provider of a bound type")
    }

    pub fn model(&self) -> &'static Model {
        &self.provider().model
    }

    /// The operation that creates the resource, or reads it if it has none.
    pub fn operation(&self, kind: Kind) -> Option<&'static Bound> {
        ENGINE
            .bounds
            .iter()
            .find(|b| b.kind == kind && b.target == self.key && !b.whole && b.through.is_none())
    }
}

pub(super) fn leaf(name: &str) -> &str {
    name.rsplit('/').next().unwrap_or_default()
}

/// One segment of an official path.
#[derive(Clone, Debug)]
pub(super) enum Segment {
    Literal(String),
    Variable(String),
    /// A variable that stands for one or more segments.
    Many(String),
}

/// The name of a resource in a path: a variable, or a fixed word for a type
/// with one resource.
#[derive(Clone, Debug)]
pub(super) enum Name {
    Variable(String),
    Fixed(String),
}

/// A served operation.
pub(super) struct Bound {
    pub provider: &'static str,
    pub id: String,
    pub kind: Kind,
    target: String,
    pub op: Operation,
    /// The action of a handler.
    pub action: String,
    pub max_body: usize,
    /// The variables of the resource group, the subscription and a whole ARM
    /// scope. Empty where the path has none.
    pub group: String,
    pub subscription: String,
    pub scope: String,
    /// The names of the resources, outermost first.
    pub names: Vec<Name>,
    accepted: BTreeSet<String>,
    /// Lists every type of the collection of the target.
    pub whole: bool,
    /// The type and path through which a list finds its resources.
    pub through: Option<(String, String)>,
}

impl Bound {
    pub fn target(&self) -> Option<&'static Type> {
        find_type(&self.target)
    }

    pub fn provider(&self) -> &'static Provider {
        ENGINE
            .providers
            .iter()
            .find(|p| p.key == self.provider)
            .expect("the provider of a bound operation")
    }

    pub fn body(&self) -> Option<&Parameter> {
        self.op.parameters.iter().find(|p| p.place == "body")
    }

    pub fn query(&self, name: &str) -> Option<&Parameter> {
        self.op
            .parameters
            .iter()
            .find(|p| p.place == "query" && lower(&p.name) == name)
    }

    pub fn accepts(&self, name: &str) -> bool {
        self.accepted.contains(name)
    }

    pub fn lists(&self) -> bool {
        self.op.pageable.is_some() && self.op.method == "GET"
    }
}

pub(super) struct Route {
    /// The official name of the operation.
    pub id: String,
    pub provider: &'static str,
    method: String,
    segments: Vec<Segment>,
    literals: usize,
    bound: Option<usize>,
    /// It can stand for a path of another provider, so it applies only to a
    /// request with its own api-version.
    generic: bool,
}

impl Route {
    pub fn bound(&self) -> Option<&'static Bound> {
        self.bound.map(|at| &ENGINE.bounds[at])
    }

    pub fn provider(&self) -> &'static Provider {
        ENGINE
            .providers
            .iter()
            .find(|p| p.key == self.provider)
            .expect("the provider of a route")
    }
}

#[derive(Default)]
pub(super) struct Engine {
    pub providers: Vec<Provider>,
    types: BTreeMap<String, &'static Type>,
    pub bounds: Vec<Bound>,
    routes: Vec<Route>,
}

pub(super) fn find_type(key: &str) -> Option<&'static Type> {
    ENGINE.types.get(key).copied()
}

#[cfg(test)]
pub(super) fn types() -> impl Iterator<Item = &'static Type> {
    ENGINE.types.values().copied()
}

fn template(path: &str, multi: &[String]) -> Vec<Segment> {
    path.trim_matches('/')
        .split('/')
        .map(
            |part| match part.strip_prefix('{').and_then(|p| p.strip_suffix('}')) {
                Some(name) if multi.iter().any(|m| m == name) => Segment::Many(name.to_owned()),
                Some(name) => Segment::Variable(name.to_owned()),
                None => Segment::Literal(part.to_owned()),
            },
        )
        .collect()
}

fn literal(segments: &[Segment], at: usize) -> Option<&str> {
    match segments.get(at) {
        Some(Segment::Literal(text)) => Some(text),
        _ => None,
    }
}

fn variable(segments: &[Segment], at: usize) -> Option<&str> {
    match segments.get(at) {
        Some(Segment::Variable(name)) => Some(name),
        _ => None,
    }
}

fn is(segments: &[Segment], at: usize, word: &str) -> bool {
    literal(segments, at).is_some_and(|text| same(text, word))
}

pub(super) type Values = BTreeMap<String, String>;

fn matches(template: &[Segment], parts: &[String], values: &mut Values) -> bool {
    let Some((first, rest)) = template.split_first() else {
        return parts.is_empty();
    };
    let (name, text) = match (first, parts.first()) {
        (Segment::Many(name), _) => {
            for n in (1..=(parts.len() + 1).saturating_sub(template.len())).rev() {
                if matches(rest, &parts[n..], values) {
                    values.insert(name.clone(), parts[..n].join("/"));
                    return true;
                }
            }
            return false;
        }
        (Segment::Literal(word), Some(text)) => {
            return same(word, text) && matches(rest, &parts[1..], values);
        }
        (Segment::Variable(name), Some(text)) => (name, text),
        (_, None) => return false,
    };
    values.insert(name.clone(), text.clone());
    matches(rest, &parts[1..], values)
}

/// The most specific official route of a path, and whether the path exists for
/// any method. A path of several api-versions belongs to the requested one.
pub(super) fn route(
    method: &str,
    parts: &[String],
    version: &str,
) -> (Option<(&'static Route, Values)>, bool) {
    let mut best: Option<(&'static Route, Values)> = None;
    let mut found = false;
    for route in &ENGINE.routes {
        let exact = |r: &Route| r.provider().version == version;
        if route.generic && !exact(route) {
            continue;
        }
        let mut values = Values::new();
        if !matches(&route.segments, parts, &mut values) {
            continue;
        }
        found = true;
        if route.method == method
            && best.as_ref().is_none_or(|(b, _)| {
                route.literals > b.literals
                    || route.literals == b.literals && exact(route) && !exact(b)
            })
        {
            best = Some((route, values));
        }
    }
    (best, found)
}

/// Whether a provider serves the namespace.
pub(super) fn serves(namespace: &str) -> bool {
    ENGINE
        .providers
        .iter()
        .any(|p| same(&p.namespace, namespace))
}

macro_rules! models {
    ($($key:literal)*) => {
        &[$(($key, include_str!(concat!(
            "../../../../../internal/azure/arm/models/", $key, ".json"
        )))),*]
    };
}
const MODELS: &[(&str, &str)] = models!(
    "Microsoft.AppConfiguration"
    "Microsoft.ContainerRegistry"
    "Microsoft.DocumentDB"
    "Microsoft.EventHub"
    "Microsoft.KeyVault"
    "Microsoft.ManagedIdentity"
    "Microsoft.Network"
    "Microsoft.Network.dns"
    "Microsoft.Network.privateDns"
    "Microsoft.OperationalInsights"
    "Microsoft.Resources"
    "Microsoft.Resources.deployments"
    "Microsoft.ServiceBus"
    "Microsoft.Storage"
    "Microsoft.Web"
);

pub(super) static ENGINE: LazyLock<Engine> = LazyLock::new(|| {
    let specs: Vec<ProviderSpec> = serde_json::from_str(include_str!(
        "../../../../generated/azure-catalog/bindings.json"
    ))
    .expect("generated bindings");
    let mut engine = Engine::default();
    for spec in specs {
        engine.add(spec);
    }
    engine.providers.sort_by_key(|p| p.key);
    engine
});

/// The official path of an operation on stored resources, taken apart.
struct Address {
    op: Operation,
    subscription: String,
    group: String,
    types: Vec<String>,
    names: Vec<Name>,
    /// How many official values the type segment has that was filled in.
    variants: usize,
}

/// Read the path of an operation. A variable type segment becomes the type of
/// the binding.
fn address(op: &Operation, own: &str) -> Address {
    let mut segments = template(&op.path, &[]);
    let mut out = Address {
        op: op.clone(),
        subscription: variable(&segments, 1)
            .expect("a subscription in the path")
            .into(),
        group: String::new(),
        types: Vec::new(),
        names: Vec::new(),
        variants: 0,
    };
    let mut at = 2;
    if is(&segments, 2, "resourceGroups")
        && let Some(group) = variable(&segments, 3)
    {
        out.group = group.into();
        at = 4;
    }
    at += 2;
    while at < segments.len() {
        if let Some(name) = variable(&segments, at).map(str::to_owned) {
            let word = own
                .split('/')
                .nth(out.types.len())
                .expect("a type for the variable segment");
            let (op, variants) = op.for_type(&name, word).expect("an official type");
            (out.op, out.variants) = (op, variants);
            segments[at] = Segment::Literal(word.to_owned());
        }
        out.types.push(
            literal(&segments, at)
                .expect("one segment for a type")
                .into(),
        );
        if let Some(segment) = segments.get(at + 1) {
            out.names.push(match segment {
                Segment::Literal(word) => Name::Fixed(word.clone()),
                Segment::Variable(name) | Segment::Many(name) => Name::Variable(name.clone()),
            });
        }
        at += 2;
    }
    out
}

impl Engine {
    fn add(&mut self, spec: ProviderSpec) {
        let ProviderSpec {
            namespace,
            version,
            model,
            title,
            issues,
            _bounds: _,
            types,
            bindings,
            handlers,
            protocol,
        } = spec;
        let key: &'static str = MODELS
            .iter()
            .find(|(key, _)| *key == if model.is_empty() { &namespace } else { &model })
            .expect("a pinned model for every provider")
            .0;
        let text = MODELS.iter().find(|(k, _)| *k == key).expect("model").1;
        let model: Model = serde_json::from_str(text).expect("pinned model");
        let start = self.bounds.len();
        let mut variants = BTreeMap::new();
        for binding in &bindings {
            let op = &model.operations[&binding.operation];
            let target = format!("{namespace}/{}", binding.target);
            let group = target == "Microsoft.Resources/resourceGroups";
            let plain = group || binding.kind == Kind::Available;
            let mut read = if plain {
                let segments = template(&op.path, &[]);
                Address {
                    op: op.clone(),
                    subscription: variable(&segments, 1).expect("a subscription").into(),
                    group: variable(&segments, 3).unwrap_or_default().into(),
                    types: Vec::new(),
                    names: Vec::new(),
                    variants: 0,
                }
            } else {
                address(op, &binding.target)
            };
            if group && !read.group.is_empty() {
                read.names = vec![Name::Variable(read.group.clone())];
            }
            if read.variants > 0 {
                variants.insert(binding.operation.clone(), read.variants);
            }
            let through = (!binding.through.is_empty()).then(|| {
                let reference = types
                    .iter()
                    .find(|t| t.name == binding.target)
                    .and_then(|t| t.refs.iter().find(|r| r.path == binding.through))
                    .expect("the reference of a list");
                (lower(reference.first_type()), binding.through.clone())
            });
            let whole =
                !plain && through.is_none() && !same(&read.types.join("/"), &binding.target);
            self.bounds.push(Bound {
                provider: key,
                id: binding.operation.clone(),
                kind: binding.kind,
                target: lower(&target),
                op: read.op,
                action: String::new(),
                max_body: 0,
                group: read.group,
                subscription: read.subscription,
                scope: String::new(),
                names: read.names,
                accepted: binding.query.iter().map(|q| lower(q)).collect(),
                whole,
                through,
            });
        }
        for handler in &handlers {
            let op = model.operations[&handler.operation].clone();
            let segments = template(&op.path, &model.routes[&handler.operation].multi);
            let scope = match segments.first() {
                Some(Segment::Many(name)) => name.clone(),
                _ => String::new(),
            };
            let (mut subscription, mut group) = (String::new(), String::new());
            if is(&segments, 0, "subscriptions") {
                subscription = variable(&segments, 1).expect("a subscription").into();
                if is(&segments, 2, "resourceGroups") {
                    group = variable(&segments, 3).unwrap_or_default().into();
                }
            }
            self.bounds.push(Bound {
                provider: key,
                id: handler.operation.clone(),
                kind: Kind::Handler,
                target: String::new(),
                op,
                action: handler.action.clone(),
                max_body: handler.max_body,
                group,
                subscription,
                scope,
                names: Vec::new(),
                accepted: handler.query.iter().map(|q| lower(q)).collect(),
                whole: false,
                through: None,
            });
        }
        self.route(key, &model, start, &variants);
        for extra in protocol {
            self.protocol(key, &extra);
        }
        let own = self.types(key, &namespace, types, &self.bounds[start..]);
        for t in &own {
            self.types.insert(t.key.clone(), t);
        }
        self.providers.push(Provider {
            namespace,
            version,
            key,
            title,
            issues,
            operations: model.operations.keys().cloned().collect(),
            model,
            types: own,
        });
    }

    fn types(
        &self,
        key: &'static str,
        namespace: &str,
        specs: Vec<TypeSpec>,
        bounds: &[Bound],
    ) -> Vec<&'static Type> {
        let names: Vec<String> = specs.iter().map(|t| t.name.clone()).collect();
        let full = |name: &str| lower(&format!("{namespace}/{name}"));
        specs
            .into_iter()
            .map(|spec| {
                let own = full(&spec.name);
                let of = |kind: Kind| {
                    bounds.iter().find(|b| {
                        b.kind == kind && b.target == own && !b.whole && b.through.is_none()
                    })
                };
                let get = of(Kind::Get).expect("a get operation for every type");
                let put = of(Kind::Put);
                assert!(put.is_some() || !spec.within.is_empty());
                let response = put.map_or(get, |p| p).op.answer().to_owned();
                let request = put
                    .and_then(Bound::body)
                    .map_or_else(|| response.clone(), |b| b.schema.clone());
                let parent = spec.name.rsplit_once('/').map(|(parent, _)| full(parent));
                let children = names
                    .iter()
                    .filter(|n| {
                        n.rsplit_once('/')
                            .is_some_and(|(parent, _)| same(parent, &spec.name))
                    })
                    .map(|n| full(n))
                    .collect();
                &*Box::leak(Box::new(Type {
                    provider: key,
                    full: format!("{namespace}/{}", spec.name),
                    group: own == "microsoft.resources/resourcegroups",
                    key: own,
                    parent,
                    children,
                    request,
                    response,
                    versioned: put.is_some_and(|p| {
                        p.op.parameters
                            .iter()
                            .any(|h| h.place == "header" && h.name == "If-Match")
                    }),
                    spec,
                }))
            })
            .collect()
    }

    fn route(
        &mut self,
        key: &'static str,
        model: &Model,
        start: usize,
        variants: &BTreeMap<String, usize>,
    ) {
        for (id, official) in &model.routes {
            let bound: Vec<usize> = (start..self.bounds.len())
                .filter(|at| self.bounds[*at].id == *id)
                .collect();
            if let Some(count) = variants.get(id) {
                // One route for each official value of the type segment, so
                // another value is an unknown type.
                assert_eq!(bound.len(), *count, "{id} serves only some types");
                for at in bound {
                    let segments = template(&self.bounds[at].op.path, &[]);
                    self.push(key, id, &official.method, segments, Some(at));
                }
                continue;
            }
            assert!(bound.len() < 2, "{id} is bound twice");
            let segments = template(&official.path, &official.multi);
            self.push(key, id, &official.method, segments, bound.first().copied());
        }
    }

    fn push(
        &mut self,
        provider: &'static str,
        id: &str,
        method: &str,
        segments: Vec<Segment>,
        bound: Option<usize>,
    ) {
        let generic = segments.iter().enumerate().any(|(i, s)| {
            matches!(s, Segment::Many(_))
                || is(&segments, i, "providers")
                    && !matches!(segments.get(i + 1), None | Some(Segment::Literal(_)))
        });
        self.routes.push(Route {
            id: id.to_owned(),
            provider,
            method: method.to_owned(),
            literals: segments
                .iter()
                .filter(|s| matches!(s, Segment::Literal(_)))
                .count(),
            segments,
            bound,
            generic,
        });
    }

    fn protocol(&mut self, key: &'static str, extra: &Protocol) {
        let like = self
            .bounds
            .iter()
            .find(|b| b.provider == key && b.id == extra.like)
            .expect("the operation that an address follows");
        let mut op = like.op.clone();
        op.path.clone_from(&extra.path);
        let bound = Bound {
            provider: key,
            id: like.id.clone(),
            kind: Kind::Handler,
            target: String::new(),
            op,
            action: like.action.clone(),
            max_body: 0,
            group: like.group.clone(),
            subscription: like.subscription.clone(),
            scope: like.scope.clone(),
            names: Vec::new(),
            accepted: BTreeSet::new(),
            whole: false,
            through: None,
        };
        let id = like.id.clone();
        self.bounds.push(bound);
        let at = self.bounds.len() - 1;
        self.push(key, &id, "GET", template(&extra.path, &[]), Some(at));
        // A protocol address is no official route, so it is never generic.
        self.routes.last_mut().expect("the new route").generic = false;
    }
}

/// The definition of the body of a request or an answer.
pub(super) fn definition(name: &str) -> Schema {
    Schema::named(name)
}
