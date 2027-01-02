//! Project already-authorized rows onto official operation shapes. Top-level
//! keys remain logical names for the protocol writer. Nested keys use the
//! model's wire names. Projection never mutates a stored document.
use crate::{
    dispatch::{Context, Fields},
    raw::{Fault, Raw},
    store::Row,
    tags,
    value::{Failure, project},
};
use serde_json::Value;
use std::borrow::Cow;

pub(crate) mod hooks;
mod tags_output;
pub use hooks::{Hooks, View};
#[cfg(all(test, feature = "all-services"))]
mod tests;

pub struct Projection<'a, 'c> {
    pub call: &'a Context<'c>,
    pub hooks: &'a mut dyn Hooks,
}

fn shape_matches(res: &Value, op: &Value, shape: &str) -> bool {
    res["Shape"] == shape || res["Summary"] == shape || op["Element"] == shape
}

fn official<'a>(call: &'a Context<'_>) -> Option<&'a str> {
    call.service
        .model()
        .operations
        .get(call.name)?
        .output
        .as_deref()
        .filter(|s| !s.is_empty())
}

impl Projection<'_, '_> {
    pub fn list_output(
        &mut self,
        res: &Value,
        page: &[Row],
        output_token: &str,
        next: &str,
    ) -> Result<Fields, Failure> {
        self.list_output_refs(res, &page.iter().collect::<Vec<_>>(), output_token, next)
    }

    pub(crate) fn list_output_refs(
        &mut self,
        res: &Value,
        page: &[&Row],
        output_token: &str,
        next: &str,
    ) -> Result<Fields, Failure> {
        let call = self.call;
        let model = call.service.model();
        let mut out = Fields::new();
        if let Some(shape) = official(call).and_then(|s| model.shapes.get(s)) {
            for (name, member) in &shape.members {
                let Some(target) = model.shapes.get(&member.shape).filter(|s| s.kind == "list")
                else {
                    continue;
                };
                let Some(element) = target.member.as_ref().map(|m| m.shape.as_str()) else {
                    continue;
                };
                let mut items = Vec::new();
                if shape_matches(res, call.spec, element) {
                    for row in page {
                        let mut document = self.response_document(res, row, element)?;
                        if !call.spec["Answer"].is_null() {
                            document = self.hooks.answer(call, row)?;
                        }
                        if let Some(value) = project(model, element, &Raw::Object(document), 0) {
                            items.push(value);
                        }
                    }
                } else if model
                    .shapes
                    .get(element)
                    .is_some_and(|s| s.kind == "string")
                    && let Some(key) = call.spec["ListValue"].as_str().filter(|s| !s.is_empty())
                {
                    for row in page {
                        if let Some(value @ Raw::String(_)) = row.document.get(key) {
                            items.push(value.clone());
                        }
                    }
                } else {
                    continue;
                }
                out.insert(name.clone(), Raw::Array(items));
            }
        }
        if !next.is_empty() {
            out.insert(output_token.into(), Raw::String(next.into()));
        }
        Ok(out)
    }

    pub fn response_document(
        &mut self,
        res: &Value,
        row: &Row,
        shape: &str,
    ) -> Result<Fields, Failure> {
        let call = self.call;
        let effective;
        let row = if row.service == "pcs"
            && matches!(row.document.get("status"),Some(Raw::String(v)) if v=="CREATING")
            && !matches!(
                row.document.get("simulatorLifecycle"),
                None | Some(Raw::Null)
            ) {
            effective = self.hooks.pcs_effective(call, row)?;
            &effective
        } else {
            row
        };
        let mut doc = row.document.clone();
        if crate::table::schemas::projection(call.service, res) {
            let count = match doc.get("SchemaVersions") {
                Some(Raw::Array(v)) => v.len(),
                _ => 0,
            };
            doc.insert("VersionCount".into(), Raw::Number(count.to_string()));
        } else if crate::table::odb::project(call.service, res) {
            crate::table::odb::status(&mut doc);
        } else if let Some(crate::attach::Hook::Document(project)) =
            call.service.attached(res, "ProjectResponse")
        {
            project(&mut doc);
        } else if !res["ProjectResponse"].is_null() {
            self.hooks.project_response(call, res, &mut doc)?;
        }
        self.views(res, row, shape, &mut doc)?;
        if call.service.definition().model == "resource-groups" && shape == "Group" {
            doc.remove("ApplicationTag");
            return Ok(doc);
        }
        let model = call.service.model();
        let key = tags::tag_member(model, shape);
        if !key.is_empty() {
            let member = &model.shapes[shape].members[key];
            doc.insert(
                key.into(),
                tags::render_tags(model, &member.shape, &row.tags),
            );
        }
        Ok(doc)
    }

    pub fn output(&mut self, row: &Row) -> Result<Fields, Failure> {
        let call = self.call;
        let svc = call.service.definition();
        if svc.model == "resource-groups"
            && matches!(call.name, "GetGroupQuery" | "UpdateGroupQuery")
        {
            let query = Fields::from([
                ("GroupName".into(), Raw::String(row.name.clone())),
                (
                    "ResourceQuery".into(),
                    row.document
                        .get("ResourceQuery")
                        .cloned()
                        .unwrap_or(Raw::Null),
                ),
            ]);
            return Ok(Fields::from([("GroupQuery".into(), Raw::Object(query))]));
        }
        let mut out = Fields::new();
        let model = call.service.model();
        let Some(output) = official(call) else {
            return Ok(out);
        };
        let shape = &model.shapes[output];
        let res = svc
            .resources
            .iter()
            .find(|r| r["Kind"] == row.kind)
            .ok_or_else(|| hooks::unsupported(call))?;
        let mut row = Cow::Borrowed(row);
        if let Some(view) = hooks::direct(
            &svc.model,
            &row.kind,
            output,
            shape.members.contains_key("hasWorkflows"),
        ) {
            let mut doc = row.document.clone();
            self.hooks
                .decorate(view, call, res, &row, output, &mut doc)?;
            row.to_mut().document = doc;
        }
        let answer;
        let members = if call.spec["Answer"].is_null() {
            &row.document
        } else {
            answer = self.hooks.answer(call, &row)?;
            &answer
        };
        let tag_key = tags::tag_member(model, output);
        for (name, m) in &shape.members {
            if m.location.as_deref() == Some("statusCode") {
                continue;
            }
            let value = if shape_matches(res, call.spec, &m.shape) {
                let doc = self.response_document(res, &row, &m.shape)?;
                project(model, &m.shape, &Raw::Object(doc), 0)
            } else if name == tag_key {
                project(
                    model,
                    &m.shape,
                    &tags::render_tags(model, &m.shape, &row.tags),
                    0,
                )
            } else if model.metadata.protocol == "ec2" && name == "Return" {
                Some(Raw::Bool(true))
            } else {
                members
                    .get(name)
                    .and_then(|v| project(model, &m.shape, v, 0))
            };
            if let Some(value) = value {
                out.insert(name.clone(), value);
            }
        }
        Ok(out)
    }
}
