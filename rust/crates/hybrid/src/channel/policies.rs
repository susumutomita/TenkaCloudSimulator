//! The policies of the topic and of the queue. They keep everybody but the emulator's
//! CloudFormation from sending a request, and everybody but this simulator from
//! reading one.
use serde_json::{Value, json};

fn document(statements: Value) -> String {
    json!({"Version": "2012-10-17", "Statement": statements}).to_string()
}

fn others(operator: &str) -> Value {
    json!({"ArnNotEquals": {"aws:PrincipalArn": operator}})
}

/// CloudFormation sends without asking the policy of the topic. A call that it makes
/// for somebody names it in aws:CalledVia.
pub fn topic_policy(topic: &str, operator: &str) -> String {
    document(json!([
        {"Sid": "OnlyCloudFormationPublishes", "Effect": "Deny", "Principal": "*",
            "Action": "sns:Publish", "Resource": topic,
            "Condition": {"Null": {"aws:CalledVia": "true"}}},
        {"Sid": "OnlyTheOperatorManages", "Effect": "Deny", "Principal": "*", "Resource": topic,
            "Condition": others(operator),
            "Action": ["sns:SetTopicAttributes", "sns:AddPermission", "sns:RemovePermission",
                "sns:DeleteTopic", "sns:Subscribe"]},
    ]))
}

pub fn queue_policy(topic: &str, queue: &str, operator: &str) -> String {
    document(json!([
        {"Effect": "Allow", "Principal": {"Service": "sns.amazonaws.com"},
            "Action": "sqs:SendMessage", "Resource": queue,
            "Condition": {"ArnEquals": {"aws:SourceArn": topic}}},
        {"Effect": "Deny", "Principal": "*", "Action": "sqs:SendMessage", "Resource": queue,
            "Condition": {"ArnNotEquals": {"aws:SourceArn": topic}}},
        {"Effect": "Deny", "Principal": "*", "NotAction": "sqs:SendMessage", "Resource": queue,
            "Condition": others(operator)},
    ]))
}
