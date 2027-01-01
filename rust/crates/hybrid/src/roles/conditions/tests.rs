use super::{settle::settled_statements, stack::requests, statement::Statement};
use crate::{
    ports::Principal,
    provision::{self, Subject, json},
    roles::{
        context::{Entries, caller_context},
        policy::{members, texts},
        read::Role,
    },
};
use anyhow::{Result, bail};
use std::collections::BTreeMap;

/// Evaluates the operators that these tests use as IAM does.
fn judge(entries: &Entries, conditions: &[&str]) -> Result<Vec<bool>> {
    let holds = |condition: &&str| {
        let condition = json::parse(condition.as_bytes()).unwrap().json;
        for (operator, tests) in members(Some(&condition)).unwrap() {
            for (key, wanted) in members(Some(tests)).unwrap() {
                let wanted = texts(wanted).unwrap();
                let entry = entries.get(&key.to_lowercase());
                let is = |value: &String| wanted.contains(&value.as_str());
                let first = entry.is_some_and(|entry| is(&entry.values[0]));
                let values = entry.map_or(&[][..], |entry| &entry.values);
                let holds = match operator {
                    "Null" => is(&entry.is_none().to_string()),
                    "StringEquals" | "Bool" => first,
                    "StringNotEquals" => !first,
                    "ForAllValues:StringEquals" => values.iter().all(is),
                    "ForAnyValue:StringEquals" => values.iter().any(is),
                    other => bail!("{other}"),
                };
                if !holds {
                    return Ok(false);
                }
            }
        }
        Ok(true)
    };
    conditions.iter().map(holds).collect()
}

fn subjects(region: &str, template: &str) -> Vec<Subject> {
    if template.is_empty() {
        return Vec::new();
    }
    let none = BTreeMap::new();
    let template = provision::parse(template.as_bytes(), region).unwrap();
    let values = template.values(&none, &[]);
    template.subjects(&values, "library", &none).unwrap()
}

fn settled(version: &str, change: [&str; 2], call: &str, statements: &[String]) -> String {
    let region = "us-east-1";
    let statements = statements.join(",");
    let document = format!(r#"{{"Version":"{version}","Statement":[{statements}]}}"#);
    let principal = Principal {
        arn: "arn:aws:iam::000000000000:role/team/reports".into(),
        forwarded: true,
        ..Principal::default()
    };
    let role = Role::default();
    let caller = caller_context(region, &principal, &role, crate::clock::now());
    let [present, next] = change.map(|template| subjects(region, template));
    let services = requests(caller, &present, &next);
    let statements = Statement::read(&document).unwrap();
    settled_statements(&statements, &services, call, region, "000000000000", &judge)
        .unwrap()
        .unwrap_or_default()
}

/// The results are those of the version in Go.
#[test]
fn a_change_of_a_stack_settles_the_conditions_of_its_policies() {
    let library = "Resources:\n  Readers: {Type: AWS::Cognito::UserPool, Properties: {UserPoolTags: {team: books}}}\n  Desk: {Type: AWS::Cognito::UserPoolClient, Properties: {UserPoolId: !Ref Readers}}\n  Journal: {Type: AWS::Logs::LogGroup, Properties: {Tags: [{Key: team, Value: books}]}}\n";
    let more = format!("{library}  Diary: {{Type: AWS::Logs::LogGroup}}\n");
    let statement = |effect: &str, action: &str, resource: &str, condition: &str| {
        let condition = match condition {
            "" => String::new(),
            some => format!(r#","Condition":{{{some}}}"#),
        };
        format!(r#"{{"Effect":"{effect}","Action":"{action}","Resource":"{resource}"{condition}}}"#)
    };
    let tagged = r#""Null":{"aws:RequestTag/team":"false"}"#;
    let owned = r#""Null":{"aws:ResourceTag/team":"false"}"#;
    let address = r#""StringEquals":{"aws:SourceIp":"127.0.0.1"}"#;
    let here = r#""StringEquals":{"aws:RequestedRegion":"us-east-1"}"#;
    let pools = "arn:aws:cognito-idp:us-east-1:000000000000:userpool/*";
    let parts = "arn:aws:cognito:us-east-1:000000000000:user-pool-*";
    let one_pool = "arn:aws:cognito-idp:us-east-1:000000000000:userpool/us-east-1_a";
    let allow = |action, condition| statement("Allow", action, "*", condition);
    let deny = |action, condition| statement("Deny", action, "*", condition);
    let create = r#"{"Action":["logs:CreateLogGroup"],"Effect":"Allow","Resource":"*"}"#;
    let now = "2012-10-17";
    for (version, change, call, statements, want) in [
        (
            now,
            ["", library],
            "",
            vec![allow("logs:CreateLogGroup", tagged)],
            create.to_owned(),
        ),
        // One of the two new resources has no tag.
        (
            now,
            ["", &more],
            "",
            vec![allow("logs:CreateLogGroup", tagged)],
            String::new(),
        ),
        // Nobody can decide about the refusal.
        (
            now,
            ["", library],
            "",
            vec![
                allow("logs:CreateLogGroup", tagged),
                deny("logs:CreateLogGroup", address),
            ],
            String::new(),
        ),
        // The text of a variable stands for itself in an old version.
        (
            "2008-10-17",
            ["", library],
            "",
            vec![allow(
                "logs:CreateLogGroup",
                r#""StringNotEquals":{"aws:RequestTag/team":"${aws:RequestedRegion}"}"#,
            )],
            String::new(),
        ),
        // The tags of the pool decide about its client, which has another name.
        (
            now,
            [library, ""],
            "",
            vec![
                statement("Allow", "cognito-idp:DeleteUserPoolClient", pools, owned),
                statement("Deny", "cognito-idp:DeleteUserPoolClient", one_pool, ""),
            ],
            format!(
                r#"{{"Action":["cognito-idp:DeleteUserPoolClient"],"Effect":"Allow","Resource":"{pools}"}},{{"Action":["cognito-idp:DeleteUserPoolClient"],"Effect":"Allow","Resource":"{parts}"}},{{"Action":["cognito-idp:DeleteUserPoolClient"],"Effect":"Deny","Resource":"{parts}"}}"#
            ),
        ),
        // A refusal of the call for every stack comes before what allows it for some.
        (
            now,
            ["", library],
            "CreateStack",
            vec![
                statement("Allow", "cloudformation:*", "s*", here),
                deny("cloudformation:*", here),
            ],
            r#"{"Action":["cloudformation:CreateStack"],"Effect":"Deny","Resource":"*"}"#.into(),
        ),
    ] {
        let want = match want.as_str() {
            "" => want,
            some => format!(r#"{{"Statement":[{some}],"Version":"2012-10-17"}}"#),
        };
        assert_eq!(
            settled(version, change, call, &statements),
            want,
            "{statements:?}"
        );
    }
}
