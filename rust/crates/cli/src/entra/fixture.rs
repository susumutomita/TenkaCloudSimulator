//! `entra-verification-fixture`: the keys and one optional ID token with which a
//! program tests how it checks tokens. Nobody can sign in there.
use super::{Result, Stop, errno, host, json_line, listener::Listener, pace::Limits, publish};
use serde::Serialize;
use std::{
    net::{Ipv4Addr, SocketAddr, SocketAddrV4},
    sync::Arc,
    time::Duration,
};
use tenka_sim_entra::verification::{METADATA_PATH, Metadata, VerificationFixture};
use tenkacloud_simulator::Options;

const LIMITS: Limits = Limits {
    head_bytes: Limits::heads(8192),
    head: Duration::from_secs(3),
    request: Duration::from_secs(5),
    reply: Duration::from_secs(5),
    idle: Duration::from_secs(15),
};

#[derive(Serialize)]
struct Ready {
    #[serde(flatten)]
    metadata: Metadata,
    verification_metadata_url: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    test_id_token: Option<String>,
}

pub(super) async fn run(options: &Options, stop: &Stop) -> Result {
    let address = match options.get("listen").unwrap_or_default().parse() {
        Ok(SocketAddr::V4(address)) if *address.ip() == Ipv4Addr::LOCALHOST => address,
        _ => {
            return Err(
                "Entra verification fixture requires numeric IPv4 loopback (127.0.0.1)".into(),
            );
        }
    };
    stop.check()?;
    let listener = Listener::bind(address)
        .await
        .map_err(|error| format!("listen tcp4 {address}: bind: {}", errno(&error)))?;
    let address = SocketAddrV4::new(Ipv4Addr::LOCALHOST, listener.address().port());
    let fixture = VerificationFixture::new(address)?;
    let nonce = options.values("test-id-token-nonce").last();
    let test_id_token = nonce
        .map(|nonce| fixture.test_id_token(nonce, host().unix_millis().div_euclid(1000)))
        .transpose()?;
    publish(&json_line(&Ready {
        metadata: fixture.metadata(),
        verification_metadata_url: format!("http://{address}{METADATA_PATH}"),
        test_id_token,
    })?)?;
    let handler = Arc::new(move |request| fixture.handle(&request));
    let mut server = listener.serve(None, LIMITS, handler);
    tokio::select! {
        biased;
        _ = stop.wait() => {}
        error = server.failed() => return Err(error),
    }
    if !server.finish(Duration::from_secs(2)).await {
        return Err("context deadline exceeded".into());
    }
    Ok(())
}
