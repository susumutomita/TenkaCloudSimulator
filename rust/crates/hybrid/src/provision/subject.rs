//! What the conditions of a policy can ask about the resources of a template.
use super::{
    error::{Error, Result},
    senders::{HIDDEN_ROLES, asks, listed},
    tags::{Tags, is_dynamic},
    template::Template,
    types::*,
    value::{
        Fields, Pattern, attribute_of, is, is_computed, is_null, members_call, pattern, string,
    },
    values::Values,
};
use std::{collections::BTreeMap, slice, sync::LazyLock};
use tenka_sim_rules::cfn::{Object, Value};

/// What the conditions of a policy can ask about a resource of a template before the
/// resource exists.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Subject {
    pub id: String,
    pub kind: String,
    /// The tags that the resource gets, with those of its stack.
    pub tags: Tags,
    /// The resources whose tags count for this one because it has none itself, such as
    /// the user pool of a client. There are none if the template does not show all of
    /// them.
    pub parents: Vec<String>,
    /// The service that gets a role from this resource. It is `UNKNOWN_SERVICE` if
    /// Tenka does not know the service, and empty without a role.
    pub passed_to: String,
    /// A service that gets requests to read a resource that can belong to anybody, such
    /// as the value of a secret or a key for encryption. Only a subject that is no
    /// resource of the template has it.
    pub reads: String,
    /// The services that get requests from the service of this resource, in the name of
    /// the role, about resources that the template does not show.
    pub asks: Vec<String>,
    /// The service can send requests to another Region.
    pub elsewhere: bool,
    /// The operations whose requests are also about a resource that the template does
    /// not show.
    pub further: Vec<String>,
    /// Where the ARN of a WAF resource starts to differ from that of another one, up to
    /// the ID that only WAF knows, for example `global/webacl/gate/`. It is empty for
    /// any other resource, and if the template does not show the name.
    pub path: String,
}

/// Stands for a service that Tenka cannot name.
pub const UNKNOWN_SERVICE: &str = "unknown";

/// The property with the tags of a type that has some, and those of its stack. For any
/// other type, nobody knows whether it can have some, even if it states them.
fn tag_property(kind: &str) -> Option<&'static str> {
    Some(match kind {
        "AWS::Cognito::IdentityPool" => "IdentityPoolTags",
        "AWS::Cognito::UserPool" => "UserPoolTags",
        "AWS::Route53::HostedZone" => "HostedZoneTags",
        "AWS::S3Files::FileSystem" => "FileSystemTags",
        "AWS::CloudWatch::Alarm"
        | "AWS::CloudWatch::CompositeAlarm"
        | "AWS::DynamoDB::Table"
        | "AWS::ECR::Repository"
        | "AWS::Events::EventBus"
        | "AWS::KMS::Key"
        | "AWS::Logs::LogGroup"
        | "AWS::S3Files::AccessPoint"
        | "AWS::SNS::Topic"
        | "AWS::SQS::Queue"
        | "AWS::SSM::Parameter"
        | "AWS::SecretsManager::Secret"
        | "AWS::Shield::Protection"
        | "AWS::StepFunctions::Activity"
        | "AWS::StepFunctions::StateMachine" => "Tags",
        _ => return None,
    })
}

/// For types without tags, which property names the resources that they belong to, and
/// the type of those. Any other reference does not count: a client in a foreign user
/// pool can name an identity provider of the stack.
fn owner(kind: &str) -> Option<(&'static str, &'static str)> {
    Some(match kind {
        "AWS::Cognito::UserPoolClient"
        | "AWS::Cognito::UserPoolDomain"
        | "AWS::Cognito::UserPoolGroup"
        | "AWS::Cognito::UserPoolIdentityProvider"
        | "AWS::Cognito::UserPoolResourceServer"
        | "AWS::Cognito::UserPoolUser"
        | "AWS::Cognito::UserPoolUserToGroupAttachment" => ("UserPoolId", POOL),
        "AWS::Logs::LogStream" | "AWS::Logs::MetricFilter" | "AWS::Logs::SubscriptionFilter" => {
            ("LogGroupName", "AWS::Logs::LogGroup")
        }
        "AWS::SNS::Subscription" | "AWS::SNS::TopicInlinePolicy" => ("TopicArn", "AWS::SNS::Topic"),
        "AWS::SNS::TopicPolicy" => ("Topics", "AWS::SNS::Topic"),
        "AWS::SQS::QueueInlinePolicy" => ("Queue", "AWS::SQS::Queue"),
        "AWS::SQS::QueuePolicy" => ("Queues", "AWS::SQS::Queue"),
        "AWS::SecretsManager::ResourcePolicy" => ("SecretId", "AWS::SecretsManager::Secret"),
        _ => return None,
    })
}

/// The service that a type passes a role to.
fn role_taker(kind: &str) -> &'static str {
    match kind {
        "AWS::ApiGateway::Account" => "apigateway.amazonaws.com",
        "AWS::CodeBuild::Project" => "codebuild.amazonaws.com",
        "AWS::Cognito::UserPool" => "cognito-idp.amazonaws.com",
        "AWS::EC2::Instance" => "ec2.amazonaws.com",
        "AWS::ECS::TaskDefinition" => "ecs-tasks.amazonaws.com",
        "AWS::Events::Rule" => "events.amazonaws.com",
        "AWS::Lambda::Function" => "lambda.amazonaws.com",
        "AWS::Pipes::Pipe" => "pipes.amazonaws.com",
        "AWS::Scheduler::Schedule" => "scheduler.amazonaws.com",
        "AWS::StepFunctions::StateMachine" => "states.amazonaws.com",
        _ => UNKNOWN_SERVICE,
    }
}

/// Where the ARN of a WAF resource starts.
fn web_path(values: &Values, kind: &str, properties: &Value) -> Option<String> {
    let set = match kind {
        WEB_ACL => "webacl",
        _ if kind == WAF[0] => "ipset",
        _ if kind == WAF[1] => "regexpatternset",
        _ if kind == WAF[2] => "rulegroup",
        _ => return None,
    };
    let name = values.text(properties.at("Name"))?;
    let place = match values.text(properties.at("Scope"))?.as_str() {
        "CLOUDFRONT" => "global",
        "REGIONAL" => "regional",
        _ => return None,
    };
    Some(format!("{place}/{set}/{name}/"))
}

impl Template {
    /// Describes the resources that a stack has with this template. `values` are those
    /// of the request, and `tags` those of the stack.
    pub fn subjects(
        &self,
        values: &Values,
        stack: &str,
        tags: &BTreeMap<String, String>,
    ) -> Result<Vec<Subject>> {
        if self.nested()
            || !is_null(self.document.at("Transform"))
            || members_call(&self.document, "Fn::Transform")
        {
            return Err(Error::Opaque);
        }
        let mut subjects = Vec::new();
        for (id, resource) in self.resources() {
            let condition = string(resource.at("Condition"));
            if condition.and_then(|name| values.condition(name)) == Some(false) {
                continue;
            }
            let kind = resource.at("Type").text();
            let properties = resource.at("Properties");
            let mut subject = Subject {
                id: id.clone(),
                kind: kind.into(),
                passed_to: passed_to(kind, properties.fields()).into(),
                asks: asks(kind, properties.fields()),
                elsewhere: values.any_elsewhere(properties.fields()),
                parents: values.parents(kind, properties),
                path: web_path(values, kind, properties).unwrap_or_default(),
                ..Subject::default()
            };
            if kind == "AWS::Logs::SubscriptionFilter"
                && values.is_log_destination(properties.at("DestinationArn"))
            {
                subject.further.push("PutSubscriptionFilter".into());
            }
            if let Some(property) = tag_property(kind) {
                subject.tags = values.tags(properties.at(property));
            }
            if subject.tags.complete {
                subject.tags.inherit(stack, id, tags);
            }
            subjects.push(subject);
        }
        subjects.extend(values.reads(tags).into_iter().map(|service| Subject {
            reads: service.into(),
            ..Subject::default()
        }));
        Ok(subjects)
    }
}

/// A property that names a Region. A colon is in the condition key of a policy. A
/// regional certificate or domain is no Region.
static REGION_PROPERTY: Pattern =
    LazyLock::new(|| pattern(r"^(?i:[^:]*region)([^:a]|a[^:l]|$)[^:]*$"));

static REGION_NAME: Pattern = LazyLock::new(|| pattern(r"^[a-z]+(-[a-z]+)+-[0-9]+$"));

/// A text with nothing but one resource or its attribute.
static ONLY_RESOURCE: Pattern =
    LazyLock::new(|| pattern(r"^\$\{([A-Za-z0-9]+)(\.[A-Za-z0-9.]+)?\}$"));

impl Values {
    pub(super) fn parents(&self, kind: &str, properties: &Value) -> Vec<String> {
        owner(kind).map_or_else(Vec::new, |(property, owner)| {
            self.resources(properties.at(property), owner)
        })
    }

    fn any_elsewhere(&self, members: &Object) -> bool {
        members
            .iter()
            .any(|(name, item)| self.is_elsewhere(item, REGION_PROPERTY.is_match(name)))
    }

    /// A property with another Region than that of the stack, or with one that nobody
    /// can read. `named` is true for the value of such a property.
    fn is_elsewhere(&self, value: &Value, named: bool) -> bool {
        let settled = self.settle(value);
        let stated = settled.as_ref().is_none_or(|settled| settled.stated);
        let value = settled.map_or(value, |settled| settled.value);
        match value {
            Value::Array(items) => return items.iter().any(|item| self.is_elsewhere(item, named)),
            Value::Object(members) if !named || !is_computed(value) => {
                return self.any_elsewhere(members);
            }
            _ => {}
        }
        named
            && stated
            && self.text(value).is_none_or(|text| {
                is_dynamic(&text) || REGION_NAME.is_match(&text) && text != self.region
            })
    }

    /// A value that can be a destination of CloudWatch Logs. Such a one can be in
    /// another account, and has tags of its own.
    fn is_log_destination(&self, value: &Value) -> bool {
        let others = [
            "AWS::Kinesis::Stream",
            "AWS::KinesisFirehose::DeliveryStream",
            "AWS::Lambda::Alias",
            "AWS::Lambda::Function",
            "AWS::Lambda::Version",
        ];
        others
            .iter()
            .all(|kind| self.resources(value, kind).is_empty())
            && self
                .text(value)
                .is_none_or(|text| is_dynamic(&text) || text.contains(":logs:"))
    }

    /// The resources of a type that a property names, or none if it can name anything
    /// else.
    pub(super) fn resources(&self, value: &Value, kind: &str) -> Vec<String> {
        let Some(settled) = self.settle(value) else {
            return Vec::new();
        };
        let list = match settled.value {
            Value::Array(items) => items.as_slice(),
            value => slice::from_ref(value),
        };
        let mut found = Vec::new();
        for item in list {
            let name = self.settle(item).and_then(|item| named(item.value));
            match name.filter(|name| is(self.resource(name).at("Type"), kind)) {
                Some(name) if found.contains(&name) => {}
                Some(name) => found.push(name),
                None => return Vec::new(),
            }
        }
        found
    }
}

/// The resource that a call names.
fn named(value: &Value) -> Option<String> {
    let call = value.object().filter(|call| call.len() == 1)?;
    let mut name = call.at("Ref").text();
    if name.is_empty() {
        name = attribute_of(call).0;
    }
    if name.is_empty() {
        let found = ONLY_RESOURCE.captures(call.at("Fn::Sub").text());
        name = found
            .and_then(|found| found.get(1))
            .map_or("", |id| id.as_str());
    }
    Some(name.to_owned())
}

/// A property with a role that a service can take. Amazon EC2 takes one in an instance
/// profile, and API Gateway as credentials.
static ROLE_PROPERTY: Pattern = LazyLock::new(|| {
    pattern(r"(?i)(role(arn|name)?s?|snscallerarn|instanceprofile(arn|name)?|credentials(arn)?)$")
});

/// The service that gets a role from a resource. IAM itself takes a role only for an
/// instance profile, and a custom resource none.
fn passed_to(kind: &str, properties: &Object) -> &'static str {
    if kind.starts_with("AWS::IAM::") && kind != "AWS::IAM::InstanceProfile"
        || !kind.starts_with("AWS::")
        || kind == "AWS::CloudFormation::CustomResource"
    {
        ""
    } else if listed(HIDDEN_ROLES, kind, properties) {
        UNKNOWN_SERVICE
    } else if !names_role(properties) {
        ""
    } else {
        role_taker(kind)
    }
}

fn names_role(members: &Object) -> bool {
    fn within(value: &Value) -> bool {
        match value {
            Value::Array(items) => items.iter().any(within),
            Value::Object(members) => names_role(members),
            _ => false,
        }
    }
    members
        .iter()
        .any(|(name, item)| ROLE_PROPERTY.is_match(name) || within(item))
}
