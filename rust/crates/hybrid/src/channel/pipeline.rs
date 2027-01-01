//! Creates, changes and deletes the pipeline of a stack in the CodePipeline of this
//! simulator. The name is the physical ID.
mod declaration;

use super::{
    Channel,
    asks::{StackAction, about},
    read::{list, pairs, text},
    request::{Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    emulator::Call,
    failure::{EmulatorFailure, unanswered},
    provision::new_fault,
};
use anyhow::{Context, Result, bail, ensure};
use declaration::{
    CREATES, Left, Present, Properties, actions, fingerprint, new_name, stack_tags, tag_list,
    valid_name,
};
use http::Method;
use serde_json::{Value, json};
use std::{collections::BTreeMap, time::Duration};
use time::OffsetDateTime;

const READS: &str = "GetPipeline";
const UPDATES: &str = "UpdatePipeline";
const DELETES: &str = "DeletePipeline";
const STARTS: &str = "StartPipelineExecution";
const FIELD: &str = "Name";

impl Channel {
    /// Sends one request to this simulator. `tags` are those of CloudFormation.
    fn call_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        operation: &'static str,
        input: &Value,
        tags: Option<BTreeMap<String, String>>,
    ) -> Result<Value> {
        let Some(own) = &self.pipelines else {
            let kind = "Tenka does not serve CodePipeline";
            bail!(new_fault(operation, "", kind));
        };
        ctx.check()?;
        let target = format!("CodePipeline_20150709.{operation}");
        let call = Call::new(region, "codepipeline", Method::POST, "/")
            .header("content-type", "application/x-amz-json-1.1")
            .header("x-amz-target", &target)
            .body(input.to_string());
        let answer = match tags {
            Some(tags) => own.call_for_stack(call, tags)?,
            None => own.call(call)?,
        };
        let status = answer.status().as_u16();
        let body = serde_json::from_slice::<Value>(answer.body());
        if status != 200 {
            let kind = body.unwrap_or_default();
            let kind = kind["__type"].as_str().unwrap_or_default();
            bail!(EmulatorFailure {
                operation: operation.into(),
                code: kind.rsplit('#').next().unwrap_or_default().into(),
                message: String::new(),
                status,
            });
        }
        if answer.body().is_empty() {
            return Ok(Value::Null);
        }
        body.with_context(|| unanswered(operation, "", status))
    }

    /// Reads all pages of a list.
    fn pipeline_pages<T>(
        &self,
        ctx: &Ctx,
        region: &str,
        operation: &'static str,
        mut input: Value,
        read: impl Fn(&Value) -> Option<Vec<T>>,
    ) -> Result<Vec<T>> {
        let mut found = Vec::new();
        loop {
            let page = self.call_pipeline(ctx, region, operation, &input, None)?;
            let rows = read(&page).zip(text(&page["nextToken"]));
            let (rows, next) = rows.with_context(|| unanswered(operation, "", 200))?;
            found.extend(rows);
            if next.is_empty() {
                return Ok(found);
            }
            input["nextToken"] = next.into();
        }
    }

    /// None if there is no pipeline with this name.
    pub(super) fn present_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        name: &str,
    ) -> Result<Option<Present>> {
        if !valid_name(name) {
            return Ok(None);
        }
        let answer = self.call_pipeline(ctx, region, READS, &json!({"name": name}), None);
        let mut answer = match answer {
            Err(error)
                if EmulatorFailure::of(&error)
                    .is_some_and(|one| one.code == "PipelineNotFoundException") =>
            {
                return Ok(None);
            }
            answer => answer?,
        };
        let incomplete = || unanswered(READS, "", 200);
        let arn = text(&answer["metadata"]["pipelineArn"]).filter(|arn| !arn.is_empty());
        let arn = arn.with_context(incomplete)?;
        let created = answer["metadata"]["created"].as_f64().unwrap_or_default();
        let created = Duration::from_millis((created * 1000.0) as u64);
        let Value::Object(mut declaration) = answer["pipeline"].take() else {
            bail!(incomplete());
        };
        declaration.remove("name");
        let version = declaration.get("version").and_then(Value::as_f64);
        let input = json!({"resourceArn": arn});
        let tags = self.pipeline_pages(ctx, region, "ListTagsForResource", input, |page| {
            pairs(&page["tags"], "key", "value")
        })?;
        Ok(Some(Present {
            arn,
            name: name.into(),
            version: (version.unwrap_or_default() as i64).to_string(),
            created: OffsetDateTime::UNIX_EPOCH + created,
            declaration,
            tags: tags.into_iter().collect(),
        }))
    }

    /// The pipelines that CloudFormation created for a resource, the newest one first. A
    /// pipeline that replaces another one exists beside it for a while.
    fn pipelines_of(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
    ) -> Result<Vec<Present>> {
        let names = self.pipeline_pages(ctx, region, "ListPipelines", json!({}), |page| {
            list(&page["pipelines"], |one| text(&one["name"]))
        })?;
        let mut found = Vec::new();
        for name in names {
            let present = self.present_pipeline(ctx, region, &name)?;
            found.extend(present.filter(|one| one.made_for(request)));
        }
        found.sort_by_key(|one| std::cmp::Reverse(one.created));
        Ok(found)
    }

    pub(super) fn pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            self.delete_pipeline(ctx, region, request)?;
            return Ok(Attributes::new());
        }
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(CREATES, "StackId", error))?;
        let mut wanted = Properties::parse(&request.properties)?;
        if wanted.name.is_empty() {
            wanted.name = self.unnamed_pipeline(ctx, region, request, &status)?;
        }
        let name = wanted.name.clone();
        if !valid_name(&name) {
            bail!(new_fault(CREATES, FIELD, "invalid name of a pipeline"));
        }
        let (arn, version) = match self.present_pipeline(ctx, region, &name)? {
            Some(present) => {
                let kind = "a pipeline with this name already exists";
                ensure!(present.made_for(request), new_fault(CREATES, FIELD, kind));
                // An earlier delivery of this request can have made the pipeline.
                self.update_pipeline(ctx, region, request, &present, &wanted, &status)?;
                let present = self.present_pipeline(ctx, region, &name)?;
                present.map_or_else(Default::default, |one| (one.arn, one.version))
            }
            None if request.updates() && name == request.physical => {
                bail!(new_fault(UPDATES, FIELD, "the pipeline does not exist"));
            }
            None => {
                let arn = self.create_pipeline(ctx, region, request, &wanted)?;
                (arn, "1".into())
            }
        };
        *physical = name;
        Ok(Attributes::from_iter([
            ("Arn".into(), arn.into()),
            ("Version".into(), version.into()),
        ]))
    }

    /// The name of a pipeline whose template states none.
    fn unnamed_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        status: &str,
    ) -> Result<String> {
        if request.creates() {
            return Ok(new_name(request));
        }
        if Properties::parse(&request.old)?.name.is_empty() {
            return Ok(request.physical.clone());
        }
        if status == "UPDATE_ROLLBACK_IN_PROGRESS" {
            // CloudFormation goes back to the pipeline that it had before.
            let found = self.pipelines_of(ctx, region, request)?;
            let before = found.into_iter().find(|one| one.name != request.physical);
            if let Some(before) = before {
                return Ok(before.name);
            }
        }
        Ok(new_name(request))
    }

    fn create_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        wanted: &Properties,
    ) -> Result<String> {
        let account = request.account();
        let arn = format!("arn:aws:codepipeline:{region}:{account}:{}", wanted.name);
        let name = "codepipeline:CreatePipeline";
        let mut needed = actions(name, &arn, &wanted.declaration);
        let mut input = wanted.input();
        if !wanted.tags.is_empty() {
            needed.push(StackAction::new("codepipeline:TagResource", &arn));
            input["tags"] = tag_list(&wanted.tags);
        }
        self.allow_all(ctx, region, request, FIELD, &needed)?;
        let tags = Some(stack_tags(request));
        self.call_pipeline(ctx, region, CREATES, &input, tags)?;
        Ok(arn)
    }

    fn update_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        present: &Present,
        wanted: &Properties,
        status: &str,
    ) -> Result<()> {
        let left = Left::of(present, wanted, request, status);
        let arn = &present.arn;
        let (mut needed, mut calls) = (Vec::new(), Vec::new());
        if left.declaration {
            let name = "codepipeline:UpdatePipeline";
            needed.extend(actions(name, arn, &wanted.declaration));
            calls.push((UPDATES, wanted.input()));
        }
        if left.restart {
            let name = "codepipeline:StartPipelineExecution";
            needed.push(StackAction::new(name, arn));
        }
        if !left.added.is_empty() {
            needed.push(StackAction::new("codepipeline:TagResource", arn));
            let input = json!({"resourceArn": arn, "tags": tag_list(&left.added)});
            calls.push(("TagResource", input));
        }
        if !left.removed.is_empty() {
            needed.push(StackAction::new("codepipeline:UntagResource", arn));
            let input = json!({"resourceArn": arn, "tagKeys": left.removed});
            calls.push(("UntagResource", input));
        }
        if left.restart {
            // The token keeps a second start from having an effect.
            let token = fingerprint(request);
            let token = token.iter().map(|byte| format!("{byte:02x}"));
            let token = token.collect::<String>();
            let input = json!({"name": present.name, "clientRequestToken": token});
            calls.push((STARTS, input));
        }
        self.allow_all(ctx, region, request, FIELD, &needed)?;
        for (operation, input) in calls {
            self.call_pipeline(ctx, region, operation, &input, None)?;
        }
        Ok(())
    }

    fn delete_pipeline(&self, ctx: &Ctx, region: &str, request: &CustomRequest) -> Result<()> {
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(DELETES, "StackId", error))?;
        let present = self.present_pipeline(ctx, region, &request.physical)?;
        let present = match present.filter(|one| one.made_for(request)) {
            Some(present) => Some(present),
            None => self.undone_pipeline(ctx, region, request, &status)?,
        };
        let Some(present) = present else {
            return Ok(());
        };
        let action = StackAction::new("codepipeline:DeletePipeline", &present.arn);
        self.allow(ctx, region, request, "PhysicalResourceId", action)?;
        let input = json!({"name": present.name});
        self.call_pipeline(ctx, region, DELETES, &input, None)?;
        Ok(())
    }

    /// The pipeline that the last change of a stack created. If the creation failed or
    /// an update is undone, the emulator sends a name of its own instead of the physical
    /// ID. No other deletion may use this: the newest pipeline is then the one that the
    /// stack keeps.
    fn undone_pipeline(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        status: &str,
    ) -> Result<Option<Present>> {
        if !status.contains("ROLLBACK") && status != "DELETE_IN_PROGRESS" {
            return Ok(None);
        }
        let Some(newest) = self.pipelines_of(ctx, region, request)?.into_iter().next() else {
            return Ok(None);
        };
        let last = self
            .last_change(ctx, region, &request.stack)
            .map_err(|error| about(DELETES, "StackId", error))?;
        // A pipeline states its time in whole milliseconds.
        let start = last.start();
        let start = start - Duration::from_nanos(u64::from(start.nanosecond() % 1_000_000));
        Ok((newest.created >= start).then_some(newest))
    }
}
