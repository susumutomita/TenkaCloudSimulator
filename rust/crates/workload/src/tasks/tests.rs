//! The bridge between a stand-in for the AWS Emulator and one for CodeBuild.
//! The time is that of the tests.
use super::*;
use std::collections::BTreeSet;

const ROLE: &str = "arn:aws:iam::000000000000:role/team/flow";
const EXECUTION: &str = "arn:aws:states:us-east-1:000000000000:execution:flow:one";
const ID: &str = "archive:11111111-2222-3333-4444-555555555555";

#[derive(Default)]
struct State {
    /// The inputs of the waiting tasks.
    tasks: Vec<String>,
    workers: BTreeSet<String>,
    /// The pages of the history. WORKER is the last worker.
    pages: Vec<String>,
    worker: String,
    beats: u32,
    ended: bool,
    /// The calls that the emulator does not answer.
    lost: u32,
    /// The looks at a build until it ends with this status.
    looks: u32,
    status: &'static str,
    refusal: &'static str,
    denied: &'static str,
    doubt: Option<Doubt>,
    calls: Vec<(String, Value)>,
    answers: Vec<Value>,
}

#[derive(Default)]
struct Flow(Mutex<State>);

fn page(worker: &str) -> String {
    format!(
        r#"{{"events":[{{"id":4,"activityStartedEventDetails":{{"workerName":"{worker}"}}}},{{"id":3}}]}}"#
    )
}

impl Flow {
    fn new(tasks: &[String]) -> Self {
        Self(Mutex::new(State {
            tasks: tasks.to_vec(),
            pages: vec![page("WORKER")],
            looks: 1,
            status: "SUCCEEDED",
            ..State::default()
        }))
    }

    fn answer(&self, region: &str, operation: &str, input: Value) -> Result<Value, Fault> {
        let mut state = lock(&self.0);
        if state.lost > 0 && operation != "GetActivityTask" {
            state.lost -= 1;
            return Err(Fault::default());
        }
        let gone = || Err(Fault("TaskTimedOut".into()));
        let text = |name: &str| input[name].as_str().unwrap_or_default().to_owned();
        match operation {
            "CreateActivity" => {
                let name = text("name");
                let arn = format!("arn:aws:states:{region}:000000000000:activity:{name}");
                return Ok(json!({"activityArn": arn}));
            }
            "DescribeActivity" if region != "us-east-1" => {
                return Err(Fault("ActivityDoesNotExist".into()));
            }
            "GetActivityTask" => {
                assert!(state.workers.insert(text("workerName")));
                let Some(task) = state.tasks.pop() else {
                    drop(state);
                    return Err(Fault::default());
                };
                state.worker = text("workerName");
                return Ok(json!({"taskToken": "token", "input": task}));
            }
            "DescribeStateMachineForExecution" if text("executionArn") == EXECUTION => {
                return Ok(json!({"roleArn": ROLE}));
            }
            "GetExecutionHistory" => {
                let page = state.pages.get(text("nextToken").len());
                let page = page.ok_or_else(|| Fault("InvalidToken".into()))?;
                let page = page.replace("WORKER", &state.worker);
                return Ok(serde_json::from_str(&page).unwrap());
            }
            "SendTaskHeartbeat" => {
                state.beats += 1;
                if state.ended {
                    return gone();
                }
            }
            "SendTaskSuccess" | "SendTaskFailure" => {
                let mut input = input;
                input["operation"] = operation.into();
                state.answers.push(input);
                if state.ended {
                    return gone();
                }
            }
            "DescribeActivity" => {}
            _ => return Err(Fault("ExecutionDoesNotExist".into())),
        }
        Ok(json!({}))
    }
}

impl Machines for Flow {
    fn operator<'a>(&'a self, _: &'a str) -> Later<'a, Result<String, String>> {
        Box::pin(async { Ok("arn:aws:iam::000000000000:user/emulator".into()) })
    }
    fn states<'a>(
        &'a self,
        region: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, Result<Value, Fault>> {
        let answer = self.answer(region, operation, input);
        Box::pin(async { answer })
    }
    fn refusal<'a>(
        &'a self,
        _: &'a str,
        role: &'a str,
        action: &'a str,
        resource: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>> {
        assert_eq!(role, ROLE);
        let project = "arn:aws:codebuild:us-east-1:000000000000:project/archive";
        assert_eq!(resource, project);
        let state = lock(&self.0);
        let refused = (state.denied == action).then(|| "no".to_owned());
        let answer = state.doubt.clone().map_or(Ok(refused), Err);
        Box::pin(async { answer })
    }
    fn codebuild<'a>(
        &'a self,
        region: &'a str,
        role: &'a str,
        operation: &'a str,
        input: Value,
    ) -> Later<'a, (u16, Vec<u8>)> {
        assert_eq!((region, role), ("us-east-1", ROLE));
        let mut state = lock(&self.0);
        state.calls.push((operation.into(), input));
        let begun = json!({"id": ID, "arn": "arn", "startTime": 1700000000.25, "buildComplete": false, "buildStatus": "IN_PROGRESS"});
        let answer = match operation {
            _ if !state.refusal.is_empty() => (400, state.refusal.to_owned()),
            "StartBuild" => (200, json!({"build": begun}).to_string()),
            _ if state.looks > 0 => {
                state.looks -= 1;
                (200, json!({"builds": [begun]}).to_string())
            }
            _ => {
                let build = json!({
                    "id": ID, "arn": "arn", "projectName": "archive",
                    "startTime": 1700000000.25, "endTime": 1700000009,
                    "buildComplete": true, "buildStatus": state.status,
                    "phases": [{"phaseType": "BUILD", "startTime": 1700000001.5}],
                    "exportedEnvironmentVariables": [{"name": "startTime", "value": "<early>"}],
                });
                (200, json!({"builds": [build]}).to_string())
            }
        };
        Box::pin(async move { (answer.0, answer.1.into_bytes()) })
    }
}

fn task(wait: bool, parameters: Value) -> String {
    json!({"Execution": EXECUTION, "Wait": wait, "Input": parameters}).to_string()
}

async fn until(flow: &Flow, done: impl Fn(&State) -> bool) {
    for _ in 0..100_000 {
        if done(&lock(&flow.0)) {
            return;
        }
        sleep(Duration::from_millis(100)).await;
    }
    panic!("never happened: {:?}", lock(&flow.0).calls);
}

async fn open(flow: &Arc<Flow>) -> Bridge {
    let bridge = Bridge::new(flow.clone());
    for _ in 0..2 {
        let activity = bridge.open("us-east-1").await;
        let arn = "arn:aws:states:us-east-1:000000000000:activity:tenka-builds";
        assert_eq!(activity.as_deref(), Ok(arn));
    }
    bridge
}

/// The one answer to the tasks.
async fn told(flow: Flow) -> (Value, Vec<(String, Value)>) {
    let flow = Arc::new(flow);
    let bridge = open(&flow).await;
    until(&flow, |state| !state.answers.is_empty()).await;
    bridge.close().await;
    let mut state = lock(&flow.0);
    assert_eq!(state.answers.len(), 1);
    (state.answers.remove(0), std::mem::take(&mut state.calls))
}

#[tokio::test(start_paused = true)]
async fn a_task_receives_the_end_of_its_build() {
    let parameters = json!({"ProjectName": "archive", "TimeoutInMinutesOverride": 5.0, "EnvironmentVariablesOverride": [{"Name": "NOTE", "Value": "Keep This"}]});
    let input = json!({"projectName": "archive", "timeoutInMinutesOverride": 5, "environmentVariablesOverride": [{"name": "NOTE", "value": "Keep This"}]});
    let finished = |status: &str| {
        format!(
            r#"{{"Build":{{"Arn":"arn","BuildComplete":true,"BuildStatus":"{status}","EndTime":1700000009000,"ExportedEnvironmentVariables":[{{"Name":"startTime","Value":"\u003cearly\u003e"}}],"Id":"{ID}","Phases":[{{"PhaseType":"BUILD","StartTime":1700000001500}}],"ProjectName":"archive","StartTime":1700000000250}}}}"#
        )
    };
    for status in ["SUCCEEDED", "STOPPED"] {
        let flow = Flow::new(&[task(true, parameters.clone())]);
        lock(&flow.0).status = status;
        let (answer, calls) = told(flow).await;
        let expected = match status {
            "SUCCEEDED" => {
                json!({"operation": "SendTaskSuccess", "taskToken": "token", "output": finished(status)})
            }
            _ => {
                json!({"operation": "SendTaskFailure", "taskToken": "token", "error": "States.TaskFailed", "cause": finished(status)})
            }
        };
        assert_eq!(answer, expected);
        let looked = ("BatchGetBuilds".to_owned(), json!({"ids": [ID]}));
        let started = ("StartBuild".to_owned(), input.clone());
        assert_eq!(calls, [started, looked.clone(), looked]);
    }
    // A task that goes on, an ARN, and a history of two pages.
    let arn = "arn:aws:codebuild:us-east-1:000000000000:project/archive";
    let flow = Flow::new(&[task(false, json!({"ProjectName": arn}))]);
    let first = r#"{"nextToken":"x","events":[{"id":9,"activityStartedEventDetails":{"workerName":"tenka-builds-another"}}]}"#;
    lock(&flow.0).pages.insert(0, first.into());
    let (answer, calls) = told(flow).await;
    assert_eq!(answer["operation"], "SendTaskSuccess");
    let started = ("StartBuild".to_owned(), json!({"projectName": "archive"}));
    assert_eq!(calls, [started]);
}

#[tokio::test(start_paused = true)]
async fn a_task_that_may_not_build_starts_nothing() {
    let named = || task(true, json!({"ProjectName": "archive"}));
    let project = |name: &str| task(true, json!({"ProjectName": name}));
    let plain = |_: &mut State| {};
    type Change = fn(&mut State);
    let cases: [(String, Change, &str, &str); 12] = [
        (
            named(),
            |state| state.denied = "codebuild:StartBuild",
            "CodeBuild.AccessDeniedException",
            "The role arn:aws:iam::000000000000:role/team/flow is not authorized to perform: codebuild:StartBuild on resource: arn:aws:codebuild:us-east-1:000000000000:project/archive",
        ),
        (
            named(),
            |state| {
                state.doubt = Some(Doubt {
                    reason: "the tide decides".into(),
                    undecided: true,
                });
            },
            "CodeBuild.AccessDeniedException",
            "TenkaCloud Simulator refuses this request: the tide decides",
        ),
        (
            named(),
            |state| {
                state.doubt = Some(Doubt {
                    reason: "no answer".into(),
                    undecided: false,
                });
            },
            FAILED,
            "TenkaCloud Simulator: no answer",
        ),
        (
            named().replace(":one", ":two"),
            plain,
            FAILED,
            "TenkaCloud Simulator: cannot read the role of the state machine",
        ),
        (
            named(),
            |state| state.pages = vec![page("tenka-builds-another")],
            FAILED,
            "TenkaCloud Simulator: the task does not belong to the execution that it names",
        ),
        (
            named(),
            |state| state.pages = vec![r#"{"nextToken":"xxxx","events":[]}"#.into()],
            FAILED,
            "TenkaCloud Simulator: cannot read the history of the execution",
        ),
        (
            task(true, json!({})),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task needs the name of a CodeBuild project in this account and Region",
        ),
        (
            project("arn:aws:codebuild:us-east-1:111111111111:project/archive"),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task needs the name of a CodeBuild project in this account and Region",
        ),
        (
            project("arn:aws:codebuild:eu-west-1:000000000000:project/archive"),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task needs the name of a CodeBuild project in this account and Region",
        ),
        (
            task(true, json!([])),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task's parameters are not an object",
        ),
        (
            json!({"Execution": EXECUTION}).to_string(),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task has no parameters",
        ),
        (
            "text".into(),
            plain,
            FAILED,
            "TenkaCloud Simulator: the task has no parameters",
        ),
    ];
    for (task, change, code, cause) in cases {
        let flow = Flow::new(&[task]);
        change(&mut lock(&flow.0));
        let (answer, calls) = told(flow).await;
        assert_eq!(
            (&answer["error"], &answer["cause"]),
            (&code.into(), &cause.into())
        );
        assert_eq!(calls, []);
    }
    // CodeBuild itself can refuse the build.
    for (refusal, code) in [
        (
            r#"{"__type":"com.amazonaws.codebuild#ResourceNotFoundException","message":"none"}"#,
            "CodeBuild.ResourceNotFoundException",
        ),
        (r#"{"message":"none"}"#, "CodeBuild.CodeBuildException"),
    ] {
        let flow = Flow::new(&[named()]);
        lock(&flow.0).refusal = refusal;
        let (answer, _) = told(flow).await;
        assert_eq!(
            (&answer["error"], &answer["cause"]),
            (&code.into(), &"none".into())
        );
    }
}

#[tokio::test(start_paused = true)]
async fn a_build_ends_with_its_execution_and_a_task_with_the_simulator() {
    for (denied, stops) in [("", true), ("codebuild:StopBuild", false)] {
        let flow = Flow::new(&[task(true, json!({"ProjectName": "archive"}))]);
        let flow = Arc::new(flow);
        (lock(&flow.0).looks, lock(&flow.0).denied) = (u32::MAX, denied);
        let bridge = open(&flow).await;
        until(&flow, |state| state.beats > 2).await;
        let looks = lock(&flow.0).calls.len();
        assert!((60..=70).contains(&looks), "{looks} looks for 3 heartbeats");
        lock(&flow.0).ended = true;
        until(&flow, |state| !state.answers.is_empty()).await;
        let stopped = lock(&flow.0).calls.iter().any(|call| call.0 == "StopBuild");
        assert_eq!(stopped, stops);
        bridge.close().await;
    }
    let flow = Arc::new(Flow::new(&[task(true, json!({"ProjectName": "archive"}))]));
    lock(&flow.0).looks = u32::MAX;
    let bridge = open(&flow).await;
    until(&flow, |state| state.calls.len() > 2).await;
    bridge.close().await;
    sleep(Duration::from_secs(600)).await;
    assert!(lock(&flow.0).answers.is_empty());
}

#[tokio::test(start_paused = true)]
async fn earlier_stacks_go_on_and_lost_answers_are_repeated() {
    // More tasks than can run at a time, and an emulator that starts later.
    let tasks = vec![task(true, json!({"ProjectName": "archive"})); PLACES + 1];
    let flow = Arc::new(Flow::new(&tasks));
    lock(&flow.0).lost = 3;
    let bridge = Bridge::new(flow.clone());
    bridge.resume();
    until(&flow, |state| state.answers.len() == PLACES + 1).await;
    let regions: Vec<_> = bridge
        .0
        .known
        .lock()
        .await
        .activities
        .keys()
        .cloned()
        .collect();
    assert_eq!(regions, ["us-east-1"]);
    bridge.close().await;
}

#[test]
fn a_long_cause_keeps_the_end_of_the_build() {
    let mut build = json!({"id": "i", "arn": "a", "projectName": "p", "buildStatus": "FAILED", "buildComplete": true, "logs": "x".repeat(32768)});
    let short = r#"{"Build":{"Arn":"a","BuildComplete":true,"BuildStatus":"FAILED","Id":"i","ProjectName":"p"}}"#;
    assert_eq!(ended(&build), Some(Answer::failure(FAILED, short)));
    build["logs"] = "kept".into();
    let whole = short.replace(r#","ProjectName""#, r#","Logs":"kept","ProjectName""#);
    assert_eq!(ended(&build), Some(Answer::failure(FAILED, whole)));
}
