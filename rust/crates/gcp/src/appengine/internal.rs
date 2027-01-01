//! The requests that the services of the project send to its application:
//! Cloud Tasks, Cloud Scheduler, Eventarc, Cloud Functions and Workflows.
pub use super::target::{Outcome, ROUTING, Routing, Status, TARGET, Target};
use super::{
    serve::{self, Call, Cancelled},
    store,
    target::unescape,
};
use crate::PROJECT;
use crate::front::{Fault, Result};
use crate::text::lossy;
use rusqlite::Connection;
use std::sync::Mutex;
use tenka_sim_core::Host;
use tenka_sim_python::Native;
use tenka_sim_rules::gcp::appengine::{firewall, location, traffic};

/// Where a routing leads.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Resolved {
    /// The region of the application, None when the project has none.
    pub region: Option<&'static str>,
    /// The routing with the name of the host that it reaches. Without an
    /// application it has no host.
    pub routing: Routing,
}

/// The region of the application and the host that a routing reaches. No
/// routing is the one without a service and a version.
pub fn route(db: &Connection, routing: Option<&Routing>) -> Result<Resolved> {
    let mut routing = routing.cloned().unwrap_or_default();
    routing.host.clear();
    let application = match store::application(db) {
        Ok(application) => application,
        Err(Fault::Refused(_)) => {
            return Ok(Resolved {
                region: None,
                routing,
            });
        }
        Err(e) => return Err(e),
    };
    let id = &application.location;
    routing.host = traffic::hostname(&PROJECT, id, &routing.service, &routing.version);
    Ok(Resolved {
        region: Some(location(id).map_or("", |l| l.region)),
        routing,
    })
}

/// Sends a target to the application and waits for its answer, at most ten
/// seconds from the moment when it has an interpreter.
///
/// The caller passes
/// - state without its lock: a send that waits must not hold it,
/// - python as jobs::Work has it, or `&|| sim.python()`. It is called only when
///   there is a version to run,
/// - a target that Target::check accepted, with the routing that applies now,
/// - marks, the headers that only the service itself may set, such as
///   X-CloudScheduler.
///
/// An outcome says how the attempt ended, also when there is no application or
/// its firewall denies the address 0.1.0.2. An error means that there was no
/// attempt: the process is ending, or the state could not be read.
pub fn send<'a>(
    state: &Mutex<Connection>,
    host: &dyn Host,
    python: &(dyn Fn() -> Option<&'a Native> + 'a),
    target: &Target,
    marks: &[(&str, String)],
) -> Result<Outcome> {
    let (path, query) = target.parts();
    let path = unescape(path).ok_or("the target was not checked")?;
    let chosen = {
        let db = state.lock().map_err(|_| "the state is not available")?;
        let resolved = route(&db, target.app_engine_routing.as_ref())?;
        if resolved.region.is_none() {
            return Ok(Outcome::new(
                404,
                b"the project has no App Engine application",
            ));
        }
        let Routing {
            service,
            version,
            host: name,
        } = resolved.routing;
        let service = if service.is_empty() {
            "default".into()
        } else {
            service
        };
        serve::choose(
            &db,
            firewall::allows_project,
            |_| Ok(Some((service, version))),
            |service| match service.shard_by.as_str() {
                "COOKIE" | "RANDOM" => serve::random_point(host),
                _ => Ok(traffic::point(&service.id, firewall::INTERNAL)),
            },
        )
        .map(|version| (version, name))
    };
    let (version, name) = match chosen {
        Ok(chosen) => chosen,
        Err(Fault::Refused(refusal)) => {
            return Ok(Outcome::new(refusal.code, refusal.message.as_bytes()));
        }
        Err(e) => return Err(e),
    };
    let python = python().ok_or("the interpreter is not available")?;
    let mut headers: Vec<_> = marks
        .iter()
        .map(|(name, value)| ((*name).to_owned(), value.clone()))
        .collect();
    headers.extend(target.headers.clone());
    let call = Call {
        method: &target.http_method,
        mount: "",
        path: &lossy(&path),
        query,
        host: &name,
        scheme: "http",
        headers,
        body: &target.body,
        client: firewall::INTERNAL,
        background: true,
        gone: Default::default(),
    };
    let reply = serve::invoke(&version, &call, Some(python))
        .map_err(|Cancelled| "the process is ending")?;
    let body = reply.body();
    /// How much of a reply an outcome holds.
    const MOST_TEXT: usize = 256;
    Ok(Outcome::new(
        reply.status().as_u16(),
        &body[..body.len().min(MOST_TEXT)],
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;

    struct Host;
    impl tenka_sim_core::Host for Host {
        fn unix_millis(&self) -> i64 {
            0
        }
        fn elapsed(&self) -> std::time::Duration {
            std::time::Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            bytes.fill(0);
            Ok(())
        }
        fn sleep(&self, _: std::time::Duration) -> tenka_sim_core::Task {
            Box::pin(async {})
        }
        fn spawn(&self, _: tenka_sim_core::Task) {}
        fn log(&self, _: &str) {}
    }

    /// A target reaches the routed version with the marks of its service, and
    /// the default firewall rule does not hold it back. Other rules do.
    #[test]
    fn a_target_reaches_the_application_as_the_project() {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        let state = Mutex::new(db);
        let python = std::sync::OnceLock::new();
        let interpreter = || python.get_or_init(|| Native::new().ok()).as_ref();
        let send = |target: &Target| {
            let mut target = target.clone();
            target.check("Target").unwrap();
            let marks = [("X-AppEngine-TaskName", "one".to_owned())];
            send(&state, &Host, &interpreter, &target, &marks).unwrap()
        };
        let sql = |text: &str, code: &[u8]| {
            let db = state.lock().unwrap();
            for one in text.split(';') {
                let takes = usize::from(one.contains('?'));
                db.execute(one, rusqlite::params_from_iter([code].iter().take(takes)))
                    .unwrap();
            }
        };
        let target = Target {
            app_engine_routing: Some(Routing {
                service: "worker".into(),
                version: "v2".into(),
                host: String::new(),
            }),
            relative_uri: "/a%20b?x=1#y".into(),
            body: b"hi".into(),
            ..Default::default()
        };
        assert_eq!(send(&target).status.code, 5);
        let resolved = route(&state.lock().unwrap(), None).unwrap();
        assert_eq!(
            (resolved.region, resolved.routing.host.as_str()),
            (None, "")
        );

        let mut zip = zip::ZipWriter::new(std::io::Cursor::new(Vec::new()));
        zip.start_file("main.py", zip::write::SimpleFileOptions::default())
            .unwrap();
        zip.write_all(
            br#"
def app(environ, start_response):
    start_response("500 No", [])
    names = ["PATH_INFO", "QUERY_STRING", "HTTP_X_APPENGINE_TASKNAME", "REMOTE_ADDR", "SERVER_NAME"]
    return [" ".join([environ[n] for n in names]).encode(), environ["wsgi.input"].read()]
"#,
        )
        .unwrap();
        let code = zip.finish().unwrap().into_inner();
        sql(
            "INSERT INTO gcp_appengine_applications VALUES('tenkacloud-local','us-central','SERVING','','');
             INSERT INTO gcp_appengine_services VALUES('tenkacloud-local','worker','COOKIE','');
             INSERT INTO gcp_appengine_firewall VALUES('tenkacloud-local',2147483647,'DENY','*','');
             INSERT INTO gcp_appengine_versions VALUES('tenkacloud-local','worker','v2','python312','SERVING','{}','{}',?,'',1,'','',1)",
            &code,
        );
        let resolved = route(&state.lock().unwrap(), target.app_engine_routing.as_ref()).unwrap();
        assert_eq!(resolved.region, Some("us-central1"));
        let host = "v2-dot-worker-dot-tenkacloud-local.uc.r.appspot.com";
        assert_eq!(resolved.routing.host, host);
        let reply = send(&target);
        assert_eq!((reply.http, reply.status.code), (500, 13));
        assert_eq!(
            reply.status.message,
            format!("HTTP status code 500: /a b x=1 one 0.1.0.2 {host}hi")
        );
        sql(
            "INSERT INTO gcp_appengine_firewall VALUES('tenkacloud-local',5,'DENY','0.1.0.2/32','')",
            b"",
        );
        assert_eq!(send(&target).http, 403);
        if let Some(python) = interpreter() {
            python.close();
        }
        sql("DELETE FROM gcp_appengine_firewall WHERE priority=5", b"");
        let ended = super::send(&state, &Host, &interpreter, &target, &[]);
        assert!(ended.is_err(), "a run that was stopped has no outcome");
    }
}
