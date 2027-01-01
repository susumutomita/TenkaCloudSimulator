//! The request that opens an MQTT connection.
use super::{Broker, Seat};
use crate::iot::refuse;
use http::{Request, header};
use std::sync::Arc;
use tenka_sim_aws_catalog::{attach::fault, raw::Fault, value::Failure};

const PATH: &str = "/mqtt";

/// Whether a WebSocket request opens an MQTT connection. Its credential is in
/// the query, so its path alone names the service.
pub fn names(request: &Request<Vec<u8>>) -> bool {
    percent_encoding::percent_decode_str(request.uri().path()).eq(PATH.bytes())
        && request
            .headers()
            .get(header::AUTHORIZATION)
            .is_none_or(|value| value.is_empty())
}

/// The Region of the presigned URL. The signature of a local session or of the
/// operator was verified before; other TCSIM keys are dummies, as for every
/// service of the simulator.
fn region(request: &Request<Vec<u8>>, regions: &[&str]) -> Result<String, Failure> {
    let query = request.uri().query().unwrap_or_default();
    let all = |name: &str| {
        form_urlencoded::parse(query.as_bytes())
            .filter(|(key, _)| key == name)
            .map(|(_, value)| value.into_owned())
            .collect::<Vec<_>>()
    };
    let credential = all("X-Amz-Credential");
    let scope = credential
        .first()
        .map(|credential| credential.split('/').collect::<Vec<_>>())
        .unwrap_or_default();
    let algorithm = all("X-Amz-Algorithm");
    let signed = algorithm
        .first()
        .is_some_and(|name| name == "AWS4-HMAC-SHA256");
    let region = match scope[..] {
        [key, _, region, "iotdevicegateway", "aws4_request"]
            if signed && credential.len() == 1 && key.starts_with("TCSIM") =>
        {
            region
        }
        _ => {
            return Err(Fault {
                kind: "denied".into(),
                message: "Presign the /mqtt URL with Signature Version 4 for the service iotdevicegateway and local TCSIM credentials.".into(),
            }
            .into());
        }
    };
    let chosen = request
        .headers()
        .get("x-simulator-region")
        .map_or(&b""[..], |value| value.as_bytes());
    if !regions.contains(&region) || !chosen.is_empty() && chosen != region.as_bytes() {
        return Err(Fault::invalid("The Region of the credential scope is not available.").into());
    }
    Ok(region.into())
}

/// Admit a connection. `valid` tells whether the request is a WebSocket of
/// version 13 that offers the subprotocol mqtt.
pub fn open(
    request: &Request<Vec<u8>>,
    regions: &[&str],
    principal: &str,
    valid: bool,
    broker: &Arc<Broker>,
) -> Result<Seat, Failure> {
    let region = region(request, regions)?;
    if !valid {
        return Err(refuse(
            "Open /mqtt as a version 13 WebSocket with the subprotocol mqtt.",
        ));
    }
    broker.admit(&region, principal).ok_or_else(|| {
        fault("limit", "ThrottlingException", "The simulator serves at most 100 MQTT connections, of which 25 per identity may wait for their CONNECT.")
    })
}
