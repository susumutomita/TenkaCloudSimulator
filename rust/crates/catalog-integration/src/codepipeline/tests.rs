//! What the clock, the builds of AWS CodeBuild and the receiver of events do to
//! an execution. The requests themselves are compared with the Go program.
mod bay;
use super::{
    events::{Event, Events},
    job::pipeline,
    notices::{self, Notice},
    watch::{self, Desk},
};
use bay::{Bay, Tx, begin, compile, review};
use serde_json::json;
use std::sync::{Arc, Mutex};
use tenka_sim_catalog_compute::codebuild::container::course::{Course, Exported, Phase};
use time::{Duration, macros::datetime};

fn ended(status: &str, code: &str) -> Course {
    Course {
        status: status.into(),
        phases: vec![Phase {
            kind: "BUILD".into(),
            status: status.into(),
            code: code.into(),
            message: if code.is_empty() { "" } else { "exit status 3" }.into(),
            ..Phase::default()
        }],
        exported: vec![Exported {
            name: "TAG".into(),
            value: "seven".into(),
        }],
        ..Course::default()
    }
}

#[test]
fn an_approval_fails_at_its_deadline_and_the_history_lasts_a_year() {
    let bay = Bay::new(None);
    bay.pipeline("p", review());
    let start = bay.now();
    let (first, second) = (bay.start("p"), bay.start("p"));
    assert_eq!(
        bay.look(&first),
        "InProgress, Fetch Succeeded, Review InProgress"
    );
    // Nobody asks for two days longer than the seven days of an approval.
    bay.now.set(bay.now.get() + Duration::days(9));
    bay.with("p", |_, _| Ok(()));
    assert_eq!(bay.look(&first), "Failed, Fetch Succeeded, Review Failed");
    let (at, fails): (i64, String) = bay
        .db
        .query_row(
            "SELECT update_ms,json_extract(detail,'$.output.executionResult.errorDetails.message') FROM aws_codepipeline_actions WHERE status='Failed'",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(at - start, 7 * 24 * 60 * 60 * 1000);
    assert!(fails.contains("timed out"), "{fails}");
    // The next one holds the stage since now. Both leave after a year.
    assert_eq!(
        bay.look(&second),
        "InProgress, Fetch Succeeded, Review InProgress"
    );
    bay.now.set(datetime!(2027-11-06 12:00 UTC));
    bay.with("p", |_, _| Ok(()));
    assert_eq!((bay.look(&first), bay.look(&second)), Default::default());
}

#[test]
fn an_action_waits_for_its_build_and_passes_its_results_on() {
    let bay = Bay::new(None);
    bay.pipeline(
        "p",
        compile(r##"[{"name":"A","value":"#{Source.VersionId}"}]"##),
    );
    let (first, second) = (bay.start("p"), bay.start("p"));
    assert_eq!(
        bay.look(&first),
        "InProgress, Fetch Succeeded, Compile InProgress"
    );
    assert_eq!(bay.look(&second), "InProgress, Fetch Succeeded");
    assert_eq!(*bay.yard.told.lock().unwrap(), ["p hold/p/app v1 true"]);
    let site = bay.detail("Compile")["artifacts"][0]["s3location"]["key"].clone();
    let site = ("hold".into(), site.as_str().unwrap().to_owned());
    bay.shore
        .objects
        .borrow_mut()
        .insert(site.clone(), b"site".into());

    bay.now.set(bay.now.get() + Duration::minutes(1));
    bay.end_build(&ended("SUCCEEDED", ""));
    assert_eq!(
        bay.look(&first),
        "Succeeded, Fetch Succeeded, Compile Succeeded, Publish Succeeded"
    );
    let live = ("site".into(), "seven.zip".into());
    assert_eq!(bay.shore.objects.borrow()[&live], b"site");

    // The stage is free for the second execution, whose build fails.
    bay.end_build(&ended("FAILED", "COMMAND_EXECUTION_ERROR"));
    assert_eq!(bay.look(&second), "Failed, Fetch Succeeded, Compile Failed");
    let detail = bay.detail("Compile");
    assert_eq!(
        detail["output"]["executionResult"]["errorDetails"],
        json!({"code": "JobFailed", "message": "Build terminated with state: FAILED. Phase: BUILD, Code: COMMAND_EXECUTION_ERROR, Message: exit status 3"})
    );
    assert!(detail["artifacts"].is_null() && detail["output"]["outputArtifacts"].is_null());

    let third = bay.start("p");
    bay.db
        .execute("DELETE FROM aws_codebuild_builds", [])
        .unwrap();
    bay.with("p", |_, _| Ok(()));
    assert_eq!(bay.look(&third), "Failed, Fetch Succeeded, Compile Failed");
    assert_eq!(*bay.log.borrow(), [""; 0]);
}

#[test]
fn a_build_starts_only_with_the_change_that_wants_it() {
    let bay = Bay::new(None);
    bay.pipeline("p", compile(""));
    let lost = bay.scene("us-east-1", |scene| {
        let tx = bay.db.unchecked_transaction()?;
        let full = |_: Tx<'_>| Err(rusqlite::Error::ExecuteReturnedResults.into());
        scene.change(tx, full, |job| job.with("p", |row| begin(job, row)))
    });
    assert!(lost.is_err() && bay.yard.running.lock().unwrap().is_empty());
    assert_eq!(bay.yard.told.lock().unwrap()[1..], ["released"]);
    for (denied, why) in [
        (
            "codebuild:StartBuild",
            "does not allow codebuild:StartBuild on arn:aws:codebuild:us-east-1:000000000000:project/sails.",
        ),
        (
            "",
            "Error calling startBuild: The project sails does not exist.",
        ),
    ] {
        bay.shore.denied.set(denied);
        if denied.is_empty() {
            bay.db
                .execute(
                    "DELETE FROM aws_catalog_resources WHERE service='codebuild'",
                    [],
                )
                .unwrap();
        }
        assert_eq!(
            bay.look(&bay.start("p")),
            "Failed, Fetch Succeeded, Compile Failed"
        );
        let message =
            bay.detail("Compile")["output"]["executionResult"]["errorDetails"]["message"].clone();
        assert!(message.as_str().unwrap().ends_with(why), "{message}");
    }
}

/// Tells nobody at first.
#[derive(Clone, Default)]
struct Bell(Arc<Mutex<(bool, Vec<Event>)>>);
impl Events for Bell {
    fn send(&self, event: &Event) -> std::result::Result<(), String> {
        let mut heard = self.0.lock().unwrap();
        if !heard.0 {
            heard.0 = true;
            return Err("nobody listens".into());
        }
        heard.1.push(event.clone());
        Ok(())
    }
}

#[test]
fn every_change_is_told_once_in_its_order() {
    let bell = Bell::default();
    let bay = Bay::new(Some(Box::new(bell.clone())));
    bay.pipeline("p", review());
    bay.start("p");
    // An execution can leave the history before its events are sent.
    bay.db
        .execute("DELETE FROM aws_codepipeline_executions", [])
        .unwrap();
    watch::send(&bay, &bay.sources);
    assert!(bell.0.lock().unwrap().1.is_empty());
    watch::send(&bay, &bay.sources);
    watch::send(&bay, &bay.sources);
    let heard = &bell.0.lock().unwrap().1;
    let told: Vec<_> = heard
        .iter()
        .map(|event| {
            let kind = event.detail_type.split(' ').nth(1).unwrap();
            let action = event.detail["action"].as_str().unwrap_or_default();
            format!("{kind} {} {action}", event.state)
        })
        .collect();
    assert_eq!(
        told,
        [
            "Pipeline STARTED ",
            "Stage STARTED ",
            "Action STARTED Fetch",
            "Action SUCCEEDED Fetch",
            "Stage SUCCEEDED ",
            "Stage STARTED ",
            "Action STARTED Review",
        ]
    );
    let first = heard[0].json("000000000000");
    assert_eq!(first["id"].as_str().unwrap().len(), 36);
    assert_eq!(
        first["resources"][0],
        pipeline(&bay.db, &heard[0].pipeline).unwrap().unwrap().arn
    );
    assert_eq!(first["detail"]["start-time"], "2026-11-06T12:00:00.000Z");
    assert_eq!(
        heard[3].detail["output-artifacts"][0]["s3location"]["bucket"],
        "hold"
    );

    // A notification rule names some of these changes.
    let arn = &heard[0].pipeline;
    let mut wanted = json!({
        "Name": "tide-events", "DetailType": "FULL", "Resource": arn,
        "EventTypeIds": ["codepipeline-pipeline-pipeline-execution-started", "codepipeline-pipeline-manual-approval-needed"],
        "Targets": [{"TargetType": "SNS", "TargetAddress": "t"}, {"TargetType": "SNS", "TargetAddress": "t"}],
    });
    let notice = Notice {
        arn: "arn:aws:codestar-notifications:us-east-1:000000000000:notificationrule/1".into(),
        ..Notice::parse(&wanted).unwrap()
    };
    notices::prepare(&bay.db).unwrap();
    notice.save(&bay.db).unwrap();
    assert_eq!(
        notices::of_pipeline(&bay.db, arn).unwrap(),
        std::slice::from_ref(&notice)
    );
    assert_eq!(
        notices::named(&bay.db, "us-east-1", "tide-events")
            .unwrap()
            .len(),
        1
    );
    let rule: String = bay
        .db
        .query_row("SELECT rule FROM aws_pipeline_notices", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert!(rule.ends_with(r#""Topics":["t"],"Tags":null}"#), "{rule}");
    let told = heard.iter().filter(|event| notice.wants(event));
    let told: Vec<_> = told
        .map(|event| notice.message(event, "000000000000").unwrap())
        .collect();
    assert_eq!(told.len(), 2);
    assert!(
        told[0].starts_with(r#"{"account":"000000000000","additionalAttributes":{},"detail":{"#)
    );
    for (property, value) in [
        ("Name", json!("a b")),
        ("DetailType", json!("ALL")),
        ("Status", json!("ON")),
        (
            "EventTypeIds",
            json!(["codebuild-project-build-state-failed"]),
        ),
        ("Targets", json!([{"TargetType": "AWSChatbotSlack"}])),
        ("Targets", json!(vec![json!({"TargetType": "SNS"}); 11])),
    ] {
        let before = std::mem::replace(&mut wanted[property], value);
        assert_eq!(Notice::parse(&wanted).unwrap_err().0, property);
        wanted[property] = before;
    }
}
