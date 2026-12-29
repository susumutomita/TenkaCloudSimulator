use super::{Canonical, Fault, Input, Keys, Model, Object, Operation, Page, Raw, Row};
use crate::value::project;
use std::borrow::Borrow;

/// Generic list bindings from a resource and operation definition.
#[derive(Default)]
pub struct List<'a> {
    pub kind: &'a str,
    pub shape: &'a str,
    pub summary: &'a str,
    pub element: &'a str,
    pub identity_only: bool,
    pub missing: &'a str,
    pub names: &'a str,
    pub failures: &'a str,
    pub failure_item: Option<&'a Object>,
    pub list_value: &'a str,
    pub has_more: &'a str,
    pub total: &'a str,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Missing {
    pub code: String,
    pub fault: Fault,
}

impl List<'_> {
    /// Apply before EC2 and RDS filters. Preserve duplicates and requested
    /// order until the page boundary actually requires sorting by sequence.
    /// Supplying a Vec<&Row> avoids copying documents on repeated names.
    pub fn named<T: Borrow<Row> + Clone>(
        &self,
        input: &Input,
        rows: Vec<T>,
    ) -> Result<(Vec<T>, Vec<Raw>), Missing> {
        let names = match input.get(self.names) {
            Some(Canonical::Array(a)) => a.as_slice(),
            Some(s @ Canonical::String(_)) => std::slice::from_ref(s),
            _ => return Ok((rows, Vec::new())),
        };
        let mut selected = Vec::new();
        let mut failures = Vec::new();
        for name in names {
            let identifier = match name {
                Canonical::String(s) => s.as_str(),
                _ => "",
            };
            if let Some(row) = rows.iter().rfind(|&item| {
                let r = item.borrow();
                (!self.identity_only && r.name == identifier)
                    || r.arn == identifier
                    || r.id == identifier
            }) {
                selected.push(row.clone());
            } else if !self.failures.is_empty() {
                let failure = if let Some(template) = self.failure_item {
                    let mut item = template.clone();
                    for value in item.values_mut() {
                        if let Raw::String(s) = value {
                            *s = s.replace("$name", identifier);
                        }
                    }
                    Raw::Object(item)
                } else {
                    Raw::String(identifier.into())
                };
                failures.push(failure);
            } else {
                return Err(Missing {
                    code: if self.missing.is_empty() {
                        format!("{}NotFound", self.shape)
                    } else {
                        self.missing.into()
                    },
                    fault: Fault {
                        kind: "notfound".into(),
                        message: format!("The {} {identifier} does not exist.", self.kind),
                    },
                });
            }
        }
        Ok((selected, failures))
    }

    /// The caller supplies responseDocument or the operation's Answer hook.
    pub fn output<T: Borrow<Row>>(
        &self,
        model: &Model,
        op: &Operation,
        keys: &Keys,
        page: &Page<T>,
        failures: Vec<Raw>,
        mut document: impl FnMut(&Row, &str) -> Object,
    ) -> Object {
        let mut out = Object::new();
        let Some(shape) = op.output.as_ref().and_then(|k| model.shapes.get(k)) else {
            return out;
        };
        for (name, member) in &shape.members {
            let target = &model.shapes[&member.shape];
            if target.kind != "list" {
                continue;
            }
            let Some(item) = &target.member else {
                continue;
            };
            let element = item.shape.as_str();
            let items = if [self.shape, self.summary, self.element].contains(&element) {
                page.rows
                    .iter()
                    .filter_map(|r| {
                        project(
                            model,
                            element,
                            &Raw::Object(document(r.borrow(), element)),
                            0,
                        )
                    })
                    .collect()
            } else if !self.list_value.is_empty() && model.shapes[element].kind == "string" {
                page.rows
                    .iter()
                    .filter_map(|r| {
                        r.borrow()
                            .document
                            .get(self.list_value)
                            .filter(|v| matches!(v, Raw::String(_)))
                            .cloned()
                    })
                    .collect()
            } else {
                continue;
            };
            out.insert(name.clone(), Raw::Array(items));
        }
        if !page.next.is_empty() {
            out.insert(keys.output_token.clone(), Raw::String(page.next.clone()));
        }
        if !self.has_more.is_empty() {
            out.insert(self.has_more.into(), Raw::Bool(!page.next.is_empty()));
        }
        if !self.total.is_empty() {
            out.insert(self.total.into(), Raw::Number(page.total.to_string()));
        }
        if !self.failures.is_empty()
            && let Some(member) = shape.members.get(self.failures)
            && let Some(value) = project(model, &member.shape, &Raw::Array(failures), 0)
        {
            out.insert(self.failures.into(), value);
        }
        out
    }
}
