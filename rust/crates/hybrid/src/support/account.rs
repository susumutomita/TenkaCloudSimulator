//! The questions about settings that the AWS Emulator answers.
use super::setting::{DEFAULT_KEY, PARAMETERS, SHIELD, Setting, Unlike};
use crate::{
    clock::Ctx,
    emulator::Emulator,
    failure::{EmulatorFailure, unanswered},
    form::Form,
    say,
    stacks::{StackResource, at, text_at, xml},
};
use anyhow::{Result, anyhow, bail};
use serde_json::{Map, Value, json};

const MEDIA: &str = "application/x-amz-json-1.1";

/// Who has the settings of an account while it runs.
pub trait Account: Send + Sync {
    /// One operation of Systems Manager or Shield.
    fn call(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value>;

    /// The stack that has created a parameter, or an empty name. That stack could
    /// not create it at the next start if it were there already.
    fn stack_of(&self, ctx: &Ctx, setting: &Setting) -> String;
}

impl Account for Emulator {
    fn call(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value> {
        if service != "shield" {
            let target = format!("{PARAMETERS}{operation}");
            return self.json(ctx, region, service, MEDIA, &target, input);
        }
        let target = format!("{SHIELD}{operation}");
        self.json(ctx, region, service, MEDIA, &target, input)
            .map_err(|error| match EmulatorFailure::of(&error) {
                // Messages name an operation of Shield with its version.
                Some(failure) => EmulatorFailure {
                    operation: target.clone(),
                    ..failure.clone()
                }
                .into(),
                None => error,
            })
    }

    fn stack_of(&self, ctx: &Ctx, setting: &Setting) -> String {
        let form = Form::of([
            ("Action", "DescribeStackResources"),
            ("Version", "2010-05-15"),
            ("PhysicalResourceId", setting.name.as_str()),
        ]);
        let answer = self.query(ctx, &setting.region, "cloudformation", &form);
        let Ok((data, 200)) = answer else {
            return String::new(); // No stack has it.
        };
        let found = xml(&data, |root| {
            let rows = at(root, "DescribeStackResourcesResult>StackResources>member");
            rows.into_iter().find_map(|row| {
                let one = StackResource::of(row);
                (one.physical == setting.name
                    && one.kind == "AWS::SSM::Parameter"
                    && one.status != "DELETE_COMPLETE")
                    .then(|| text_at(row, "StackName"))
            })
        });
        found.ok().flatten().unwrap_or_default()
    }
}

/// The text of a member, which can be missing.
fn text<'a>(about: &'a Value, member: &str, operation: &'static str) -> Result<&'a str> {
    match &about[member] {
        Value::Null => Ok(""),
        Value::String(text) => Ok(text),
        _ => Err(unanswered(operation, "", 200).into()),
    }
}

fn list<'a>(about: &'a Value, member: &str, operation: &'static str) -> Result<&'a [Value]> {
    match &about[member] {
        Value::Null => Ok(&[]),
        Value::Array(items) => Ok(items),
        _ => Err(unanswered(operation, "", 200).into()),
    }
}

/// The input that creates a parameter as it is now, and whether the next start can
/// have it.
pub fn present_parameter(
    account: &dyn Account,
    ctx: &Ctx,
    setting: &Setting,
) -> Result<(Setting, bool)> {
    const GET: &str = "GetParameter";
    const DESCRIBE: &str = "DescribeParameters";
    const TAGS: &str = "ListTagsForResource";
    let call = |operation: &str, input: Value| {
        account.call(ctx, &setting.region, "ssm", operation, &input)
    };
    let answer =
        call(GET, json!({"Name": setting.name, "WithDecryption": true})).map_err(|error| {
            match EmulatorFailure::of(&error) {
                Some(failure) if failure.code == "ParameterNotFound" => anyhow!(Unlike::Missing),
                _ => error,
            }
        })?;
    let about = &answer["Parameter"];
    // The request can have an ARN.
    let name = text(about, "Name", GET)?;
    let value = text(about, "Value", GET)?;
    let filter = json!([{"Key": "Name", "Option": "Equals", "Values": [name]}]);
    let described = call(DESCRIBE, json!({"ParameterFilters": filter}))?;
    let tags = call(
        TAGS,
        json!({"ResourceType": "Parameter", "ResourceId": name}),
    )?;
    let [known] = list(&described, "Parameters", DESCRIBE)? else {
        bail!("the AWS Emulator does not describe it");
    };
    if name.is_empty() || value.is_empty() {
        bail!("the AWS Emulator does not describe it");
    }
    let mut present = Setting::named_parameter(&setting.region, name);
    let key = text(known, "KeyId", DESCRIBE)?;
    if !key.is_empty() && key != DEFAULT_KEY {
        say(format_args!(
            "the next start will not have {present}: its KMS key ends with the AWS Emulator"
        ));
        return Ok((present, false));
    }
    let mut input = Map::new();
    let mut set = |member: &str, text: &str| input.insert(member.into(), text.into());
    set("Name", name);
    set("Type", text(about, "Type", GET)?);
    set("Value", value);
    for member in ["Description", "AllowedPattern", "Tier", "DataType"] {
        let text = text(known, member, DESCRIBE)?;
        if !text.is_empty() {
            set(member, text);
        }
    }
    let policies = list(known, "Policies", DESCRIBE)?
        .iter()
        .map(|policy| text(policy, "PolicyText", DESCRIBE))
        .collect::<Result<Vec<_>>>()?;
    if !policies.is_empty() {
        set("Policies", &format!("[{}]", policies.join(",")));
    }
    let tags = list(&tags, "TagList", TAGS)?;
    if !tags.is_empty() {
        input.insert("Tags".into(), tags.into());
    }
    present.parameter = input;
    Ok((present, true))
}

/// Creates a setting in the emulator, but never replaces one. What the emulator has
/// already is this setting only if it has the same value, or one of `unread`, which
/// went through the simulator. A program that calls the emulator directly can have
/// created or changed the parameter, and nobody knows whether the emulator had lost
/// it before.
pub fn give(account: &dyn Account, ctx: &Ctx, setting: &Setting, unread: &[String]) -> Result<()> {
    let call = |operation: &str, input: &Value| {
        account.call(ctx, &setting.region, &setting.service, operation, input)
    };
    let sent = if setting.is_parameter() {
        call("PutParameter", &Value::Object(setting.parameter.clone()))
    } else {
        call("CreateSubscription", &json!({}))
    };
    let Err(error) = sent else { return Ok(()) };
    let there = EmulatorFailure::of(&error).is_some_and(|failure| {
        matches!(
            failure.code.as_str(),
            "ParameterAlreadyExists" | "ResourceAlreadyExistsException"
        )
    });
    if !there {
        return Err(error);
    }
    if !setting.is_parameter() {
        return Ok(()); // A subscription has no value.
    }
    let input = json!({"Name": setting.name, "WithDecryption": true});
    let present = call("GetParameter", &input)?;
    let value = text(&present["Parameter"], "Value", "GetParameter")?;
    if value != setting.value() && !unread.iter().any(|one| one == value) {
        bail!(Unlike::Another);
    }
    Ok(())
}

/// The subscription is a setting only while it is active.
pub fn present_subscription(account: &dyn Account, ctx: &Ctx, setting: &Setting) -> Result<()> {
    const STATE: &str = "GetSubscriptionState";
    let state = account.call(ctx, &setting.region, &setting.service, STATE, &json!({}))?;
    if text(&state, "SubscriptionState", STATE)? != "ACTIVE" {
        bail!(Unlike::Missing);
    }
    Ok(())
}
