//! A parsed template and what it says before the stack exists.
use super::{
    constant::constant,
    document::decode,
    error::{Error, Result, refuse},
    gateway_stages::KeptStages,
    types::*,
    value::{Fields, FieldsMut, is, is_null, object, results},
    yaml,
};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::Arc,
};
use tenka_sim_rules::cfn::{Object, Value};

pub(super) const METADATA_KEY: &str = "TenkaProvisioning";
pub(super) const MAX_SOURCE: usize = 1 << 20;
const MAX_LOGICAL_ID: usize = 255;

/// The resources in the text of a template, which nobody has to understand. It is 0 if
/// the text cannot be read.
pub fn template_size(source: &[u8]) -> usize {
    let inside = |node: yaml::Node, name: &str| {
        let found = (node.kind == yaml::Kind::Mapping).then(|| {
            let mut members = node.content.into_iter();
            while let (Some(key), Some(value)) = (members.next(), members.next()) {
                if key.value == name {
                    return Some(value);
                }
            }
            None
        });
        found.flatten()
    };
    yaml::document(source)
        .ok()
        .and_then(|mut document| inside(document.content.pop()?, "Resources"))
        .filter(|resources| resources.kind == yaml::Kind::Mapping)
        .map_or(0, |resources| resources.content.len() / 2)
}

/// A parsed template and the exact text it came from.
#[derive(Clone)]
pub struct Template {
    pub(super) source: Vec<u8>,
    /// `Values` of this template see it as it is when they are made.
    pub(super) document: Arc<Object>,
    pub(super) region: String,
    /// The properties that a resource with a helper keeps, by logical ID.
    pub(super) kept: BTreeMap<String, Object>,
    /// By the logical ID of a REST API with a helper.
    pub(super) gateways: BTreeMap<String, KeptStages>,
    /// The IDs of the resources that the stack has, by logical ID.
    pub(super) physical: BTreeMap<String, String>,
}

/// Maps an ARN that the emulator lacks to a local equivalent.
pub type Replacements = BTreeMap<String, String>;

/// Accepts JSON or YAML with CloudFormation short tags.
pub fn parse(source: &[u8], region: &str) -> Result<Template> {
    if source.len() > MAX_SOURCE {
        return refuse(format!("template exceeds {MAX_SOURCE} bytes"));
    }
    let document = decode(source)?;
    if document.at("Resources").object().is_none() {
        return refuse("template has no Resources");
    }
    Ok(Template {
        source: source.into(),
        document: Arc::new(document),
        region: region.into(),
        kept: BTreeMap::new(),
        gateways: BTreeMap::new(),
        physical: BTreeMap::new(),
    })
}

/// Whether a text says that `Template::render` wrote it. Only `original` shows whether
/// that is true.
pub fn prepared(text: &[u8]) -> bool {
    decode(text).is_ok_and(|document| !is_null(document.at("Metadata").at(METADATA_KEY)))
}

/// The property that refers to content outside the stack, and how its ARNs begin.
pub(super) fn arn_property(kind: &str) -> Option<(&'static str, &'static str)> {
    match kind {
        ROLE => Some(("ManagedPolicyArns", "arn:aws:iam::aws:policy/")),
        FUNCTION => Some(("Layers", "arn:aws:lambda:")),
        _ => None,
    }
}

impl Template {
    pub(super) fn resources(&self) -> &Object {
        self.document.at("Resources").fields()
    }

    pub(super) fn resource(&self, id: &str) -> &Value {
        self.resources().at(id)
    }

    pub(super) fn kind(&self, id: &str) -> &str {
        self.resource(id).at("Type").text()
    }

    /// Puts a resource into the template.
    pub(super) fn insert(&mut self, id: String, resource: Value) {
        let document = Arc::make_mut(&mut self.document);
        let section = document
            .entry("Resources".into())
            .or_insert_with(|| object([]));
        if let Some(resources) = section.fields_mut() {
            resources.insert(id, resource);
        }
    }

    pub(super) fn resource_mut(&mut self, id: &str) -> Option<&mut Value> {
        Arc::make_mut(&mut self.document)
            .at_mut("Resources")?
            .at_mut(id)
    }

    pub(super) fn properties_mut(&mut self, id: &str) -> Option<&mut Object> {
        self.resource_mut(id)?.at_mut("Properties")?.fields_mut()
    }

    /// Visits the resources of these types in the order of their IDs.
    pub(super) fn each(
        &self,
        selected: &[&str],
        mut visit: impl FnMut(&str, &str, &Value) -> Result,
    ) -> Result {
        for (id, resource) in self.resources() {
            let kind = resource.at("Type").text();
            if selected.contains(&kind) {
                visit(id, kind, resource).map_err(|error| error.within(id))?;
            }
        }
        Ok(())
    }

    /// The IDs and types of the resources of these types, in order.
    pub(super) fn selected<'a>(&self, selected: &[&'a str]) -> Vec<(String, &'a str)> {
        let resources = self.resources().iter();
        resources
            .filter_map(|(id, resource)| {
                let kind = resource.at("Type").text();
                let kind = selected.iter().find(|one| **one == kind)?;
                Some((id.clone(), *kind))
            })
            .collect()
    }

    /// Changes the properties of the resources of these types, in order.
    pub(super) fn change(
        &mut self,
        selected: &[&str],
        mut visit: impl FnMut(&str, &str, &mut Object) -> Result,
    ) -> Result {
        for (id, kind) in self.selected(selected) {
            if let Some(properties) = self.properties_mut(&id) {
                visit(&id, kind, properties).map_err(|error| error.within(&id))?;
            }
        }
        Ok(())
    }

    /// Names the caller's own text, if it is not the one that `parse` got. `original`
    /// returns it.
    pub fn keep(&mut self, source: Vec<u8>) {
        self.source = source;
    }

    /// Whether `text` is the source of the template.
    pub fn is(&self, text: &[u8]) -> bool {
        self.source == text
    }

    /// A scalable target of the template without tags. `render` moves them to a helper.
    pub fn untagged(&self, id: &str) -> bool {
        self.kind(id) == TARGET_TYPE
            && is_null(self.resource(id).at("Properties").at("Tags"))
            && self.kind(&format!("{id}{TAGS_SUFFIX}")) != TAGS_TYPE
    }

    /// Refuses metadata that `render` would replace.
    pub fn check_metadata(&self) -> Result {
        match self.document.get("Metadata") {
            None => Ok(()),
            Some(Value::Object(metadata)) if metadata.contains_key(METADATA_KEY) => {
                refuse("the template contains reserved metadata")
            }
            Some(Value::Object(_)) => Ok(()),
            Some(_) => refuse("the Metadata section of the template must be an object"),
        }
    }

    pub fn has(&self, kind: &str) -> bool {
        let mut resources = self.resources().values();
        resources.any(|resource| is(resource.at("Type"), kind))
    }

    /// A stack whose template the emulator would read by itself.
    pub fn nested(&self) -> bool {
        self.has("AWS::CloudFormation::Stack")
    }

    /// The AWS managed policies and layers that the selected types use and whose ARN
    /// does not depend on another resource.
    pub fn external(&self, selected: &[&str]) -> Vec<String> {
        let mut found = BTreeSet::new();
        for (id, kind) in self.selected(selected) {
            let Some((property, prefix)) = arn_property(kind) else {
                continue;
            };
            let mut value = self.resource(&id).at("Properties").at(property).clone();
            self.replace(&mut value, &mut |arn| {
                if arn.starts_with(prefix) {
                    found.insert(arn.to_owned());
                }
                None
            });
        }
        found.into_iter().collect()
    }

    /// Replaces each constant text that `choose` accepts. The arguments of a function
    /// whose result depends on the stack are no ARNs.
    fn replace(&self, value: &mut Value, choose: &mut dyn FnMut(&str) -> Option<String>) {
        replace(value, &self.region, choose);
    }

    /// Whether the template can hold one more resource with this name. Parameters and
    /// resources share their names.
    pub(super) fn free(&self, id: &str) -> Result {
        let parameters = self.document.at("Parameters").fields();
        if self.resources().contains_key(id) || parameters.contains_key(id) {
            refuse(format!("logical ID {id} is reserved"))
        } else if id.len() > MAX_LOGICAL_ID {
            refuse(format!(
                "logical ID {id} has more than {MAX_LOGICAL_ID} characters"
            ))
        } else {
            Ok(())
        }
    }

    /// The resources that only the emulator can name, such as those of Fn::ForEach.
    pub(super) fn generates(&self) -> bool {
        self.resources().keys().any(|id| id.starts_with("Fn::"))
    }
}

pub(super) fn replace(
    value: &mut Value,
    region: &str,
    choose: &mut dyn FnMut(&str) -> Option<String>,
) {
    results(value, &mut |value| {
        let replacement = constant(value, region).and_then(|text| choose(&text));
        if let Some(replacement) = replacement {
            *value = Value::String(replacement);
        }
    });
}

/// Puts the texts of failures together as Go's `errors.Join` does.
pub(super) fn join_errors(errors: impl IntoIterator<Item = Result>) -> Result {
    let texts: Vec<_> = errors
        .into_iter()
        .filter_map(|result| result.err().map(|error| error.to_string()))
        .collect();
    if texts.is_empty() {
        Ok(())
    } else {
        Err(Error::Text(texts.join("\n")))
    }
}
