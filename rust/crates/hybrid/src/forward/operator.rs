//! Requests of the operator of this simulator.
use super::{
    Answer, Denial, Forwarding,
    admit::{Invalid, verify},
    backend, objects, refused, stack_form,
};
use crate::{
    Input, Reply,
    failure::{Refusal, plain, stack_failure},
    grants::Grant,
    sign::{Signature, header, payload_hash},
};
use http::{Method, StatusCode};
use tenka_sim_rules::sdk::{OPERATOR, routes::routed};

impl Forwarding {
    pub(super) fn operator(&self, request: &Input, secret: &str) -> Answer {
        let headers = request.headers();
        if headers.contains_key("x-simulator-token") {
            return Answer::Denied(Denial::Mixed);
        }
        let Some(signature) = Signature::of(headers) else {
            return Answer::Denied(Denial::Header);
        };
        let service = signature.service.as_str();
        let operator = signature.key == OPERATOR;
        let group = operator && self.routes.divided(service) && {
            let target = header(headers, "x-amz-target");
            self.routes.group_delegated(service, target)
        };
        if !group && !self.routes.delegated(service) {
            return Answer::Native {
                routed: operator && self.routes.enabled(service),
            };
        }
        if !operator {
            // The emulator does not know the roles of this simulator.
            let refusal = Refusal::unserved(service);
            return Answer::Reply(refusal.reply(header(headers, "content-type")));
        }
        let payload = match verify(request, &signature, secret) {
            Ok(payload) => payload,
            Err(Invalid::Refused(refusal)) => {
                return Answer::Reply(refusal.reply(header(headers, "content-type")));
            }
            Err(Invalid::Stale) => return Answer::Denied(Denial::Stale),
            Err(Invalid::Signature) => return Answer::Denied(Denial::Signature),
        };
        if group && !whole_group(request, service) {
            return Answer::Reply(plain(
                StatusCode::FORBIDDEN,
                "Invalid local AWS operation group request",
            ));
        }
        Answer::Reply(backend(
            self.for_operator(request, &signature, &payload)
                .unwrap_or_else(|reply| reply),
            "aws-emulator",
        ))
    }

    fn for_operator(
        &self,
        request: &Input,
        signature: &Signature,
        payload: &str,
    ) -> Result<Reply, Reply> {
        let service = signature.service.as_str();
        let ctx = &self.ctx(service, header(request.headers(), "x-amz-target"));
        let signer = self.emulator.operator();
        let caller = Grant::operator(signer);
        let _page = self.enter_page(ctx, request.uri().path(), service)?;
        if service == "s3" && !header(request.headers(), "x-amz-content-sha256").is_empty() {
            return Ok(self.finish(ctx, request, signature, &caller, None, &|| {
                if objects::too_large(request, signature) {
                    return objects::relay(&self.emulator, ctx, request, signature, signer);
                }
                let body = request.body().clone();
                self.emulator
                    .relay(ctx, request, signature, Some(signer), payload, body)
            }));
        }
        let zones = self.ports.zones.as_deref().filter(|_| service == "route53");
        let entered;
        let (asked, request) = match zones {
            Some(zones) => {
                entered = zones
                    .enter(ctx, request)
                    .map_err(|error| plain(StatusCode::BAD_GATEWAY, &format!("{error:#}")))?;
                (request, &entered)
            }
            None => (request, request),
        };
        let mut stack = (service == "cloudformation")
            .then(|| stack_form(request.body()))
            .transpose()
            .map_err(|failure| stack_failure(&failure.into()))?;
        let _pools = match service {
            "cognito-idp" => self.enter_pools(ctx)?,
            _ => None,
        };
        let body = self
            .complete(
                ctx,
                request,
                signature,
                signer,
                stack.as_mut(),
                request.body().clone(),
            )
            .map_err(|error| refused(&error))?;
        let send = |body: Vec<u8>| {
            let payload = payload_hash(&body);
            self.emulator
                .relay(ctx, request, signature, Some(signer), &payload, body)
        };
        let reply = self.finish(ctx, request, signature, &caller, stack.as_ref(), &|| {
            let reply = send(body.clone())?;
            match &self.ports.stacks {
                Some(stacks) => stacks.change_code(ctx, request, signature, &body, reply, &send),
                None => Ok(reply),
            }
        });
        Ok(match zones {
            Some(zones) => zones.leave(asked, reply),
            None => reply,
        })
    }
}

/// An operation of a service of Tenka that the emulator answers has the protocol of
/// that service and nothing else.
fn whole_group(request: &Input, service: &str) -> bool {
    let headers = request.headers();
    let (media, target) = (
        header(headers, "content-type"),
        header(headers, "x-amz-target"),
    );
    request.method() == Method::POST
        && request.uri().path() == "/"
        && request.uri().query().is_none_or(str::is_empty)
        && routed(service).is_some_and(|service| service.matches(media, target))
}
