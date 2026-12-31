use super::{Error, catalog, response};
use ::http::{Request, Response, StatusCode, header};
use serde_json::{Value, json};
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_rules::startup::standalone::Sakura;

pub struct Scope {
    environment: String,
    project: String,
    zone: String,
    base: String,
    owner: String,
    serial: AtomicU64,
}

type Reply = Response<Vec<u8>>;

fn reply(status: StatusCode, body: String) -> Reply {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "application/json")
        .header(header::CACHE_CONTROL, "no-store")
        .body(body.into_bytes())
        .expect("static Sakura response headers")
}

impl Scope {
    pub fn new(scope: Sakura<'_>) -> Self {
        Self {
            environment: scope.environment.into(),
            project: scope.project.into(),
            zone: scope.zone.into(),
            base: format!("/cloud/zone/{}/api/cloud/1.1/", scope.zone),
            owner: scope.owner.into(),
            serial: AtomicU64::new(0),
        }
    }

    // A saved database must still belong to the configured namespace on
    // each read, including when the requested row itself is immutable.
    pub fn verify(&self, db: &mut rusqlite::Connection) -> Result<(), &'static str> {
        let tx = db.transaction().map_err(|_| "state unavailable")?;
        let fresh = crate::schema::check(
            &tx,
            [&self.environment, &self.project, &self.zone, &self.owner],
        )
        .map_err(|_| "Sakura scope mismatch")?;
        if fresh != [false, false] {
            return Err("Sakura scope not initialized");
        }
        tx.commit().map_err(|_| "state unavailable")
    }

    pub fn capabilities(&self) -> Value {
        let mut operations = Vec::new();
        for dir in catalog::DIRECTORIES {
            operations.push(format!("GET /{}", dir.path));
            operations.push(format!("GET /{}/{{id}}", dir.path));
        }
        operations.sort();
        json!({
            "service":"IaaS regions, zones and configuration plans","apiVersion":"1.1","zone":self.zone,
            "endpoint":format!("/_simulator/providers/sakura{}",self.base.trim_end_matches('/')),
            "operations":operations,"authorization":"Configured local owner only","availabilityReported":false
        })
    }

    fn fail(&self, status: StatusCode, code: &str, message: &str) -> Reply {
        let serial = self.serial.fetch_add(1, Ordering::Relaxed).wrapping_add(1);
        reply(
            status,
            json!({"is_ok":false,"is_fatal":true,"serial":format!("local-{serial:016x}"),
            "status":status.to_string(),"error_code":code,"error_msg":message})
            .to_string(),
        )
    }

    pub fn handle(
        &self,
        db: &mut rusqlite::Connection,
        selected: &str,
        console: bool,
        request: &Request<Vec<u8>>,
    ) -> Option<Reply> {
        let path = request.uri().path().strip_prefix(&self.base)?;
        if !matches!(path.split('/').next(), Some("region" | "zone" | "product")) {
            return None;
        }
        if console || selected != self.owner {
            return Some(self.fail(
                StatusCode::FORBIDDEN,
                "forbidden",
                "Local resource owner authority required",
            ));
        }
        // The local marker is required in addition to the simulator principal.
        use base64::{Engine, engine::general_purpose::STANDARD};
        let expected = STANDARD.encode(format!("{}:{}", "TCSIMSAKURA", "dummy-local-only"));
        let mut values = request.headers().get_all(header::AUTHORIZATION).iter();
        let marker = values
            .next()
            .and_then(|v| v.to_str().ok())
            .and_then(|s| s.split_once(' '));
        if values.next().is_some()
            || !matches!(marker, Some((scheme, value)) if value == expected && scheme.eq_ignore_ascii_case("Basic"))
        {
            return Some(self.fail(
                StatusCode::UNAUTHORIZED,
                "unauthorized",
                "The fixed local dummy Basic marker is required",
            ));
        }
        let bad = |message| self.fail(StatusCode::BAD_REQUEST, "bad_request", message);
        if path.contains('%') {
            return Some(bad("Encoded path syntax is unsupported"));
        }
        let limit = || {
            self.fail(
                StatusCode::PAYLOAD_TOO_LARGE,
                "simulator_request_limit",
                "Request exceeds the local bound",
            )
        };
        if request.body().len() > 65536 {
            return Some(limit());
        }
        if !matches!(
            std::str::from_utf8(request.body()).map(str::trim),
            Ok("" | "{}")
        ) {
            return Some(bad("This operation requires an empty body"));
        }
        Some(match response(request.method().as_str(),path,request.uri().query()) {
            Ok(body) => match self.verify(db) {
                Ok(()) => reply(StatusCode::OK, body),
                Err(_) => self.fail(StatusCode::INTERNAL_SERVER_ERROR, "simulator_internal", "Local resource state unavailable"),
            },
            Err(Error::QueryLimit) => limit(),
            Err(Error::InvalidId) => bad("A canonical positive resource ID is required"),
            Err(Error::GetOnly) => {
                let mut r = self.fail(StatusCode::METHOD_NOT_ALLOWED,"method_not_allowed","Method is unsupported for this route");
                r.headers_mut().insert(header::ALLOW,header::HeaderValue::from_static("GET"));
                r
            }
            Err(Error::NotFound(kind)) => self.fail(StatusCode::NOT_FOUND,"not_found",&format!("{kind} not found")),
            Err(Error::DetailQuery) => bad("Query is unsupported for this operation"),
            Err(Error::UnsupportedResource) => self.fail(StatusCode::NOT_IMPLEMENTED,"simulator_unsupported","This resource is not implemented here"),
            Err(Error::UnsupportedOperation) => self.fail(StatusCode::NOT_IMPLEMENTED,"simulator_unsupported","This operation is not implemented: no traffic, console or monitoring data exists here"),
            Err(Error::UnsupportedQuery|Error::InvalidPage|Error::InvalidQuery|Error::InvalidRegionFilter) => bad("Invalid or ambiguous JSON request"),
        })
    }
}
