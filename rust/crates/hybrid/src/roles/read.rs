//! Reads roles and policies from the emulator. An answer must be complete and about
//! what was asked: a part that is missing could be a policy, so nothing is taken for
//! an empty list or a default.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    form::{Form, unescape},
    ports::Principal,
    stacks::{at, iam_form, is_role, text_at, xml},
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use roxmltree::Node;
use std::fmt;

/// Why nobody can decide for a role. The role's caller may read it, unlike other
/// errors.
#[derive(Debug)]
pub struct RoleRefusal {
    pub reason: String,
    pub cause: Option<crate::ports::Undetermined>,
}

impl fmt::Display for RoleRefusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.reason)
    }
}

impl std::error::Error for RoleRefusal {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        self.cause.as_ref().map(|cause| cause as _)
    }
}

impl RoleRefusal {
    pub fn of(error: &anyhow::Error) -> Option<&Self> {
        error.chain().find_map(|error| error.downcast_ref())
    }
}

/// A role of the emulator.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Role {
    pub arn: String,
    pub id: String,
    /// The ARN of the permissions boundary, if the role has one.
    pub boundaries: Vec<String>,
    pub tags: Vec<(String, String)>,
}

/// The name in the ARN of a role.
pub fn name_of(arn: &str) -> &str {
    let arn = arn.trim_end_matches('/');
    arn.rsplit('/').next().unwrap_or(arn)
}

impl Role {
    pub fn name(&self) -> &str {
        name_of(&self.arn)
    }
}

/// A policy that decides what a role may do. Its name is an ARN unless the policy is
/// part of the role.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Policy {
    pub name: String,
    pub document: String,
    pub inline: bool,
    /// It is the permissions boundary.
    pub limits: bool,
}

/// The members of a list that an answer must have. Anything else in it is an error.
pub fn list<'a, 'd>(node: Node<'a, 'd>, path: &str) -> Option<Vec<Node<'a, 'd>>> {
    let lists = at(node, path);
    let items = || {
        lists
            .iter()
            .flat_map(|list| list.children().filter(Node::is_element))
    };
    let whole = !lists.is_empty() && items().all(|item| item.tag_name().name() == "member");
    whole.then(|| items().collect())
}

/// A text that an answer must have.
pub fn full(node: Node<'_, '_>, path: &str) -> Option<String> {
    Some(text_at(node, path)).filter(|text| !text.is_empty())
}

/// A text that an answer must repeat from the question.
pub fn repeated(node: Node<'_, '_>, path: &str, form: &Form, parameter: &str) -> Option<String> {
    full(node, path).filter(|text| text == form.get(parameter))
}

/// Reads one answer of IAM. It must be the one to the operation and must have its
/// result. `read` gives nothing if a part of it is missing.
pub fn iam<T>(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    form: &Form,
    read: impl FnOnce(Node<'_, '_>) -> Option<T>,
) -> Result<T> {
    let action = form.get("Action");
    let (data, status) = emulator.query(ctx, region, "iam", form)?;
    let answered = |root: Node<'_, '_>| {
        let result = root.children().find(Node::is_element)?;
        let right = root.tag_name().name() == format!("{action}Response")
            && result.tag_name().name() == format!("{action}Result");
        right.then(|| read(root))
    };
    let answer = match status {
        200 => xml(&data, answered).ok().flatten(),
        _ => None,
    };
    answer
        .with_context(|| format!("the AWS Emulator did not answer {action} (HTTP {status})"))?
        .with_context(|| format!("the AWS Emulator did not answer {action} completely"))
}

/// A question to IAM with these parameters.
pub fn ask(action: &str, parameters: &[(&str, &str)]) -> Form {
    let mut form = iam_form(action);
    for (name, value) in parameters {
        form.set(*name, *value);
    }
    form
}

/// Reads the role of a principal.
pub fn role(emulator: &Emulator, ctx: &Ctx, region: &str, principal: &Principal) -> Result<Role> {
    let arn = &principal.arn;
    ensure!(is_role(arn), "{arn:?} is not a role");
    let form = ask("GetRole", &[("RoleName", name_of(arn))]);
    let role = iam(emulator, ctx, region, &form, read_role)
        .with_context(|| format!("cannot read the role {arn}"))?;
    // A new role can have the name of a deleted one.
    if role.arn != *arn || !principal.id.is_empty() && role.id != principal.id {
        let reason = format!("the role {arn} is not the role of this session");
        return Err(RoleRefusal {
            reason,
            cause: None,
        }
        .into());
    }
    Ok(role)
}

fn read_role(root: Node<'_, '_>) -> Option<Role> {
    let role = at(root, "GetRoleResult>Role").pop()?;
    let boundaries = at(role, "PermissionsBoundary");
    let tag = |tag: Node<'_, '_>| {
        let value = (!at(tag, "Value").is_empty()).then(|| text_at(tag, "Value"))?;
        Some((full(tag, "Key")?, value))
    };
    Some(Role {
        arn: full(role, "Arn")?,
        id: full(role, "RoleId")?,
        boundaries: boundaries
            .into_iter()
            .map(|boundary| full(boundary, "PermissionsBoundaryArn"))
            .collect::<Option<_>>()?,
        tags: list(role, "Tags")?
            .into_iter()
            .map(tag)
            .collect::<Option<_>>()?,
    })
}

/// Every policy that decides what a role may do.
pub fn policies(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    role: &str,
    boundaries: &[String],
) -> Result<Vec<Policy>> {
    const MOST: &str = "1000";
    let form = ask(
        "ListRolePolicies",
        &[("RoleName", role), ("MaxItems", MOST)],
    );
    let (inline, more_inline) = iam(emulator, ctx, region, &form, |root| {
        let result = at(root, "ListRolePoliciesResult").pop()?;
        let names = list(result, "PolicyNames")?;
        let names: Option<Vec<_>> = names.into_iter().map(|name| text_of(name)).collect();
        Some((names?, full(result, "IsTruncated")?))
    })?;
    let form = ask(
        "ListAttachedRolePolicies",
        &[("RoleName", role), ("MaxItems", MOST)],
    );
    let (managed, more_managed) = iam(emulator, ctx, region, &form, |root| {
        let result = at(root, "ListAttachedRolePoliciesResult").pop()?;
        let policies = list(result, "AttachedPolicies")?;
        let arns: Option<Vec<_>> = policies
            .into_iter()
            .map(|one| full(one, "PolicyArn"))
            .collect();
        Some((arns?, full(result, "IsTruncated")?))
    })?;
    if more_inline != "false" || more_managed != "false" {
        bail!("the role has more than {MOST} policies");
    }
    let mut policies = Vec::new();
    for name in inline {
        let form = ask(
            "GetRolePolicy",
            &[("RoleName", role), ("PolicyName", &name)],
        );
        let document = iam(emulator, ctx, region, &form, |root| {
            let result = at(root, "GetRolePolicyResult").pop()?;
            repeated(result, "RoleName", &form, "RoleName")?;
            repeated(result, "PolicyName", &form, "PolicyName")?;
            full(result, "PolicyDocument")
        })?;
        policies.push(Policy {
            document: decoded(&name, &document)?,
            name,
            inline: true,
            limits: false,
        });
    }
    let boundaries = boundaries.iter().map(|arn| (arn.clone(), true));
    let managed = managed.into_iter().map(|arn| (arn, false));
    for (name, limits) in managed.chain(boundaries) {
        policies.push(Policy {
            document: policy_document(emulator, ctx, region, &name)?,
            name,
            inline: false,
            limits,
        });
    }
    Ok(policies)
}

/// The version of a managed policy that is in effect.
pub fn policy_document(emulator: &Emulator, ctx: &Ctx, region: &str, arn: &str) -> Result<String> {
    let form = ask("GetPolicy", &[("PolicyArn", arn)]);
    let version = iam(emulator, ctx, region, &form, |root| {
        let policy = at(root, "GetPolicyResult>Policy").pop()?;
        repeated(policy, "Arn", &form, "PolicyArn")?;
        full(policy, "DefaultVersionId")
    })?;
    let form = ask(
        "GetPolicyVersion",
        &[("PolicyArn", arn), ("VersionId", &version)],
    );
    let document = iam(emulator, ctx, region, &form, |root| {
        let version = at(root, "GetPolicyVersionResult>PolicyVersion").pop()?;
        repeated(version, "VersionId", &form, "VersionId")?;
        full(version, "Document")
    })?;
    decoded(arn, &document)
}

/// The text of a policy, which IAM encodes for a URL. A plus is not a space there.
fn decoded(name: &str, document: &str) -> Result<String> {
    unescape(&document.replace('+', "%2B"))
        .ok_or_else(|| anyhow!("the policy {name} has no readable document"))
}

fn text_of(node: Node<'_, '_>) -> Option<String> {
    let text: String = node.children().filter_map(|child| child.text()).collect();
    Some(text).filter(|text| !text.is_empty())
}

/// The condition keys in some policy documents.
pub fn condition_keys(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    documents: &[String],
) -> Result<Vec<String>> {
    if documents.is_empty() {
        return Ok(Vec::new());
    }
    let mut form = iam_form("GetContextKeysForCustomPolicy");
    for (i, document) in documents.iter().enumerate() {
        form.set(format!("PolicyInputList.member.{}", i + 1), document);
    }
    iam(emulator, ctx, region, &form, |root| {
        let names = list(root, "GetContextKeysForCustomPolicyResult>ContextKeyNames")?;
        names.into_iter().map(text_of).collect()
    })
}

/// The ARN that the emulator gives to this simulator.
pub fn operator(emulator: &Emulator, ctx: &Ctx, region: &str) -> Result<String> {
    let form = Form::of([("Action", "GetCallerIdentity"), ("Version", "2011-06-15")]);
    let answer = emulator.query(ctx, region, "sts", &form).ok();
    answer
        .filter(|(_, status)| *status == 200)
        .and_then(|(data, _)| xml(&data, |root| text_at(root, "GetCallerIdentityResult>Arn")).ok())
        .filter(|arn| arn.starts_with("arn:aws:iam::"))
        .context("cannot read the identity of this simulator in the AWS Emulator")
}
