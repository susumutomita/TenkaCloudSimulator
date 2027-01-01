//! The role for a request that changes a stack.
use super::{
    Made, StandIns,
    caller::Caller,
    form::{parameters, reads_one_way, stack_name, tags},
    judge::judge,
    stack::{AWAITS_CHANGE_SET, Stack, change_set, change_set_template},
};
use crate::{
    clock::{self, Ctx},
    form::Form,
    grants::Grant,
    provision::{self, Subject},
    roles::{
        conditions::{
            settle::{EVALUATED_CALLS, settled_statements},
            stack::requests,
        },
        context::caller_context,
    },
    say,
    sign::Signer,
    stacks::question,
};
use anyhow::{Result, bail};
use std::collections::BTreeMap;

/// The bytes to which CloudFormation limits TemplateBody.
const TEMPLATE_BODY: usize = 51_200;

/// The resources that a stack has, and those that it gets.
type Subjects = (Vec<Subject>, Vec<Subject>);

fn subjects_of(
    source: &[u8],
    region: &str,
    stack: &str,
    (given, kept): (&BTreeMap<String, String>, &[String]),
    tags: &BTreeMap<String, String>,
) -> provision::Result<Vec<Subject>> {
    let template = provision::parse(source, region)?;
    template.subjects(&template.values(given, kept), stack, tags)
}

impl StandIns {
    /// The role for a request that changes a stack, or nothing if the caller's own role
    /// is right. The role may send only the request that comes back: it names what
    /// Tenka has read, so nobody can exchange that.
    pub(super) fn change(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Grant,
        body: Vec<u8>,
    ) -> Result<(Option<Made>, Vec<u8>)> {
        let form = std::str::from_utf8(&body).ok().and_then(Form::parse);
        let form = form.filter(|form| {
            EVALUATED_CALLS.contains(&form.get("Action"))
                && form.get("RoleARN").is_empty()
                && reads_one_way(form)
        });
        let Some(mut form) = form else {
            return Ok((None, body));
        };
        Ok(match self.for_form(ctx, region, caller, &mut form)? {
            Some(made) => (Some(made), form.encode().into_bytes()),
            None => (None, body),
        })
    }

    fn for_form(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Grant,
        form: &mut Form,
    ) -> Result<Option<Made>> {
        let emulator = &*self.emulator;
        if form.get("StackName").is_empty() {
            // The ID of a change set is enough to execute it.
            let name = form.get("ChangeSetName");
            let Some((_, stack)) = change_set(emulator, ctx, region, "", name)? else {
                return Ok(None);
            };
            form.set("StackName", stack.id);
        }
        let now = Stack::read(emulator, ctx, region, form.get("StackName"))?;
        let subjects = self.subjects(ctx, region, &caller.signer, now.as_ref(), form)?;
        let some = |(present, next): &Subjects| !present.is_empty() || !next.is_empty();
        let Some((present, next)) = subjects.filter(some) else {
            return Ok(None);
        };
        let Some(policies) = Caller::read(emulator, ctx, region, caller, true)? else {
            return Ok(None);
        };
        let entries = caller_context(region, &policies.principal, &policies.role, clock::now());
        let settled = settled_statements(
            &policies.statements,
            &requests(entries, &present, &next),
            form.get("Action"),
            region,
            policies.account(),
            &|entries, conditions| judge(emulator, ctx, region, entries, conditions),
        )?;
        let Some(settled) = settled else {
            return Ok(None);
        };
        let stack = form.get("StackName");
        let made = self.create(ctx, region, stack, caller, &policies, &settled)?;
        // Another request can have changed the stack in the meantime. Without an answer,
        // the role goes.
        let then = Stack::read(emulator, ctx, region, stack)?;
        let key = |stack: Option<Stack>| stack.map(|one| (one.id, one.status, one.changed));
        if key(then) != key(now) {
            bail!("the stack {stack} changed during the evaluation");
        }
        Ok(Some(made))
    }

    /// The resources that the stack has and those that the request gives it. There are
    /// none if the emulator can tell what is wrong, if the stack has a service role, or
    /// if it is not at rest, because a failed update can leave resources that no template
    /// names. Otherwise the request names the stack by its ID, which no other stack gets.
    fn subjects(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Signer,
        now: Option<&Stack>,
        form: &mut Form,
    ) -> Result<Option<Subjects>> {
        let emulator = &*self.emulator;
        let action = form.get("Action").to_owned();
        let name = stack_name(form.get("StackName")).to_owned();
        let rests = |one: &Stack| {
            one.role.is_empty()
                && (one.status.ends_with("_COMPLETE") || one.status == AWAITS_CHANGE_SET)
        };
        if now.is_some() == (action == "CreateStack") || !now.is_none_or(rests) {
            return Ok(None);
        }
        let empty = Stack::default();
        let stack = now.unwrap_or(&empty);
        if now.is_some() {
            form.set("StackName", &stack.id);
        }
        let mut source = Vec::new();
        let mut present = Vec::new();
        if now.is_some() && stack.status != AWAITS_CHANGE_SET {
            let asked = question("GetTemplate", &stack.id);
            let template = emulator.present_template(ctx, region, &asked)?;
            source = template.unwrap_or_default();
            let values = (&stack.values, stack.hidden.as_slice());
            match subjects_of(&source, region, &name, values, &stack.tags) {
                Ok(found) => present = found,
                Err(_) => return Ok(None),
            }
        }
        let next = match action.as_str() {
            "CreateStack" | "UpdateStack" => {
                if form.has("TemplateBody") || form.has("TemplateURL") {
                    source = emulator.named_template(ctx, caller, region, form)?.0;
                    if source.len() > TEMPLATE_BODY {
                        say(format_args!(
                            "the template of the stack {name} is too large to send with the request. The AWS Emulator evaluates the policies of the role for it alone"
                        ));
                        return Ok(None);
                    }
                    let Ok(text) = String::from_utf8(source.clone()) else {
                        return Ok(None); // No form can hold it.
                    };
                    // The object could change before the emulator reads it.
                    form.remove("TemplateURL");
                    form.set("TemplateBody", text);
                }
                let (mut given, mut kept) = parameters(form);
                kept.retain(|name| match stack.values.get(name) {
                    Some(value) => {
                        given.insert(name.clone(), value.clone());
                        false
                    }
                    None => true,
                });
                let tags = tags(form).unwrap_or_else(|| stack.tags.clone());
                subjects_of(&source, region, &name, (&given, &kept), &tags)
            }
            "ExecuteChangeSet" => {
                let asked = form.get("ChangeSetName");
                let Some((id, change)) = change_set(emulator, ctx, region, &stack.id, asked)?
                else {
                    return Ok(None);
                };
                if id.is_empty() || change.id != stack.id {
                    bail!("the change set does not belong to the stack {}", stack.id);
                }
                form.set("ChangeSetName", id); // Another one can get its name.
                let text = change_set_template(emulator, ctx, region, form)?;
                let values = (&change.values, change.hidden.as_slice());
                subjects_of(text.as_bytes(), region, &name, values, &change.tags)
            }
            _ => Ok(Vec::new()),
        };
        // The emulator owns template errors.
        Ok(next.ok().map(|next| (present, next)))
    }
}
