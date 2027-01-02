//! The operation that a change answers with, and the receipts of retries.
use super::{Map, Result, call::Call, internal, invalid, missing, read, spec::Kind, store};
use crate::OWNER;
use rusqlite::Transaction;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_rules::gcp::catalog as rules;

const WITHDRAWN: &str = "The resource was deleted before this operation could finish.";

fn withdrawn() -> Value {
    // 10 is ABORTED in google.rpc.Code.
    json!({"code": 10, "message": WITHDRAWN})
}

impl Call<'_> {
    /// A change, its operation and its receipt share one transaction. The
    /// receipt is read first: a deletion that succeeded took its target away.
    pub fn change(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let id = self.text("requestId").to_owned();
        if id.is_empty() || self.dry() {
            return self.apply(tx);
        }
        let params: Vec<String> = self
            .params
            .iter()
            .map(|(key, value)| match value {
                Value::String(text) => format!("{key}:{text}"),
                other => format!("{key}:{other}"),
            })
            .collect();
        let body = crate::rest::go_json(&self.body).map_err(|_| internal())?;
        let print: String = Sha256::digest(format!("{}map[{}]{body}", self.path, params.join(" ")))
            .iter()
            .map(|byte| format!("{byte:02x}"))
            .collect();
        let name = self.service.name();
        let now = self.now.unix_timestamp();
        let since = now - rules::RECEIPT_SECONDS;
        if let Some((before, mut answer)) = store::receipt(tx, name, self.id, &id, since)? {
            if before != print {
                return Err(invalid(format!(
                    "requestId {id:?} was already used with a different request."
                )));
            }
            // An operation that waited then may have ended since.
            if answer["done"] == false {
                let operation = answer["name"].as_str().unwrap_or_default();
                answer = match store::operation(tx, None, operation)? {
                    Some(operation) => operation,
                    None => {
                        // Only an operation that has ended leaves the log, and
                        // one that waited ends with its resource.
                        answer["done"] = true.into();
                        answer["error"] = withdrawn();
                        answer["metadata"]["statusMessage"] = WITHDRAWN.into();
                        answer
                    }
                };
            }
            return Ok(answer);
        }
        let answer = self.apply(tx)?;
        store::keep_receipt(tx, name, self.id, &id, &print, &answer, now)?;
        Ok(answer)
    }

    fn apply(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        match self.bound.kind {
            Kind::Create => self.create(tx),
            Kind::Delete => self.remove(tx),
            Kind::Set => self.assign(tx),
            _ => self.patch(tx),
        }
    }

    fn long_running(&self) -> bool {
        self.service
            .schema(&self.method.response)
            .is_some_and(|s| s.property("done").is_some() && s.property("response").is_some())
    }

    /// Whether the method answers with the operation of a flat API.
    pub fn flat_operation(&self) -> bool {
        self.flat()
            && self.service.schema(&self.method.response).is_some_and(|s| {
                s.property("targetLink").is_some() && s.property("status").is_some()
            })
    }

    /// Answer with the resource, or with an operation where the official
    /// method does. It has finished unless the collection waits for something.
    pub fn respond(
        &self,
        tx: &Transaction<'_>,
        mut result: Map,
        message: Option<&str>,
    ) -> Result<Value> {
        let c = self.collection()?;
        read::project(self, c, &mut result);
        if self.flat_operation() {
            return self.finished(tx, &result);
        }
        if !self.long_running() {
            return Ok(result.into());
        }
        let type_url = &self.service.api.type_url;
        let scope = if c.operations.is_empty() {
            self.root()
        } else {
            rules::ancestor(&self.target, &c.operations)
        };
        let name = format!("{scope}/operations/operation-{}", self.hex::<10>()?);
        let response = match message {
            None => json!({"@type": "type.googleapis.com/google.protobuf.Empty"}),
            Some(message) => {
                let kind = if message.starts_with("type.googleapis.com/") {
                    message.to_owned()
                } else {
                    format!("{type_url}{message}")
                };
                result.insert("@type".into(), kind.into());
                result.into()
            }
        };
        let mut operation = json!({"name": name, "done": true, "response": response});
        if !c.awaits.is_empty() {
            let permission = self.permission();
            let mut metadata = json!({
                "@type": format!("{type_url}OperationMetadata"),
                "apiVersion": self.service.model().version,
                "target": self.target,
                "verb": permission.rsplit('.').next(),
                "requestedCancellation": false,
                "createTime": self.stamp,
            });
            match self.bound.kind {
                Kind::Create => {
                    operation = json!({"name": name, "done": false});
                    metadata["statusMessage"] = c.awaits.as_str().into();
                }
                Kind::Delete => metadata["endTime"] = self.stamp.as_str().into(),
                _ => {
                    metadata["endTime"] = self.stamp.as_str().into();
                    metadata["statusMessage"] =
                        format!("Only the stored configuration changed. {}", c.awaits).into();
                }
            }
            operation["metadata"] = metadata;
        }
        self.keep(tx, &name, &scope, operation)
    }

    /// An operation that is not done waits for the resource it creates, which
    /// it cannot outlive.
    fn keep(
        &self,
        tx: &Transaction<'_>,
        name: &str,
        scope: &str,
        operation: Value,
    ) -> Result<Value> {
        if self.dry() {
            return Ok(operation);
        }
        let api = self.service.name();
        store::record(tx, api, name, scope, &operation)?;
        if operation["done"] == false {
            store::wait(tx, api, name, &self.target)?;
        }
        Ok(operation)
    }

    pub fn withdraw(&self, tx: &Transaction<'_>) -> Result<()> {
        store::withdraw(
            tx,
            self.service.name(),
            &self.target,
            &withdrawn(),
            &self.stamp,
        )
    }

    /// The finished operation of a flat API for its target.
    fn finished(&self, tx: &Transaction<'_>, target: &Map) -> Result<Value> {
        let schema = self
            .service
            .schema(&self.method.response)
            .ok_or_else(internal)?;
        let short = format!(
            "operation-{}-{}",
            self.now.unix_timestamp_nanos() / 1_000_000,
            self.hex::<8>()?
        );
        let scope = self.root();
        let name = format!("{scope}/operations/{short}");
        let mut operation = Map::new();
        read::defaults(schema, &mut operation);
        let link = match target.get("selfLink").and_then(Value::as_str) {
            Some(link) if !link.is_empty() => link.to_owned(),
            _ => self.link(&self.target),
        };
        let place = match self.place.split('/').next() {
            Some("zones") => "zone",
            Some("regions") => "region",
            _ => "",
        };
        let stamp = self.stamp.as_str();
        for (field, value) in [
            ("id", self.number()?.into()),
            ("name", short.into()),
            ("operationType", self.verb().into()),
            ("status", "DONE".into()),
            ("progress", 100.into()),
            ("targetLink", link.into()),
            ("targetId", target.get("id").cloned().unwrap_or_default()),
            ("user", OWNER.get().into()),
            ("insertTime", stamp.into()),
            ("startTime", stamp.into()),
            ("endTime", stamp.into()),
            ("selfLink", self.link(&name).into()),
            (place, self.link(&scope).into()),
            (
                "clientOperationId",
                Some(self.text("requestId"))
                    .filter(|id| !id.is_empty())
                    .into(),
            ),
        ] {
            let value: Value = value;
            if schema.property(field).is_some() && !value.is_null() {
                operation.insert(field.into(), value);
            }
        }
        self.keep(tx, &name, &scope, operation.into())
    }

    pub fn operation(&self, tx: &Transaction<'_>) -> Result<Value> {
        store::operation(tx, Some(self.service.name()), &self.path)?
            .ok_or_else(|| missing(format!("Operation '{}' was not found.", self.path)))
    }

    pub fn operations(&self, tx: &Transaction<'_>) -> Result<Value> {
        let scope = self
            .path
            .strip_suffix("/operations")
            .ok_or_else(|| invalid("The list path must name the operations collection."))?;
        self.unfiltered(false)?;
        // Flat lists always have pages. The others return the whole scope
        // unless the request asks for a page.
        let paged = self.flat()
            || self.params.contains_key("pageSize")
            || self.params.contains_key("pageToken");
        let page = self.page(scope, "operations")?;
        let size = paged.then_some(page.size);
        let found = store::operations(
            tx,
            self.service.name(),
            scope,
            if paged { page.after } else { 0 },
            size,
        )?;
        let (items, next) = page.take(size, found);
        let response = self
            .service
            .schema(&self.method.response)
            .ok_or_else(internal)?;
        let field = response
            .all()
            .filter(|(_, p)| {
                p.kind == "array" && p.items.as_ref().is_some_and(|i| !i.reference.is_empty())
            })
            .map(|(name, _)| name)
            .last()
            .unwrap_or("operations");
        let mut out = Map::new();
        out.insert(field.into(), items.into());
        read::defaults(response, &mut out);
        if let Some(next) = next {
            out.insert("nextPageToken".into(), next.into());
        }
        Ok(out.into())
    }
}
