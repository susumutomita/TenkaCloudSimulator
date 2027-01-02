//! DocumentDB sessions use the same authority as the signed AWS API.
//! Only the issuance marker survives sign-in. Check authorization again
//! under the database lock before every command.
use super::{Host, Simulator, ports};
use std::sync::{Arc, Mutex, OnceLock};
use tenka_sim_aws::sdk::ports::{Identity, scram::Challenge};
use tenka_sim_aws_catalog::{
    docdb::{
        self, Cursors, Error, Result,
        bson::{self, B, Doc},
        fields::Fields,
        frame::Message,
    },
    rds::endpoints::{self, Release},
    store::Row,
};
const TITLE: &str = "Amazon Relational Database Service";
const ACTION: &str = "rds:ModifyDBCluster";
const MECHANISM: &str = "SCRAM-SHA-256";

pub struct Endpoint {
    pub id: String,
    pub mode: String,
    pub view: ports::Open,
    owner: Row,
    release: Release,
}
impl Endpoint {
    fn new((row, release): (Row, Release)) -> Self {
        let id = endpoints::port_id(&row);
        Self {
            mode: release.version.clone(),
            view: ports::Open {
                id: id.clone(),
                service: TITLE.into(),
                region: row.region.clone(),
                resource: row.arn.clone(),
                protocol: "mongodb".into(),
                action: ACTION.into(),
                number: 0,
                secure: true,
            },
            id,
            owner: row,
            release,
        }
    }
}
#[derive(Default)]
pub struct Shared {
    cursors: Mutex<Cursors>,
    seed: OnceLock<[u8; 32]>,
}
pub struct Session {
    endpoint: Arc<Endpoint>,
    shared: Arc<Shared>,
    connection: i32,
    port: u16,
    identity: Option<Identity>,
    challenge: Option<Challenge>,
    short: bool,
    started: bool,
    complete: bool,
    watching: bool,
    ended: bool,
}
impl Session {
    pub fn new(endpoint: Arc<Endpoint>, shared: Arc<Shared>, connection: i32, port: u16) -> Self {
        Self {
            endpoint,
            shared,
            connection,
            port,
            identity: None,
            challenge: None,
            short: false,
            started: false,
            complete: false,
            watching: false,
            ended: false,
        }
    }
    pub fn signed(&self) -> bool {
        self.identity.is_some()
    }
    pub fn watching(&self) -> bool {
        self.watching
    }
    pub fn ended(&self) -> bool {
        self.ended
    }
    fn info(&self) -> Doc {
        let release = &self.endpoint.release;
        let mut versions: Vec<_> = release
            .version
            .split('.')
            .map(|v| B::Int(v.parse().unwrap_or_default()))
            .collect();
        versions.push(B::Int(0));
        vec![
            ("version".into(), B::String(release.version.clone())),
            ("versionArray".into(), B::Array(versions)),
            ("bits".into(), B::Int(64)),
            ("maxBsonObjectSize".into(), B::Int(1 << 20)),
            ("ok".into(), B::Double(1.0)),
        ]
    }
    fn hello(&mut self, f: &mut Fields, now: i64) -> Result<Doc> {
        if *f.any("loadBalanced") == B::Bool(true) {
            return Err(Error(
                303,
                "Feature not supported: load balancer mode".into(),
            ));
        }
        if !f.string("apiVersion").is_empty() {
            return Err(Error(303, "Feature not supported: the Stable API".into()));
        }
        self.watching = !self.signed();
        let mut out = vec![];
        if *f.any("saslSupportedMechs") != B::None {
            out.push((
                "saslSupportedMechs".into(),
                B::Array(vec![B::String(MECHANISM.into())]),
            ))
        }
        let me = B::String(format!("127.0.0.1:{}", self.port));
        let primary = if f.of == "hello" {
            "isWritablePrimary"
        } else {
            "ismaster"
        };
        out.extend([
            ("helloOk".into(), B::Bool(true)),
            (primary.into(), B::Bool(true)),
            ("secondary".into(), B::Bool(false)),
            ("setName".into(), B::String("rs0".into())),
            ("setVersion".into(), B::Int(1)),
            ("hosts".into(), B::Array(vec![me.clone()])),
            ("primary".into(), me.clone()),
            ("me".into(), me),
            ("maxBsonObjectSize".into(), B::Int(1 << 20)),
            ("maxMessageSizeBytes".into(), B::Int(4 << 20)),
            ("maxWriteBatchSize".into(), B::Int(1000)),
            ("localTime".into(), B::Date(now)),
            ("logicalSessionTimeoutMinutes".into(), B::Int(30)),
            ("connectionId".into(), B::Int(self.connection)),
            ("minWireVersion".into(), B::Int(0)),
            ("maxWireVersion".into(), B::Int(self.endpoint.release.wire)),
            ("readOnly".into(), B::Bool(false)),
            ("ok".into(), B::Double(1.0)),
        ]);
        Ok(out)
    }
}
fn failed() -> Error {
    Error(18, "Authentication failed.".into())
}
fn step(text: String, done: bool) -> Doc {
    vec![
        ("conversationId".into(), B::Int(1)),
        ("done".into(), B::Bool(done)),
        ("payload".into(), B::Binary(0, text.into_bytes())),
        ("ok".into(), B::Double(1.0)),
    ]
}
fn payload<'a>(f: &mut Fields<'a>) -> &'a [u8] {
    match f.any("payload") {
        B::Binary(_, v) => v,
        B::None => &[],
        _ => {
            f.fail("payload");
            &[]
        }
    }
}
impl<H: Host> Simulator<H> {
    pub fn docdb_targets(&self) -> (String, Option<Vec<Endpoint>>) {
        let targets = || {
            self.port_access()?;
            let db = self._state.lock().ok()?;
            Some(
                endpoints::targets(&db, self.host.unix_millis())
                    .ok()?
                    .into_iter()
                    .map(Endpoint::new)
                    .collect(),
            )
        };
        (TITLE.into(), targets())
    }
    fn scram_start(&self, s: &mut Session, f: &mut Fields) -> Result<Doc> {
        let mechanism = f.string("mechanism");
        let bytes = payload(f);
        let mut opts = f.document("options");
        s.short = match opts.any("skipEmptyExchange") {
            B::Bool(v) => *v,
            B::None => false,
            _ => {
                opts.fail("skipEmptyExchange");
                false
            }
        };
        f.check()?;
        opts.done()?;
        if s.signed() {
            return Err(Error(20, "The connection is already authenticated.".into()));
        }
        if mechanism != MECHANISM {
            return Err(Error(
                301,
                format!("The simulator supports {MECHANISM} only, not '{mechanism:.64}'."),
            ));
        }
        if s.started {
            return Err(failed());
        }
        s.started = true;
        let text = std::str::from_utf8(bytes).map_err(|_| failed())?;
        if s.shared.seed.get().is_none() {
            let mut seed = [0; 32];
            self.host.random(&mut seed).map_err(|_| Error::internal())?;
            let _ = s.shared.seed.set(seed);
        }
        let seed = s.shared.seed.get().ok_or_else(Error::internal)?;
        let (proof, response) = self
            .port_access()
            .ok_or_else(failed)?
            .authority
            .scram_start(&self.host, seed, text)
            .ok_or_else(failed)?;
        s.challenge = Some(proof);
        Ok(step(response, false))
    }
    fn docdb_allowed(
        &self,
        db: &rusqlite::Connection,
        id: &Identity,
        endpoint: &Endpoint,
    ) -> Result<String> {
        let (user, policy) = self
            .port_access()
            .and_then(|a| a.authority.port_live(id, db, &self.host))
            .ok_or_else(|| {
                Error(
                    13,
                    "The credentials of the connection are no longer valid.".into(),
                )
            })?;
        let arn = &endpoint.owner.arn;
        if policy.decision(ACTION, arn).as_str() != "allowed" {
            return Err(Error(
                13,
                format!("not authorized: the identity needs {ACTION} on {arn}"),
            ));
        }
        Ok(user)
    }
    fn scram_continue(&self, s: &mut Session, f: &mut Fields) -> Result<Doc> {
        let bytes = payload(f);
        if f.number("conversationId", 0) != 1 || f.check().is_err() {
            return Err(failed());
        }
        if std::mem::take(&mut s.complete) {
            return Ok(step(String::new(), true));
        }
        let text = std::str::from_utf8(bytes).map_err(|_| failed())?;
        let (id, response) = s
            .challenge
            .take()
            .and_then(|p| p.finish(text))
            .ok_or_else(failed)?;
        let db = self._state.lock().map_err(|_| Error::internal())?;
        self.docdb_allowed(&db, &id, &s.endpoint)?;
        s.identity = Some(id);
        s.watching = false;
        s.complete = !s.short;
        Ok(step(response, s.short))
    }
    pub fn docdb_answer(
        &self,
        s: &mut Session,
        m: &Message,
        begin: impl FnOnce(),
        spent: impl Fn() -> bool,
        holds: impl FnMut(usize) -> bool,
    ) -> Result<Vec<u8>> {
        let name = m.body.first().map_or("", |(k, _)| k);
        let mut f = Fields::new(name, &m.body);
        let response = (|| {
            let reply = match name {
                "hello" | "ismaster" | "isMaster" => {
                    let db = self._state.lock().map_err(|_| Error::internal())?;
                    begin();
                    let now = self.host.unix_millis();
                    docdb::check_cluster(&db, &s.endpoint.owner, now)?;
                    s.hello(&mut f, now)?
                }
                "buildInfo" | "buildinfo" => s.info(),
                "ping" if !s.signed() => vec![("ok".into(), B::Double(1.0))],
                "saslStart" => self.scram_start(s, &mut f)?,
                "saslContinue" => self.scram_continue(s, &mut f)?,
                _ => {
                    docdb::writes(name)?;
                    let Some(id) = &s.identity else {
                        return Err(Error(13, format!("command {name} requires authentication")));
                    };
                    let db = self._state.lock().map_err(|_| Error::internal())?;
                    let user = self
                        .docdb_allowed(&db, id, &s.endpoint)
                        .inspect_err(|_| s.ended = true)?;
                    let mut cursors = s.shared.cursors.lock().map_err(|_| Error::internal())?;
                    begin();
                    let ctx = docdb::Context {
                        owner: &s.endpoint.owner,
                        now: self.host.unix_millis(),
                        principal: &user,
                        directory: self.catalog.ports.as_ref().ok_or_else(Error::internal)?,
                        retries: s.endpoint.release.retries,
                        elapsed: &|| self.host.elapsed(),
                        random: &mut |b| self.host.random(b).is_ok(),
                    };
                    return ctx.execute(&db, &mut cursors, m, spent, holds);
                }
            };
            bson::encode(&reply)
        })();
        if let Err(e) = &response
            && (matches!(e.0, 18 | 91) || e.0 == 13 && name == "saslContinue")
        {
            s.ended = true
        }
        response
    }
}
