//! The reviewed definitions: which official methods of an API are served, in
//! which role, and what the official schema does not say about a collection.
use super::model::{Model, Property};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::{
    collections::BTreeMap,
    sync::{LazyLock, OnceLock},
};
use tenka_sim_rules::gcp::catalog as rules;

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq)]
#[serde(rename_all = "kebab-case")]
pub(super) enum Kind {
    Create,
    Get,
    List,
    Patch,
    /// An update of the whole resource: PUT, or PATCH without a mask.
    Replace,
    Delete,
    OperationGet,
    OperationList,
    /// A custom method, such as Compute Engine setLabels, that writes every
    /// field of its request onto an existing resource.
    Set,
}

impl Kind {
    pub fn verb(self) -> &'static str {
        match self {
            Self::Create => "create",
            Self::Get | Self::OperationGet => "get",
            Self::List | Self::OperationList => "list",
            Self::Patch | Self::Replace => "update",
            Self::Delete => "delete",
            Self::Set => "set",
        }
    }
}

#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Hooks {
    pub check: Option<String>,
    pub check_query: Option<String>,
    pub transition: Option<String>,
    pub read: Option<String>,
    pub unwrap: Option<String>,
    pub fit: Option<String>,
    pub conflict: Option<String>,
    pub settle: Option<String>,
    pub derive: Option<String>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Binding {
    pub kind: Kind,
    /// Empty for operations and for directories that are no collection.
    #[serde(default)]
    pub collection: String,
    #[serde(default)]
    pub refuse: Vec<String>,
    /// The field that guards an update: it must equal the stored one, which
    /// is then made anew.
    #[serde(default)]
    pub fingerprint: String,
    #[serde(default)]
    pub permission: String,
    #[serde(default)]
    pub hooks: Hooks,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Reference {
    collection: String,
    #[serde(default)]
    or: Option<Vec<String>>,
    /// Whether the named resource cannot be deleted meanwhile.
    #[serde(default)]
    pub blocks: bool,
    /// The query parameter of a deletion that lifts `blocks`.
    #[serde(default, rename = "Override")]
    pub lifted: String,
}

impl Reference {
    pub fn targets(&self) -> impl Iterator<Item = &str> {
        std::iter::once(&self.collection)
            .chain(self.or.iter().flatten())
            .map(String::as_str)
    }
}

/// One collection of an API. `bindings.json` explains each field by example;
/// the meaning of the less obvious ones stands here.
#[derive(Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Collection {
    #[serde(rename = "ID")]
    pub id: String,
    pub schema: String,
    pub parent: String,
    /// A segment without a resource of its own between the parent and this
    /// collection, such as a Firestore collection group.
    pub implicit: String,
    implicit_pattern: String,
    /// The ID of a new resource comes from this query parameter, or from this
    /// field of the body, or else from the server.
    #[serde(rename = "IDParam")]
    pub id_param: String,
    #[serde(rename = "IDField")]
    pub id_field: String,
    #[serde(rename = "IDPattern")]
    id_pattern: String,
    /// The field `name` holds the ID alone.
    pub short_name: bool,
    /// The ID field holds the full resource name.
    pub full_name: bool,
    limit: i64,
    /// The limit counts the resources of the project, not of the parent.
    pub project_limit: bool,
    pub every_location: bool,
    /// Compute Engine pages: by name, 500 at most.
    pub name_ordered_pages: bool,
    pub generate: Map<String, Value>,
    pub mutable: Vec<String>,
    pub permission: String,
    /// Fields that the schema marks as required although another one may take
    /// their place.
    pub relax: Vec<String>,
    /// Fields that a new resource needs although the schema does not say so;
    /// of `a|b` one is enough.
    pub needs: Vec<String>,
    pub cascade: bool,
    pub references: BTreeMap<String, Reference>,
    /// Why a new resource never becomes ready. Its operation stays open.
    pub awaits: String,
    /// Stored values that forbid a deletion.
    pub protection: Map<String, Value>,
    /// The collection whose resource holds the operations of this one.
    pub operations: String,
    message: String,
    pub zonal: bool,
    pub global: bool,
    pub regional: bool,
    /// Fields that only `view=FULL` returns.
    pub full_view_fields: Vec<String>,
    pub unsupported: Vec<String>,
    pub hooks: Hooks,
    #[serde(skip)]
    patterns: OnceLock<[Option<Regex>; 2]>,
}

impl Collection {
    /// The protobuf message of the resource in the response of an operation.
    pub fn message(&self) -> &str {
        if self.message.is_empty() {
            &self.schema
        } else {
            &self.message
        }
    }

    pub fn limit(&self) -> i64 {
        if self.limit == 0 {
            rules::RESOURCES
        } else {
            self.limit
        }
    }

    fn patterns(&self) -> &[Option<Regex>; 2] {
        self.patterns.get_or_init(|| {
            [&self.id_pattern, &self.implicit_pattern].map(|text| {
                (!text.is_empty()).then(|| Regex::new(text).expect("reviewed ID pattern"))
            })
        })
    }

    pub fn valid_id(&self, id: &str) -> bool {
        match &self.patterns()[0] {
            Some(pattern) => pattern.is_match(id),
            None => rules::resource_id(id),
        }
    }

    pub fn pattern(&self) -> &str {
        if self.id_pattern.is_empty() {
            rules::ID_PATTERN
        } else {
            &self.id_pattern
        }
    }

    pub fn valid_implicit(&self, id: &str) -> bool {
        match &self.patterns()[1] {
            Some(pattern) => pattern.is_match(id),
            None => rules::resource_id(id),
        }
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Api {
    pub key: String,
    pub title: String,
    pub issues: Vec<i64>,
    /// Empty for flat APIs, which answer with an operation of their own.
    #[serde(default, rename = "TypeURL")]
    pub type_url: String,
    /// `location`, `project` or `zonal`.
    pub scope: String,
    /// The start of every selfLink. It selects the flat conventions of
    /// Compute Engine.
    #[serde(default)]
    pub self_link: String,
    pub collections: BTreeMap<String, Collection>,
    pub order: Vec<String>,
    pub bindings: BTreeMap<String, Binding>,
    #[serde(default)]
    pub unavailable: Vec<String>,
    #[serde(default)]
    unserved: BTreeMap<String, String>,
}

impl Api {
    pub fn flat(&self) -> bool {
        !self.self_link.is_empty()
    }

    /// Flat paths name global, a region or a zone instead of a location.
    pub fn placed(&self) -> bool {
        self.scope == "zonal"
    }

    pub fn ordered(&self) -> impl Iterator<Item = &Collection> {
        self.order.iter().map(|id| &self.collections[id])
    }

    /// Why an official method is not served, where the review gives a reason.
    /// A key with a final dot covers all methods below it.
    pub fn refusal(&self, name: &str, method: &str) -> String {
        let mut text = format!("Method {name}.{method} is not implemented by the simulator.");
        for (id, reason) in &self.unserved {
            if id == method || id.ends_with('.') && method.starts_with(id.as_str()) {
                text.push(' ');
                text.push_str(reason);
            }
        }
        text
    }
}

/// An official route, taken apart at its slashes.
pub(super) struct Template {
    pub method: String,
    pub http_method: String,
    pub segments: Vec<String>,
    /// The custom verb behind a colon, or nothing.
    pub verb: String,
}

pub(super) struct Service {
    pub api: Api,
    text: &'static str,
    model: OnceLock<(Model, Vec<Template>)>,
}

/// The few facts about a model that do not need all of its schemas.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Summary {
    pub version: String,
    #[serde(default)]
    pub service_path: String,
    pub routes: BTreeMap<String, serde::de::IgnoredAny>,
}

impl Service {
    pub fn name(&self) -> &str {
        self.api.key.split('.').next().unwrap_or_default()
    }

    fn load(&self) -> &(Model, Vec<Template>) {
        self.model.get_or_init(|| {
            let model: Model = serde_json::from_str(self.text).expect("pinned discovery model");
            let templates = model
                .routes
                .iter()
                .map(|(id, route)| template(id, &route.http_method, &route.flat_path))
                .collect();
            (model, templates)
        })
    }

    pub fn model(&self) -> &Model {
        &self.load().0
    }

    pub fn templates(&self) -> &[Template] {
        &self.load().1
    }

    pub fn schema(&self, name: &str) -> Option<&Property> {
        self.model().schemas.get(name)
    }

    pub fn summary(&self) -> Summary {
        serde_json::from_str(self.text).expect("pinned discovery model")
    }
}

fn template(id: &str, http_method: &str, flat: &str) -> Template {
    let mut segments: Vec<String> = flat
        .trim_matches('/')
        .split('/')
        .map(str::to_owned)
        .collect();
    let mut verb = String::new();
    if let Some(last) = segments.last_mut()
        && let Some((before, after)) = last.split_once(':')
        && (before.ends_with('}') || !before.contains('{'))
    {
        verb = after.to_owned();
        *last = before.to_owned();
    }
    Template {
        method: id.to_owned(),
        http_method: http_method.to_owned(),
        segments,
        verb,
    }
}

macro_rules! models {
    ($($key:literal)*) => {
        &[$(($key, include_str!(concat!(
            "../../../../../internal/gcp/catalog/models/", $key, ".json"
        )))),*]
    };
}
const MODELS: &[(&str, &str)] = models!(
    "alloydb.v1"
    "apigateway.v1"
    "artifactregistry.v1"
    "backupdr.v1"
    "biglake.v1"
    "blockchainnodeengine.v1"
    "cloudbuild.v1"
    "clouddeploy.v1"
    "cloudlocationfinder.v1"
    "composer.v1"
    "compute.v1"
    "dataform.v1"
    "datafusion.v1"
    "dataplex.v1"
    "dataproc.v1"
    "datastream.v1"
    "developerconnect.v1"
    "file.v1"
    "firebaseapphosting.v1"
    "firestore.v1"
    "gkebackup.v1"
    "hypercomputecluster.v1"
    "ids.v1"
    "logging.v2"
    "looker.v1"
    "lustre.v1"
    "managedkafka.v1"
    "memcache.v1"
    "metastore.v1"
    "monitoring.v3"
    "netapp.v1"
    "networkconnectivity.v1"
    "networkmanagement.v1"
    "networksecurity.v1"
    "networkservices.v1"
    "osconfig.v1"
    "redis.v1"
    "securesourcemanager.v1"
    "servicedirectory.v1"
    "spanner.v1"
    "vmwareengine.v1"
    "workloadmanager.v1"
    "workstations.v1"
);

pub(super) static SERVICES: LazyLock<BTreeMap<String, Service>> = LazyLock::new(|| {
    let apis: Vec<Api> = serde_json::from_str(include_str!(
        "../../../../generated/gcp-catalog/bindings.json"
    ))
    .expect("generated bindings");
    apis.into_iter()
        .map(|api| {
            let (_, text) = MODELS
                .iter()
                .find(|(key, _)| *key == api.key)
                .expect("a pinned model for every reviewed API");
            let service = Service {
                api,
                text,
                model: OnceLock::new(),
            };
            (service.name().to_owned(), service)
        })
        .collect()
});

/// The service that the first segment of a provider-relative path names.
pub(super) fn service(path: &str) -> Option<&'static Service> {
    SERVICES.get(path.trim_start_matches('/').split('/').next()?)
}
