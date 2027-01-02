//! The builds that state machines in the AWS Emulator start. Their tasks wait
//! for an activity, and this is its worker: it takes one task after another,
//! starts a build for each and answers the token of the task.
mod rules;
#[cfg(test)]
mod tests;

use crate::{
    log::lock,
    routes::{Doubt, Later},
};
use rules::{ACTIVITY, Answer, FAILED, Order, build, ended, is_role, output, project};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_rules::aws::REGIONS;
use tokio::{
    runtime::Handle,
    sync::Semaphore,
    task::JoinSet,
    time::{Instant, sleep, timeout},
};

/// The longest build and one hour. The build itself has an end.
const TIME: Duration = Duration::from_secs((2160 + 60) * 60);
/// The state machine waits 60 seconds for a sign of life.
const ALIVE: Duration = Duration::from_secs(20);
/// Between two looks at a running build.
const LOOK: Duration = Duration::from_secs(1);
const AGAIN: Duration = Duration::from_secs(1);
/// The builds that tasks wait for at one time.
const PLACES: usize = 64;

/// The error code of the emulator for one call, or empty without an answer.
#[derive(Clone, Debug, Default)]
pub struct Fault(pub String);

impl Fault {
    /// The execution stopped, or its task timed out.
    fn ended(&self) -> bool {
        ["TaskTimedOut", "TaskDoesNotExist", "InvalidToken"].contains(&&*self.0)
    }
}

/// Step Functions and the roles in the AWS Emulator, and the CodeBuild of this
/// simulator.
pub trait Machines: Send + Sync {
    /// The ARN that the emulator gives to this simulator (Go:
    /// localEmulator.operator).
    fn operator<'a>(&'a self, region: &'a str) -> Later<'a, Result<String, String>>;

    /// One call of Step Functions as the operator (Go: localEmulator.jsonCall
    /// with "states").
    fn states<'a>(
        &'a self,
        region: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, Result<Value, Fault>>;

    /// What refuses an action on a resource to a role, or nothing if the role
    /// may do it (Go: localEmulator.refusal).
    fn refusal<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        action: &'a str,
        resource: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>>;

    /// The status and the body of an answer of this simulator's CodeBuild (Go:
    /// functionServer.serve, whose localServer signs as the operator).
    fn codebuild<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, (u16, Vec<u8>)>;
}

#[derive(Default)]
struct Known {
    /// The activity of each Region that has a worker.
    activities: BTreeMap<String, String>,
    builder: Option<String>,
}

struct Inner {
    machines: Arc<dyn Machines>,
    places: Arc<Semaphore>,
    known: tokio::sync::Mutex<Known>,
    /// None after the end.
    workers: Mutex<Option<JoinSet<()>>>,
    runtime: Handle,
}

/// One task that a worker received. Each poll has a random worker name, which
/// Step Functions writes to the history of the execution.
struct Task {
    region: String,
    token: String,
    input: String,
    worker: String,
}

#[derive(Clone)]
pub struct Bridge(Arc<Inner>);

fn worker() -> Option<String> {
    let mut name = [0; 16];
    #[expect(clippy::disallowed_methods, reason = "name of one worker")]
    getrandom::fill(&mut name).ok()?;
    Some(format!("{ACTIVITY}-{:032x}", u128::from_be_bytes(name)))
}

impl Bridge {
    /// Call this in the runtime that runs the workers.
    pub fn new(machines: Arc<dyn Machines>) -> Self {
        Self(Arc::new(Inner {
            machines,
            places: Arc::new(Semaphore::new(PLACES)),
            known: Default::default(),
            workers: Mutex::new(Some(JoinSet::new())),
            runtime: Handle::current(),
        }))
    }

    /// End every worker. A task that waits gets no answer and no heartbeat, so
    /// it fails, and the state machine decides whether to build again.
    pub async fn close(&self) {
        let workers = lock(&self.0.workers).take();
        if let Some(mut workers) = workers {
            workers.shutdown().await;
        }
    }

    fn spawn(&self, work: impl Future<Output = ()> + Send + 'static) {
        if let Some(workers) = &mut *lock(&self.0.workers) {
            while workers.try_join_next().is_some() {}
            workers.spawn_on(work, &self.0.runtime);
        }
    }

    fn states<'a>(
        &'a self,
        region: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, Result<Value, Fault>> {
        self.0.machines.states(region, operation, input)
    }

    /// Create or find the activity of a Region and start its worker.
    pub async fn open(&self, region: &str) -> Result<String, String> {
        let mut known = self.0.known.lock().await;
        if let Some(activity) = known.activities.get(region) {
            return Ok(activity.clone());
        }
        let input = json!({"name": ACTIVITY});
        let created = self.states(region, "CreateActivity", input).await;
        let created = created.unwrap_or_default();
        let activity = created["activityArn"].as_str().unwrap_or_default();
        if !activity.ends_with(&format!(":activity:{ACTIVITY}")) {
            return Err("cannot prepare the activity for builds in the AWS Emulator".into());
        }
        known.activities.insert(region.into(), activity.into());
        self.spawn(self.clone().serve(region.into(), activity.into()));
        Ok(activity.into())
    }

    /// Serve the state machines of earlier stacks. Their Regions have an
    /// activity. The AWS Emulator can start after this simulator.
    pub fn resume(&self) {
        let bridge = self.clone();
        self.spawn(async move {
            for region in REGIONS {
                while bridge.resumed(region).await.is_none() {
                    sleep(2 * AGAIN).await;
                }
            }
        });
    }

    /// None if the emulator did not answer.
    async fn resumed(&self, region: &str) -> Option<()> {
        let identity = {
            let mut known = self.0.known.lock().await;
            if known.builder.is_none() {
                known.builder = self.0.machines.operator(region).await.ok();
            }
            known.builder.clone()?
        };
        let account = identity.split(':').nth(4)?;
        let activity = format!("arn:aws:states:{region}:{account}:activity:{ACTIVITY}");
        let input = json!({"activityArn": activity});
        match self.states(region, "DescribeActivity", input).await {
            Ok(_) => self.open(region).await.ok().map(|_| ()),
            Err(fault) => (fault.0 == "ActivityDoesNotExist").then_some(()),
        }
    }

    async fn serve(self, region: String, activity: String) {
        while let Ok(place) = self.0.places.clone().acquire_owned().await {
            let task = self.task(&region, &activity).await;
            let Some(task) = task else {
                drop(place);
                sleep(AGAIN).await;
                continue;
            };
            if task.token.is_empty() {
                continue;
            }
            let bridge = self.clone();
            self.spawn(async move {
                bridge.run(task).await;
                drop(place);
            });
        }
    }

    /// Step Functions holds the call for up to a minute until there is a task.
    async fn task(&self, region: &str, activity: &str) -> Option<Task> {
        let worker = worker()?;
        let input = json!({"activityArn": activity, "workerName": worker});
        let call = self.states(region, "GetActivityTask", input);
        let task = timeout(Duration::from_secs(90), call).await.ok()?.ok()?;
        let text = |name: &str| task[name].as_str().unwrap_or_default().to_owned();
        Some(Task {
            region: region.into(),
            token: text("taskToken"),
            input: text("input"),
            worker,
        })
    }

    async fn run(&self, task: Task) {
        let built = timeout(TIME, self.build(&task)).await;
        let built = built.unwrap_or_else(|_| Err("context deadline exceeded".into()));
        let answer = built.unwrap_or_else(|error| {
            Answer::failure(FAILED, format!("TenkaCloud Simulator: {error}"))
        });
        self.answer(&task, answer).await;
    }

    /// Repeat the call, because a task without an answer would wait until the
    /// execution times out.
    async fn answer(&self, task: &Task, answer: Answer) {
        let (operation, input) = match answer {
            Answer::Success(output) => (
                "SendTaskSuccess",
                json!({"taskToken": task.token, "output": output}),
            ),
            Answer::Failure { code, cause } => (
                "SendTaskFailure",
                json!({"taskToken": task.token, "error": code, "cause": cause}),
            ),
        };
        for _ in 0..60 {
            let call = self.states(&task.region, operation, input.clone());
            match timeout(Duration::from_secs(20), call).await {
                Ok(Ok(_)) => return,
                Ok(Err(fault)) if fault.ended() => return,
                _ => sleep(AGAIN).await,
            }
        }
    }

    /// Start the build of one task, and wait for it if the task does.
    async fn build(&self, task: &Task) -> Result<Answer, String> {
        let order = Order::read(&task.input)?;
        let role = self.role(task, &order.execution).await?;
        let project = project(&task.region, &role, order.project())?;
        let permitted = async |action: &str| {
            let machines = &self.0.machines;
            machines
                .refusal(&task.region, &role, action, &project)
                .await
        };
        match permitted("codebuild:StartBuild").await {
            Ok(None) => {}
            Ok(Some(_)) => {
                return Ok(Answer::denied(format!(
                    "The role {role} is not authorized to perform: codebuild:StartBuild on resource: {project}"
                )));
            }
            Err(doubt) if doubt.undecided => {
                return Ok(Answer::denied(format!(
                    "TenkaCloud Simulator refuses this request: {}",
                    doubt.reason
                )));
            }
            Err(doubt) => return Err(doubt.reason),
        }
        let call = async |operation: &str, input: Value| {
            let machines = &self.0.machines;
            let answer = machines.codebuild(&task.region, &role, operation, input);
            let (status, body) = answer.await;
            build(status, &body)
        };
        let wait = order.wait;
        let started = match call("StartBuild", order.input()).await {
            Ok(build) => build,
            Err(refused) => return Ok(refused),
        };
        if !wait {
            return Ok(Answer::Success(output(&started)));
        }
        // Until the build has ended, keep the task alive, and stop the build
        // when the execution no longer needs it.
        let id = started["id"].as_str().unwrap_or_default();
        let mut beat = Instant::now();
        loop {
            sleep(LOOK).await;
            match call("BatchGetBuilds", json!({"ids": [id]})).await {
                Err(refused) => return Ok(refused),
                Ok(build) => {
                    if let Some(answer) = ended(&build) {
                        return Ok(answer);
                    }
                }
            }
            if beat.elapsed() < ALIVE {
                continue;
            }
            beat = Instant::now();
            let input = json!({"taskToken": task.token});
            let alive = self.states(&task.region, "SendTaskHeartbeat", input).await;
            if alive.is_err_and(|fault| fault.ended()) {
                if let Ok(None) = permitted("codebuild:StopBuild").await {
                    let _ = call("StopBuild", json!({"id": id})).await;
                }
                return Err("the execution no longer waits for the build".into());
            }
        }
    }

    /// The role of the execution that a task names. Any state machine can use
    /// the activity and name another execution, so the history of the execution
    /// must show the worker that received this task.
    async fn role(&self, task: &Task, execution: &str) -> Result<String, String> {
        let input = json!({"executionArn": execution});
        let machine = self.states(&task.region, "DescribeStateMachineForExecution", input);
        let machine = machine.await.unwrap_or_default();
        let role = machine["roleArn"].as_str().filter(|role| is_role(role));
        let role = role.ok_or("cannot read the role of the state machine")?;
        let mut query =
            json!({"executionArn": execution, "reverseOrder": true, "maxResults": 1000});
        loop {
            let page = self.states(&task.region, "GetExecutionHistory", query.clone());
            let page = page
                .await
                .map_err(|_| "cannot read the history of the execution")?;
            let took =
                |event: &Value| event["activityStartedEventDetails"]["workerName"] == *task.worker;
            if page["events"]
                .as_array()
                .is_some_and(|all| all.iter().any(took))
            {
                return Ok(role.into());
            }
            match page["nextToken"].as_str() {
                Some(next) if !next.is_empty() => query["nextToken"] = next.into(),
                _ => {
                    return Err("the task does not belong to the execution that it names".into());
                }
            }
        }
    }
}
