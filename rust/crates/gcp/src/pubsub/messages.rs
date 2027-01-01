//! Publishing: the checks of messages and their way to the subscriptions.
use super::*;

pub(super) type Attributes = BTreeMap<String, String>;

/// A message that a publisher gives.
#[derive(Default)]
pub(super) struct Message {
    pub data: Vec<u8>,
    /// None when it has none, which is stored as null.
    pub attributes: Option<Attributes>,
    pub ordering: String,
}

static NONE: Attributes = BTreeMap::new();

impl Message {
    fn attributes(&self) -> &Attributes {
        self.attributes.as_ref().unwrap_or(&NONE)
    }

    /// How many bytes it takes in the state file. JSON writes some characters of
    /// an attribute as six.
    fn stored(&self) -> Result<i64> {
        let attributes = rest::go_json(&self.attributes)?;
        Ok((self.data.len() + self.ordering.len() + attributes.len()) as i64)
    }
}

/// The attributes of a stored message.
pub(super) fn attributes(stored: &str) -> Result<Attributes> {
    Ok(serde_json::from_str::<Option<Attributes>>(stored)?.unwrap_or_default())
}

fn checked(messages: &[Message]) -> Result<()> {
    rules::messages(messages.iter().map(|m| rules::Message {
        data: m.data.len(),
        attributes: m.attributes(),
        ordering: &m.ordering,
    }))?;
    Ok(())
}

/// Says whether publish takes a message, before there is a topic.
pub fn check_message(name: &str, data: &[u8], attributes: &BTreeMap<String, String>) -> Result<()> {
    const FORM: &str = "TOPIC. The simulator has only this project.";
    referred("topics", name, "The topic", FORM)?;
    rules::messages(std::iter::once(rules::Message {
        data: data.len(),
        attributes,
        ordering: "",
    }))?;
    Ok(())
}

/// Publishes one message for another service of the simulator, which has checked
/// its caller, and returns its ID. A pull that waits sees it after the commit.
pub fn publish(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: &str,
    data: &[u8],
    attributes: &BTreeMap<String, String>,
) -> Result<String> {
    let message = Message {
        data: data.into(),
        attributes: Some(attributes.clone()).filter(|a| !a.is_empty()),
        ordering: String::new(),
    };
    checked(std::slice::from_ref(&message))?;
    let state = State::settled(tx, host, false)?;
    let topic = state.refer_topic("The topic", name)?;
    let ids = state.accept(&topic, &[message])?;
    ids.into_iter()
        .next()
        .ok_or_else(|| "a published message has no ID".into())
}

impl State<'_> {
    pub fn publish_to(&self, id: &str, body: &[u8]) -> Result<Value> {
        const WHY: &str = "a published message has data, attributes and an orderingKey. The service sets the ID and the time.";
        const MESSAGE: Fields = &[
            ("data", Kind::Bytes),
            ("attributes", Kind::Texts),
            ("orderingKey", Kind::Text),
        ];
        const REQUEST: Fields = &[("messages", Kind::List(&Kind::Object(MESSAGE)))];
        let mut given = decode(body, "PublishRequest", WHY, REQUEST)?;
        let given = match given.remove("messages") {
            Some(Value::Array(given)) => given,
            _ => Vec::new(),
        };
        let given = given
            .into_iter()
            .map(|mut m| {
                let attributes = m.get_mut("attributes").map(Value::take);
                Ok(Message {
                    data: bytes(m["data"].as_str().unwrap_or("")).unwrap_or_default(),
                    attributes: attributes.map(serde_json::from_value).transpose()?,
                    ordering: m["orderingKey"].as_str().unwrap_or("").into(),
                })
            })
            .collect::<Result<Vec<_>>>()?;
        checked(&given)?;
        let ids = self.accept(&self.topic(id)?, &given)?;
        Ok(json!({"messageIds": ids}))
    }

    fn accept(&self, topic: &Topic, messages: &[Message]) -> Result<Vec<String>> {
        self.store(topic, messages)?
            .map_err(|full| full.refusal.into())
    }

    /// Gives as many of the messages to the topic as fit, and says how many.
    pub fn store_fitting(&self, topic: &Topic, mut messages: &[Message]) -> Result<(usize, bool)> {
        let mut full = false;
        while !messages.is_empty() {
            let Err(reason) = self.store(topic, messages)? else {
                break;
            };
            let sizes = messages.iter().map(Message::stored);
            let sizes = sizes.collect::<Result<Vec<_>>>()?;
            messages = &messages[..reason.fitting(sizes.into_iter())];
            full = true;
        }
        Ok((messages.len(), full))
    }

    /// Gives every message to the subscriptions of the topic whose filter it
    /// matches. A message that nothing holds is not kept.
    fn store(
        &self,
        topic: &Topic,
        messages: &[Message],
    ) -> Result<std::result::Result<Vec<String>, rules::Full>> {
        let attached = self
            .subscriptions("detached=0 AND topic=?", topic.seq)?
            .iter()
            .map(|s| Ok((s.seq, Filter::parse(&s.spec.filter)?)))
            .collect::<Result<Vec<_>>>()?;
        let keep = topic.retention > 0
            || self.tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_pubsub_snapshots WHERE topic=?)",
                [topic.seq],
                |r| r.get(0),
            )?;
        let mut more = rules::Room { count: 0, bytes: 0 };
        let mut targets = Vec::with_capacity(messages.len());
        for m in messages {
            let to: Vec<i64> = attached
                .iter()
                .filter(|(_, filter)| filter.matches(m.attributes()))
                .map(|(seq, _)| *seq)
                .collect();
            if keep || !to.is_empty() {
                more.count += 1;
                more.bytes += m.stored()?;
            }
            targets.push(to);
        }
        if more.count > 0
            && let Err(full) = self.make_room(topic, more)?
        {
            return Ok(Err(full));
        }
        let count = messages.len() as i64;
        let last: i64 = self.tx.query_row(
            "INSERT INTO gcp_pubsub_issued(id,message) VALUES(1,?)
             ON CONFLICT(id) DO UPDATE SET message=message+excluded.message RETURNING message",
            [count],
            |r| r.get(0),
        )?;
        let mut ids = Vec::with_capacity(messages.len());
        for ((m, to), seq) in messages.iter().zip(targets).zip(last - count + 1..) {
            ids.push(seq.to_string());
            if !keep && to.is_empty() {
                continue;
            }
            self.tx.execute(
                "INSERT INTO gcp_pubsub_messages(seq,project,topic,published,bytes,ordering,attributes,data)
                 VALUES(?,?,?,?,?,?,?,?)",
                params![
                    seq, PROJECT, topic.seq, self.now, m.stored()?, m.ordering,
                    rest::go_json(&m.attributes)?, m.data
                ],
            )?;
            for subscription in to {
                self.tx.execute(
                    "INSERT INTO gcp_pubsub_deliveries(subscription,message,state,due) VALUES(?,?,'ready',0)",
                    [subscription, seq],
                )?;
            }
        }
        Ok(Ok(ids))
    }

    /// Checks the limits of the messages that are held. When one is reached, it
    /// first removes what no subscription can deliver any more.
    fn make_room(
        &self,
        topic: &Topic,
        more: rules::Room,
    ) -> Result<std::result::Result<(), rules::Full>> {
        let owner = format!("topic {}", topic.id);
        let limits: [(&str, &str, &dyn rusqlite::ToSql, _); 2] = [
            (&owner, "topic=?", &topic.seq, rules::TOPIC_ROOM),
            ("project", "project=?", &PROJECT, rules::PROJECT_ROOM),
        ];
        for (name, condition, value, limit) in limits {
            let room = || -> Result<_> {
                let held = self.tx.query_row(
                    &format!(
                        "SELECT count(*),coalesce(sum(bytes),0) FROM gcp_pubsub_messages WHERE {condition}"
                    ),
                    [value],
                    |r| {
                        Ok(rules::Room {
                            count: r.get(0)?,
                            bytes: r.get(1)?,
                        })
                    },
                )?;
                Ok(rules::room(name, limit, held, more))
            };
            if room()?.is_err() {
                self.trim(condition, value)?;
                if let Err(full) = room()? {
                    return Ok(Err(full));
                }
            }
        }
        Ok(Ok(()))
    }
}
