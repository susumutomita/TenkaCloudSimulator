//! The functions of a user pool that a federated sign-in runs.
use super::{
    Service,
    binding::{Pool, region},
    import::MARK,
    pools::refuse,
    users::{Attempt, Attributes, Identity},
};
use crate::{clock::Ctx, form::Form};
use anyhow::{Result, bail};
use serde_json::{Map, Value, json};
use std::fmt;

#[derive(Clone, Debug, Default)]
pub struct Triggers {
    pub sign_up: String,
    pub confirmed: String,
    pub before: String,
    pub after: String,
    pub token: String,
}

impl Triggers {
    /// Refuses functions whose answers this sign-in cannot apply, a pool whose owner
    /// cannot create a user with the name of a federated user, and one whose imported
    /// users cannot be known.
    pub fn of(pool: &Pool) -> Result<Self> {
        if !pool.username_attributes.is_empty() {
            bail!(refuse(
                "The user pool uses email addresses or phone numbers as user names, which a delegated sign-in cannot support."
            ));
        }
        let config = &pool.lambda_config;
        if !matches!(config.get("InboundFederation"), None | Some(Value::Null))
            && config["InboundFederation"] != ""
        {
            bail!(refuse(
                "The user pool has an inbound federation trigger, which a delegated sign-in cannot apply."
            ));
        }
        let named = |name: &str| config.get(name).and_then(Value::as_str).unwrap_or_default();
        let mut token = named("PreTokenGeneration");
        // Cognito keeps both settings equal. The version is in this one.
        if let Some(versioned) = config
            .get("PreTokenGenerationConfig")
            .filter(|c| !c.is_null())
        {
            let arn = versioned["LambdaArn"].as_str().unwrap_or_default();
            if versioned["LambdaVersion"] != "V1_0"
                || arn.is_empty()
                || !token.is_empty() && token != arn
            {
                bail!(refuse(
                    "Only version V1_0 of the pre token generation trigger is supported."
                ));
            }
            token = arn;
        }
        let marked = pool
            .schema_attributes
            .iter()
            .any(|a| a.name == MARK && a.mutable);
        if !named("PreSignUp").is_empty() && !marked {
            bail!(refuse(format!(
                "The user pool has a PreSignUp trigger, and its attribute {MARK} cannot be changed. A delegated sign-in needs that attribute to recognize the user that it adds."
            )));
        }
        Ok(Self {
            sign_up: named("PreSignUp").into(),
            confirmed: named("PostConfirmation").into(),
            before: named("PreAuthentication").into(),
            after: named("PostAuthentication").into(),
            token: token.into(),
        })
    }
}

/// The decision of a function against a sign-in.
#[derive(Clone, Debug)]
pub struct Denied {
    trigger: &'static str,
    message: String,
}

impl fmt::Display for Denied {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{} failed with error {}.", self.trigger, self.message)
    }
}

impl std::error::Error for Denied {}

/// Cognito's message for an answer without the right shape.
pub fn unreadable(trigger: &'static str) -> anyhow::Error {
    let message = "Unrecognizable lambda output".into();
    Denied { trigger, message }.into()
}

impl Denied {
    /// Tells the application about the refusal, as Cognito does.
    pub fn callback(&self, address: &str, asked: &Form) -> String {
        let text = self.to_string();
        let mut answer = Form::of([
            ("error", "invalid_request"),
            ("error_description", text.as_str()),
        ]);
        for state in asked.all("state") {
            answer.add("state", state);
        }
        format!("{address}?{}", answer.encode())
    }
}

/// What a trigger gets beside the attributes of the user.
pub struct Question<'a> {
    pub function: &'a str,
    pub trigger: &'static str,
    pub source: &'static str,
    pub request: Value,
    pub response: Value,
}

impl Service {
    /// Runs a trigger whose answer can only allow or refuse the sign-in.
    pub(super) fn run(
        &self,
        ctx: &Ctx,
        question: Question<'_>,
        attempt: &Attempt,
        attributes: &Attributes,
    ) -> Result<()> {
        if question.function.is_empty() {
            return Ok(());
        }
        self.ask(ctx, question, attempt, attributes).map(drop)
    }

    /// Runs one trigger with the event that Cognito documents, and returns the members
    /// of its answer.
    pub(super) fn ask(
        &self,
        ctx: &Ctx,
        question: Question<'_>,
        attempt: &Attempt,
        attributes: &Attributes,
    ) -> Result<Map<String, Value>> {
        let trigger = question.trigger;
        let mut request = question.request;
        request["userAttributes"] = json!(attributes);
        let event = json!({
            "version": "1",
            "region": region(&attempt.pool).unwrap_or_default(),
            "userPoolId": attempt.pool,
            "userName": attempt.user,
            "triggerSource": question.source,
            "callerContext": {
                "awsSdkVersion": "aws-sdk-unknown-unknown",
                "clientId": attempt.client,
            },
            "request": request,
            "response": question.response,
        });
        let event = event.to_string().into_bytes();
        let (answer, failed) = self.owner.trigger(ctx, question.function, event)?;
        let answer: Option<Value> = serde_json::from_slice(&answer).ok();
        if failed {
            let answer = answer.unwrap_or_default();
            let message = answer["errorMessage"].as_str().unwrap_or_default();
            let end = (0..=message.len().min(512)).rev();
            let end = end.into_iter().find(|end| message.is_char_boundary(*end));
            let message = message[..end.unwrap_or(0)].to_owned();
            bail!(Denied { trigger, message });
        }
        match answer {
            Some(Value::Object(members)) => Ok(members),
            _ => Err(unreadable(trigger)),
        }
    }

    /// Lets the PreSignUp trigger decide about a new identity.
    pub(super) fn allow_sign_up(
        &self,
        ctx: &Ctx,
        function: &str,
        attempt: &Attempt,
        who: &Identity,
    ) -> Result<()> {
        let mut attributes = who.attributes.clone();
        for alias in ["cognito:email_alias", "cognito:phone_number_alias"] {
            attributes.insert(alias.into(), String::new());
        }
        let question = Question {
            function,
            trigger: "PreSignUp",
            source: "PreSignUp_ExternalProvider",
            request: json!({"validationData": {}}),
            response: json!({
                "autoConfirmUser": false,
                "autoVerifyEmail": false,
                "autoVerifyPhone": false,
            }),
        };
        self.run(ctx, question, attempt, &attributes)
    }
}
