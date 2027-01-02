//! Reads the tags of a resource. They are unknown if the emulator does not list it,
//! because that says nothing about its tags.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    form::Form,
    provision::Tags,
    stacks::{at, question, text_at, xml},
};
use http::Method;
use roxmltree::Node;
use serde_json::{Value, json};
use std::collections::BTreeMap;

const MEDIA: &str = "application/x-amz-json-1.1";
type Values = BTreeMap<String, String>;

pub fn tags(emulator: &Emulator, ctx: &Ctx, region: &str, arn: &str) -> Tags {
    let mut arn = arn;
    if arn.starts_with("arn:aws:logs:") {
        // A request can name the streams of a group.
        let group = arn.strip_suffix(":*").unwrap_or(arn);
        arn = group.split(":log-stream:").next().unwrap_or(group);
    }
    if arn.ends_with('*') {
        return Tags::default(); // It names several resources.
    }
    let kind = arn
        .strip_prefix("arn:aws:")
        .and_then(|rest| rest.split_once(':'));
    let found = match kind {
        Some(("cognito-idp", _)) => of_pool(emulator, ctx, region, arn),
        Some(("cloudformation", _)) => of_stack(emulator, ctx, region, arn),
        Some(("bedrock", _)) => of_model(emulator, ctx, region, arn),
        _ => listed(emulator, ctx, region, arn),
    };
    found.map_or_else(Tags::default, |values| Tags {
        complete: true,
        values,
        open: Vec::new(),
    })
}

/// A missing text is an empty one, and any other value has no meaning.
fn text(value: &Value) -> Option<String> {
    match value {
        Value::Null => Some(String::new()),
        Value::String(text) => Some(text.clone()),
        _ => None,
    }
}

fn pairs(list: &Value, (name, value): (&str, &str)) -> Option<Values> {
    match list {
        Value::Null => Some(Values::new()),
        Value::Array(items) => {
            let pair = |tag: &Value| Some((text(&tag[name])?, text(&tag[value])?));
            items.iter().map(pair).collect()
        }
        _ => None,
    }
}

fn of_pool(emulator: &Emulator, ctx: &Ctx, region: &str, arn: &str) -> Option<Values> {
    let target = "AWSCognitoIdentityProviderService.ListTagsForResource";
    let asked = json!({ "ResourceArn": arn });
    let answer = emulator.json(ctx, region, "cognito-idp", MEDIA, target, &asked);
    match &answer.ok()?["Tags"] {
        Value::Null => Some(Values::new()),
        Value::Object(tags) => {
            let pair = |(name, value): (&String, &Value)| Some((name.clone(), text(value)?));
            tags.iter().map(pair).collect()
        }
        _ => None,
    }
}

/// Only CloudFormation tells the tags of a stack.
fn of_stack(emulator: &Emulator, ctx: &Ctx, region: &str, id: &str) -> Option<Values> {
    let asked = question("DescribeStacks", id);
    let (data, status) = emulator.query(ctx, region, "cloudformation", &asked).ok()?;
    let read = |root: Node<'_, '_>| {
        let stacks = at(root, "DescribeStacksResult>Stacks>member");
        let [stack] = stacks[..] else {
            return None;
        };
        let tag = |tag| (text_at(tag, "Key"), text_at(tag, "Value"));
        let tags = at(stack, "Tags>member").into_iter().map(tag);
        (text_at(stack, "StackId") == id).then(|| tags.collect())
    };
    (status == 200).then(|| xml(&data, read).ok().flatten())?
}

/// The list of all tagged resources has none of Amazon Bedrock, such as an inference
/// profile.
fn of_model(emulator: &Emulator, ctx: &Ctx, region: &str, arn: &str) -> Option<Values> {
    let asked = json!({ "resourceARN": arn }).to_string().into_bytes();
    let path = "/listTagsForResource";
    let answer = emulator.rest(
        ctx,
        region,
        "bedrock",
        Method::POST,
        path,
        Form::default(),
        Some(asked),
    );
    let (data, status) = answer.ok()?;
    let answer = (status == 200).then(|| serde_json::from_slice::<Value>(&data).ok());
    pairs(&answer.flatten()?["tags"], ("key", "value"))
}

fn listed(emulator: &Emulator, ctx: &Ctx, region: &str, arn: &str) -> Option<Values> {
    let target = "ResourceGroupsTaggingAPI_20170126.GetResources";
    let asked = json!({ "ResourceARNList": [arn] });
    let answer = emulator.json(ctx, region, "tagging", MEDIA, target, &asked);
    match answer.ok()?["ResourceTagMappingList"]
        .as_array()?
        .as_slice()
    {
        [one] if one["ResourceARN"] == arn => pairs(&one["Tags"], ("Key", "Value")),
        _ => None,
    }
}
