//! The discovery document of the Admin API: the methods and their paths, their
//! parameters and the fields of their messages.
use serde::Deserialize;
use std::{collections::BTreeMap, sync::LazyLock};

#[derive(Deserialize)]
pub struct Model {
    /// All official methods. A method without a description in methods is not
    /// served.
    pub routes: BTreeMap<String, Route>,
    pub methods: BTreeMap<String, Method>,
    schemas: BTreeMap<String, Schema>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Route {
    http_method: String,
    flat_path: String,
}

#[derive(Deserialize)]
pub struct Method {
    #[serde(default)]
    parameters: BTreeMap<String, Parameter>,
    /// The message in the body, for a method that takes one.
    pub request: Option<String>,
}

#[derive(Deserialize)]
struct Parameter {
    location: String,
}

#[derive(Deserialize)]
struct Schema {
    #[serde(default)]
    properties: BTreeMap<String, Property>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Property {
    #[serde(default)]
    read_only: bool,
}

pub static MODEL: LazyLock<Model> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../../internal/gcp/appengine/model.json"
    ))
    .expect("pinned App Engine model")
});

/// What the service does with a field of a request.
#[derive(Debug, PartialEq, Eq)]
pub enum Field {
    Official,
    /// The service sets it, and a client may send it back.
    Output,
    Unknown,
}

/// Fields that the document marks only in their text, or that the service
/// assigns.
const OUTPUT: &[(&str, &str)] = &[
    ("Version", "createTime"),
    ("Version", "name"),
    ("Application", "name"),
    ("Service", "id"),
    ("Service", "name"),
];

impl Method {
    pub fn reads(&self, parameter: &str) -> bool {
        self.parameters
            .get(parameter)
            .is_some_and(|p| p.location == "query")
    }
}

impl Route {
    /// The IDs in a path of this method, and how many of its parts are fixed.
    /// The last part may end in a colon and a verb.
    fn read<'a, 'b>(&'a self, parts: &'b [String]) -> Option<(BTreeMap<&'a str, &'b str>, usize)> {
        let template: Vec<&str> = self.flat_path.split('/').collect();
        if template.len() != parts.len() {
            return None;
        }
        let (mut ids, mut fixed) = (BTreeMap::new(), 0);
        for (i, (template, part)) in template.iter().zip(parts).enumerate() {
            let (mut template, mut part) = (*template, part.as_str());
            if i + 1 == parts.len() {
                let (base, verb) = template.split_once(':').unwrap_or((template, ""));
                let (given, asked) = part.split_once(':').unwrap_or((part, ""));
                if verb != asked || part.contains(':') == verb.is_empty() || given.is_empty() {
                    return None;
                }
                (template, part) = (base, given);
            }
            if let Some(name) = template.strip_prefix('{') {
                ids.insert(name.trim_end_matches('}'), part);
            } else if template == part {
                fixed += 1;
            } else {
                return None;
            }
        }
        Some((ids, fixed))
    }
}

impl Model {
    /// The method of a decoded path. The one with the most fixed parts wins.
    pub fn find(&self, method: &str, parts: &[String]) -> Option<(&str, BTreeMap<&str, String>)> {
        let mut best: Option<(&str, BTreeMap<&str, &str>, usize)> = None;
        for (id, route) in self.routes.iter().filter(|r| r.1.http_method == method) {
            if let Some((ids, fixed)) = route.read(parts)
                && best.as_ref().is_none_or(|best| fixed > best.2)
            {
                best = Some((id, ids, fixed));
            }
        }
        best.map(|(id, ids, _)| {
            let ids = ids.into_iter().map(|(name, id)| (name, id.into()));
            (id, ids.collect())
        })
    }

    pub fn field(&self, schema: &str, name: &str) -> Field {
        let property = self
            .schemas
            .get(schema)
            .and_then(|s| s.properties.get(name));
        match property {
            None => Field::Unknown,
            Some(p) if p.read_only || OUTPUT.contains(&(schema, name)) => Field::Output,
            Some(_) => Field::Official,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_path_names_one_method() {
        let find = |method: &str, path: &str| {
            let parts: Vec<String> = path.split('/').map(Into::into).collect();
            let (id, ids) = MODEL.find(method, &parts)?;
            let ids: Vec<String> = ids.into_values().collect();
            Some(format!("{id} {}", ids.join(" ")))
        };
        for (method, path, expected) in [
            ("GET", "v1/apps/a", "apps.get a"),
            ("POST", "v1/apps/a:repair", "apps.repair a"),
            (
                "POST",
                "v1/apps/a/firewall/ingressRules:batchUpdate",
                "apps.firewall.ingressRules.batchUpdate a",
            ),
            (
                "GET",
                "v1/apps/a/services/b/versions/c",
                "apps.services.versions.get a b c",
            ),
        ] {
            assert_eq!(find(method, path).as_deref(), Some(expected));
        }
        for (method, path) in [
            ("PUT", "v1/apps/a"),
            ("GET", "v1/apps/a:"),
            ("GET", "v1/apps/a:stop"),
            ("GET", "v1/apps/:listRuntimes"),
            ("GET", "v1/other/a"),
        ] {
            assert_eq!(find(method, path), None, "{method} {path}");
        }
    }

    #[test]
    fn a_field_is_known_by_its_message() {
        assert_eq!(MODEL.field("Version", "createTime"), Field::Output);
        assert_eq!(MODEL.field("Version", "diskUsageBytes"), Field::Output);
        assert_eq!(MODEL.field("Version", "handlers"), Field::Official);
        assert_eq!(MODEL.field("Version", "Handlers"), Field::Unknown);
    }
}
