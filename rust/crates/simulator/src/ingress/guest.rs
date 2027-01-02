//! Requests of virtual machines. They arrive on the private network of one
//! machine, whose proxy ended the TLS of its client, so the name of the host
//! is that of AWS. Only a signature with the role of a machine opens the API:
//! no page, access token, cookie or operator key does.
use super::{Reply, Simulator, error};
use crate::{
    NativeHost,
    access::handoff::sdk_error,
    vm::{Inside, plain},
};
use http::{Request, StatusCode, header};
use std::sync::Arc;
use tenka_sim_aws::{
    buckets,
    sdk::{Alive, Session},
};
use tenka_sim_rules::sdk::s3::{
    Error, HostBucket, LocalTls,
    endpoint::{Endpoint, endpoint},
    signed,
};

const METADATA: &str = "169.254.169.254";

fn text(request: &Request<Vec<u8>>, name: header::HeaderName) -> &str {
    let value = request.headers().get(name);
    value.and_then(|v| v.to_str().ok()).unwrap_or_default()
}

/// Nothing for a request that is not for AWS. Names of other networks stay
/// unknown to the machine.
pub(crate) fn api(
    simulator: Option<&Simulator<NativeHost>>,
    request: &Request<Vec<u8>>,
) -> Option<Reply> {
    let host = text(request, header::HOST).to_ascii_lowercase();
    let name = host.split_once(':').map_or(host.as_str(), |(name, _)| name);
    let signature = text(request, header::AUTHORIZATION);
    // A client with the metadata address as its endpoint needs no proxy.
    let direct = name == METADATA && signature.starts_with("AWS4-HMAC-SHA256 ");
    if !direct && !name.ends_with(".amazonaws.com") {
        return None;
    }
    let Some(simulator) = simulator else {
        return Some(plain(
            StatusCode::SERVICE_UNAVAILABLE,
            "the AWS API is not ready",
        ));
    };
    let mut request = request.clone();
    let uri = request.uri().path_and_query().map_or("/", |p| p.as_str());
    *request.uri_mut() = format!("https://{host}{uri}").parse().ok()?;
    request.extensions_mut().insert(LocalTls);
    request.extensions_mut().insert(Inside);
    match endpoint(name) {
        Some(Endpoint::Bucket(bucket)) => {
            request
                .extensions_mut()
                .insert(HostBucket(bucket.to_owned()));
        }
        // An access point, for example: its path would be read as a bucket.
        None if !direct && signed(signature) => {
            return Some(simulator.refuse(&request, Error::Unrouted));
        }
        _ => {}
    }
    Some(simulator.guest(request))
}

impl Simulator<NativeHost> {
    fn refuse(&self, request: &Request<Vec<u8>>, why: Error) -> Reply {
        buckets::refuse_signed(&self.host, request, why)
    }
    fn guest(&self, mut request: Request<Vec<u8>>) -> Reply {
        let signature = text(&request, header::AUTHORIZATION);
        let Some(access) = self
            .access
            .as_ref()
            .filter(|_| signature.contains(" Credential=TCSIMASIA"))
            .filter(|_| !request.uri().path().starts_with("/_simulator/"))
        else {
            return match signed(signature) {
                true => self.refuse(&request, Error::Key),
                false => sdk_error(&request),
            };
        };
        let reply = match access.admit(&self.host, &mut request, &self._state) {
            Ok(principal) => {
                if let Some(reply) = self.data_channel(&mut request) {
                    return reply;
                }
                request.extensions_mut().insert(Arc::new(principal));
                std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| self.provide(request)))
                    .unwrap_or_else(|_| {
                        error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error")
                    })
            }
            Err(refusal) => refusal,
        };
        Self::response_headers(reply, false)
    }

    /// What CloudShell gives the AWS CLI of the person who opened it.
    pub(crate) fn lend(&self, session: &Session, alive: Alive) -> anyhow::Result<String> {
        let access = self.access.as_ref();
        let access = access.ok_or_else(|| anyhow::anyhow!("no access to lend"))?;
        access.authority.shell(session, alive, &self.host)
    }

    /// What the metadata address of a machine says about its role.
    pub(crate) fn instance_role(
        &self,
        owner: &tenka_sim_aws::ec2::lease::Owner,
        path: &str,
    ) -> anyhow::Result<Option<String>> {
        let Some(access) = &self.access else {
            return Ok(None);
        };
        let state = self._state.lock();
        let mut db = state.map_err(|_| anyhow::anyhow!("state unavailable"))?;
        let host = &self.host;
        access
            .instances
            .answer(&access.authority, &mut db, host, owner, path)
    }
}
