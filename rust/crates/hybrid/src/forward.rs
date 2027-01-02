//! The requests that the official AWS Emulator answers. Their callers authenticate
//! to this simulator, which signs a request of the operator again and leaves one of
//! a role as it is. A failure is final, also for a write.
pub mod admit;
pub mod objects;
mod operator;
pub mod role;

use crate::{
    Input, Reply,
    clock::{self, Ctx},
    emulator::{CONNECTION_HEADERS, Emulator, OBJECT_LIMIT, read},
    failure::{Failure, plain, stack_failure},
    form::Form,
    gate::Place,
    grants::{Grant, Grants},
    ports::{OWNED_LIMIT, Ports},
    routes::Assignments,
    sign::{Signature, header},
};
use admit::{CALL, PREPARATION, SETTING, sign_in_page};
use anyhow::Result;
use http::{
    HeaderValue, StatusCode,
    header::{CONTENT_LENGTH, LOCATION, SET_COOKIE},
};
use std::sync::Arc;
use tokio::sync::watch;

/// The header that names the owner of an answer.
pub const BACKEND: &str = "x-simulator-aws-backend";

/// Why the credentials or the signature are not valid here.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Denial {
    /// There is an access token of this simulator, too.
    Mixed,
    /// The header is not one of this simulator.
    Header,
    Stale,
    Signature,
}

/// Who answers a request.
pub enum Answer {
    Reply(Reply),
    Denied(Denial),
    /// This simulator. `routed` tells that the operator chose it for the service.
    Native {
        routed: bool,
    },
}

pub struct Forwarding {
    pub emulator: Arc<Emulator>,
    pub routes: Assignments,
    pub grants: Arc<Grants>,
    pub ports: Ports,
    pub stop: watch::Receiver<bool>,
}

/// Whether a CloudFormation request asks for the template that the stack has.
pub fn reuses_template(form: &Form) -> bool {
    let previous = form.get("UsePreviousTemplate");
    !previous.is_empty() && !previous.eq_ignore_ascii_case("false")
}

/// Whether a CloudFormation request brings or names a template for a stack.
pub fn takes_template(form: &Form) -> bool {
    matches!(
        form.get("Action"),
        "CreateStack" | "UpdateStack" | "CreateChangeSet"
    )
}

/// Reads a CloudFormation request before anything else does, so that no step takes
/// another value of an ambiguous request than the owner of the stack.
pub fn stack_form(body: &[u8]) -> Result<Form, Failure> {
    let form = std::str::from_utf8(body)
        .ok()
        .and_then(Form::parse)
        .ok_or_else(|| Failure::invalid("Invalid CloudFormation query."))?;
    if let Some((name, _)) = form.iter().find(|(_, values)| values.len() != 1) {
        return Err(Failure::invalid(format!(
            "Ambiguous CloudFormation query: {name} is repeated."
        )));
    }
    let (body, url, reused) = (
        form.has("TemplateBody"),
        form.has("TemplateURL"),
        reuses_template(&form),
    );
    if takes_template(&form)
        && (form.get("StackName").is_empty() || body && url || reused && (body || url))
    {
        return Err(Failure::invalid(
            "Specify one StackName and only one of TemplateBody, TemplateURL and UsePreviousTemplate.",
        ));
    }
    Ok(form)
}

fn unavailable() -> Reply {
    plain(StatusCode::BAD_GATEWAY, "Local AWS Emulator unavailable")
}

fn backend(mut reply: Reply, owner: &'static str) -> Reply {
    reply
        .headers_mut()
        .insert(BACKEND, HeaderValue::from_static(owner));
    reply
}

/// The answer of the emulator without what describes its connection, and without
/// what this simulator decides for browsers.
fn passed(mut reply: Reply) -> Reply {
    let headers = reply.headers_mut();
    for name in CONNECTION_HEADERS {
        headers.remove(name);
    }
    headers.remove("content-security-policy");
    headers.remove("x-content-type-options");
    headers.remove(SET_COOKIE);
    reply
}

impl Forwarding {
    /// Answers a request that an AWS client signed, if the AWS Emulator has to do
    /// with it. `secret` is the operator token. `secure` tells that the request came
    /// over TLS to the numeric loopback address.
    pub fn answer(&self, request: &Input, secret: &str, secure: bool) -> Answer {
        let authorization = header(request.headers(), "authorization");
        if self.of_role(request) {
            let reply = if secure {
                self.role(request, None)
            } else {
                role::denied()
            };
            return Answer::Reply(reply);
        }
        if !tenka_sim_rules::sdk::reserved(authorization) {
            return Answer::Native { routed: false };
        }
        self.operator(request, secret)
    }

    /// The size and the time of a request that may go to the emulator. Its headers
    /// say so, and nothing is verified yet. One more byte than the limit tells a
    /// content that is too large.
    pub fn bounds(&self, headers: &http::HeaderMap) -> Option<(usize, std::time::Duration)> {
        let text = header(headers, "authorization");
        let role = self.routes.roles && !header(headers, "x-amz-security-token").is_empty();
        if !role && !text.contains("Credential=TCSIMOPERATOR/") {
            return None;
        }
        let signature = Signature::of(headers)?;
        let service = signature.service.as_str();
        let target = header(headers, "x-amz-target");
        let leaves = self.routes.delegated(service) || self.routes.group_delegated(service, target);
        let calls = self.ports.calls.as_deref();
        let most = if leaves {
            admit::limit(service)
        } else if role && !text.contains("Credential=TCSIM") && calls?.serves(service) {
            OWNED_LIMIT
        } else {
            return None;
        };
        Some((most + 1, admit::time(service)))
    }

    /// The time for a request. A change of a setting has less, because others wait for
    /// it, and goes on when everything ends: the emulator could finish it after the
    /// read of its copy.
    fn ctx(&self, service: &str, target: &str) -> Ctx {
        let settings = self.ports.settings.as_deref();
        if settings.is_some_and(|settings| settings.changes(service, target)) {
            return Ctx::lasting(admit::time(service).min(SETTING));
        }
        Ctx::lasting(admit::time(service)).stopped_by(self.stop.clone())
    }

    /// Holds a request at the address of a sign-in page back while a sign-in has
    /// changed a user pool. If the emulator does not know the service of a
    /// signature, it lets a user pool answer there. It knows S3.
    fn enter_page(&self, ctx: &Ctx, path: &str, service: &str) -> Result<Option<Place>, Reply> {
        if service == "s3" || service == "s3express" || !sign_in_page(path) {
            return Ok(None);
        }
        self.enter_pools(ctx)
    }

    fn enter_pools(&self, ctx: &Ctx) -> Result<Option<Place>, Reply> {
        match self.emulator.pools.read(&ctx.within(CALL)) {
            Ok(place) => Ok(Some(place)),
            Err(_) => Err(plain(
                StatusCode::SERVICE_UNAVAILABLE,
                "A sign-in still changes a user pool. Retry later.",
            )),
        }
    }

    /// The content with what the emulator needs and the caller cannot know. It is
    /// the caller's own in all other cases. `stack` is the form of a CloudFormation
    /// request.
    fn complete(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        caller: &crate::sign::Signer,
        stack: Option<&mut Form>,
        body: Vec<u8>,
    ) -> Result<Vec<u8>> {
        let Some(form) = stack else {
            let target = header(request.headers(), "x-amz-target");
            return Ok(match target.strip_prefix(USER_POOLS) {
                Some(operation) if signature.service == "cognito-idp" => {
                    adapt_attributes(operation, body)
                }
                _ => body,
            });
        };
        match &self.ports.stacks {
            Some(stacks) => stacks.prepare(
                &ctx.within(PREPARATION),
                caller,
                &signature.region,
                form,
                body,
            ),
            None => Ok(body),
        }
    }

    /// Sends a request of the caller to the emulator and returns its answer. The
    /// operator is a caller without limits. `stack` is the form of a CloudFormation
    /// request, whose content Tenka may have changed.
    fn finish(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        caller: &Grant,
        stack: Option<&Form>,
        send: &dyn Fn() -> Result<Reply>,
    ) -> Reply {
        let (service, region) = (signature.service.as_str(), signature.region.as_str());
        let target = header(request.headers(), "x-amz-target");
        let sent = match &self.ports.settings {
            Some(settings) => settings.through(ctx, signature, target, request.body(), send),
            None => send(),
        };
        let mut reply = match sent {
            Ok(reply) => reply,
            Err(_) => return unavailable(),
        };
        if reply.status().is_redirection() && reply.headers().contains_key(LOCATION) {
            return plain(
                StatusCode::BAD_GATEWAY,
                "Local AWS Emulator redirect refused",
            );
        }
        let (whole, good) = (
            reply.status() == StatusCode::OK,
            reply.status().is_success(),
        );
        let names = self.ports.names.as_deref();
        match service {
            "cognito-idp" => {
                let sign_ins = self.ports.sign_ins.as_deref();
                let own = sign_ins.and_then(|own| own.certificate(target, reply.status().as_u16()));
                if let Some(certificate) = own {
                    reply.headers_mut().remove(CONTENT_LENGTH);
                    *reply.status_mut() = StatusCode::OK;
                    *reply.body_mut() = certificate;
                    return backend(passed(reply), "tenka");
                }
            }
            "sts" if whole => {
                let asked = std::str::from_utf8(request.body())
                    .ok()
                    .and_then(Form::parse);
                if let Some(form) =
                    asked.filter(|form| self.routes.roles && form.get("Action") == "AssumeRole")
                    && !self.grants.remember(&form, reply.body(), caller.limited)
                {
                    return plain(StatusCode::BAD_GATEWAY, "Invalid local STS grant");
                }
            }
            "cloudformation" => {
                if let Some((progress, form)) = self.ports.progress.as_deref().zip(stack)
                    && whole
                {
                    progress.called(region, form);
                }
                if let Some((stacks, form)) = self.ports.stacks.as_deref().zip(stack)
                    && whole
                    && form.get("Action") == "GetTemplate"
                {
                    // The stack can come from an earlier policy.
                    match stacks.restore(ctx, region, form, reply.body()) {
                        Ok(template) => *reply.body_mut() = template,
                        Err(_) => return unavailable(),
                    }
                }
            }
            "cloudfront" if good => {
                if let Some(names) = names {
                    let body = std::mem::take(reply.body_mut());
                    *reply.body_mut() = names.distributions(body);
                }
            }
            "logs" if whole => {
                if let Some(names) = names {
                    let body = std::mem::take(reply.body_mut());
                    *reply.body_mut() = names.records(target, request.body(), body);
                }
            }
            "ecr" if whole => {
                if let Some(names) = names {
                    names.registry(ctx, region);
                }
            }
            "lambda" if good && names_function_url(request.uri().path()) => {
                if let Some(names) = names {
                    names.function_urls(reply.body());
                }
            }
            _ => {}
        }
        // A caller reads the size of an object there. The body can be another one now.
        if request.method() != http::Method::HEAD && reply.headers().contains_key(CONTENT_LENGTH) {
            let length = reply.body().len().into();
            reply.headers_mut().insert(CONTENT_LENGTH, length);
        }
        backend(passed(reply), "aws-emulator")
    }

    /// A bounded call of the operator for another part of this program.
    pub fn read(&self, reply: Result<Reply>) -> Result<(Vec<u8>, u16)> {
        let (data, status) = read(reply)?;
        anyhow::ensure!(data.len() <= OBJECT_LIMIT, "invalid AWS Emulator response");
        Ok((data, status))
    }
}

const USER_POOLS: &str = "AWSCognitoIdentityProviderService.";

/// Whether the answer to a request to the Lambda API can have a function URL.
fn names_function_url(path: &str) -> bool {
    path.starts_with("/2021-10-31/functions/")
        && (path.ends_with("/url") || path.ends_with("/urls"))
}

/// Changes True and False, which Amazon Cognito accepts for the two verification
/// attributes, to the only spelling that the emulator accepts. Everything else in
/// the request stays with the owner.
fn adapt_attributes(operation: &str, body: Vec<u8>) -> Vec<u8> {
    use serde_json::Value;
    if !matches!(operation, "AdminCreateUser" | "AdminUpdateUserAttributes") {
        return body;
    }
    let Ok(Value::Object(mut request)) = serde_json::from_slice(&body) else {
        return body;
    };
    let mut changed = false;
    if let Some(Value::Array(attributes)) = request.get_mut("UserAttributes") {
        for attribute in attributes {
            let name = attribute["Name"].as_str().unwrap_or_default();
            if !matches!(name, "email_verified" | "phone_number_verified") {
                continue;
            }
            let value = match attribute["Value"].as_str() {
                Some("True") => "true",
                Some("False") => "false",
                _ => continue,
            };
            attribute["Value"] = value.into();
            changed = true;
        }
    }
    if changed {
        Value::Object(request).to_string().into_bytes()
    } else {
        body
    }
}

/// The failure of a preparation for the caller of CloudFormation.
fn refused(error: &anyhow::Error) -> Reply {
    if Failure::of(error).is_none() {
        crate::say(format_args!(
            "a request for a stack could not be prepared: {error:#}"
        ));
    }
    stack_failure(error)
}

fn expired(grant: &Grant) -> bool {
    !grant.live(clock::now())
}

#[test]
fn cognito_gets_the_only_spelling_that_the_emulator_knows() {
    let body = br#"{"UserAttributes":[{"Name":"email_verified","Value":"True"},{"Name":"name","Value":"True"}]}"#.to_vec();
    let changed = adapt_attributes("AdminCreateUser", body.clone());
    assert_eq!(changed, br#"{"UserAttributes":[{"Name":"email_verified","Value":"true"},{"Name":"name","Value":"True"}]}"#);
    assert_eq!(adapt_attributes("SignUp", body.clone()), body);
}
