//! Gives a scalable target the tags of its template. CreateStack of the emulator leaves
//! them out.
use super::{
    Channel,
    asks::{FOREIGN, StackAction, about},
    read::given,
    request::{Attributes, CustomRequest, PHYSICAL},
    web_acl::INCOMPLETE,
};
use crate::{
    clock::Ctx,
    provision::{TAGS_SUFFIX, TARGET_TYPE, Template, new_fault, parse},
    stacks::text_at,
};
use anyhow::{Context, Error, Result, bail, ensure};
use serde::Deserialize;
use serde_json::{Value, json};
use std::collections::BTreeMap;

const TAGS: &str = "TagResource";
const UNTAGS: &str = "UntagResource";
const FINDS: &str = "DescribeScalableTargets";
const FIELD: &str = "Target";

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Stated {
    target: String,
    #[serde(deserialize_with = "given")]
    tags: Vec<Tag>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Tag {
    key: String,
    #[serde(deserialize_with = "given")]
    value: String,
}

/// The tags that differ from those that a target has.
fn left(
    present: &BTreeMap<String, String>,
    mut removed: Vec<String>,
    mut tags: BTreeMap<String, String>,
) -> (Vec<String>, BTreeMap<String, String>) {
    removed.retain(|key| present.contains_key(key));
    tags.retain(|key, value| present.get(key) != Some(value));
    (removed, tags)
}

impl Channel {
    pub(super) fn target_tags(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            self.untag_target(ctx, region, request)?;
            return Ok(Attributes::new());
        }
        let invalid = || new_fault(TAGS, "Tags", "the value has the wrong type");
        let parse = |text: &str| -> Result<Stated> {
            serde_json::from_str(text).ok().with_context(invalid)
        };
        let wanted = parse(&request.properties)?;
        let old = match request.old.as_str() {
            "" => Stated::default(),
            old => parse(old)?,
        };
        let own = format!("{}|tags", wanted.target);
        if own.len() > PHYSICAL {
            let kind = "the ID of the scalable target is too long to have tags";
            bail!(new_fault(TAGS, FIELD, kind));
        }
        let unowned = |error| about(TAGS, FIELD, error);
        self.asks(ctx, region, request).map_err(unowned)?;
        let logical = logical(request);
        self.owns(ctx, region, request, logical, TARGET_TYPE, &wanted.target)
            .map_err(unowned)?;
        *physical = own;
        let arn = self.target_arn(ctx, region, &wanted.target)?;
        let tags = wanted.tags.into_iter().map(|tag| (tag.key, tag.value));
        let tags = tags.collect::<BTreeMap<_, _>>();
        let removed = old.tags.into_iter().map(|tag| tag.key);
        let removed = removed.filter(|key| old.target == wanted.target && !tags.contains_key(key));
        let removed = removed.collect();
        self.retag(ctx, region, request, &arn, removed, tags)?;
        Ok(Attributes::new())
    }

    fn scaling(&self, ctx: &Ctx, region: &str, operation: &str, input: &Value) -> Result<Value> {
        let target = format!("AnyScaleFrontendService.{operation}");
        let service = "application-autoscaling";
        let media = "application/x-amz-json-1.1";
        self.emulator
            .json(ctx, region, service, media, &target, input)
    }

    /// Looks up a target. Its physical ID holds its three names.
    fn target_arn(&self, ctx: &Ctx, region: &str, target: &str) -> Result<String> {
        let names = target.split('|').collect::<Vec<_>>();
        let &[resource, dimension, namespace] = names.as_slice() else {
            bail!(new_fault(FINDS, FIELD, "not a scalable target"));
        };
        let question = json!({
            "ServiceNamespace": namespace, "ResourceIds": [resource], "ScalableDimension": dimension,
        });
        let found = self.scaling(ctx, region, FINDS, &question)?;
        let rows = found["ScalableTargets"].as_array();
        let Some([row]) = rows.map(Vec::as_slice) else {
            bail!(new_fault(FINDS, FIELD, "the scalable target is missing"));
        };
        let arn = row["ScalableTargetARN"].as_str().unwrap_or_default();
        ensure!(!arn.is_empty(), new_fault(FINDS, FIELD, INCOMPLETE));
        Ok(arn.into())
    }

    /// Removes the tags of a target whose template has none any more. If the stack or
    /// the target ends, or if the target's own properties hold the tags again, there is
    /// nothing to do. If nobody can tell, the deletion fails: no later update would
    /// remove the tags.
    fn untag_target(&self, ctx: &Ctx, region: &str, request: &CustomRequest) -> Result<()> {
        let managed: Stated = serde_json::from_str(&request.properties)
            .ok()
            .with_context(|| new_fault(UNTAGS, "Tags", "the value has the wrong type"))?;
        if managed.tags.is_empty() {
            return Ok(()); // Tenka never tagged this target.
        }
        let id = logical(request);
        match self.asks(ctx, region, request) {
            Err(FOREIGN) => return Ok(()), // No stack sent this request now.
            Err(error) => return Err(about(UNTAGS, FIELD, error)),
            Ok(_) => {}
        }
        // Only a template and a resource that one attempt read whole decide.
        let (template, target) = self
            .poll(ctx, |ctx| {
                let template = self.current_template(ctx, region, &request.stack)?;
                let target = self.listed(ctx, region, &request.stack, id)?;
                Ok::<_, Error>((template, target))
            })
            .map_err(|error| about(UNTAGS, FIELD, error))?;
        let stays = target.is_some_and(|target| {
            target.kind == TARGET_TYPE
                && target.physical == managed.target
                && !target.status.starts_with("DELETE_")
        });
        if !template.untagged(id) || !stays {
            return Ok(()); // The target ends, was replaced, or has the tags itself.
        }
        let arn = self.target_arn(ctx, region, &managed.target)?;
        let keys = managed.tags.into_iter().map(|tag| tag.key).collect();
        self.retag(ctx, region, request, &arn, keys, BTreeMap::new())
    }

    /// Changes the tags that differ. It checks the permissions for all changes before
    /// the first one. A rollback of a refused change finds nothing to change, so it
    /// needs no permission.
    fn retag(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        arn: &str,
        removed: Vec<String>,
        tags: BTreeMap<String, String>,
    ) -> Result<()> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Present {
            #[serde(deserialize_with = "given")]
            tags: BTreeMap<String, String>,
        }
        const LISTS: &str = "ListTagsForResource";
        let present = self.scaling(ctx, region, LISTS, &json!({"ResourceARN": arn}))?;
        let present = serde_json::from_value::<Present>(present)
            .ok()
            .with_context(|| new_fault(LISTS, "", INCOMPLETE))?;
        let (removed, tags) = left(&present.tags, removed, tags);
        let mut changes = Vec::new();
        if !removed.is_empty() {
            let name = "application-autoscaling:UntagResource";
            changes.push((UNTAGS, name, "TagKeys", json!(removed)));
        }
        if !tags.is_empty() {
            let name = "application-autoscaling:TagResource";
            changes.push((TAGS, name, "Tags", json!(tags)));
        }
        for (_, name, field, _) in &changes {
            self.allow(ctx, region, request, field, StackAction::new(name, arn))?;
        }
        for (operation, _, field, value) in changes {
            let input = json!({"ResourceARN": arn, field: value});
            self.scaling(ctx, region, operation, &input)?;
        }
        Ok(())
    }

    /// The template of a stack with everything that Tenka and the transforms of the
    /// emulator added.
    fn current_template(&self, ctx: &Ctx, region: &str, stack: &str) -> Result<Template> {
        let text = self.describe(ctx, region, "GetTemplate", stack, &[], |root| {
            Some(text_at(root, "GetTemplateResult>TemplateBody"))
        })?;
        let unread = "the template of the stack cannot be read";
        let template = parse(text.as_bytes(), region).ok();
        template.with_context(|| new_fault(UNTAGS, "StackId", unread))
    }
}

fn logical(request: &CustomRequest) -> &str {
    let logical = request.logical.as_str();
    logical.strip_suffix(TAGS_SUFFIX).unwrap_or(logical)
}
