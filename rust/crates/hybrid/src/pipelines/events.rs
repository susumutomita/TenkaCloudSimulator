//! The events of pipelines for the rules on the default bus of the emulator and for
//! the notification rules of its stacks. The emulator accepts no event of an AWS
//! service from outside. So this simulator asks it for the rules that match, and
//! calls their targets in the name of the service.
use crate::{
    clock::Ctx,
    emulator::{Call, Emulator},
    form::Form,
    roles::grants::{LOCAL_ACCOUNT, ServiceRequest},
    stacks::{at, text_at, xml},
    start::Start,
};
use anyhow::{Result, bail, ensure};
use http::Method;
use serde_json::{Value, json};
use std::{sync::Arc, time::Duration};
use tenka_sim_catalog_integration::codepipeline::{
    events::{Event, Events},
    notices::{Notice, SERVICE},
};
use tokio::sync::watch;

const MEDIA: &str = "application/x-amz-json-1.1";
const EVENTS: &str = "events.amazonaws.com";
const SNS: &str = "2010-03-31";
/// The longest time for one event.
const WAIT: Duration = Duration::from_secs(5 * 60);

/// The notification rules of a pipeline, by its ARN.
pub type Notices = Box<dyn Fn(&str) -> Result<Vec<Notice>, String> + Send + Sync>;

pub struct Telegraph {
    emulator: Arc<Emulator>,
    notices: Notices,
    stop: watch::Receiver<bool>,
}

/// What a rule sends to one of its targets, or why it sends nothing.
#[derive(Debug, PartialEq)]
enum Parcel<'a> {
    Function(&'a str, String),
    Topic(&'a str, String),
}

/// A retry policy and a queue for failures matter only after a failure.
const KNOWN: [&str; 5] = ["Id", "Arn", "Input", "RetryPolicy", "DeadLetterConfig"];

fn parcel<'a>(region: &str, target: &'a Value, event: &str) -> Result<Parcel<'a>, String> {
    const INVALID: &str = "the AWS Emulator returned an invalid target";
    let fields = target.as_object().ok_or(INVALID)?;
    let text = |name: &str| match &target[name] {
        Value::Null => Ok(""),
        Value::String(text) => Ok(text.as_str()),
        _ => Err(INVALID),
    };
    let (id, arn, input) = (text("Id")?, text("Arn")?, text("Input")?);
    if let Some(name) = fields.keys().find(|name| !KNOWN.contains(&name.as_str())) {
        return Err(format!(
            "the target {id} has {name}, which the simulator does not evaluate for this event"
        ));
    }
    let body = if input.is_empty() { event } else { input }.to_owned();
    let parts: Vec<_> = arn.split(':').collect();
    match parts[..] {
        [_, _, "lambda", place, _, "function", _, ..] if place == region => {
            Ok(Parcel::Function(arn, body))
        }
        [_, _, "sns", place, _, _] if place == region => Ok(Parcel::Topic(arn, body)),
        _ => Err(format!(
            "the simulator sends such an event to Lambda functions and SNS topics only, not to {arn}"
        )),
    }
}

impl Telegraph {
    /// Whether this simulator has the pipelines and the emulator the bus.
    pub fn wanted(start: &Start) -> bool {
        start.routes.owned("codepipeline") && start.routes.delegated("events")
    }

    pub fn new(start: &Start, notices: Notices) -> Self {
        Self {
            emulator: start.emulator.clone(),
            notices,
            stop: start.stop.clone(),
        }
    }

    fn ask(&self, ctx: &Ctx, region: &str, operation: &str, input: &Value) -> Result<Value> {
        let target = format!("AWSEvents.{operation}");
        self.emulator
            .json(ctx, region, "events", MEDIA, &target, input)
    }

    /// Gives each item that `operation` lists to `take`. The next page is read after the
    /// work with this one.
    fn each(
        &self,
        ctx: &Ctx,
        region: &str,
        (operation, list): (&str, &str),
        mut input: Value,
        take: &mut dyn FnMut(&Value) -> Result<()>,
    ) -> Result<()> {
        loop {
            let mut page = self.ask(ctx, region, operation, &input)?;
            page[list]
                .as_array()
                .into_iter()
                .flatten()
                .try_for_each(&mut *take)?;
            match page["NextToken"].take() {
                Value::String(token) if !token.is_empty() => input["NextToken"] = token.into(),
                _ => return Ok(()),
            }
        }
    }

    /// Calls the targets of every rule that matches. It fails only if the rules cannot
    /// be read.
    fn to_rules(&self, ctx: &Ctx, event: &Event) -> Result<()> {
        let region = &event.region;
        let body = event.text(LOCAL_ACCOUNT);
        let body = body.map_err(|error| anyhow::Error::msg(format!("{error:?}")))?;
        let rules = ("ListRules", "Rules");
        self.each(ctx, region, rules, json!({}), &mut |rule| {
            let text = |name: &str| rule[name].as_str().unwrap_or_default();
            let pattern = text("EventPattern");
            if !text("State").starts_with("ENABLED") || pattern.is_empty() {
                return Ok(());
            }
            let test = json!({"EventPattern": pattern, "Event": body});
            if self.ask(ctx, region, "TestEventPattern", &test)?["Result"] != true {
                return Ok(());
            }
            let question = json!({"Rule": text("Name")});
            let targets = ("ListTargetsByRule", "Targets");
            self.each(ctx, region, targets, question, &mut |target| {
                let source = text("Arn");
                if let Err(error) = self.to_target(ctx, region, source, target, &body) {
                    lost("A rule", source, event, &error);
                }
                Ok(())
            })
        })
    }

    /// Calls a target as EventBridge, whose resource policy must let the rule in.
    fn to_target(
        &self,
        ctx: &Ctx,
        region: &str,
        source: &str,
        target: &Value,
        body: &str,
    ) -> Result<()> {
        let request = ServiceRequest {
            service: EVENTS,
            source,
            ..ServiceRequest::default()
        };
        match parcel(region, target, body).map_err(anyhow::Error::msg)? {
            Parcel::Function(arn, body) => self.to_function(ctx, region, arn, request, body),
            Parcel::Topic(arn, body) => self.to_topic(ctx, region, arn, request, &body),
        }
    }

    fn to_function(
        &self,
        ctx: &Ctx,
        region: &str,
        function: &str,
        request: ServiceRequest<'_>,
        body: String,
    ) -> Result<()> {
        let parts: Vec<_> = function.split(':').collect();
        let path = format!("/2015-03-31/functions/{}", parts[6]);
        let mut query = Form::default();
        if let [_, _, _, _, _, _, _, qualifier] = parts[..] {
            query.set("Qualifier", qualifier);
        }
        let place = format!("{path}/policy");
        let (data, status) = self.emulator.rest(
            ctx,
            region,
            "lambda",
            Method::GET,
            &place,
            query.clone(),
            None,
        )?;
        let answer: Value = serde_json::from_slice(&data).unwrap_or_default();
        let request = ServiceRequest {
            action: "lambda:InvokeFunction",
            resource: function,
            ..request
        };
        ensure!(
            status == 200 && request.grants(answer["Policy"].as_str().unwrap_or_default()),
            "the policy of {function} does not allow {} to invoke it",
            request.service
        );
        let place = format!("{path}/invocations");
        let call = Call::new(region, "lambda", Method::POST, &place)
            .query(query)
            .header("content-type", "application/json")
            .header("x-amz-invocation-type", "Event")
            .body(body);
        let (_, status) = self.emulator.call(ctx, call)?;
        ensure!(
            status == 202,
            "the AWS Emulator refused to invoke {function}: {status}"
        );
        Ok(())
    }

    /// Asks a topic for its policy.
    fn admitted(
        &self,
        ctx: &Ctx,
        region: &str,
        topic: &str,
        request: ServiceRequest<'_>,
    ) -> Result<()> {
        let form = Form::of([
            ("Action", "GetTopicAttributes"),
            ("Version", SNS),
            ("TopicArn", topic),
        ]);
        let (data, status) = self.emulator.query(ctx, region, "sns", &form)?;
        let request = ServiceRequest {
            action: "sns:Publish",
            resource: topic,
            ..request
        };
        let allowed = status == 200
            && xml(&data, |root| {
                at(root, "GetTopicAttributesResult>Attributes>entry")
                    .into_iter()
                    .any(|entry| {
                        text_at(entry, "key") == "Policy"
                            && request.grants(&text_at(entry, "value"))
                    })
            })
            .unwrap_or_default();
        if !allowed {
            bail!(
                "the policy of {topic} does not allow {} to publish",
                request.service
            );
        }
        Ok(())
    }

    fn to_topic(
        &self,
        ctx: &Ctx,
        region: &str,
        topic: &str,
        request: ServiceRequest<'_>,
        body: &str,
    ) -> Result<()> {
        self.admitted(ctx, region, topic, request)?;
        let form = Form::of([
            ("Action", "Publish"),
            ("Version", SNS),
            ("TopicArn", topic),
            ("Message", body),
        ]);
        let (_, status) = self.emulator.query(ctx, region, "sns", &form)?;
        ensure!(
            status == 200,
            "the AWS Emulator refused to publish on {topic}: {status}"
        );
        Ok(())
    }

    /// Publishes an event on the topics of the notification rules of its pipeline.
    fn to_notices(&self, ctx: &Ctx, event: &Event) -> Result<(), String> {
        for notice in (self.notices)(&event.pipeline)? {
            if !notice.wants(event) {
                continue;
            }
            let message = notice
                .message(event, LOCAL_ACCOUNT)
                .map_err(|error| format!("{error:?}"))?;
            let request = ServiceRequest {
                service: SERVICE,
                source: &notice.arn,
                ..ServiceRequest::default()
            };
            for topic in notice.rule.topics.iter().flatten() {
                if let Err(error) = self.to_topic(ctx, &event.region, topic, request, &message) {
                    lost("A notification rule", &notice.arn, event, &error);
                }
            }
        }
        Ok(())
    }
}

fn lost(who: &str, rule: &str, event: &Event, error: &anyhow::Error) {
    crate::say(format_args!(
        "{who} did not deliver an event of a pipeline. rule: {rule}, pipeline: {}, state: {}, error: {error}",
        event.pipeline, event.state
    ));
}

impl Events for Telegraph {
    fn send(&self, event: &Event) -> Result<(), String> {
        let ctx = Ctx::lasting(WAIT).stopped_by(self.stop.clone());
        let rules = self.to_rules(&ctx, event).map_err(|e| e.to_string());
        let notices = self.to_notices(&ctx, event);
        match (rules, notices) {
            (Ok(()), Ok(())) => Ok(()),
            (Err(one), Err(other)) => Err(format!("{one}\n{other}")),
            (Err(one), _) | (_, Err(one)) => Err(one),
        }
    }
}

#[test]
fn a_target_gets_the_event_or_its_own_input() {
    let region = "us-east-1";
    let function = "arn:aws:lambda:us-east-1:000000000000:function:tell";
    let plain = json!({"Id": "1", "Arn": function, "RetryPolicy": {}});
    assert_eq!(
        parcel(region, &plain, "event"),
        Ok(Parcel::Function(function, "event".into()))
    );
    let topic = "arn:aws:sns:us-east-1:000000000000:news";
    let fixed = json!({"Id": "1", "Arn": topic, "Input": "{}"});
    assert_eq!(
        parcel(region, &fixed, "event"),
        Ok(Parcel::Topic(topic, "{}".into()))
    );
    let changed = json!({"Id": "1", "Arn": topic, "InputPath": "$.detail"});
    assert!(
        parcel(region, &changed, "event")
            .unwrap_err()
            .contains("InputPath")
    );
    for arn in [
        "arn:aws:sqs:us-east-1:000000000000:queue",
        "arn:aws:sns:eu-west-1:000000000000:news",
    ] {
        assert!(parcel(region, &json!({"Id": "1", "Arn": arn}), "event").is_err());
    }
}
