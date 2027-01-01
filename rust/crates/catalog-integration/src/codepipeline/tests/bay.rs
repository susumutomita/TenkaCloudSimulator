//! A Simulator without requests: a database, stores and containers in memory.
use super::super::{
    Result, SERVICE,
    events::{self, Events},
    execution::detail,
    job::{Job, Scene},
    source::Started,
    watch::{self, Desk},
    work::{Sources, Task},
};
use http::Extensions;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{
    cell::{Cell, RefCell},
    collections::BTreeMap,
    sync::{Arc, Mutex},
};
use tenka_sim_aws_catalog::{
    attach::{Allows, ObjectFault, PipelineObject, PipelineStore, Platform},
    raw::json_object,
    store::{Row, write},
    value::Failure,
};
use tenka_sim_catalog_compute::codebuild::{
    Build,
    container::course::Course,
    ports::{Caller, Config, Container, Containers, Done, Pipeline},
    settings::{Limits, Settings, Work},
};
use time::{OffsetDateTime, macros::datetime};

pub type Tx<'a> = rusqlite::Transaction<'a>;
pub type Objects = BTreeMap<(String, String), Vec<u8>>;

/// The roles and the objects. Every bucket exists and has versions.
#[derive(Default)]
pub struct Shore {
    pub objects: RefCell<Objects>,
    pub denied: Cell<&'static str>,
}
impl Platform for Shore {
    fn pipelines(&self) -> Option<&dyn PipelineStore> {
        Some(self)
    }
}
impl PipelineStore for Shore {
    fn role(&self, _: &Tx<'_>, _: &str, _: &str) -> std::result::Result<Option<Allows>, Failure> {
        let denied = self.denied.get();
        Ok(Some(Box::new(move |action, _| action != denied)))
    }
    fn versioned(&self, _: &Tx<'_>, _: &str, _: &str) -> std::result::Result<bool, ObjectFault> {
        Ok(true)
    }
    fn read(
        &self,
        _: &Tx<'_>,
        _: &str,
        bucket: &str,
        key: &str,
    ) -> std::result::Result<PipelineObject, ObjectFault> {
        let objects = self.objects.borrow();
        let data = objects.get(&(bucket.into(), key.into()));
        Ok(PipelineObject {
            data: data.ok_or(ObjectFault::NoObject)?.clone(),
            version: "v1".into(),
            etag: "\"e\"".into(),
            modified: OffsetDateTime::UNIX_EPOCH,
        })
    }
    fn write(
        &self,
        _: &Tx<'_>,
        _: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> std::result::Result<(), ObjectFault> {
        let place = (bucket.into(), key.into());
        self.objects.borrow_mut().insert(place, data.into());
        Ok(())
    }
}

/// Containers that only note what is asked of them.
#[derive(Default)]
pub struct Yard {
    pub told: Mutex<Vec<String>>,
    pub running: Arc<Mutex<Vec<Done>>>,
}
struct Hull(Arc<Mutex<Vec<Done>>>);
impl Container for Hull {
    fn launch(self: Box<Self>, _: &str, _: &Build, done: Option<Done>) {
        self.0.lock().unwrap().extend(done);
    }
}
impl Containers for Yard {
    fn settle(
        &self,
        _: &tenka_sim_aws_catalog::dispatch::Fields,
        input: &tenka_sim_aws_catalog::dispatch::Fields,
        pipeline: Option<&Pipeline>,
    ) -> std::result::Result<Settings, Failure> {
        let pipeline = pipeline.expect("a pipeline starts the build");
        let variables = input.contains_key("environmentVariablesOverride");
        self.told.lock().unwrap().push(format!(
            "{} {}/{} {} {variables}",
            pipeline.name,
            pipeline.bucket,
            pipeline.key.rsplit_once('/').unwrap().0,
            pipeline.revision
        ));
        Ok(Settings {
            work: Work::Contained(Box::new(Hull(self.running.clone()))),
            limits: Limits {
                timeout: 60,
                queued: 480,
                concurrent: None,
            },
            snapshot: Default::default(),
        })
    }
    fn reserve(&self, _: Caller<'_>, _: &str) -> std::result::Result<bool, Failure> {
        Ok(false)
    }
    fn release(&self, _: &str) {
        self.told.lock().unwrap().push("released".into());
    }
    fn stop(&self, _: &str) {}
}

pub struct Bay {
    pub db: Connection,
    pub now: Cell<OffsetDateTime>,
    pub shore: Shore,
    pub yard: Arc<Yard>,
    pub sources: Arc<Sources>,
    extensions: Extensions,
    random: Cell<u8>,
    pub log: RefCell<Vec<String>>,
}

impl Desk for Bay {
    fn change(
        &self,
        region: &str,
        change: &mut dyn FnMut(&Job<'_, '_>) -> Result<()>,
    ) -> Result<()> {
        self.scene(region, |scene| {
            scene.change(
                self.db.unchecked_transaction()?,
                |tx| Ok(tx.commit()?),
                change,
            )
        })
    }
    fn now(&self) -> i64 {
        self.now.get().unix_timestamp() * 1000
    }
    fn pause(&self) -> bool {
        true
    }
    fn closing(&self) -> bool {
        false
    }
    fn log(&self, line: &str) {
        self.log.borrow_mut().push(line.into());
    }
}

fn action(name: &str, category: &str, provider: &str, more: Value) -> Value {
    let mut action = json!({"name": name, "actionTypeId": {
        "category": category, "owner": "AWS", "provider": provider, "version": "1"}});
    for (member, value) in more.as_object().unwrap() {
        action[member] = value.clone();
    }
    action
}

pub fn compile(variables: &str) -> Value {
    action(
        "Compile",
        "Build",
        "CodeBuild",
        json!({
            "namespace": "Built", "inputArtifacts": [{"name": "app"}], "outputArtifacts": [{"name": "site"}],
            "configuration": {"ProjectName": "sails", "EnvironmentVariables": variables},
        }),
    )
}

impl Bay {
    pub fn new(receiver: Option<Box<dyn Events>>) -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
            .unwrap();
        db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
            .unwrap();
        events::prepare(&db, receiver.is_some()).unwrap();
        let yard = Arc::new(Yard::default());
        let mut extensions = Extensions::new();
        extensions.insert(Arc::new(Config {
            containers: Some(yard.clone()),
            ..Config::default()
        }));
        let bay = Self {
            db,
            now: Cell::new(datetime!(2026-11-06 12:00 UTC)),
            shore: Shore::default(),
            yard,
            sources: Arc::new(Sources::new(None, receiver)),
            extensions,
            random: Cell::new(0),
            log: RefCell::default(),
        };
        let source = ("quay".into(), "app.zip".into());
        bay.shore.objects.borrow_mut().insert(source, b"app".into());
        bay.row("codebuild", "project", "sails", &json!({"name": "sails"}));
        bay
    }

    fn row(&self, service: &str, kind: &str, name: &str, document: &Value) {
        let tx = self.db.unchecked_transaction().unwrap();
        let path = if kind == "project" { "project/" } else { "" };
        let row = Row {
            service: service.into(),
            kind: kind.into(),
            id: name.into(),
            name: name.into(),
            region: "us-east-1".into(),
            arn: format!("arn:aws:{service}:us-east-1:000000000000:{path}{name}"),
            generation: 1,
            document: json_object(document.to_string().as_bytes()).unwrap(),
            seq: write::next_seq(&tx).unwrap(),
            ..Row::default()
        };
        write::insert_row(&tx, &row).unwrap();
        tx.commit().unwrap();
    }

    /// A pipeline whose second stage has the action, and whose third deploys.
    pub fn pipeline(&self, name: &str, second: Value) {
        let input = second["outputArtifacts"][0]["name"]
            .as_str()
            .unwrap_or("app");
        let key = match second["namespace"].as_str() {
            Some(_) => "#{Built.TAG}.zip",
            None => "live.zip",
        };
        let stages = [
            action(
                "Fetch",
                "Source",
                "S3",
                json!({
                    "namespace": "Source", "outputArtifacts": [{"name": "app"}],
                    "configuration": {"S3Bucket": "quay", "S3ObjectKey": "app.zip", "PollForSourceChanges": "false"},
                }),
            ),
            second.clone(),
            action(
                "Publish",
                "Deploy",
                "S3",
                json!({
                    "inputArtifacts": [{"name": input}],
                    "configuration": {"BucketName": "site", "Extract": "false", "ObjectKey": key},
                }),
            ),
        ];
        let stages = stages.iter().zip(["Source", "Middle", "Release"]);
        let stages: Vec<_> = stages
            .map(|(action, name)| json!({"name": name, "actions": [action]}))
            .collect();
        self.row(
            SERVICE,
            "pipeline",
            name,
            &json!({
                "name": name, "version": 1, "executionMode": "SUPERSEDED", "roleArn": "arn:aws:iam::000000000000:role/pipeline",
                "artifactStore": {"type": "S3", "location": "hold"}, "stages": stages,
            }),
        );
    }

    pub fn scene<T>(&self, region: &str, work: impl FnOnce(&Scene<'_>) -> T) -> T {
        work(&Scene {
            region,
            account: "000000000000",
            now: self.now.get(),
            random: &|bytes| {
                for byte in bytes {
                    self.random.set(self.random.get().wrapping_add(7));
                    *byte = self.random.get();
                }
                true
            },
            platform: &self.shore,
            extensions: &self.extensions,
            sources: &self.sources,
        })
    }

    pub fn with<T>(&self, name: &str, mut work: impl FnMut(&Job<'_, '_>, &Row) -> Result<T>) -> T {
        let mut value = None;
        self.change("us-east-1", &mut |job| {
            value = Some(job.with(name, |row| work(job, row))?);
            Ok(())
        })
        .unwrap();
        value.unwrap()
    }

    pub fn start(&self, name: &str) -> String {
        self.with(name, begin)
    }

    /// The status of an execution and of its actions in their order.
    pub fn look(&self, id: &str) -> String {
        let text = |sql: &str| {
            let mut statement = self.db.prepare(sql).unwrap();
            let rows = statement.query_map([id], |row| row.get(0)).unwrap();
            rows.collect::<rusqlite::Result<Vec<String>>>().unwrap()
        };
        let mut seen = text("SELECT status FROM aws_codepipeline_executions WHERE id=?");
        seen.extend(text(
            "SELECT a.action||' '||a.status FROM aws_codepipeline_actions a JOIN aws_codepipeline_executions x ON x.seq=a.execution WHERE x.id=? ORDER BY a.seq",
        ));
        seen.join(", ")
    }

    /// The detail of the newest run of an action.
    pub fn detail(&self, action: &str) -> Value {
        let text: String = self
            .db
            .query_row(
                "SELECT detail FROM aws_codepipeline_actions WHERE action=? ORDER BY seq DESC LIMIT 1",
                [action],
                |row| row.get(0),
            )
            .unwrap();
        detail(&text).unwrap()
    }

    /// End the running build as its container does, and let the worker go on.
    pub fn end_build(&self, course: &Course) {
        self.db
            .execute(
                "UPDATE aws_codebuild_builds SET plan=?,end_ms=? WHERE number=(SELECT max(number) FROM aws_codebuild_builds)",
                (serde_json::to_string(course).unwrap(), self.now()),
            )
            .unwrap();
        let done = self.yard.running.lock().unwrap().remove(0);
        done();
        let task = self.sources.next().expect("the end wakes the pipeline");
        assert!(matches!(&task, Task::Advance { region, .. } if region == "us-east-1"));
        watch::work(self, &self.sources, &task);
    }
}

pub fn begin(job: &Job<'_, '_>, row: &Row) -> Result<String> {
    let started = Started {
        kind: "StartPipelineExecution",
        detail: "arn:aws:iam::000000000000:user/tide",
        token: None,
        pins: json!({}),
    };
    let id = job.begin(row, &started)?;
    job.advance(row)?;
    Ok(id)
}

pub fn review() -> Value {
    action("Review", "Approval", "Manual", json!({}))
}
