//! Resource group deployments of templates. A template creates resources only
//! through the create operations of the other providers, so it can do nothing
//! that a direct request cannot.
use super::{
    Answer, Failure, Result,
    call::Call,
    fail, query_refused, read, records,
    records::{DEPLOYMENTS, OPERATIONS, TEMPLATES},
    refuse,
    spec::{Name, Values},
    store,
    template::{Deployment, budgeted},
    value::{any_of, lookup, same, text},
    whatif,
};
use crate::expression::value;
use http::StatusCode;
use rusqlite::Transaction;
use serde_json::{Map, Value, json, value::RawValue};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    time::Duration,
};
use tenka_sim_rules::{
    azure::{SUBSCRIPTION, expression::evaluate::upper},
    policy::lower,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const NAME: usize = 64;
/// The state before the deployment, its outputs and its errors each have a
/// share of the stored record, so a deployment that started can be saved.
const STATE: usize = 256 << 10;
const FAILURE: usize = 1 << 10;
/// The time for all resources of a rehearsal.
const REHEARSAL: Duration = Duration::from_secs(10);

/// Serve an operation on deployments. None for any other operation.
pub(super) fn serve(call: &Call<'_>, tx: &Transaction<'_>) -> Option<Result<Answer>> {
    Some(match call.bound.id.as_str() {
        "Deployments_CreateOrUpdate" => deploy(call, tx),
        "Deployments_Validate" => validate(call, tx),
        "Deployments_WhatIf" => whatif::what_if(call, tx),
        // The protocol of long-running operations adds this address.
        "Deployments_Get" if call.values.contains_key("operationId") => status(call, tx),
        "Deployments_Get" => call.deployment(tx).map(|found| (200, Some(found))),
        "Deployments_CheckExistence" => match call.deployment(tx) {
            Ok(_) => Ok((204, None)),
            Err(missing) if missing.status == 404 => Ok((404, None)),
            Err(other) => Err(other),
        },
        "Deployments_ListByResourceGroup" => list(call, tx),
        "Deployments_Delete" => delete(call, tx),
        "Deployments_ExportTemplate" => export(call, tx),
        "Deployments_CalculateTemplateHash" => {
            let (minified, hash) = template_hash(&String::from_utf8_lossy(call.request.body()));
            Ok((
                200,
                Some(json!({"minifiedTemplate":minified,"templateHash":hash})),
            ))
        }
        "DeploymentOperations_List" => list_operations(call, tx),
        "DeploymentOperations_Get" => get_operation(call, tx),
        _ => return None,
    })
}

impl Call<'_> {
    fn named(&self, variable: &str) -> &str {
        self.values.get(variable).map_or("", String::as_str)
    }

    pub fn group_document(&self, tx: &Transaction<'_>) -> Result<Value> {
        let row = store::find(tx, &self.group_key())?;
        Ok(row.ok_or_else(|| self.group_missing())?.document)
    }

    fn deployment_key(&self) -> String {
        lower(&format!(
            "{}/providers/Microsoft.Resources/deployments/{}",
            self.group_key(),
            self.named("deploymentName")
        ))
    }

    /// The stored deployment of the request path.
    fn deployment(&self, tx: &Transaction<'_>) -> Result<Value> {
        let Some(mut found) = DEPLOYMENTS.find(tx, &self.deployment_key())? else {
            self.group_document(tx)?;
            return Err(fail(
                404,
                "DeploymentNotFound",
                format!(
                    "Deployment '{}' could not be found.",
                    self.named("deploymentName")
                ),
            ));
        };
        interrupted(&mut found);
        Ok(found)
    }

    fn operations(&self, tx: &Transaction<'_>) -> Result<Vec<Value>> {
        self.deployment(tx)?;
        let found = OPERATIONS.find(tx, &self.deployment_key())?;
        match found.ok_or_else(super::internal)?["value"].take() {
            Value::Array(list) => Ok(list),
            _ => Ok(Vec::new()),
        }
    }
}

/// Correct the state of a deployment that an earlier process did not finish.
/// A deployment of this one is a single transaction, so nobody sees it run.
fn interrupted(document: &mut Value) {
    if text(document, "properties.provisioningState") == "Running" {
        document["properties"]["provisioningState"] = json!("Failed");
        document["properties"]["error"] = fail(
            500,
            "InternalServerError",
            "The simulator stopped before the deployment finished. The resources written before remain.",
        )
        .body();
    }
}

fn supported(object: &Value, place: &str, names: &[&str]) -> Result<()> {
    let unknown = object
        .as_object()
        .and_then(|object| object.keys().find(|name| !any_of(name, names)));
    match unknown {
        Some(name) => Err(refuse(format!(
            "Member '{place}{name}' is not supported by the simulator."
        ))),
        None => Ok(()),
    }
}

/// The template without white space and its hash. As in the official example,
/// both ignore case. Azure does not publish its hash.
fn template_hash(template: &str) -> (String, String) {
    let mut compact = String::with_capacity(template.len());
    let (mut quoted, mut escaped) = (false, false);
    for c in template.chars() {
        if quoted || !matches!(c, ' ' | '\t' | '\r' | '\n') {
            compact.push(c);
        }
        quoted ^= c == '"' && !escaped;
        escaped = quoted && c == '\\' && !escaped;
    }
    let minified = upper(&compact);
    let sum = Sha256::digest(&minified);
    let first = sum[..8]
        .iter()
        .fold(0, |hash, byte| hash << 8 | u64::from(*byte));
    (minified, first.to_string())
}

/// Evaluate the template of the request up to the point where the first
/// resource would be written, then go on with it.
pub(super) fn with_deployment<T>(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    run: impl FnOnce(Deployment<'_>) -> Result<T>,
) -> Result<T> {
    let name = call.named("deploymentName");
    if name.len() > NAME {
        return Err(fail(
            400,
            "DeploymentNameLengthLimitExceeded",
            format!("The deployment name '{name}' exceeds the limit of {NAME} characters."),
        ));
    }
    let allowed = |c: char| c.is_ascii_alphanumeric() || "-._()".contains(c);
    if !name.chars().all(allowed) {
        return Err(fail(
            400,
            "DeploymentNameInvalidCharacters",
            format!(
                "The deployment name '{name}' has invalid characters. Only letters, digits, '-', '.', '_', '(' and ')' are allowed."
            ),
        ));
    }
    supported(&call.body, "", &["properties", "tags"])?;
    let properties = &call.body["properties"];
    supported(
        properties,
        "properties.",
        &[
            "template",
            "parameters",
            "mode",
            "validationLevel",
            "whatIfSettings",
        ],
    )?;
    let mode = text(properties, "mode");
    if mode != "Incremental" {
        return Err(refuse(format!(
            "Deployment mode '{mode}' is not supported by the simulator; only Incremental never deletes resources."
        )));
    }
    let missing = || super::malformed("the deployment needs an inline template object.");
    if !properties["template"].is_object() {
        return Err(missing());
    }
    let body = String::from_utf8_lossy(call.request.body());
    let member = |text: &str, name: &str| -> Option<String> {
        let mut members: BTreeMap<String, &RawValue> = serde_json::from_str(text).ok()?;
        Some(members.remove(name)?.get().to_owned())
    };
    let template = member(&body, "properties").and_then(|p| member(&p, "template"));
    let (_, hash) = template_hash(&template.ok_or_else(missing)?);
    run(budgeted(call.host, |b| {
        Deployment::new(call, tx, b, properties, hash)
    })?)
}

/// What came of writing one resource, or of the outputs without one.
pub(super) struct Outcome {
    pub planned: Option<usize>,
    status: u16,
    started: OffsetDateTime,
    finished: OffsetDateTime,
    /// The documents before and after a rehearsal.
    pub before: Option<Value>,
    pub after: Value,
    failure: Option<Failure>,
}

fn stamp(at: OffsetDateTime) -> String {
    at.format(&Rfc3339).unwrap_or_default()
}

/// A duration as ARM writes it, such as `PT1.5S`.
fn duration(from: OffsetDateTime, to: OffsetDateTime) -> String {
    format!("PT{}S", (to - from).as_seconds_f64())
}

/// An error without control characters and with a bounded text, because it
/// can repeat the request.
fn brief(mut failure: Failure) -> Failure {
    failure.message = failure.message.replace(char::is_control, " ");
    if failure.message.len() > FAILURE {
        let end = failure.message.floor_char_boundary(FAILURE);
        failure.message.truncate(end);
        failure.message.push_str("...");
    }
    failure
}

pub(super) fn failures(outcomes: &[Outcome]) -> Vec<Failure> {
    outcomes.iter().filter_map(|o| o.failure.clone()).collect()
}

impl<'c> Deployment<'c> {
    pub fn now(&self) -> OffsetDateTime {
        let nanos = self.call.host.unix_nanos();
        OffsetDateTime::from_unix_timestamp_nanos(nanos).unwrap_or(self.call.now)
    }

    pub fn id(&self) -> String {
        format!(
            "{}/providers/Microsoft.Resources/deployments/{}",
            text(&self.group, "id"),
            self.name
        )
    }

    /// Write the resources in order. Nothing of a resource remains that could
    /// not be written, and those that need it are not attempted.
    fn run(&mut self, before: &mut BTreeMap<usize, Value>) -> Result<Vec<Outcome>> {
        let mut out = Vec::new();
        let mut blocked = BTreeSet::new();
        for at in self.order.clone() {
            if self
                .until
                .is_some_and(|until| self.call.host.elapsed() > until)
            {
                return Err(self.refused(vec![fail(
                    400,
                    "InvalidTemplate",
                    format!(
                        "The check of the template takes longer than the {}s that the simulator allows. Use fewer resources whose bodies refer to each other.",
                        REHEARSAL.as_secs()
                    ),
                )]));
            }
            if !self.resources[at].written() {
                continue;
            }
            if self.resources[at].after.iter().any(|i| blocked.contains(i)) {
                blocked.insert(at);
                continue;
            }
            let started = self.now();
            self.settle(at)?;
            let result = self.write(at);
            let mut outcome = Outcome {
                planned: Some(at),
                status: 0,
                started,
                finished: self.now(),
                before: before.remove(&at),
                after: Value::Null,
                failure: None,
            };
            match result {
                Ok((status, document)) => {
                    outcome.status = status;
                    outcome.after = document;
                }
                Err(internal) if internal.status == 500 => return Err(internal),
                Err(failure) => {
                    blocked.insert(at);
                    outcome.failure = Some(brief(self.guarded(at, failure)));
                }
            }
            out.push(outcome);
        }
        Ok(out)
    }

    /// The error of a resource as answers and records show it. The text of a
    /// provider can repeat the request, so it is left out when the resource
    /// uses a secure parameter.
    fn guarded(&self, at: usize, failure: Failure) -> Failure {
        let p = &self.resources[at];
        if !p.secret || p.fault.is_some() {
            return failure;
        }
        fail(
            failure.status,
            &failure.code,
            format!(
                "The provider refused the resource '{}'. It uses a secure parameter, so the simulator leaves out the message.",
                p.id
            ),
        )
    }

    /// The request for a resource in the name of the deployment.
    fn request(&self, at: usize) -> Result<Call<'_>> {
        let p = &self.resources[at];
        let mut values = Values::from([
            (p.bound.subscription.clone(), SUBSCRIPTION.into()),
            (p.bound.group.clone(), text(&self.group, "name").into()),
        ]);
        for (name, given) in p.bound.names.iter().zip(&p.names) {
            if let Name::Variable(name) = name {
                values.insert(name.clone(), given.clone());
            }
        }
        let mut call = self.call.on_behalf(p.bound, values)?;
        call.request = &self.plain;
        call.rehearsal = self.until.is_some();
        Ok(call)
    }

    fn write(&self, at: usize) -> Result<(u16, Value)> {
        let p = &self.resources[at];
        if let Some(fault) = &p.fault {
            return Err(fault.clone());
        }
        let mut call = self.request(at)?;
        call.decode(&p.data)?;
        self.tx.execute_batch("SAVEPOINT resource")?;
        let result = call.place(self.tx).and_then(|(status, _)| {
            if !call.rehearsal {
                return Ok((status, Value::Null));
            }
            let (document, _) = call.current(self.tx)?.ok_or_else(super::internal)?;
            Ok((status, document))
        });
        if result.is_err() {
            self.tx.execute_batch("ROLLBACK TO resource")?;
        }
        self.tx.execute_batch("RELEASE resource")?;
        result
    }

    /// Find what the deployment would write, and undo it. A body that refers
    /// to a resource sees what the deployment would: everything that was
    /// written before it, and what that changed elsewhere.
    pub fn rehearse(&mut self) -> Result<Vec<Outcome>> {
        self.until = Some(self.call.host.elapsed() + REHEARSAL);
        self.tx.execute_batch("SAVEPOINT rehearsal")?;
        let result = self.rehearsed();
        self.tx
            .execute_batch("ROLLBACK TO rehearsal; RELEASE rehearsal")?;
        self.until = None;
        result
    }

    fn rehearsed(&mut self) -> Result<Vec<Outcome>> {
        let mut before = BTreeMap::new();
        for at in 0..self.resources.len() {
            if !self.resources[at].written() {
                continue;
            }
            match self.request(at).and_then(|call| call.current(self.tx)) {
                Ok(Some((document, _))) => {
                    before.insert(at, document);
                }
                Ok(None) => {}
                Err(internal) if internal.status == 500 => return Err(internal),
                // The write reports it.
                Err(_) => {}
            }
        }
        let outcomes = self.run(&mut before)?;
        store::within_budget(self.tx)?;
        Ok(outcomes)
    }

    /// The state of the deployment that answers show.
    fn properties(
        &self,
        state: &str,
        started: OffsetDateTime,
        correlation: &str,
    ) -> Map<String, Value> {
        let describe = |at: usize| {
            let p = &self.resources[at];
            json!({"id":p.id,"resourceType":p.kind.full,"resourceName":p.name})
        };
        let mut providers: BTreeMap<&str, BTreeSet<&str>> = BTreeMap::new();
        let mut dependencies = Vec::new();
        for (at, p) in self.resources.iter().enumerate() {
            if !p.written() {
                continue;
            }
            providers
                .entry(&p.kind.provider().namespace)
                .or_default()
                .insert(&p.kind.spec.name);
            if !p.after.is_empty() {
                let mut entry = describe(at);
                entry["dependsOn"] = p.after.iter().map(|at| describe(*at)).collect();
                dependencies.push(entry);
            }
        }
        let providers: Vec<Value> = providers
            .into_iter()
            .map(|(namespace, types)| {
                let types: Vec<Value> = types
                    .into_iter()
                    .map(|name| json!({"resourceType":name}))
                    .collect();
                json!({"namespace":namespace,"resourceTypes":types})
            })
            .collect();
        let now = self.now();
        let out = json!({
            "provisioningState":state,"correlationId":correlation,"timestamp":stamp(now),
            "duration":duration(started, now),"mode":self.mode,
            "parameters":self.shown_parameters(),"templateHash":self.hash,
            "providers":providers,"dependencies":dependencies
        });
        match out {
            Value::Object(out) => out,
            _ => Map::new(),
        }
    }

    fn document(&self, properties: Map<String, Value>) -> Value {
        let mut out = json!({
            "id":self.id(),"name":self.name,"type":"Microsoft.Resources/deployments",
            "properties":properties
        });
        if let Some(tags) = self.call.body.get("tags") {
            out["tags"] = tags.clone();
        }
        out
    }

    /// Store every part of the deployment each time, because newer history
    /// may have displaced the first version.
    fn save(&self, document: &Value, operations: &[Value]) -> Result<()> {
        let (key, scope) = (self.call.deployment_key(), self.call.group_key());
        DEPLOYMENTS.save(self.tx, &key, &scope, document)?;
        TEMPLATES.save(self.tx, &key, &scope, &value(&self.public))?;
        OPERATIONS.save(self.tx, &key, &scope, &json!({"value":operations}))
    }

    /// The entry of one step of the deployment.
    fn operation(&self, o: &Outcome) -> Result<Value> {
        let id = self.call.uuid()?.replace('-', "")[..16].to_uppercase();
        let status = o
            .failure
            .as_ref()
            .map_or(o.status, |failure| failure.status);
        let mut properties = json!({
            "provisioningOperation":"EvaluateDeploymentOutput","timestamp":stamp(o.finished),
            "duration":duration(o.started, o.finished),
            "provisioningState":if o.failure.is_some() { "Failed" } else { "Succeeded" },
            "statusCode":status_name(status)
        });
        if let Some(p) = o.planned.map(|at| &self.resources[at]) {
            properties["provisioningOperation"] = json!("Create");
            properties["targetResource"] =
                json!({"id":p.id,"resourceType":p.kind.full,"resourceName":p.name});
        }
        if let Some(failure) = &o.failure {
            properties["statusMessage"] = json!({"status":"Failed","error":failure.body()});
        }
        Ok(json!({
            "id":format!("{}/operations/{id}", self.id()),"operationId":id,"properties":properties
        }))
    }
}

/// The name of an HTTP status without spaces.
fn status_name(status: u16) -> String {
    if status == 413 {
        return "RequestEntityTooLarge".into();
    }
    StatusCode::from_u16(status)
        .ok()
        .and_then(|status| status.canonical_reason())
        .unwrap_or_default()
        .replace(' ', "")
}

fn deploy(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    with_deployment(call, tx, |mut d| {
        let (started, correlation) = (d.now(), call.uuid()?);
        let first = d.document(d.properties("Running", started, &correlation));
        if store::written(&first, false).len() > STATE {
            return Err(refuse(format!(
                "The parameters and dependencies of the deployment exceed the simulator's {} KiB limit.",
                STATE >> 10
            )));
        }
        // The positions in the list of deployments count both versions.
        d.save(&first, &[])?;
        let mut outcomes = d.run(&mut BTreeMap::new())?;
        let mut details = failures(&outcomes);
        let mut outputs = d.results.clone().unwrap_or_default();
        if details.is_empty() {
            let started = d.now();
            if d.results.is_none() {
                match d.late(Deployment::settled_outputs) {
                    Ok(found) => outputs = found,
                    Err(internal) if internal.status == 500 => return Err(internal),
                    Err(failure) => {
                        let failure = brief(failure);
                        let mut outer = fail(
                            400,
                            "DeploymentOutputEvaluationFailed",
                            format!(
                                "Unable to evaluate template outputs. Please see the error details. {}",
                                failure.message
                            ),
                        );
                        outer.details.push(failure);
                        details.push(outer);
                    }
                }
            }
            if !outputs.is_empty() || !details.is_empty() {
                outcomes.push(Outcome {
                    planned: None,
                    status: 200,
                    started,
                    finished: d.now(),
                    before: None,
                    after: Value::Null,
                    failure: details.first().cloned(),
                });
            }
        }
        let operations = outcomes
            .iter()
            .map(|o| d.operation(o))
            .collect::<Result<Vec<_>>>()?;
        let state = if details.is_empty() {
            "Succeeded"
        } else {
            "Failed"
        };
        let mut properties = d.properties(state, started, &correlation);
        if details.is_empty() {
            if !outputs.is_empty() {
                properties.insert("outputs".into(), outputs.into());
            }
            let written = outcomes.iter().filter_map(|o| o.planned);
            let written = written.map(|at| json!({"id":d.resources[at].id})).collect();
            properties.insert("outputResources".into(), written);
        } else {
            let mut error = fail(
                409,
                "DeploymentFailed",
                "At least one resource deployment operation failed. Please list deployment operations for details. Please see https://aka.ms/arm-deployment-operations for usage details.",
            );
            error.details = details;
            properties.insert("error".into(), error.body());
        }
        let document = d.document(properties);
        d.save(&document, &operations)?;
        // Clients read the outcome of a long-running operation at this
        // address, so a failed deployment shows its error there.
        let status = format!(
            "{}?api-version={}",
            call.external(&format!("{}/operationStatuses/{correlation}", d.id())),
            call.bound.provider().version
        );
        call.headers.borrow_mut().extend([
            ("azure-asyncoperation", status),
            ("retry-after", "0".into()),
        ]);
        Ok((201, Some(document)))
    })
}

fn validate(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    with_deployment(call, tx, |mut d| {
        if d.level != "Template" {
            let details = failures(&d.rehearse()?);
            if !details.is_empty() {
                return Err(d.refused(details));
            }
        }
        let mut properties = d.properties("Succeeded", d.now(), &call.uuid()?);
        let resources = d.resources.iter().filter(|p| p.written());
        let resources = resources.map(|p| json!({"id":p.id})).collect();
        properties.insert("validatedResources".into(), resources);
        Ok((200, Some(d.document(properties))))
    })
}

fn list(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    call.group_document(tx)?;
    let filter = match call.params.get("$filter") {
        Some(Value::String(filter)) if !filter.is_empty() => Some(
            filter
                .strip_prefix("provisioningState eq '")
                .and_then(|rest| rest.strip_suffix('\''))
                .filter(|state| !state.is_empty())
                .ok_or_else(|| {
                    fail(
                        400,
                        "InvalidFilterInQueryString",
                        "The $filter must have the form: provisioningState eq '{state}'.",
                    )
                })?,
        ),
        _ => None,
    };
    let size = call.page_size()?;
    let scope = call.group_key();
    let place = format!("{}:{scope}", DEPLOYMENTS.kind);
    let mut after = call.position(&place, DEPLOYMENTS.kind)?;
    let pageable = call
        .bound
        .op
        .pageable
        .as_ref()
        .ok_or_else(super::internal)?;
    let mut out = json!({});
    let mut items = Vec::new();
    for (seq, mut document) in DEPLOYMENTS.after(tx, &scope, after)? {
        interrupted(&mut document);
        let state = text(&document, "properties.provisioningState");
        if filter.is_none_or(|wanted| same(state, wanted)) {
            if items.len() == size {
                let token = read::token(&place, DEPLOYMENTS.kind, after);
                out[&pageable.next_link_name] = json!(call.next_link(&token));
                break;
            }
            items.push(document);
        }
        after = seq;
    }
    out[&pageable.item_name] = json!(items);
    Ok((200, Some(out)))
}

fn delete(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    call.group_document(tx)?;
    records::remove(tx, &call.deployment_key())?;
    Ok((204, None))
}

fn export(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    call.deployment(tx)?;
    let template = TEMPLATES.find(tx, &call.deployment_key())?;
    let template = template.ok_or_else(super::internal)?;
    Ok((200, Some(json!({"template":template}))))
}

fn list_operations(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    let mut list = call.operations(tx)?;
    if let Some(top) = call.params.get("$top").and_then(Value::as_i64) {
        let top = usize::try_from(top).unwrap_or(0);
        if top == 0 {
            return Err(query_refused("Query parameter '$top' must be positive."));
        }
        list.truncate(top);
    }
    Ok((200, Some(json!({"value":list}))))
}

fn get_operation(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    let wanted = call.named("operationId");
    call.operations(tx)?
        .into_iter()
        .find(|entry| same(text(entry, "operationId"), wanted))
        .map(|entry| (200, Some(entry)))
        .ok_or_else(|| {
            fail(
                404,
                "DeploymentOperationNotFound",
                format!("Deployment operation '{wanted}' could not be found."),
            )
        })
}

/// Answer the address that the create answer names in `Azure-AsyncOperation`.
/// It belongs to the documented protocol for long-running operations, not to
/// the operations of the specification.
fn status(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    let found = call.deployment(tx)?;
    if !same(
        text(&found, "properties.correlationId"),
        call.named("operationId"),
    ) {
        return Err(fail(
            404,
            "NotFound",
            "The deployment has no such operation status.",
        ));
    }
    let mut out = json!({"status":text(&found, "properties.provisioningState")});
    if let Some(failure) = lookup(&found, "properties.error") {
        out["error"] = failure.clone();
    }
    Ok((200, Some(out)))
}
