//! One waiting message while its rule runs. The caller reads the message,
//! evaluates it without holding the database, and then finishes it: what the
//! actions write and the end of the wait are one transaction. A stop undoes
//! both and the next start runs the message again, so nothing but a Lambda
//! function happens twice.
use super::{
    actions::{Action, Runner, Scene},
    queue::{Here, Record, trigger},
    sql::{Eval, Json, Node, Source, Statement, V2016},
    version,
};
use crate::iot::message::Message;
use base64::{Engine as _, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{Platform, text},
    deliver::{attempt, events::Tables},
    generate::{Entropy, Generator},
    raw::Raw,
    store::{Row, read::find_arn},
};
use time::OffsetDateTime;

/// The starts of the simulator that may find the same message first. One that
/// ended the process, such as by the lack of memory, would do so at every start.
const STARTS: i64 = 3;

/// The events for Lambda functions, in the order in which rules made them.
pub const EVENTS: Tables = Tables {
    events: "aws_iot_rule_events",
    records: "aws_iot_rule_actions",
};

/// The state of this process failed.
pub struct Broken;
impl<E: std::error::Error> From<E> for Broken {
    fn from(_: E) -> Self {
        Self
    }
}
fn broken(_: tenka_sim_aws_catalog::value::Failure) -> Broken {
    Broken
}

/// What one run needs of its process.
pub struct Process<'a> {
    pub account: &'a str,
    pub now: OffsetDateTime,
    pub platform: &'a dyn Platform,
}

/// The oldest waiting message, with its rule as the rule is now.
pub struct Waiting {
    seq: i64,
    starts: i64,
    region: String,
    message: Message,
    rule: Row,
    trace: String,
}

/// What became of a message before any action ran.
pub struct Evaluated {
    client: String,
    result: Result<Ready, (&'static str, String)>,
}
struct Ready {
    payload: Vec<u8>,
    actions: Vec<Action>,
    on_error: Option<Action>,
}

/// The messages of republish actions in a run that was committed.
pub struct Ran {
    pub region: String,
    pub published: Vec<Message>,
}

pub enum Outcome {
    Ran(Ran),
    /// The rule changed meanwhile. The message still waits for it.
    Replaced,
}

/// Count this start of the simulator for the message that is first to run.
pub fn count_start(db: &Connection) -> rusqlite::Result<()> {
    db.execute(
        "UPDATE aws_iot_rule_messages SET starts=starts+1 WHERE seq=(SELECT min(seq) FROM aws_iot_rule_messages)",
        [],
    )?;
    Ok(())
}

pub fn oldest(db: &Connection, entropy: &mut dyn Entropy) -> Result<Option<Waiting>, Broken> {
    let found = db
        .query_row(
            "SELECT seq, starts, rule, region, topic, payload, client, hops FROM aws_iot_rule_messages ORDER BY seq LIMIT 1",
            [],
            |row| {
                let message = Message {
                    topic: row.get(4)?,
                    payload: row.get(5)?,
                    client: row.get(6)?,
                    hops: row.get(7)?,
                    ..Message::default()
                };
                Ok((row.get(0)?, row.get(1)?, row.get::<_, String>(2)?, row.get(3)?, message))
            },
        )
        .optional()?;
    let Some((seq, starts, rule, region, message)) = found else {
        return Ok(None);
    };
    let uuid = Generator::parse("uuid").map_err(|_| Broken)?;
    Ok(Some(Waiting {
        seq,
        starts,
        region,
        message,
        rule: find_arn(db, "iot", &rule).map_err(|_| Broken)?,
        trace: uuid.issue("", entropy).map_err(|_| Broken)?,
    }))
}

impl Waiting {
    /// Why the message may not run again.
    pub fn exhausted(&self) -> Option<String> {
        (self.starts >= STARTS).then(|| {
            format!(
                "The simulator stopped {} times before the rule had run; the message was dropped.",
                self.starts
            )
        })
    }

    /// Everything that needs no transaction, which other requests wait for.
    pub fn evaluate(
        &self,
        process: &Process<'_>,
        entropy: &mut dyn Entropy,
    ) -> Result<Evaluated, Broken> {
        let rule = &self.rule.document;
        let version = version(rule);
        let client = match self.message.client.as_str() {
            "" => "n/a",
            client => client,
        };
        let source = Source {
            payload: &self.message.payload,
            topic: &self.message.topic,
            client,
            account: process.account,
            now: process.now,
            v2016: version == V2016,
        };
        let mut eval = Eval::new(source, entropy);
        let selected = Statement::parse(text(rule, "sql"), version)
            .and_then(|statement| eval.select(&statement));
        let actions = match rule.get("actions") {
            Some(Raw::Array(actions)) => &actions[..],
            _ => &[],
        };
        let ended = |status, detail: String| {
            Ok(Evaluated {
                client: client.into(),
                result: Err((status, detail)),
            })
        };
        let payload = match selected {
            Err(reason) => return ended("FAILED", format!("SQL: {reason}")),
            Ok(None) => return ended("SKIPPED", "The WHERE clause was not true.".into()),
            Ok(_) if actions.is_empty() => {
                return ended("SKIPPED", "The rule has no action.".into());
            }
            Ok(Some(payload)) => payload,
        };
        let scene = Scene {
            region: &self.region,
            account: process.account,
            rule: &self.rule.name,
            version,
        };
        let mut prepare = |action| scene.prepare(action, Some(&mut eval)).ok_or(Broken);
        let actions = actions.iter().map(&mut prepare).collect::<Result<_, _>>()?;
        let on_error = rule.get("errorAction").map(prepare).transpose()?;
        Ok(Evaluated {
            client: client.into(),
            result: Ok(Ready {
                payload,
                actions,
                on_error,
            }),
        })
    }

    /// End the wait and run the actions, both or neither. A message whose wait
    /// was cancelled meanwhile does nothing.
    pub fn finish(
        &self,
        db: &Connection,
        process: &Process<'_>,
        evaluated: &Evaluated,
    ) -> Result<Outcome, Broken> {
        let mut published = Vec::new();
        let Some(tx) = self.ending(db)? else {
            return Ok(self.ran(published));
        };
        let now = find_arn(&tx, "iot", &self.rule.arn).map_err(|_| Broken)?;
        if (now.seq, now.generation) != (self.rule.seq, self.rule.generation) {
            return Ok(Outcome::Replaced);
        }
        let run = Run {
            waiting: self,
            tx: &tx,
            platform: process.platform,
            here: self.here(process),
        };
        match &evaluated.result {
            Err((status, detail)) => run.record(status, detail, None)?,
            Ok(ready) => run.all(ready, &evaluated.client, &mut published)?,
        }
        tx.commit()?;
        Ok(self.ran(published))
    }

    /// A message whose run cannot be stored must not hold back the others.
    /// After a stop this fails as well, and the message stays.
    pub fn drop_it(
        &self,
        db: &Connection,
        process: &Process<'_>,
        reason: Option<String>,
    ) -> Result<(), Broken> {
        let lost = "The simulator could not finish the rule; the message was dropped.";
        if let Some(tx) = self.ending(db)? {
            let run = Run {
                waiting: self,
                tx: &tx,
                platform: process.platform,
                here: self.here(process),
            };
            run.record("FAILED", reason.as_deref().unwrap_or(lost), None)?;
            tx.commit()?;
        }
        Ok(())
    }

    /// A transaction in which the message no longer waits.
    fn ending<'a>(&self, db: &'a Connection) -> Result<Option<Transaction<'a>>, Broken> {
        let tx = db.unchecked_transaction()?;
        let ended = tx.execute("DELETE FROM aws_iot_rule_messages WHERE seq=?", [self.seq])?;
        Ok((ended > 0).then_some(tx))
    }

    fn here<'a>(&'a self, process: &Process<'a>) -> Here<'a> {
        Here {
            region: &self.region,
            account: process.account,
            now: process.now,
        }
    }

    fn ran(&self, published: Vec<Message>) -> Outcome {
        Outcome::Ran(Ran {
            region: self.region.clone(),
            published,
        })
    }
}

struct Run<'a> {
    waiting: &'a Waiting,
    tx: &'a Transaction<'a>,
    platform: &'a dyn Platform,
    here: Here<'a>,
}

impl Run<'_> {
    fn record(&self, status: &str, detail: &str, action: Option<&Action>) -> rusqlite::Result<()> {
        let record = Record {
            rule: &self.waiting.rule.arn,
            topic: &self.waiting.message.topic,
            trace: &self.waiting.trace,
            action: action.map_or("", |action| action.kind.member),
            resource: action.map_or("", |action| &action.target),
            status,
            detail,
        };
        record.keep(self.tx, self.here)
    }

    fn all(&self, ready: &Ready, client: &str, published: &mut Vec<Message>) -> Result<(), Broken> {
        let mut failures = Vec::new();
        for action in &ready.actions {
            if let Some(reason) = self.act(action, &ready.payload, published)? {
                failures.push([action.kind.name.into(), action.target.clone(), reason]);
            }
        }
        if let Some(on_error) = ready.on_error.as_ref().filter(|_| !failures.is_empty()) {
            let message = self.failed(client, failures);
            self.act(on_error, message.as_bytes(), published)?;
        }
        Ok(())
    }

    /// The documented message for the error action: one for all failed actions
    /// of a rule.
    fn failed(&self, client: &str, failures: Vec<[String; 3]>) -> String {
        let mut json = Json::default();
        let text = |json: &mut Json, text: &str| json.add(Node::Text(text.into()));
        let mut entries = Vec::new();
        for entry in failures {
            let names = ["failedAction", "failedResource", "errorMessage"];
            let members = names.iter().zip(&entry);
            let members = members.map(|(name, value)| (name.to_string(), text(&mut json, value)));
            let members = members.collect();
            entries.push(json.add(Node::Object(members)));
        }
        let Waiting {
            message,
            rule,
            trace,
            ..
        } = self.waiting;
        let mut members = [
            ("ruleName", rule.name.as_str()),
            ("topic", &message.topic),
            ("cloudwatchTraceId", trace),
            ("clientId", client),
            ("base64OriginalPayload", &STANDARD.encode(&message.payload)),
        ]
        .map(|(name, value)| (name.to_owned(), text(&mut json, value)))
        .to_vec();
        members.push(("failures".into(), json.add(Node::Array(entries))));
        let whole = json.add(Node::Object(members.into_iter().collect()));
        json.encode(Some(whole))
    }

    /// Run one action, whose refusal undoes what it wrote, and record it. The
    /// answer is the reason of a failed action.
    fn act(
        &self,
        action: &Action,
        payload: &[u8],
        published: &mut Vec<Message>,
    ) -> Result<Option<String>, Broken> {
        let waiting = self.waiting;
        let runner = Runner {
            tx: self.tx,
            platform: self.platform,
            region: &waiting.region,
            rule: &waiting.rule.name,
            rule_arn: &waiting.rule.arn,
            hops: waiting.message.hops,
            trigger: &|message| {
                trigger(self.tx, self.here, message)
                    .map_err(|_| tenka_sim_aws_catalog::authorize::internal())
            },
        };
        let mut done = Default::default();
        let refused = attempt(self.tx, || {
            done = action.run(&runner, payload)?;
            Ok(())
        })
        .map_err(broken)?;
        if let Some(reason) = refused {
            self.record("FAILED", &reason, Some(action))?;
            return Ok(Some(reason));
        }
        let lambda = action.kind.member == "lambda";
        let detail = match &done.missed {
            _ if lambda => "Lambda accepted the event; its function has not ended yet.".into(),
            Some(missed) => format!(
                "The subscribers of the topic get the message, but a rule did not take it: {missed}"
            ),
            None => "The action succeeded.".into(),
        };
        self.record("DELIVERED", &detail, Some(action))?;
        published.extend(done.published);
        if lambda {
            self.tx.execute(
                "INSERT INTO aws_iot_rule_events(attempt, function, event, accepted) VALUES((SELECT max(seq) FROM aws_iot_rule_actions),?,?,?)",
                params![
                    action.target,
                    payload,
                    (self.here.now.unix_timestamp_nanos() / 1_000_000) as i64
                ],
            )?;
        }
        Ok(None)
    }
}
