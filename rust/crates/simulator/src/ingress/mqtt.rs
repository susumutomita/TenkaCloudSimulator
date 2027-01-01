//! MQTT connections: the request that opens one, and the database that each
//! of its packets and deliveries gets with a policy that is read again.
use super::{Host, Reply, Simulator, error};
use crate::{access::Principal, access::lasting::Credential, catalog};
use http::{Request, StatusCode};
use std::sync::{Arc, Mutex};
use tenka_sim_aws_catalog::raw::Fault;
use tenka_sim_catalog_network::mqtt::{Caller, Client, End, Here, Seat, names, open};
use tenka_sim_rules::{
    aws::{ACCOUNT, REGIONS},
    policy::ADMINISTRATOR,
};
use tenka_sim_wire::websocket::{self, PendingUpgrade};
use time::OffsetDateTime;

/// A connection that the server serves once its 101 was sent. It travels with
/// that response, and gives its place back when nobody takes it.
#[derive(Clone)]
pub struct Opened(Arc<Mutex<Option<(PendingUpgrade, Line)>>>);

impl Opened {
    pub fn take(self) -> Option<(PendingUpgrade, Line)> {
        self.0.lock().ok()?.take()
    }
}

/// The server's side of an MQTT connection.
pub struct Line {
    pub seat: Seat,
    credential: Credential,
}

impl Line {
    pub fn client(&self) -> &Arc<Client> {
        self.seat.client()
    }
}

pub(super) fn opens(request: &Request<Vec<u8>>) -> bool {
    websocket::requested(request) && names(request)
}

impl<H: Host> Simulator<H> {
    pub(super) fn open_mqtt(&self, actor: &Principal, request: &mut Request<Vec<u8>>) -> Reply {
        let broken = || error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
        let principal = match actor.selected.as_str() {
            "" => ADMINISTRATOR,
            selected => selected,
        };
        let valid = websocket::check(request).is_ok() && websocket::offers(request, "mqtt");
        let seat = match open(request, REGIONS, principal, valid, &self.catalog.mqtt) {
            Ok(seat) => seat,
            Err(failure) => {
                return catalog::refuse(&self.host, "iot-data", "Publish", failure)
                    .unwrap_or_else(broken);
            }
        };
        let credential = match &self.access {
            None => Some(Credential::Operator),
            Some(access) => access.credential_of(request, actor),
        };
        let (Some(credential), Ok((mut reply, upgrade))) =
            (credential, websocket::accept(request, "mqtt"))
        else {
            return broken();
        };
        let line = Line { seat, credential };
        let opened = Opened(Arc::new(Mutex::new(Some((upgrade, line)))));
        reply.extensions_mut().insert(opened);
        reply
    }

    /// Act for a client, after the credential that opened its connection was
    /// checked again.
    pub fn act_for<T>(
        &self,
        line: &Line,
        act: impl FnOnce(&mut Caller<'_>) -> Result<T, End>,
    ) -> Result<T, End> {
        let valid = line
            .credential
            .is_valid(self.access.as_ref(), self.host.unix_millis());
        if !valid {
            return Err(End::CREDENTIALS);
        }
        let now = OffsetDateTime::from_unix_timestamp_nanos(self.host.unix_nanos())
            .map_err(|_| End::STATE)?;
        let client = line.client();
        let db = self._state.lock().map_err(|_| End::STATE)?;
        let policy = line.credential.policy(&db, &client.principal)?;
        act(&mut Caller {
            request: &Request::new(Vec::new()),
            db: &db,
            here: Here {
                region: &client.region,
                account: ACCOUNT,
                now,
            },
            permit: &mut |action, resource| match policy.decision(action, resource).as_str() {
                "allowed" => Ok(()),
                decision => Err(Fault {
                    kind: "denied".into(),
                    message: format!("IAM evaluation: {decision}"),
                }
                .into()),
            },
            broker: Some(line.seat.broker()),
        })
    }

    /// End every MQTT connection and admit no other.
    pub async fn close_connections(&self) {
        self.catalog.mqtt.close().await;
    }
}
