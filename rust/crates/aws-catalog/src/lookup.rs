//! Catalog resolution through an already scoped connection. Authorize a
//! missing candidate on its requested ARN before returning a not-found fault.
use crate::{
    attach::Hook,
    authorize::Checks,
    dispatch::{Context, Fields},
    generate::Environment,
    raw::{Fault, Raw},
    references::{Error, Result},
    response::sprint,
    store::{self, Row, read},
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;
mod parent;
mod supplied;
pub use parent::chain_id;
#[cfg(all(test, feature = "all-services"))]
mod tests;

pub struct Lookup<'a, 'c, 'e, 'p> {
    pub rds: crate::rds::Runtime<'a>,
    pub db: &'a Connection,
    pub call: &'a Context<'c>,
    pub input: &'a Fields,
    pub env: &'a mut Environment<'e>,
    pub auth: &'a mut Checks<'p>,
    pub owner: Option<Row>,
    pub ancestor: Option<Row>,
}

pub fn lookup_path<'a>(input: &'a Fields, path: &str) -> Option<&'a Raw> {
    let mut parts = path.split('.');
    let mut item = input.get(parts.next()?)?;
    for name in parts {
        let Raw::Object(fields) = item else {
            return None;
        };
        item = fields.get(name)?;
    }
    Some(item)
}
fn text(value: Option<&Raw>) -> &str {
    if let Some(Raw::String(v)) = value {
        v
    } else {
        ""
    }
}
fn field<'a>(v: &'a Value, name: &str) -> &'a str {
    v[name].as_str().unwrap_or_default()
}
fn flag(v: &Value, name: &str) -> bool {
    v[name].as_bool().unwrap_or_default()
}

fn optional(result: store::Result<Row>) -> Result<Option<Row>> {
    match result {
        Ok(r) => Ok(Some(r)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(err) => Err(err.into()),
    }
}

impl Lookup<'_, '_, '_, '_> {
    pub fn operator(&self) -> &crate::attach::Operator {
        self.rds
            .operator
            .unwrap_or_else(|| crate::attach::Operator::none())
    }
    fn model(&self) -> &str {
        &self.call.service.definition().model
    }
    fn arn(&self, res: &Value, id: &str, parent: Option<&Row>) -> String {
        self.env.arn(
            field(res, "ARN"),
            &Row {
                id: id.into(),
                name: id.into(),
                ..Row::default()
            },
            parent,
            self.input,
        )
    }
    fn unsupported(&self) -> Error {
        Failure::from(Fault {
            kind: "unimplemented".into(),
            message: format!(
                "The simulator does not implement {} {}.",
                self.call.service.definition().title,
                self.call.name
            ),
        })
        .into()
    }
    fn missing(&self, res: &Value, id: &str) -> Error {
        let kind = field(res, "Kind");
        let fields = if matches!(
            self.model(),
            "deadline" | "nova-act" | "repostspace" | "pcs"
        ) {
            Fields::from([
                ("resourceId".into(), Raw::String(id.into())),
                ("resourceType".into(), Raw::String(kind.into())),
            ])
        } else {
            Fields::new()
        };
        Failure {
            fault: Fault {
                kind: "notfound".into(),
                message: format!("The {kind} {id} does not exist."),
            },
            code: res["Missing"]
                .as_str()
                .filter(|s| !s.is_empty())
                .map(str::to_owned),
            fields,
        }
        .into()
    }
    pub fn identifier(&self, res: &Value) -> String {
        if flag(res, "Singleton") {
            return "default".into();
        }
        let spec = self.call.spec;
        std::iter::once(field(spec, "Lookup"))
            .chain(
                spec["LookupAlt"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .filter_map(Value::as_str),
            )
            .map(|path| text(lookup_path(self.input, path)))
            .find(|s| !s.is_empty())
            .unwrap_or_default()
            .into()
    }
    pub fn matches(&self, row: &Row) -> bool {
        self.call.spec["Match"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .all(|key| {
                self.input.get(key).is_none_or(|v| {
                    sprint(v) == sprint(row.document.get(key).unwrap_or(&Raw::Null))
                })
            })
    }
    fn singleton(&mut self, res: &Value, parent: Option<&Row>) -> Result<Row> {
        let mut row = Row {
            service: self.model().into(),
            region: self.call.region.clone(),
            kind: field(res, "Kind").into(),
            id: "default".into(),
            name: "default".into(),
            arn: self.arn(res, "default", parent),
            ..Row::default()
        };
        self.auth.target(&row.arn, parent, self.ancestor.as_ref())?;
        if let Some(generated) = res["Generate"].as_object() {
            for (key, value) in generated {
                if let Some(item) = self
                    .env
                    .generated(value, &row, parent)
                    .map_err(|_| store::Error::Invalid("catalog generation failed"))?
                {
                    row.document.insert(key.clone(), item);
                }
            }
        }
        Ok(row)
    }

    fn find(&self, res: &Value, id: &str, parent: Option<&Row>) -> Result<Option<Row>> {
        let service = self.model();
        let region = self.call.region.as_str();
        let kind = field(res, "Kind");
        let spec = self.call.spec;
        if service == "kafka" || flag(spec, "EveryParent") {
            return Ok(optional(read::find_arn(self.db, service, id))?
                .filter(|r| r.region == region && r.kind == kind));
        }
        if let Some(rows) = self.supplied(res)? {
            return Ok(rows.into_iter().find(|r| r.arn == id || r.id == id));
        }
        let owner = parent.map_or("", |r| r.id.as_str());
        let by = field(spec, "By");
        optional(if flag(res, "IdentityOnly") {
            read::find_identity(self.db, service, region, kind, owner, id)
        } else if !by.is_empty() {
            read::find_by(self.db, service, region, kind, owner, id, by)
        } else {
            read::find(self.db, service, region, kind, owner, id)
        })
    }

    pub(crate) fn authorize_target(&mut self, arn: &str, parent: Option<&Row>) -> Result<()> {
        if self.model() == "rds" && self.call.spec["AuthorizeEach"].is_string() {
            let arns = crate::rds::instance::named(self);
            if arns.is_empty() {
                return Err(crate::authorize::internal().into());
            }
            let action = self.auth.operation();
            for target in arns {
                self.auth.action(&action, &target)?;
            }
        } else {
            self.auth.target(arn, parent, self.ancestor.as_ref())?;
        }
        Ok(())
    }

    pub fn lookup(&mut self, res: &Value) -> Result<(Row, Option<Row>)> {
        let parent = self.parent_row(res)?;
        let p = parent.as_ref();
        let id = self.identifier(res);
        if needs_revision(self.model(), field(self.call.spec, "Resource")) {
            return Err(self.unsupported());
        }
        let mut found = self.find(res, &id, p)?;
        if found.is_none() && flag(res, "Singleton") {
            return Ok((self.singleton(res, p)?, parent));
        }
        if self.model() == "rds"
            && let Some(row) = &mut found
        {
            crate::rds::instance::advance(row, self.env.now);
        } else if let Some(row) = &mut found
            && !res["At"].is_null()
        {
            if let Some(Hook::At(at)) = self.call.service.attached(res, "At") {
                at(&mut row.document, self.env.now);
            } else if crate::table::rtb::link_clock(self.model(), res) {
                crate::table::rtb::at(row, self.env.now);
            } else if !crate::table::mediaconvert::system(self.call, res, std::slice::from_mut(row))
            {
                return Err(self.unsupported());
            }
        }
        let Some(row) = found.filter(|r| self.matches(r)) else {
            let guess = if id.starts_with("arn:") {
                id.clone()
            } else {
                self.arn(res, &id, p)
            };
            self.authorize_target(&guess, p)?;
            return Err(self.missing(res, &id));
        };
        if self.model() == "pcs" {
            return Err(self.unsupported());
        }
        self.authorize_target(&row.arn, p)?;
        if let Some(Hook::Guard(guard)) = self.call.service.attached(self.call.spec, "Guard") {
            guard(self, &row, p)?;
        } else if self.model() == "rds" && self.call.spec["Guard"].is_string() {
            crate::rds::instance::guard(self, &row)?;
        } else if !self.call.spec["Guard"].is_null()
            || (self.model() == "acm"
                && !matches!(
                    (self.call.name, field(res, "Kind")),
                    ("DescribeCertificate", "certificate")
                        | ("GetAccountConfiguration", "accountConfiguration")
                ))
        {
            return Err(self.unsupported());
        }
        Ok((row, parent))
    }
}

pub(crate) fn needs_revision(service: &str, kind: &str) -> bool {
    service == "ecs" && kind == "taskDefinition"
}
