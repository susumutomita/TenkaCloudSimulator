//! The topic and the queue that carry the requests, and when Tenka needs them.
use super::{
    Channel, HIDDEN, NAME,
    asks::MISSING,
    policies::{queue_policy, topic_policy},
};
use crate::{
    clock::Ctx,
    failure::EmulatorFailure,
    form::Form,
    provision,
    roles::read,
    stacks::{at, question, text_at, xml},
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use serde_json::{Value, json};
use std::{collections::BTreeSet, sync::Arc, time::Duration};

const CALL: Duration = Duration::from_secs(20); // for one call to the queue
const JSON: &str = "application/x-amz-json-1.0";
const UNPREPARED: &str = "cannot prepare the provisioning queue in the AWS Emulator";

fn sns(action: &str, pairs: &[(&str, &str)]) -> Form {
    let mut form = Form::of([("Action", action), ("Version", "2010-03-31")]);
    for (name, value) in pairs {
        form.set(*name, *value);
    }
    form
}

impl Channel {
    pub(super) fn sqs(
        &self,
        ctx: &Ctx,
        region: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value> {
        let target = format!("AmazonSQS.{operation}");
        self.emulator
            .json(&ctx.within(CALL), region, "sqs", JSON, &target, input)
    }

    /// Gets ready for the requests that a call to CloudFormation can cause. It is the
    /// last step before the call. A call that Tenka refuses needs no queue, and a stack
    /// waits for its resources even if the answer to the call gets lost. `template` is
    /// the one that the call brings, or empty.
    pub fn expect(
        self: &Arc<Self>,
        ctx: &Ctx,
        region: &str,
        form: &Form,
        template: &[u8],
    ) -> Result<()> {
        ctx.check()?;
        let needed = match form.get("Action") {
            "CreateStack" => provision::asks_tenka(template),
            "UpdateStack"
            | "DeleteStack"
            | "RollbackStack"
            | "CancelUpdateStack"
            | "ContinueUpdateRollback"
            | "ExecuteChangeSet" => {
                self.affected(ctx, region, form)? || provision::asks_tenka(template)
            }
            action => {
                if action.starts_with("Describe") || action.starts_with("List") {
                    self.drain(region);
                }
                false
            }
        };
        if needed {
            self.open(ctx, region)?;
        }
        Ok(())
    }

    /// Whether the change of a stack that exists can cause a request: for a resource
    /// that the stack has now, or that the change set brings. The templates name every
    /// resource only while the stack is at rest. An update that has failed or still runs
    /// can have left one that is in no template and in no list. So in any other state
    /// the answer is yes, also for a stack without such a resource.
    fn affected(&self, ctx: &Ctx, region: &str, form: &Form) -> Result<bool> {
        let (mut stack, change) = (
            form.get("StackName").to_owned(),
            form.get("ChangeSetName").to_owned(),
        );
        if stack.is_empty() && !change.is_empty() {
            // The ARN of a change set does not name the stack.
            let named = self.describe(
                ctx,
                region,
                "DescribeChangeSet",
                "",
                &[("ChangeSetName", &change)],
                |root| Some(text_at(root, "DescribeChangeSetResult>StackId")),
            );
            stack = match named {
                Err(MISSING) => return Ok(false),
                Ok(name) if !name.is_empty() => name,
                _ => bail!("cannot read the stack of the change set in the AWS Emulator"),
            };
        }
        let status = match self.describe(ctx, region, "DescribeStacks", &stack, &[], |root| {
            Some(text_at(
                root,
                "DescribeStacksResult>Stacks>member>StackStatus",
            ))
        }) {
            Err(MISSING) => return Ok(false),
            Ok(status) if !status.is_empty() => status,
            _ => bail!("cannot read the status of the stack in the AWS Emulator"),
        };
        if !status.ends_with("_COMPLETE") && status != "REVIEW_IN_PROGRESS" {
            return Ok(true);
        }
        let changes = [(!change.is_empty()).then_some(""), Some(&*change)];
        for change in changes.into_iter().flatten() {
            // This stage exists even if the emulator cannot process the template.
            let mut question = question("GetTemplate", &stack);
            question.set("TemplateStage", "Original");
            if !change.is_empty() {
                question.set("ChangeSetName", change);
            }
            let template = self.emulator.present_template(ctx, region, &question)?;
            if provision::asks_tenka(&template.unwrap_or_default()) {
                return Ok(true);
            }
        }
        Ok(false)
    }

    /// Restarts the worker for a region that already has a queue. Without one, no
    /// request waits there for this simulator.
    fn resume(self: &Arc<Self>, region: &str) -> Result<()> {
        let ctx = &self.ctx;
        let queue = match self.sqs(ctx, region, "GetQueueUrl", &json!({"QueueName": NAME})) {
            Err(error)
                if EmulatorFailure::of(&error).is_some_and(|f| f.code == "QueueDoesNotExist") =>
            {
                return Ok(());
            }
            queue => queue?,
        };
        let address = queue["QueueUrl"].as_str().unwrap_or_default();
        ensure!(
            address.ends_with(&format!("/{NAME}")),
            "cannot look for the provisioning queue in the AWS Emulator"
        );
        self.open(ctx, region)
    }

    /// Resumes the worker of a region in the background when a client first asks about
    /// stacks there. One of them can have begun to change before this process started,
    /// even if the policy now gives no type to Tenka. Its messages wait in the queue.
    pub fn drain(self: &Arc<Self>, region: &str) {
        let mut state = self.state();
        if self.ctx.ended()
            || state.serving.contains(region)
            || !state.looked.insert(region.to_owned())
        {
            return;
        }
        let (channel, place) = (self.clone(), region.to_owned());
        let started = self.crew.start("provision-drain", move || {
            let mut wait = Duration::from_secs(1);
            while channel.resume(&place).is_err() && channel.ctx.pause(wait).is_ok() {
                wait = (2 * wait).min(Duration::from_secs(30));
            }
        });
        if !started {
            state.looked.remove(region);
        }
    }

    /// Creates or finds the topic, queue and subscription, and starts the region's
    /// worker if it does not run yet. Every step is idempotent, and each change repeats
    /// them all: somebody can have deleted a part since the last one.
    pub fn open(self: &Arc<Self>, ctx: &Ctx, region: &str) -> Result<()> {
        let _place = self.opening.write(ctx)?;
        let ask = |form: Form| {
            let answer = self.emulator.query(ctx, region, "sns", &form).ok();
            let good = answer.filter(|(_, status)| *status == 200);
            good.map(|(data, _)| data).context(UNPREPARED)
        };
        let topic = xml(&ask(sns("CreateTopic", &[("Name", NAME)]))?, |root| {
            text_at(root, "CreateTopicResult>TopicArn")
        })
        .ok()
        .filter(|topic| topic.ends_with(&format!(":{NAME}")))
        .context(UNPREPARED)?;
        let queue = topic.replacen(":sns:", ":sqs:", 1);
        let operator = read::operator(&self.emulator, ctx, region)?;
        let made = self
            .sqs(ctx, region, "CreateQueue", &json!({"QueueName": NAME}))
            .map_err(|_| anyhow!(UNPREPARED))?;
        let address = made["QueueUrl"].as_str().unwrap_or_default();
        ensure!(!address.is_empty(), UNPREPARED);
        let hidden = HIDDEN.as_secs().to_string();
        let attributes = json!({"QueueUrl": address, "Attributes": {
            "Policy": queue_policy(&topic, &queue, &operator), "VisibilityTimeout": hidden}});
        self.sqs(ctx, region, "SetQueueAttributes", &attributes)
            .map_err(|_| anyhow!(UNPREPARED))?;
        ask(sns(
            "SetTopicAttributes",
            &[
                ("TopicArn", &topic),
                ("AttributeName", "Policy"),
                ("AttributeValue", &topic_policy(&topic, &operator)),
            ],
        ))?;
        ask(sns(
            "Subscribe",
            &[
                ("TopicArn", &topic),
                ("Protocol", "sqs"),
                ("Endpoint", &queue),
                ("Attributes.entry.1.key", "RawMessageDelivery"),
                ("Attributes.entry.1.value", "true"),
            ],
        ))?;
        self.delivers(ctx, region, &topic, &queue)?;
        let mut state = self.state();
        self.ctx.check()?; // The end waits only for the threads that it knows.
        if state.serving.contains(region) {
            return Ok(());
        }
        let (channel, place, address) = (self.clone(), region.to_owned(), address.to_owned());
        ensure!(
            self.crew
                .start("provision-queue", move || channel.serve(&place, &address)),
            UNPREPARED
        );
        state.serving.insert(region.to_owned());
        Ok(())
    }

    /// Returns if every message of the topic reaches the queue as it was sent, and
    /// reaches nobody else. The emulator may list a new subscription late.
    fn delivers(&self, ctx: &Ctx, region: &str, topic: &str, queue: &str) -> Result<()> {
        self.poll(ctx, |ctx| {
            let Some(subscription) = self.only_subscription(ctx, region, topic, queue)? else {
                return Ok(Err(anyhow!("the SNS topic {NAME} has a subscription that TenkaCloud Simulator did not create. Delete it, then try again"))); // Another attempt would find it again.
            };
            let form = sns("GetSubscriptionAttributes", &[("SubscriptionArn", &subscription)]);
            let (data, status) = self.emulator.query(ctx, region, "sns", &form).unwrap_or_default();
            let attributes = xml(&data, |root| {
                let entries = at(root, "GetSubscriptionAttributesResult>Attributes>entry");
                let pairs = entries.into_iter().map(|entry| (text_at(entry, "key"), text_at(entry, "value")));
                pairs.collect::<Vec<_>>()
            });
            let Some(attributes) = attributes.ok().filter(|_| status == 200) else {
                bail!("cannot read the subscription of the provisioning queue in the AWS Emulator");
            };
            let stated = |name: &str| attributes.iter().rev().find(|(key, _)| key == name).map(|(_, value)| value.as_str());
            if stated("RawMessageDelivery") != Some("true") {
                bail!("the subscription of the SQS queue {NAME} does not have raw message delivery. Delete it, then try again");
            }
            if stated("FilterPolicy").is_some_and(|filter| filter != "{}") {
                bail!("the subscription of the SQS queue {NAME} has a filter policy, which can hold requests back. Delete it, then try again");
            }
            Ok(Ok(()))
        })?
    }

    /// The ARN of the queue's subscription, or nothing if somebody else subscribed to
    /// the topic before it had its policy. That subscriber could read every request and
    /// answer it.
    fn only_subscription(
        &self,
        ctx: &Ctx,
        region: &str,
        topic: &str,
        queue: &str,
    ) -> Result<Option<String>> {
        let mut own = String::new();
        let mut form = sns("ListSubscriptionsByTopic", &[("TopicArn", topic)]);
        let mut seen = BTreeSet::new();
        loop {
            let (data, status) = self
                .emulator
                .query(ctx, region, "sns", &form)
                .unwrap_or_default();
            let page = xml(&data, |root| {
                let result = at(root, "ListSubscriptionsByTopicResult").pop()?;
                let rows = at(result, "Subscriptions>member").into_iter().map(|row| {
                    let text = |name: &str| text_at(row, name);
                    (text("Protocol"), text("Endpoint"), text("SubscriptionArn"))
                });
                Some((rows.collect::<Vec<_>>(), text_at(result, "NextToken")))
            });
            let (rows, next) = page.ok().flatten().filter(|_| status == 200).context(
                "cannot read the subscriptions of the provisioning topic in the AWS Emulator",
            )?;
            for (protocol, endpoint, arn) in rows {
                if protocol != "sqs" || endpoint != queue {
                    return Ok(None);
                }
                // An unconfirmed subscription has a text in place of an ARN.
                if arn.starts_with(&format!("{topic}:")) {
                    own = arn;
                }
            }
            if next.is_empty() {
                ensure!(
                    !own.is_empty(),
                    "the AWS Emulator lists no subscription of the provisioning queue"
                );
                return Ok(Some(own));
            }
            form.set("NextToken", next.clone());
            ensure!(
                seen.insert(next),
                "the AWS Emulator lists the subscriptions of the provisioning topic without an end"
            );
        }
    }
}
