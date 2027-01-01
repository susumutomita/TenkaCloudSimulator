//! The role that lets an import write its log, which it cannot run without.
use super::{import::ROLE_REGION, pools::conflict};
use crate::{browser::target, clock::Ctx, emulator::Emulator, form::Form};
use anyhow::{Context as _, Result, bail};
use roxmltree::{Document, Node};
use serde_json::Value;

const ROLE: &str = "tenka-cognito-import";
const PURPOSE: &str = "Lets Tenka's SAML sign-in import users";
const RIGHTS: &str = "log";
const TRUST: &str = r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cognito-idp.amazonaws.com"},"Action":"sts:AssumeRole"}]}"#;
const POLICY: &str = r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:DescribeLogStreams","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/cognito/*"}]}"#;

fn form(operation: &str, more: &[(&str, &str)]) -> Form {
    let mut form = Form::of([
        ("Action", operation),
        ("Version", "2010-05-08"),
        ("RoleName", ROLE),
    ]);
    for (name, value) in more {
        form.add(name, value);
    }
    form
}

fn child<'a, 'i>(node: Node<'a, 'i>, name: &str) -> Option<Node<'a, 'i>> {
    node.children()
        .find(|child| child.is_element() && child.tag_name().name() == name)
}

fn text(node: Node<'_, '_>, name: &str) -> String {
    let found = child(node, name).and_then(|child| child.text());
    found.unwrap_or_default().into()
}

/// Reads one answer with a function. The answer must be the one to the operation and
/// must have its result.
fn ask<T>(
    ctx: &Ctx,
    emulator: &Emulator,
    operation: &str,
    more: &[(&str, &str)],
    read: impl FnOnce(Node<'_, '_>) -> Option<T>,
) -> Result<T> {
    let question = form(operation, more);
    let (data, status) = emulator.query(ctx, ROLE_REGION, "iam", &question)?;
    let data = String::from_utf8(data)?;
    let document = Document::parse(&data).ok().filter(|_| status == 200);
    let root = document.as_ref().map(Document::root_element);
    root.filter(|root| root.tag_name().name() == format!("{operation}Response"))
        .and_then(|root| root.first_element_child())
        .filter(|part| part.tag_name().name() == format!("{operation}Result"))
        .and_then(read)
        .with_context(|| format!("the AWS Emulator did not answer {operation} (HTTP {status})"))
}

fn same(document: &str, expected: &str) -> bool {
    let read = |text: &str| serde_json::from_str::<Value>(text).ok();
    let document = target::decoded(document).and_then(|text| read(&text));
    document.is_some() && document == read(expected)
}

/// Returns the role that Tenka creates. It is used only if it has exactly the trust and
/// the rights that Tenka gives it, also right after its creation: somebody else can have
/// changed it. It gets the rights only while it has Tenka's description and no rights.
pub fn ready(ctx: &Ctx, emulator: &Emulator) -> Result<String> {
    let create = [
        ("AssumeRolePolicyDocument", TRUST),
        ("Description", PURPOSE),
    ];
    let create = form("CreateRole", &create);
    let (data, status) = emulator.query(ctx, ROLE_REGION, "iam", &create)?;
    if status != 200 {
        let data = String::from_utf8_lossy(&data);
        let known = Document::parse(&data).ok().is_some_and(|document| {
            let error = child(document.root_element(), "Error");
            error.is_some_and(|error| text(error, "Code") == "EntityAlreadyExists")
        });
        if !known {
            bail!("the AWS Emulator did not create the role {ROLE} (HTTP {status})");
        }
    }
    let (arn, trust, purpose, bounded) = ask(ctx, emulator, "GetRole", &[], |result| {
        let role = child(result, "Role").filter(|role| text(*role, "RoleName") == ROLE)?;
        let (arn, trust) = (text(role, "Arn"), text(role, "AssumeRolePolicyDocument"));
        let complete = !arn.is_empty() && !trust.is_empty();
        let bounded = child(role, "PermissionsBoundary").is_some();
        complete.then(|| (arn, trust, text(role, "Description"), bounded))
    })
    .with_context(|| format!("the AWS Emulator did not describe the role {ROLE} completely"))?;
    let foreign = || {
        conflict(format!(
            "The role {ROLE} is not as Tenka creates it, so Tenka does not use or change it. The first sign-in to a user pool with a PreSignUp trigger needs a role with this name. Find out who uses the present one."
        ))
    };
    // A list or a part of it that is missing does not say that there is no policy.
    let unread = || format!("cannot read the policies of the role {ROLE}");
    let names = ask(ctx, emulator, "ListRolePolicies", &[], |result| {
        let names = child(result, "PolicyNames")?
            .children()
            .filter(Node::is_element);
        let names = names.map(|name| name.text().unwrap_or_default().to_owned());
        let more = text(result, "IsTruncated");
        (!more.is_empty()).then(|| (names.collect::<Vec<_>>(), more))
    })
    .with_context(unread)?;
    let attached = ask(ctx, emulator, "ListAttachedRolePolicies", &[], |result| {
        let policies = child(result, "AttachedPolicies")?.children();
        let more = text(result, "IsTruncated");
        (!more.is_empty()).then(|| (policies.filter(Node::is_element).count(), more))
    })
    .with_context(unread)?;
    if !same(&trust, TRUST) || bounded || attached != (0, "false".into()) || names.1 != "false" {
        bail!(foreign());
    }
    match &names.0[..] {
        [only] if only == RIGHTS => {
            let named = [("PolicyName", RIGHTS)];
            let document = ask(ctx, emulator, "GetRolePolicy", &named, |result| {
                let right =
                    text(result, "RoleName") == ROLE && text(result, "PolicyName") == RIGHTS;
                let document = text(result, "PolicyDocument");
                (right && !document.is_empty()).then_some(document)
            })
            .with_context(unread)?;
            if !same(&document, POLICY) {
                bail!(foreign());
            }
            Ok(arn)
        }
        [] if purpose == PURPOSE => {
            let rights = [("PolicyName", RIGHTS), ("PolicyDocument", POLICY)];
            put(ctx, emulator, &form("PutRolePolicy", &rights))?;
            Ok(arn)
        }
        _ => bail!(foreign()),
    }
}

/// An operation whose answer has no result.
fn put(ctx: &Ctx, emulator: &Emulator, question: &Form) -> Result<()> {
    let (data, status) = emulator.query(ctx, ROLE_REGION, "iam", question)?;
    let data = String::from_utf8_lossy(&data);
    let name = format!("{}Response", question.get("Action"));
    let right = Document::parse(&data)
        .is_ok_and(|document| document.root_element().tag_name().name() == name);
    if status != 200 || !right {
        bail!(
            "the AWS Emulator did not answer {} (HTTP {status})",
            question.get("Action")
        );
    }
    Ok(())
}
