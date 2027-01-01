//! What several parts read about the stacks and the roles of the emulator.
use crate::{
    clock::Ctx,
    emulator::{Emulator, dot_segment},
    failure::Failure,
    form::Form,
    grants::{Grants, Issued},
    provision,
    sign::Signer,
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use http::{Method, Uri};
use regex::Regex;
use roxmltree::{Document, Node};
use serde::de::IgnoredAny;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
    time::Duration,
};

macro_rules! pattern {
    ($name:ident, $text:literal) => {
        static $name: LazyLock<Regex> =
            LazyLock::new(|| Regex::new($text).expect("the pattern is valid"));
    };
}
pattern!(
    S3_HOST,
    r"^(?:([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.)?s3(?:[.-][a-z0-9-]+)?\.amazonaws\.com$"
);
pattern!(
    PLAIN_OBJECT,
    r"^/([a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/[a-zA-Z0-9._/-]*)?)?$"
);
pattern!(ACCOUNT, "^[0-9]{12}$");
pattern!(ROLE, r"^arn:aws:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$");

pub fn is_role(arn: &str) -> bool {
    ROLE.is_match(arn)
}

/// The fields of a CloudFormation question about a stack.
pub fn question(action: &str, stack: &str) -> Form {
    Form::of([
        ("Action", action),
        ("Version", "2010-05-15"),
        ("StackName", stack),
    ])
}

/// The child elements with this path, as `xml:"a>b"` finds them in Go.
pub fn at<'a, 'd>(node: Node<'a, 'd>, path: &str) -> Vec<Node<'a, 'd>> {
    path.split('>').fold(vec![node], |nodes, name| {
        nodes
            .iter()
            .flat_map(|node| node.children())
            .filter(|node| node.tag_name().name() == name)
            .collect()
    })
}

/// The text of the last element with this path, or an empty one.
pub fn text_at(node: Node<'_, '_>, path: &str) -> String {
    at(node, path)
        .last()
        .map(|node| node.children().filter_map(|child| child.text()).collect())
        .unwrap_or_default()
}

/// Reads an answer in XML. The function gets its root element.
pub fn xml<T>(data: &[u8], read: impl FnOnce(Node<'_, '_>) -> T) -> Result<T> {
    let text = std::str::from_utf8(data)?;
    Ok(read(Document::parse(text)?.root_element()))
}

/// An S3 object that a TemplateURL names.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct TemplateObject {
    pub bucket: String,
    pub key: String,
    pub version: String,
    host: String,
    path_style: bool,
}

impl TemplateObject {
    pub fn parse(location: &str) -> Result<Self> {
        Self::read(location)
            .ok_or_else(|| Failure::invalid("TemplateURL must name an object in Amazon S3.").into())
    }

    fn read(location: &str) -> Option<Self> {
        if location.len() > 5120 || location.contains('#') {
            return None;
        }
        let uri: Uri = location.parse().ok()?;
        let authority = uri.authority()?;
        if uri.scheme_str() != Some("https") || authority.as_str().contains('@') {
            return None;
        }
        let mut query = Form::parse(uri.query().unwrap_or_default())?;
        let version = query.get("versionId").to_owned();
        if query.has("versionId") && (query.all("versionId").len() != 1 || version.is_empty()) {
            return None; // It would name another version than the caller's.
        }
        query.remove("versionId");
        let path = crate::form::unescape(uri.path().trim_start_matches('/'))?;
        let mut object = Self {
            version,
            host: authority.to_string(),
            ..Self::default()
        };
        let official = S3_HOST.captures(authority.as_str());
        if let Some(bucket) = official.as_ref().and_then(|found| found.get(1)) {
            (object.bucket, object.key) = (bucket.as_str().into(), path);
        } else if official.is_some()
            || authority.port().is_some() && authority.host() == "127.0.0.1"
        {
            object.path_style = true;
            let (bucket, key) = path.split_once('/').unwrap_or((&path, ""));
            (object.bucket, object.key) = (bucket.into(), key.into());
        }
        let usable = query.is_empty()
            && !dot_segment(&object.key)
            && tenka_sim_rules::aws::s3::valid_name(&object.bucket)
            && !object.key.is_empty()
            && object.key.len() <= 1000
            && PLAIN_OBJECT.is_match(&object.path())
            && !object.key.contains("//");
        usable.then_some(object)
    }

    pub fn path(&self) -> String {
        format!("/{}/{}", self.bucket, self.key)
    }

    pub fn url(&self) -> String {
        if self.path_style {
            return format!("https://{}{}", self.host, self.path());
        }
        format!("https://{}/{}", self.host, self.key)
    }
}

/// One line of ListStackResources or DescribeStackResource.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct StackResource {
    pub logical: String,
    pub physical: String,
    pub kind: String,
    pub status: String,
}

impl StackResource {
    pub fn of(node: Node<'_, '_>) -> Self {
        Self {
            logical: text_at(node, "LogicalResourceId"),
            physical: text_at(node, "PhysicalResourceId"),
            kind: text_at(node, "ResourceType"),
            status: text_at(node, "ResourceStatus"),
        }
    }
}

/// Whether CloudFormation answers that it does not know the stack of a question,
/// or the resource or the change set that the question names. The answer is
/// complete and repeats the name. Every other text can be about something that
/// exists, such as "Template does not exist for stack [s] in CREATE_FAILED state".
pub fn unknown_to_stacks(question: &Form, status: u16, data: &[u8]) -> bool {
    if status / 100 != 4 {
        return false;
    }
    let Ok((code, message)) = xml(data, |root| {
        (text_at(root, "Error>Code"), text_at(root, "Error>Message"))
    }) else {
        return false;
    };
    let stack = question.get("StackName");
    let resource = question.get("LogicalResourceId");
    let change = question.get("ChangeSetName");
    if [
        format!("Stack with id {stack} does not exist"),
        format!("Stack '{stack}' does not exist"),
        format!("Stack [{stack}] does not exist"),
    ]
    .contains(&message)
    {
        return code == "ValidationError";
    }
    if message == format!("Resource {resource} does not exist for stack {stack}") {
        return !resource.is_empty() && code == "ValidationError";
    }
    message == format!("ChangeSet [{change}] does not exist")
        && !change.is_empty()
        && code == "ChangeSetNotFound"
}

/// Whether the text stops inside of JSON.
fn ends_inside_json(text: &str) -> bool {
    match serde_json::Deserializer::from_str(text)
        .into_iter::<IgnoredAny>()
        .next()
    {
        None => true,
        Some(Err(error)) => error.is_eof(),
        Some(Ok(_)) => false,
    }
}

impl Emulator {
    /// The template of a request, and its object if it is in S3.
    pub fn named_template(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &Form,
    ) -> Result<(Vec<u8>, Option<TemplateObject>)> {
        let location = form.get("TemplateURL");
        if location.is_empty() {
            return Ok((form.get("TemplateBody").into(), None));
        }
        let object = TemplateObject::parse(location)?;
        Ok((
            self.read_object(ctx, caller, region, &object)?,
            Some(object),
        ))
    }

    /// The template that a GetTemplate question names, or nothing if there is no
    /// such stack or change set. Only a whole template is an answer: from a part
    /// of one, nobody could tell what Tenka did for the stack.
    pub fn present_template(
        &self,
        ctx: &Ctx,
        region: &str,
        question: &Form,
    ) -> Result<Option<Vec<u8>>> {
        let (data, status) = self.query(ctx, region, "cloudformation", question)?;
        if unknown_to_stacks(question, status, &data) {
            return Ok(None);
        }
        let text = (status == 200)
            .then(|| {
                xml(&data, |root| {
                    text_at(root, "GetTemplateResult>TemplateBody")
                })
                .ok()
            })
            .flatten();
        // Tenka wrote no template that is only unusual. It writes JSON, so a text
        // that ends inside of JSON can be a part of one of its templates.
        let whole = text.filter(|text| match provision::parse(text.as_bytes(), region) {
            Ok(_) => true,
            Err(error) => {
                (error.is_duplicate() || error.is_unsupported()) && !ends_inside_json(text)
            }
        });
        match whole {
            Some(text) => Ok(Some(text.into_bytes())),
            None => bail!(
                "cannot read the present template of the stack {} (HTTP {status})",
                question.get("StackName")
            ),
        }
    }

    /// What `name` makes of the resources that the stack has, by logical ID. It
    /// leaves out those that get no name.
    pub fn stack_ids(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        name: impl Fn(&StackResource) -> Option<String>,
    ) -> Result<BTreeMap<String, String>> {
        let mut ids = BTreeMap::new();
        let mut question = question("ListStackResources", stack);
        let mut seen = BTreeSet::new();
        loop {
            let (data, status) = self.query(ctx, region, "cloudformation", &question)?;
            let page = (status == 200)
                .then(|| {
                    xml(&data, |root| {
                        let result = at(root, "ListStackResourcesResult").pop()?;
                        let rows = at(result, "StackResourceSummaries>member");
                        Some((
                            rows.into_iter().map(StackResource::of).collect::<Vec<_>>(),
                            text_at(result, "NextToken"),
                        ))
                    })
                    .ok()
                    .flatten()
                })
                .flatten()
                .filter(|(_, next)| !seen.contains(next));
            let Some((rows, next)) = page else {
                bail!("cannot read the resources of the stack {stack} (HTTP {status})");
            };
            for row in rows {
                let present = row.status.ends_with("_COMPLETE") && row.status != "DELETE_COMPLETE";
                if let Some(id) = name(&row).filter(|id| !id.is_empty() && present) {
                    ids.insert(row.logical, id);
                }
            }
            if next.is_empty() {
                return Ok(ids);
            }
            question.set("NextToken", next.clone());
            seen.insert(next);
        }
    }

    /// Reads with the identity of the caller, so a preparation cannot reveal or
    /// deploy a template that the caller may not read.
    pub fn read_object(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        object: &TemplateObject,
    ) -> Result<Vec<u8>> {
        let mut query = Form::default();
        if !object.version.is_empty() {
            query.set("versionId", &object.version);
        }
        let path = object.path();
        let reply = self.signed(ctx, caller, region, "s3", Method::GET, &path, query, None);
        match crate::emulator::read(reply)? {
            (data, 200) => Ok(data),
            (_, 403) => Err(Failure::invalid("S3 error: Access Denied").into()),
            _ => Err(Failure::invalid("S3 error: The template object is unavailable.").into()),
        }
    }

    /// Stores the prepared copy next to the original. The caller reads it back
    /// through CloudFormation under its own bucket permissions.
    pub fn write_object(
        &self,
        ctx: &Ctx,
        region: &str,
        object: &TemplateObject,
        data: Vec<u8>,
    ) -> Result<()> {
        let path = object.path();
        let (_, status) = self.rest(
            ctx,
            region,
            "s3",
            Method::PUT,
            &path,
            Form::default(),
            Some(data),
        )?;
        ensure!(
            status == 200,
            Failure::invalid("Cannot store the prepared template next to the original.")
        );
        Ok(())
    }

    /// The account of this simulator in the emulator.
    pub fn account(&self, ctx: &Ctx, region: &str) -> Result<String> {
        self.query(ctx, region, "sts", &caller_question())
            .ok()
            .filter(|(_, status)| *status == 200)
            .and_then(|(data, _)| {
                xml(&data, |root| {
                    text_at(root, "GetCallerIdentityResult>Account")
                })
                .ok()
            })
            .filter(|account| ACCOUNT.is_match(account))
            .context("cannot read the AWS Emulator account")
    }

    /// The ARN that the emulator gives to this simulator.
    pub fn operator_arn(&self, ctx: &Ctx, region: &str) -> Result<String> {
        self.query(ctx, region, "sts", &caller_question())
            .ok()
            .filter(|(_, status)| *status == 200)
            .and_then(|(data, _)| {
                xml(&data, |root| text_at(root, "GetCallerIdentityResult>Arn")).ok()
            })
            .filter(|arn| arn.starts_with("arn:aws:iam::"))
            .context("cannot read the identity of this simulator in the AWS Emulator")
    }

    /// Asks the issuer whose credentials these are.
    pub fn identity(&self, ctx: &Ctx, region: &str, signer: &Signer) -> Result<String> {
        let call = crate::emulator::Call::new(region, "sts", Method::POST, "/")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(caller_question().encode());
        crate::emulator::read(self.call_as(ctx, signer, call))
            .ok()
            .filter(|(_, status)| *status == 200)
            .and_then(|(data, _)| {
                xml(&data, |root| {
                    text_at(root, "GetCallerIdentityResult>UserId")
                })
                .ok()
            })
            .context("the AWS Emulator does not accept the credentials of the function")
    }

    /// The ARN of the role that has this ID now.
    pub fn role_with_id(&self, ctx: &Ctx, region: &str, id: &str) -> Result<String> {
        let mut form = iam_form("ListRoles");
        loop {
            let page = self
                .query(ctx, region, "iam", &form)
                .ok()
                .filter(|(_, status)| *status == 200)
                .and_then(|(data, _)| {
                    xml(&data, |root| {
                        let roles = at(root, "ListRolesResult>Roles>member");
                        let found = roles.into_iter().find_map(|role| {
                            let arn = text_at(role, "Arn");
                            (text_at(role, "RoleId") == id && is_role(&arn)).then_some(arn)
                        });
                        let known = root.tag_name().name() == "ListRolesResponse";
                        known.then(|| (found, text_at(root, "ListRolesResult>Marker")))
                    })
                    .ok()
                    .flatten()
                });
            let (found, marker) = page.context("cannot list the roles of the AWS Emulator")?;
            if let Some(arn) = found {
                return Ok(arn);
            }
            ensure!(
                !marker.is_empty() && marker != form.get("Marker"),
                "unknown role"
            );
            form.set("Marker", marker);
        }
    }

    /// Starts a session of a role whose trust policy admits the operator. The store
    /// remembers the grant, so the session can also use this simulator.
    pub fn role_session(
        &self,
        ctx: &Ctx,
        grants: &Grants,
        region: &str,
        role: &str,
        name: &str,
        lifetime: Duration,
    ) -> Result<Issued> {
        ensure!(is_role(role), "invalid role session request");
        let form = Form::of([
            ("Action", "AssumeRole"),
            ("Version", "2011-06-15"),
            ("RoleArn", role),
            ("RoleSessionName", name),
            ("DurationSeconds", &lifetime.as_secs().to_string()),
        ]);
        let (data, status) = self.query(ctx, region, "sts", &form)?;
        ensure!(
            status == 200,
            "the AWS Emulator refused a session of {role}"
        );
        let invalid = || anyhow!("the AWS Emulator returned invalid credentials");
        let issued = Issued::parse(&data).ok_or_else(invalid)?;
        ensure!(grants.remember(&Form::default(), &data, false), invalid());
        Ok(issued)
    }
}

/// A question to IAM.
pub fn iam_form(action: &str) -> Form {
    Form::of([("Action", action), ("Version", "2010-05-08")])
}

fn caller_question() -> Form {
    Form::of([("Action", "GetCallerIdentity"), ("Version", "2011-06-15")])
}
