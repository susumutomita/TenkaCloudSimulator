//! The changes that a deployment would make. They come from rehearsing it, so
//! the prediction follows the same rules as the deployment itself.
use super::{
    Answer, Result,
    call::Call,
    deployments::{Outcome, failures, with_deployment},
    model::{Model, Schema},
    spec::definition,
    store,
    template::{Deployment, Planned, budgeted},
    value::{join, same, text},
};
use rusqlite::Transaction;
use serde_json::{Map, Value, json};
use std::collections::BTreeSet;
use tenka_sim_rules::{
    azure::expression::evaluate::{Budget, Data},
    policy::lower,
};

/// Below a path of this length the change of a whole value is reported.
const PATH: usize = 1 << 10;

pub(super) fn what_if(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    with_deployment(call, tx, |mut d| {
        let outcomes = d.rehearse()?;
        let details = failures(&outcomes);
        if !details.is_empty() {
            return Err(d.refused(details));
        }
        let format = text(&call.body, "properties.whatIfSettings.resultFormat");
        let whole = !same(format, "ResourceIdOnly");
        let named: BTreeSet<String> = outcomes
            .iter()
            .filter_map(|o| o.planned)
            .map(|at| d.resources[at].key())
            .collect();
        let mut changes = budgeted(call.host, |b| {
            let change = |o: Outcome| {
                let p = &d.resources[o.planned?];
                Some(if whole {
                    d.change(b, p, &o)
                } else {
                    json!({"resourceId":p.id,"changeType":"Deploy"})
                })
            };
            outcomes.into_iter().filter_map(change).collect::<Vec<_>>()
        });
        // Every other resource of the group stays as it is.
        let below = format!("{}/%", store::escaped(&call.group_key()));
        let others = tx
            .prepare_cached(
                "SELECT id FROM azure_arm_resources WHERE key LIKE ? ESCAPE '\\' ORDER BY seq",
            )?
            .query_map([below], |row| row.get(0))?
            .collect::<rusqlite::Result<Vec<String>>>()?;
        changes.extend(
            others
                .into_iter()
                .filter(|id| !named.contains(&lower(id)))
                .map(|id| json!({"resourceId":id,"changeType":"Ignore"})),
        );
        Ok((
            200,
            Some(json!({"status":"Succeeded","properties":{"changes":changes}})),
        ))
    })
}

impl Deployment<'_> {
    /// Compare the stored resource with the one that the deployment writes.
    fn change(&self, b: &mut Budget<'_>, p: &Planned, o: &Outcome) -> Value {
        let after = self.unresolved(payload(p, &o.after), &p.body);
        let mut out = json!({"resourceId":p.id,"changeType":"Create"});
        if let Some(before) = &o.before {
            let before = payload(p, before);
            let changes = differences(b, &before, &after, "");
            out["changeType"] = json!("NoChange");
            if !changes.is_empty() {
                out["changeType"] = json!("Modify");
                out["delta"] = changes.into();
            }
            out["before"] = before;
        }
        out["after"] = after;
        out
    }

    /// Show the text of expressions whose value is known only during the real
    /// deployment.
    fn unresolved(&self, value: Value, planned: &Data) -> Value {
        match (value, planned) {
            (_, Data::Deferred(at)) => self.deferred(*at).into(),
            (Value::Object(members), Data::Object(planned)) => members
                .into_iter()
                .map(|(name, item)| match planned.get(&name) {
                    Some(source) => {
                        let item = self.unresolved(item, source);
                        (name, item)
                    }
                    None => (name, item),
                })
                .collect(),
            (Value::Array(items), Data::Array(planned)) if items.len() == planned.len() => items
                .into_iter()
                .zip(planned.iter())
                .map(|(item, source)| self.unresolved(item, source))
                .collect(),
            (value, _) => value,
        }
    }
}

/// The part of a document that a client writes, with its identity.
fn payload(p: &Planned, document: &Value) -> Value {
    let mut out = writable(p.kind.model(), &definition(&p.kind.response), document);
    if let Some(members) = out.as_object_mut() {
        members.remove("etag"); // It is new with every write.
    }
    out["id"] = json!(p.id);
    out["name"] = json!(p.names.last());
    out["type"] = json!(p.kind.full);
    out["apiVersion"] = json!(p.kind.provider().version);
    out
}

/// The document without the members that only the server sets.
fn writable(model: &Model, s: &Schema, value: &Value) -> Value {
    let s = model.resolve(s);
    match (value, s) {
        (Value::Object(members), Some(s)) if model.is_object(s) => {
            let view = model.merged(s);
            members
                .iter()
                .filter_map(|(name, item)| match view.properties.get(name.as_str()) {
                    None => Some((name.clone(), item.clone())),
                    Some(member) if model.read_only(member) => None,
                    Some(member) => Some((name.clone(), writable(model, member, item))),
                })
                .collect()
        }
        (Value::Array(list), Some(Schema { items: Some(s), .. })) => {
            list.iter().map(|item| writable(model, s, item)).collect()
        }
        _ => value.clone(),
    }
}

/// The changes of the members from one object to another.
fn differences(b: &mut Budget<'_>, before: &Value, after: &Value, at: &str) -> Vec<Value> {
    let empty = Map::new();
    let members = |value: &Value| value.as_object().cloned().unwrap_or_else(|| empty.clone());
    let (before, after) = (members(before), members(after));
    let names: BTreeSet<&String> = before.keys().chain(after.keys()).collect();
    let mut out = Vec::new();
    for name in names {
        let path = join(at, name);
        match (before.get(name), after.get(name)) {
            (Some(old), Some(new)) => out.extend(compared(b, &path, old, new)),
            (None, new) => out.push(json!({"path":path,"propertyChangeType":"Create","after":new})),
            (old, None) => {
                out.push(json!({"path":path,"propertyChangeType":"Delete","before":old}));
            }
        }
    }
    out
}

/// Pay for reporting the members of a value one by one, each with the path
/// above it. Without the means the whole value is reported, so long names
/// cannot multiply the answer.
fn itemized(b: &mut Budget<'_>, members: usize, path: &str) -> bool {
    path.len() <= PATH && b.step(members).is_ok() && b.grow(members * path.len()).is_ok()
}

fn compared(b: &mut Budget<'_>, path: &str, old: &Value, new: &Value) -> Vec<Value> {
    if old == new {
        return Vec::new();
    }
    match (old, new) {
        (Value::Object(x), Value::Object(y)) if itemized(b, x.len() + y.len(), path) => {
            return differences(b, old, new, path);
        }
        (Value::Array(x), Value::Array(y)) if itemized(b, x.len() + y.len(), "") => {
            let children = elements(b, x, y);
            return vec![json!({"path":path,"propertyChangeType":"Array","children":children})];
        }
        _ => {}
    }
    vec![json!({"path":path,"propertyChangeType":"Modify","before":old,"after":new})]
}

/// Compare arrays by position. The path of a child is its index.
fn elements(b: &mut Budget<'_>, old: &[Value], new: &[Value]) -> Vec<Value> {
    let mut out = Vec::new();
    for i in 0..old.len().max(new.len()) {
        let path = i.to_string();
        match (old.get(i), new.get(i)) {
            (Some(x), Some(y)) => {
                let mut children = compared(b, "", x, y);
                match children.as_mut_slice() {
                    [] => {}
                    [only] if only["path"] == "" => {
                        only["path"] = json!(path);
                        out.append(&mut children);
                    }
                    _ => out.push(
                        json!({"path":path,"propertyChangeType":"Modify","children":children}),
                    ),
                }
            }
            (None, new) => out.push(json!({"path":path,"propertyChangeType":"Create","after":new})),
            (old, None) => {
                out.push(json!({"path":path,"propertyChangeType":"Delete","before":old}));
            }
        }
    }
    out
}
