//! Fields that name another resource of the same API. The named one has to
//! exist, the stored form is its full name, and a blocking reference keeps it
//! from being deleted.
use super::{
    Map, Result,
    call::Call,
    invalid, missing,
    spec::{Collection, Reference},
    store::{self, Row},
};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_rules::gcp::{PROJECT, catalog as rules};

/// Visit every text at a path such as `network`, `healthChecks[]` or
/// `nats[].subnetworks[].name`.
pub(super) fn each(
    value: &mut Value,
    path: &str,
    visit: &mut dyn FnMut(&mut String) -> Result<()>,
) -> Result<()> {
    if path.is_empty() {
        return match value {
            Value::String(text) => visit(text),
            _ => Ok(()),
        };
    }
    match value {
        Value::Object(object) => inside(object, path, visit),
        _ => Ok(()),
    }
}

pub(super) fn inside(
    object: &mut Map,
    path: &str,
    visit: &mut dyn FnMut(&mut String) -> Result<()>,
) -> Result<()> {
    let (head, rest) = path.split_once('.').unwrap_or((path, ""));
    let field = head.strip_suffix("[]").unwrap_or(head);
    let Some(child) = object.get_mut(field) else {
        return Ok(());
    };
    if field == head {
        return each(child, rest, visit);
    }
    for item in child.as_array_mut().into_iter().flatten() {
        each(item, rest, visit)?;
    }
    Ok(())
}

impl Call<'_> {
    /// A URL, a part of one or a resource name as the name in this project.
    pub fn resolve(&self, value: &str) -> Option<String> {
        let model = self.service.model();
        let api = &self.service.api;
        let root = format!("{}{}", model.root_url, model.service_path);
        let short = [api.self_link.as_str(), root.as_str()]
            .into_iter()
            .filter(|prefix| !prefix.is_empty())
            .find_map(|prefix| value.strip_prefix(prefix))
            .unwrap_or(value);
        let placed = ["global/", "regions/", "zones/"];
        let name = if api.placed() && placed.iter().any(|p| short.starts_with(p)) {
            format!("projects/{PROJECT}/{short}")
        } else {
            rules::normalize(short)
        };
        (name.starts_with("projects/") && name.split('/').count() >= 4 && !name.contains("//"))
            .then_some(name)
    }

    /// The stored form of a resource name.
    pub fn canonical(&self, name: &str) -> String {
        if self.flat() {
            self.link(name)
        } else {
            name.to_owned()
        }
    }

    fn named(
        &self,
        tx: &Transaction<'_>,
        path: &str,
        reference: &Reference,
        value: &str,
    ) -> Result<String> {
        let name = self.resolve(value);
        if name.is_none() && self.flat() {
            return Err(invalid(format!(
                "Invalid value for field '{path}': '{value}'. The URL is malformed."
            )));
        }
        let lost = |name: &str| {
            missing(format!(
                "Referenced resource '{name}' in field '{path}' was not found."
            ))
        };
        let name = name.ok_or_else(|| lost(value))?;
        let Some(row) = store::find(tx, self.service.name(), &name)? else {
            return Err(if self.flat() {
                missing(format!("The resource '{name}' was not found."))
            } else {
                lost(value)
            });
        };
        if reference.targets().any(|target| target == row.collection) {
            return Ok(self.canonical(&name));
        }
        // Compute Engine refuses a resource of another type. The other
        // services do not find it in the named collection.
        if self.flat() {
            let targets: Vec<&str> = reference.targets().collect();
            return Err(invalid(format!(
                "Field '{path}' must name a {} resource.",
                targets.join(" or ")
            )));
        }
        Err(lost(&name))
    }

    /// Resolve the references of a document that is about to be stored: all
    /// of a new one, and those in the written fields of an update. So a weak
    /// reference to a deleted resource does not block other updates.
    pub fn references(
        &self,
        tx: &Transaction<'_>,
        c: &Collection,
        document: &mut Map,
        written: Option<&[&str]>,
    ) -> Result<()> {
        for (path, reference) in &c.references {
            let field = path.split('.').next().unwrap_or_default();
            let field = field.strip_suffix("[]").unwrap_or(field);
            if written.is_some_and(|fields| !fields.contains(&field)) {
                continue;
            }
            inside(document, path, &mut |value| {
                *value = self.named(tx, path, reference, value)?;
                Ok(())
            })?;
        }
        Ok(())
    }

    /// A resource outside of the deleted tree that still names this one.
    pub fn referrer(&self, tx: &Transaction<'_>, row: &Row) -> Result<Option<String>> {
        let want = self.canonical(&row.name);
        for c in self.service.api.ordered() {
            let paths: Vec<&str> = c
                .references
                .iter()
                .filter(|(_, r)| r.blocks && !(!r.lifted.is_empty() && self.set(&r.lifted)))
                .filter(|(_, r)| r.targets().any(|target| target == row.collection))
                .map(|(path, _)| path.as_str())
                .collect();
            if paths.is_empty() {
                continue;
            }
            for mut user in store::collection(tx, self.service.name(), &c.id)? {
                if user.name == row.name
                    || user
                        .name
                        .strip_prefix(&row.name)
                        .is_some_and(|rest| rest.starts_with('/'))
                {
                    continue;
                }
                let mut found = false;
                for path in &paths {
                    inside(&mut user.document, path, &mut |value| {
                        found |= *value == want;
                        Ok(())
                    })?;
                }
                if found {
                    return Ok(Some(user.name));
                }
            }
        }
        Ok(None)
    }
}
