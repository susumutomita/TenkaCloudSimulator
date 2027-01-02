//! Whole builds between a stand-in for the services of the account and an
//! engine. The fake engine runs the real agent on this machine.
mod fake;
mod harbour;
mod real;

use crate::{
    access::Desk,
    builds::{Options, Setup},
    codebuild::Builds,
    front::Front,
    routes::Later,
    run::Ledger,
};
use harbour::{Harbour, ROLE};
use rusqlite::Connection;
use std::{
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_aws_catalog::{attach::Alone, dispatch::Fields, raw::json_object};
use tenka_sim_catalog_compute::codebuild::{
    Build, Steps,
    container::{course::Course, store},
    ports::{Caller, Containers},
    settings::Work,
};
use time::OffsetDateTime;

/// The clock, the log and the database of a simulator.
struct Office(Mutex<Connection>);

impl Desk for Office {
    fn now(&self) -> OffsetDateTime {
        OffsetDateTime::now_utc()
    }
    fn log(&self, line: &str) {
        panic!("{line}");
    }
}

impl Ledger for Office {
    fn now(&self) -> OffsetDateTime {
        Desk::now(self)
    }
    fn save<'a>(
        &'a self,
        region: &'a str,
        id: &'a str,
        course: &'a Course,
        end: i64,
    ) -> Later<'a, Result<(), String>> {
        let saved = store::save(&crate::log::lock(&self.0), region, id, course, end);
        Box::pin(async move { saved.map_err(|e| e.to_string()) })
    }
    fn connection<'a>(&'a self, _: &'a str) -> Later<'a, Result<String, String>> {
        Box::pin(async { Err("no connection".into()) })
    }
}

struct Stand {
    builds: Builds,
    office: Arc<Office>,
    harbour: Arc<Harbour>,
}

fn fields(text: &str) -> Fields {
    json_object(text.as_bytes()).expect("a JSON object")
}

const REGION: &str = "us-east-1";

impl Stand {
    /// `port` is where a container finds the endpoint of the simulator.
    async fn new(options: Options, harbour: Harbour, port: impl FnOnce(u16) -> u16) -> Self {
        let harbour = Arc::new(harbour);
        let (address, ca) = harbour.clone().listen().await;
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(
            "CREATE TABLE aws_codebuild_builds(region TEXT NOT NULL, id TEXT NOT NULL, \
             stop_ms INTEGER, end_ms INTEGER NOT NULL, plan TEXT NOT NULL, PRIMARY KEY(region, id))",
        )
        .unwrap();
        let office = Arc::new(Office(Mutex::new(db)));
        let checked = options.check(true).await.expect("the options are valid");
        let checked = checked.expect("an engine is set");
        let setup = Setup::new(checked, harbour.clone(), office.clone());
        let mut front = Front::new(&address, &ca).unwrap();
        front.port = port(front.port);
        setup.serve(front).unwrap();
        Self {
            builds: Builds::new(Arc::new(setup), office.clone(), None, "000000000000"),
            office,
            harbour,
        }
    }

    /// Start a build of a project, as the catalog does it.
    fn start(&self, number: u8, project: &str) -> String {
        let mut project = fields(project);
        project.insert(
            "serviceRole".into(),
            tenka_sim_aws_catalog::raw::Raw::String(ROLE.into()),
        );
        let settings = self.builds.settle(&project, &Fields::new(), None).unwrap();
        let uuid = format!("0000000{number}-0000-4000-8000-000000000000");
        let id = format!("tides:{uuid}");
        let extensions = http::Extensions::new();
        let caller = Caller {
            region: REGION,
            platform: &Alone,
            extensions: &extensions,
        };
        let waits = self.builds.reserve(caller, &id).unwrap();
        let start = (Desk::now(&*self.office).unix_timestamp_nanos() / 1_000_000) as i64;
        let course = Course::admitted(start, waits);
        let mut snapshot = settings.snapshot;
        let logs = format!(r#"{{"groupName":"/aws/codebuild/tides","streamName":"{uuid}"}}"#);
        snapshot.insert(
            "logs".into(),
            tenka_sim_aws_catalog::raw::Raw::Object(fields(&logs)),
        );
        let build = Build {
            id: id.clone(),
            project: "tides".into(),
            project_seq: 1,
            number: number.into(),
            start,
            end: start + settings.limits.timeout * 60_000,
            stop: None,
            timeout: settings.limits.timeout,
            steps: Steps::Contained(course.clone()),
            snapshot,
            token: String::new(),
            fingerprint: String::new(),
        };
        crate::log::lock(&self.office.0)
            .execute(
                "INSERT INTO aws_codebuild_builds VALUES(?,?,NULL,?,?)",
                (REGION, &id, build.end, course.text()),
            )
            .unwrap();
        let Work::Contained(container) = settings.work else {
            panic!("the build is not for a container");
        };
        container.launch(REGION, &build, None);
        id
    }

    fn course(&self, id: &str) -> Course {
        let plan: String = crate::log::lock(&self.office.0)
            .query_row(
                "SELECT plan FROM aws_codebuild_builds WHERE id=?",
                [id],
                |row| row.get(0),
            )
            .unwrap();
        Course::read(&plan).unwrap()
    }

    async fn until(&self, id: &str, ready: impl Fn(&Course) -> bool) -> Course {
        for _ in 0..1200 {
            let course = self.course(id);
            if ready(&course) {
                return course;
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
        panic!("{:#?}\n{}", self.course(id), self.harbour.log());
    }

    async fn ended(&self, id: &str) -> Course {
        self.until(id, |course| !course.status.is_empty()).await
    }
}

/// The phases that did not succeed.
fn failures(course: &Course) -> Vec<String> {
    let phases = course.phases.iter().filter(|p| p.status != "SUCCEEDED");
    phases
        .map(|p| format!("{} {} {}", p.kind, p.status, p.message))
        .collect()
}
