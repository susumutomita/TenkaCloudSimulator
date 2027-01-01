//! Evaluates conditions with the policy simulation of IAM.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    roles::{
        conditions::statement::Statement,
        context::{self, Entries},
        policies::SIMULATED_RESOURCES,
        read::{ask, iam},
    },
    stacks::{at, text_at},
};
use anyhow::{Context, Result};
use std::collections::BTreeMap;

/// A policy document with these statements, which have their members in order.
fn document(statements: &str) -> String {
    format!(r#"{{"Statement":[{statements}],"Version":"2012-10-17"}}"#)
}

/// Whether each of the conditions holds for a request. Each gets an action of its own.
pub fn judge(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    entries: &Entries,
    conditions: &[&str],
) -> Result<Vec<bool>> {
    let mut holds = Vec::new();
    for batch in conditions.chunks(SIMULATED_RESOURCES) {
        let mut form = ask("SimulateCustomPolicy", &[]);
        let action = |i: usize| format!("tenka:Condition{i}");
        let mut statements = Vec::new();
        for (i, condition) in batch.iter().enumerate() {
            let action = action(i);
            statements.push(format!(
                r#"{{"Action":"{action}","Condition":{condition},"Effect":"Allow","Resource":"*"}}"#
            ));
            form.set(format!("ActionNames.member.{}", i + 1), action);
        }
        form.set("PolicyInputList.member.1", document(&statements.join(",")));
        context::state(&mut form, entries);
        let decisions: BTreeMap<String, String> = iam(emulator, ctx, region, &form, |root| {
            let results = at(root, "SimulateCustomPolicyResult>EvaluationResults>member");
            let decision = |one| (text_at(one, "EvalActionName"), text_at(one, "EvalDecision"));
            Some(results.into_iter().map(decision).collect())
        })?;
        for i in 0..batch.len() {
            let decision = decisions
                .get(&action(i))
                .context("the AWS Emulator did not evaluate every condition")?;
            holds.push(decision == "allowed");
        }
    }
    Ok(holds)
}

/// Asks the emulator whether a statement is about a request. The action is a plain
/// name.
pub fn applies(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    entries: &Entries,
    statement: &Statement,
    (action, resource): (&str, &str),
) -> Result<bool> {
    let condition = statement.condition.as_deref();
    let condition = condition.map_or(String::new(), |text| format!(r#""Condition":{text},"#));
    let (field, resources) = (statement.field.name(), &statement.resources);
    let asked = document(&format!(
        r#"{{"Action":"{action}",{condition}"Effect":"Allow","{field}":{resources}}}"#
    ));
    let mut form = ask(
        "SimulateCustomPolicy",
        &[
            ("PolicyInputList.member.1", &asked),
            ("ActionNames.member.1", action),
            ("ResourceArns.member.1", resource),
        ],
    );
    context::state(&mut form, entries);
    let decisions = iam(emulator, ctx, region, &form, |root| {
        let path = "SimulateCustomPolicyResult>EvaluationResults>member>EvalDecision";
        Some(
            at(root, path)
                .into_iter()
                .map(|one| text_at(one.parent().unwrap_or(one), "EvalDecision"))
                .collect::<Vec<_>>(),
        )
    })?;
    match &decisions[..] {
        [one] => Ok(one == "allowed"),
        _ => anyhow::bail!("the AWS Emulator did not evaluate the statement"),
    }
}
