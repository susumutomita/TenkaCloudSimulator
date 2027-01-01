//! The official AWS Emulator, which answers for some services.
use super::{Host, Reply, Simulator};
use crate::access::handoff;
use http::{HeaderValue, Request, header};
use std::sync::Arc;
use tenka_sim_hybrid::forward::{Answer, BACKEND, Denial, Forwarding};
use tenka_sim_rules::sdk::s3::Error;

pub struct Beside {
    forwarding: Arc<Forwarding>,
    /// The operator token, which is the secret of the operator's key.
    secret: String,
}

pub enum Turn {
    Reply(Reply),
    /// This simulator answers. `routed` tells that the operator chose it.
    Native {
        routed: bool,
    },
}

/// Amazon S3 has answers of its own for a wrong signature.
fn denied(host: &dyn Host, request: &Request<Vec<u8>>, why: Denial) -> Reply {
    let authorization = request.headers().get(header::AUTHORIZATION);
    let s3 = authorization
        .and_then(|value| value.to_str().ok())
        .is_some_and(tenka_sim_rules::sdk::s3::signed);
    if !s3 {
        return handoff::sdk_error(request);
    }
    let error = match why {
        Denial::Mixed => Error::Mixed,
        Denial::Header => Error::Header,
        Denial::Stale => Error::Stale,
        Denial::Signature => Error::Signature,
    };
    tenka_sim_aws::buckets::refuse_signed(host, request, error)
}

impl Beside {
    pub fn answer(&self, host: &dyn Host, request: &Request<Vec<u8>>) -> Turn {
        let secure = request
            .extensions()
            .get::<tenka_sim_rules::sdk::s3::LocalTls>()
            .is_some()
            && super::request_host(request)
                .strip_prefix("127.0.0.1:")
                .and_then(|port| port.parse::<u16>().ok())
                .is_some_and(|port| port != 0);
        match self.forwarding.answer(request, &self.secret, secure) {
            Answer::Reply(mut reply) => {
                let headers = reply.headers_mut();
                headers
                    .entry(header::CACHE_CONTROL)
                    .or_insert(HeaderValue::from_static("no-store"));
                Turn::Reply(reply)
            }
            Answer::Denied(why) => Turn::Reply(denied(host, request, why)),
            Answer::Native { routed } => Turn::Native { routed },
        }
    }

    pub fn native(mut reply: Reply, routed: bool) -> Reply {
        if routed {
            let owner = HeaderValue::from_static("tenka");
            reply.headers_mut().insert(BACKEND, owner);
        }
        reply
    }
}

impl<H: Host> Simulator<H> {
    /// Gives the services that the operator routed to the official AWS Emulator
    /// away. `secret` is the operator token.
    pub fn with_emulator(
        mut self,
        forwarding: Option<(Arc<Forwarding>, &str)>,
    ) -> Result<Self, &'static str> {
        if let Some((forwarding, secret)) = forwarding {
            if self.access.is_none() || self.remote {
                return Err("AWS service routing requires authenticated standalone loopback");
            }
            self.beside = Some(Beside {
                forwarding,
                secret: secret.into(),
            });
        }
        Ok(self)
    }
}
