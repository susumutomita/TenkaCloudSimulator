//! Bind generated declarations to the reviewed official model. Keep all
//! additional declarative fields for the operation executor.
use super::{Source, model::Model};
use anyhow::{Context, Result, ensure};
use serde::Deserialize;
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Definition {
    pub model: String,
    pub title: String,
    #[serde(rename = "IAMPrefix")]
    pub iam_prefix: String,
    pub issues: Vec<u64>,
    pub bounds: Vec<String>,
    #[serde(default)]
    pub global: bool,
    #[serde(default)]
    pub resources: Vec<Value>,
    #[serde(default)]
    pub questions: Vec<Value>,
    pub ops: Vec<Value>,
    #[serde(flatten)]
    pub attributes: BTreeMap<String, Value>,
}

pub struct Service {
    definition: Definition,
    model: Model,
    operations: BTreeMap<String, (usize, OperationKind)>,
    pub(crate) profiling_group_status: bool,
    pub(crate) hooks: Option<&'static crate::table::Hooks>,
    pub(crate) input_check: Option<crate::table::ResolveCheck>,
    callbacks: &'static [&'static str],
    pub(crate) attached: BTreeMap<&'static str, crate::attach::Hook>,
}

/// Classification of the operation's own function sites. A table operation
/// may still depend on service-wide or resource-specific callbacks.
#[derive(PartialEq, Eq, Debug, Copy, Clone)]
pub enum OperationKind {
    Table,
    Hooks,
    Handler,
}

pub enum Route<'a> {
    Declared {
        spec: &'a Value,
        kind: OperationKind,
    },
    OfficialOnly,
    Unknown,
}

fn field<'a>(v: &'a Value, k: &str) -> Result<&'a str> {
    v.get(k)
        .and_then(Value::as_str)
        .filter(|x| !x.is_empty())
        .with_context(|| format!("missing catalog field {k}"))
}

impl Service {
    pub fn definition(&self) -> &Definition {
        &self.definition
    }
    pub fn model(&self) -> &Model {
        &self.model
    }
    pub(crate) fn bind(source: &Source) -> Result<Self> {
        let spec: Definition = serde_json::from_slice(source.spec)?;
        let model: Model = serde_json::from_slice(source.model)?;
        model.validate()?;
        ensure!(
            spec.model == source.name
                && !spec.title.is_empty()
                && !spec.iam_prefix.is_empty()
                && !spec.issues.is_empty(),
            "invalid service identity"
        );
        let mut kinds = BTreeSet::new();
        for res in &spec.resources {
            let kind = field(res, "Kind")?;
            let shape = field(res, "Shape")?;
            ensure!(
                kinds.insert(kind)
                    && model
                        .shapes
                        .get(shape)
                        .is_some_and(|s| s.kind == "structure"),
                "duplicate kind or missing structure {kind}"
            );
            ensure!(
                field(res, "ARN")?.starts_with("arn:{partition}:")
                    && ["ARNMember", "NameMember", "IDMember"]
                        .iter()
                        .any(|k| field(res, k).is_ok()),
                "no ARN or identity for {kind}"
            );
            if let Some(summary) = res.get("Summary") {
                ensure!(
                    model
                        .shapes
                        .contains_key(summary.as_str().context("invalid summary")?),
                    "missing summary for {kind}"
                );
            }
        }
        for res in &spec.resources {
            if let Some(parent) = res.get("Parent").and_then(Value::as_str) {
                ensure!(
                    if res.get("ParentService").is_some() {
                        spec.attributes.contains_key("Preflight")
                    } else {
                        kinds.contains(parent)
                    },
                    "unresolved parent {parent}"
                );
            }
        }
        let mut operations = BTreeMap::new();
        for (i, op) in spec.ops.iter().enumerate() {
            let name = field(op, "Name")?;
            ensure!(
                model.operations.contains_key(name),
                "operation {name} absent from official subset"
            );
            let kind = field(op, "Kind")?;
            if matches!(
                kind,
                "create" | "read" | "list" | "update" | "delete" | "put"
            ) {
                let resource = op
                    .get("Resource")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                ensure!(
                    kinds.contains(resource) || (resource.is_empty() && op.get("Handle").is_some()),
                    "unknown resource for {name}"
                );
            }
            let mode = if op.get("Handle").is_some() {
                OperationKind::Handler
            } else if op
                .as_object()
                .unwrap()
                .values()
                .filter_map(Value::as_str)
                .any(|v| source.hooks.binary_search(&v).is_ok())
            {
                OperationKind::Hooks
            } else {
                OperationKind::Table
            };
            ensure!(
                operations.insert(name.into(), (i, mode)).is_none(),
                "duplicate operation {name}"
            );
        }
        for question in &spec.questions {
            ensure!(
                operations.contains_key(field(question, "Op")?),
                "catalog {} question {} names an unbound operation",
                spec.model,
                field(question, "Path")?
            );
        }
        ensure!(
            operations.len() == model.operations.len(),
            "incomplete official operation binding"
        );
        let service = Self {
            definition: spec,
            model,
            operations,
            callbacks: source.hooks,
            attached: BTreeMap::new(),
            profiling_group_status: false,
            hooks: None,
            input_check: None,
        };
        service.check_sites()?;
        Ok(service)
    }

    fn check_sites(&self) -> Result<()> {
        let d = &self.definition;
        let mut sites = BTreeSet::new();
        for key in ["Preflight", "Ports"] {
            if let Some(value) = d.attributes.get(key) {
                register(&mut sites, &d.model, key, value)?;
            }
        }
        for (list, id, group, keys) in [
            (
                &d.ops,
                "Name",
                "",
                &[
                    "Handle",
                    "Check",
                    "Record",
                    "AuthorizeResource",
                    "AuthorizeEach",
                    "CheckInUse",
                    "Keep",
                    "CheckDelete",
                    "Merged",
                    "CheckUpdate",
                    "Guard",
                    "Answer",
                    "CheckReplacement",
                    "Patch",
                ][..],
            ),
            (
                &d.resources,
                "Kind",
                "Resources.",
                &[
                    "CheckCreate",
                    "InitDocument",
                    "At",
                    "ProjectResponse",
                    "CheckRef",
                    "Gone",
                    "Supplied",
                    "Same",
                    "IDPrefix",
                ][..],
            ),
            (&d.questions, "Path", "Questions.", &["Answer"][..]),
        ] {
            for item in list {
                let owner = format!("{}.{group}{}", d.model, field(item, id)?);
                for key in keys {
                    if let Some(value) = item.get(*key) {
                        register(&mut sites, &owner, key, value)?;
                    }
                }
            }
        }
        ensure!(
            sites.iter().copied().eq(self.callbacks.iter().copied()),
            "function index and declarations disagree"
        );
        Ok(())
    }

    /// A site that still waits for its function.
    pub(crate) fn is_callback(&self, value: &Value) -> bool {
        value
            .as_str()
            .is_some_and(|id| self.is_site(id) && !self.attached.contains_key(id))
    }
    pub(crate) fn is_site(&self, id: &str) -> bool {
        self.callbacks.binary_search(&id).is_ok()
    }
    pub(crate) fn declares(&self, operation: &str) -> bool {
        self.operations.contains_key(operation)
    }
    /// An operation whose sites all have their function is a table operation.
    pub(crate) fn settle(&mut self) {
        for (index, kind) in self.operations.values_mut() {
            let open = self.definition.ops[*index].as_object().is_some_and(|op| {
                op.values().filter_map(Value::as_str).any(|id| {
                    self.callbacks.binary_search(&id).is_ok() && !self.attached.contains_key(id)
                })
            });
            if !open {
                *kind = OperationKind::Table;
            }
        }
    }

    pub fn route(&self, name: &str) -> Route<'_> {
        if let Some(&(index, kind)) = self.operations.get(name) {
            Route::Declared {
                spec: &self.definition.ops[index],
                kind,
            }
        } else if self.model.routes.contains_key(name) {
            Route::OfficialOnly
        } else {
            Route::Unknown
        }
    }

    pub fn missing<'a>(
        &'a self,
        registered: &'a BTreeSet<String>,
    ) -> impl Iterator<Item = &'static str> + 'a {
        self.callbacks
            .iter()
            .copied()
            .filter(|id| !registered.contains(*id))
    }
}

fn register<'a>(
    sites: &mut BTreeSet<&'a str>,
    owner: &str,
    key: &str,
    value: &'a Value,
) -> Result<()> {
    let id = value.as_str().context("invalid function name")?;
    let suffix = if key == "IDPrefix" {
        "idPrefix".to_owned()
    } else {
        key[..1].to_ascii_lowercase() + &key[1..]
    };
    ensure!(
        id == format!("{owner}.{suffix}") && sites.insert(id),
        "invalid callback at {owner}.{key}"
    );
    Ok(())
}

impl Service {
    pub(crate) fn effective(&mut self) -> Result<()> {
        crate::effective::apply(&self.definition.model, &mut self.model)
    }

    pub(crate) fn code_star(&self) -> Result<Self> {
        ensure!(
            self.definition.model == "codeconnections",
            "unexpected legacy endpoint"
        );
        let mut legacy = crate::load("codeconnections")?;
        legacy.hooks = self.hooks;
        legacy.definition.iam_prefix = "codestar-connections".into();
        for res in &mut legacy.definition.resources {
            res["ARN"] = field(res, "ARN")?
                .replacen(":codeconnections:", ":codestar-connections:", 1)
                .into();
        }
        Ok(legacy)
    }
}
