//! Principals of the emulator that use a service of Tenka. Requests come from Lambda
//! functions and from clients that sign with the temporary credentials of a role. The
//! emulator owns the roles, so it decides what each one may do. Tenka then answers as
//! it answers its operator.
use super::{
    context::account,
    owned::{self, SERVICES},
    read::{RoleRefusal, name_of},
};
use crate::{
    Input, Reply,
    clock::Ctx,
    emulator::Emulator,
    forward::admit::signed_by,
    grants::Grant,
    ports::{Owned, OwnedCall, OwnedCalls, Policies, Principal, owned_failure},
    sign::{Signature, header},
    start::Start,
};
use anyhow::{Result, bail};
use http::{Method, StatusCode};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, PoisonError},
};

/// The largest request for one of these services.
const LIMIT: usize = 1 << 20;

pub struct RoleCalls {
    emulator: Arc<Emulator>,
    policies: Arc<dyn Policies>,
    owner: Arc<dyn Owned>,
    services: Vec<&'static str>,
    /// The ARNs of roles by their IDs. IAM never uses an ID again, and `call` checks
    /// that the role still has this one.
    roles: Mutex<BTreeMap<String, String>>,
}

/// The ID of a role and the name of its session in the user ID of a session.
pub fn session_parts(session: &str) -> Option<(&str, &str)> {
    let (id, name) = session.split_once(':')?;
    let unique = id.strip_prefix("AROA")?;
    let formed = (8..=64).contains(&unique.len())
        && unique
            .bytes()
            .all(|byte| byte.is_ascii_uppercase() || byte.is_ascii_digit())
        && (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || b"_+=,.@-".contains(&byte));
    formed.then_some((id, name))
}

/// The ARN of a session of a role with this name.
pub fn session_arn(account: &str, role: &str, session: &str) -> String {
    format!("arn:aws:sts::{account}:assumed-role/{role}/{session}")
}

impl RoleCalls {
    pub fn open(start: &Start, policies: Arc<dyn Policies>) -> Arc<Self> {
        let services = SERVICES.into_iter();
        let calls = Self {
            emulator: start.emulator.clone(),
            policies,
            owner: Arc::new(start.own.clone()),
            services: services.filter(|name| start.routes.owned(name)).collect(),
            roles: Mutex::default(),
        };
        if !calls.services.is_empty() {
            start.grants.keep_secrets();
        }
        Arc::new(calls)
    }

    fn authenticated(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        grant: &Grant,
    ) -> Result<Reply, Reply> {
        let deny = |code, message| Err(owned_failure(StatusCode::FORBIDDEN, code, message));
        let (uri, body) = (request.uri(), request.body());
        if body.len() > LIMIT {
            return Err(owned_failure(
                StatusCode::PAYLOAD_TOO_LARGE,
                "RequestEntityTooLargeException",
                "The request has more than 1 MiB.",
            ));
        }
        if uri.path() != "/"
            || uri.query().is_some_and(|query| !query.is_empty())
            || !signature.signs("x-amz-target")
            || !signed_by(&grant.signer, request, signature, body)
        {
            return deny(
                "InvalidSignatureException",
                "TenkaCloud Simulator cannot verify the signature of this request.",
            );
        }
        if grant.limited {
            return deny(
                "AccessDeniedException",
                "TenkaCloud Simulator cannot evaluate the policies, tags or MFA of this session. Assume the role without them.",
            );
        }
        let region = &signature.region;
        let Ok(caller) = self.caller(ctx, region, &grant.session) else {
            return deny(
                "AccessDeniedException",
                "TenkaCloud Simulator cannot find the role of this session.",
            );
        };
        let call = OwnedCall {
            region,
            service: &signature.service,
            target: header(request.headers(), "x-amz-target"),
            session: &caller.session,
            body: body.clone(),
        };
        Ok(self.call(ctx, &caller, request.method(), call))
    }
}

impl OwnedCalls for RoleCalls {
    fn services(&self) -> &[&'static str] {
        &self.services
    }

    fn answer(&self, ctx: &Ctx, request: &Input, signature: &Signature, grant: &Grant) -> Reply {
        self.authenticated(ctx, request, signature, grant)
            .unwrap_or_else(|reply| reply)
    }

    fn caller(&self, ctx: &Ctx, region: &str, session: &str) -> Result<Principal> {
        let Some((id, name)) = session_parts(session) else {
            bail!("not a session of a role");
        };
        let roles = || self.roles.lock().unwrap_or_else(PoisonError::into_inner);
        let known = roles().get(id).cloned();
        let arn = match known {
            Some(arn) => arn,
            None => {
                let arn = self.emulator.role_with_id(ctx, region, id)?;
                roles().insert(id.into(), arn.clone());
                arn
            }
        };
        Ok(Principal {
            arn,
            id: id.into(),
            session: name.into(),
            ..Principal::default()
        })
    }

    fn call(&self, ctx: &Ctx, caller: &Principal, method: &Method, call: OwnedCall<'_>) -> Reply {
        let bad = |code, message: String| owned_failure(StatusCode::BAD_REQUEST, code, &message);
        let (service, account) = (call.service, account(&caller.arn));
        let named = call.target.strip_prefix(owned::target(service));
        let resources = match named {
            Some(operation) if *method == Method::POST => {
                owned::resources(service, call.region, account, operation, &call.body)
            }
            _ => Vec::new(),
        };
        let operation = named.unwrap_or(call.target);
        if resources.is_empty() {
            let operation = match operation {
                "" => "this operation",
                name => name,
            };
            return bad(
                "UnknownOperationException",
                format!(
                    "TenkaCloud Simulator does not offer {operation} with this input to roles of the AWS Emulator."
                ),
            );
        }
        let action = format!("{service}:{operation}");
        match self
            .policies
            .refusal(ctx, call.region, caller, &action, &resources)
        {
            Ok(None) => self.owner.serve(ctx, call),
            Ok(Some(resource)) => {
                let user = session_arn(account, name_of(&caller.arn), &caller.session);
                bad(
                    "AccessDeniedException",
                    format!(
                        "User: {user} is not authorized to perform: {action} on resource: {resource}"
                    ),
                )
            }
            Err(error) => match RoleRefusal::of(&error) {
                Some(refusal) => bad(
                    "AccessDeniedException",
                    format!("TenkaCloud Simulator refuses this request: {refusal}."),
                ),
                None => owned_failure(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "InternalFailure",
                    "TenkaCloud Simulator cannot check the policies of the role.",
                ),
            },
        }
    }
}
