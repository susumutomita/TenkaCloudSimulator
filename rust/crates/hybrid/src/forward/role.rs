//! Requests of the roles of the AWS Emulator. They reach no handler of this
//! simulator but those of a service that Tenka serves to roles. The operator signs
//! only the reads of a stack's present templates and the copies that prepare a
//! stack. The request for a stack itself is signed for the role.
use super::{
    Forwarding,
    admit::{PREPARATION, interpreted, limit, relayable, signed_by},
    backend, expired, objects, refused, stack_form,
};
use crate::{
    Input, Reply,
    clock::Ended,
    failure::{Failure, Refusal, plain, stack_failure},
    sign::{self, Signature, header, payload_hash},
};
use http::StatusCode;

/// A service and a region that the signature of a request can name.
pub type Scope = (&'static str, String);

pub fn denied() -> Reply {
    stack_failure(&Failure::new("AccessDenied", "Invalid local role request.").into())
}

impl Forwarding {
    pub(super) fn of_role(&self, request: &Input) -> bool {
        self.routes.roles
            && !header(request.headers(), "x-amz-security-token").is_empty()
            && !header(request.headers(), "authorization").contains("Credential=TCSIM")
    }

    /// Answers a request of a role for a host that the caller has checked. If the
    /// host belongs to a service, the signature must have one of its scopes.
    pub fn role(&self, request: &Input, scopes: Option<&[Scope]>) -> Reply {
        self.for_role(request, scopes).unwrap_or_else(|reply| reply)
    }

    fn for_role(&self, request: &Input, scopes: Option<&[Scope]>) -> Result<Reply, Reply> {
        let headers = request.headers();
        let token = header(headers, "x-amz-security-token");
        let signature = Signature::of(headers).ok_or_else(denied)?;
        let find = || self.grants.find(&signature.key, token).ok_or_else(denied);
        let grant = find()?;
        let service = signature.service.as_str();
        if scopes.is_some_and(|scopes| {
            !scopes
                .iter()
                .any(|(name, region)| *name == service && *region == signature.region)
        }) {
            return Err(denied());
        }
        let refusal = |refusal: Refusal| refusal.reply(header(headers, "content-type"));
        let target = header(headers, "x-amz-target");
        let delegated =
            self.routes.delegated(service) || self.routes.group_delegated(service, target);
        let calls = self.ports.calls.as_deref();
        if !delegated && !calls.is_some_and(|calls| calls.serves(service)) {
            return Err(refusal(Refusal::unserved(service)));
        }
        relayable(request, service).map_err(refusal)?;
        if ["x-amz-security-token", "host", "x-amz-date"]
            .iter()
            .any(|name| !signature.signs(name))
        {
            return Err(denied());
        }
        let ctx = self.ctx(service, target);
        if let Some(calls) = calls.filter(|_| !delegated) {
            return Ok(backend(
                calls.answer(&ctx, request, &signature, &grant),
                "tenka",
            ));
        }
        let owned = |reply| backend(reply, "aws-emulator");
        let _page = self
            .enter_page(&ctx, request.uri().path(), service)
            .map_err(owned)?;
        let kept = !grant.signer.secret.is_empty();
        if kept && objects::too_large(request, &signature) {
            let verified = super::admit::verify(request, &signature, &grant.signer.secret);
            if verified.is_err() {
                return Err(owned(denied()));
            }
            return Ok(self.finish(&ctx, request, &signature, &grant, None, &|| {
                objects::relay(&self.emulator, &ctx, request, &signature, &grant.signer)
            }));
        }
        if request.body().len() > limit(service) {
            return Err(owned(denied()));
        }
        let verified = || signed_by(&grant.signer, request, &signature, request.body());
        if let Some(zones) = self.ports.zones.as_deref()
            && service == "route53"
            && kept
        {
            if !verified() {
                return Err(owned(denied()));
            }
            let failed =
                |error: anyhow::Error| owned(plain(StatusCode::BAD_GATEWAY, &format!("{error:#}")));
            let mut entered = zones.enter(&ctx, request).map_err(failed)?;
            let (uri, payload) = (entered.uri().clone(), payload_hash(entered.body()));
            sign::again(&uri, &mut entered, &signature, &grant.signer, &payload).map_err(failed)?;
            let changed = Signature::of(entered.headers()).ok_or_else(|| owned(denied()))?;
            let reply = self.finish(&ctx, &entered, &changed, &grant, None, &|| {
                let body = entered.body().clone();
                self.emulator
                    .relay(&ctx, &entered, &changed, None, "", body)
            });
            return Ok(zones.leave(request, reply));
        }
        let conditions = self.ports.conditions.as_deref();
        let stacks = self.ports.stacks.as_deref();
        let repeatable =
            conditions.is_some_and(|conditions| conditions.repeatable(request, &signature, &grant));
        let changes_code = stacks.is_some_and(|stacks| stacks.changes_code(request, service));
        let interpreted = interpreted(service);
        let verified = (interpreted || repeatable || changes_code) && kept && verified();
        if !interpreted && !verified {
            // The emulator verifies it.
            return Ok(self.finish(&ctx, request, &signature, &grant, None, &|| {
                let body = request.body().clone();
                self.emulator
                    .relay(&ctx, request, &signature, None, "", body)
            }));
        }
        let stack_call = service == "cloudformation";
        if !verified && (kept || stack_call && stacks.is_some()) {
            return Err(owned(denied()));
        }
        // Every later step for the role ends with the grant: a wait, a preparation, a
        // signature and the call itself. Any other request goes on if it has started.
        let ctx = match grant.until.filter(|_| interpreted) {
            Some(end) => ctx.before_time(end),
            None => ctx,
        };
        let mut stack = stack_call
            .then(|| stack_form(request.body()))
            .transpose()
            .map_err(|failure| owned(stack_failure(&failure.into())))?;
        let _pools = match service {
            "cognito-idp" => self.enter_pools(&ctx).map_err(owned)?,
            _ => None,
        };
        let (mut body, mut signer) = (request.body().clone(), None);
        if verified {
            body = self
                .complete(
                    &ctx,
                    request,
                    &signature,
                    &grant.signer,
                    stack.as_mut(),
                    body,
                )
                .map_err(|error| owned(refused(&error)))?;
            if body != *request.body() {
                signer = Some(&grant.signer);
            }
        }
        let mut other = None;
        if let Some(conditions) = conditions.filter(|_| stack_call && verified && !grant.limited) {
            let prepare = ctx.within(PREPARATION);
            (other, body) = conditions
                .for_change(&prepare, &signature.region, &grant, body)
                .map_err(|error| {
                    crate::say(format_args!("cannot evaluate the conditions of a role for a stack: {error:#}"));
                    owned(stack_failure(&Failure::new("InternalFailure", "TenkaCloud Simulator cannot evaluate the conditions in the policies of this role. Its log has the reason.").into()))
                })?;
            if let Some(other) = &other {
                signer = Some(other.signer());
            }
        }
        let send = |signer: Option<&sign::Signer>, body: Vec<u8>| {
            if signer.is_some() && expired(&grant) {
                // The key signs nothing after the end of its grant.
                return Err(Ended::Late.into());
            }
            let payload = payload_hash(&body);
            let reply =
                self.emulator
                    .relay(&ctx, request, &signature, signer, &payload, body.clone());
            if let Some(other) = &other {
                other.sent(matches!(&reply, Ok(reply) if reply.status() != StatusCode::OK));
                return reply;
            }
            match conditions.filter(|_| verified && repeatable && !expired(&grant)) {
                Some(conditions) => {
                    conditions.repeat(&ctx, request, &signature, &grant, &body, reply?)
                }
                None => reply,
            }
        };
        Ok(
            self.finish(&ctx, request, &signature, &grant, stack.as_ref(), &|| {
                let reply = send(signer, body.clone())?;
                match stacks.filter(|_| verified) {
                    Some(stacks) => {
                        let again = |body: Vec<u8>| send(Some(&grant.signer), body);
                        stacks.change_code(&ctx, request, &signature, &body, reply, &again)
                    }
                    None => Ok(reply),
                }
            }),
        )
    }
}
