//! Whether the policy of a topic lets a service publish.
use super::grants::ServiceRequest;
use crate::{
    clock::Ctx,
    emulator::Emulator,
    form::Form,
    stacks::{at, text_at, xml},
};
use anyhow::{Result, ensure};

impl Emulator {
    /// Asks the topic for its policy. `request` names the service and its source.
    pub fn topic_allows(
        &self,
        ctx: &Ctx,
        region: &str,
        topic: &str,
        request: ServiceRequest<'_>,
    ) -> Result<()> {
        let form = Form::of([
            ("Action", "GetTopicAttributes"),
            ("Version", "2010-03-31"),
            ("TopicArn", topic),
        ]);
        let (data, status) = self.query(ctx, region, "sns", &form)?;
        let request = ServiceRequest {
            action: "sns:Publish",
            resource: topic,
            ..request
        };
        let granted = xml(&data, |root| {
            let entries = at(root, "GetTopicAttributesResult>Attributes>entry");
            entries.into_iter().any(|entry| {
                text_at(entry, "key") == "Policy" && request.grants(&text_at(entry, "value"))
            })
        });
        ensure!(
            status == 200 && granted.unwrap_or_default(),
            "the policy of {topic} does not allow {} to publish",
            request.service
        );
        Ok(())
    }
}
