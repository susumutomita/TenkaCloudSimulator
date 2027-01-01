//! What happens to a delivery: it goes out until a deadline, comes back after a
//! failure, moves to a dead-letter topic and ends with an acknowledgment.
use super::*;
use base64::Engine;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::{
    alphabet, engine::general_purpose::STANDARD, engine::general_purpose::URL_SAFE_NO_PAD,
};

/// The most deadlines that one request looks at.
const SETTLED: i64 = 1000;
/// An ack ID holds the subscription, the message and the lease.
const HEAD: usize = 16;
const LONGEST_ACK_ID: usize = 43;

/// The dead-letter topics that had no room in this request.
type FullTopics = BTreeSet<i64>;

/// An ack ID of a request.
struct Acknowledgment<'a> {
    id: &'a str,
    message: i64,
    lease: String,
}

/// Go accepts line breaks, and bits behind the last byte, which are lost.
fn decoded(id: &str) -> Option<Vec<u8>> {
    let config = GeneralPurposeConfig::new()
        .with_decode_padding_mode(DecodePaddingMode::RequireNone)
        .with_decode_allow_trailing_bits(true);
    GeneralPurpose::new(&alphabet::URL_SAFE, config)
        .decode(id.replace(['\r', '\n'], ""))
        .ok()
}

fn acknowledgments<'a>(s: &Subscription, ids: &[&'a str]) -> Result<Vec<Acknowledgment<'a>>> {
    if ids.is_empty() {
        return Err(wrong("ackIds must not be empty."));
    }
    ids.iter()
        .map(|id| {
            let refused = || {
                let shown: String = id.chars().take(64).collect();
                wrong(format!(
                    "You have passed an invalid ack ID to the service (ack_id={shown})."
                ))
            };
            let raw = Some(*id)
                .filter(|id| id.len() <= LONGEST_ACK_ID)
                .and_then(decoded)
                .filter(|raw| raw.len() > HEAD)
                .ok_or_else(refused)?;
            let number = |from: usize| {
                let bytes: [u8; 8] = raw[from..from + 8].try_into().unwrap_or_default();
                i64::from_be_bytes(bytes)
            };
            if number(0) != s.seq {
                return Err(refused());
            }
            Ok(Acknowledgment {
                id,
                message: number(8),
                lease: String::from_utf8_lossy(&raw[HEAD..]).into_owned(),
            })
        })
        .collect()
}

fn ack_ids(given: &Map<String, Value>) -> Vec<&str> {
    let ids = given.get("ackIds").and_then(Value::as_array);
    let ids = ids.into_iter().flatten();
    ids.map(|id| id.as_str().unwrap_or("")).collect()
}

impl State<'_> {
    /// Deletes what expired and counts every deadline that passed as a failed delivery.
    pub fn settle(&self, trim: bool) -> Result<()> {
        for table in ["subscriptions", "snapshots"] {
            let ended = self.rows(
                &format!(
                    "DELETE FROM gcp_pubsub_{table} WHERE project=? AND expires>0 AND expires<=? RETURNING topic"
                ),
                params![PROJECT, self.now],
                |r| r.get(0),
            )?;
            for topic in ended {
                self.collect(topic)?;
            }
        }
        if trim {
            self.trim("project=?", &PROJECT)?;
        }
        let mut expired = BTreeMap::<i64, Vec<(i64, i64)>>::new();
        for (subscription, failure) in self.rows(
            "SELECT d.subscription,d.message,d.due FROM gcp_pubsub_deliveries d
             JOIN gcp_pubsub_subscriptions s ON s.seq=d.subscription
             WHERE d.state='leased' AND d.due<=? AND s.project=? ORDER BY d.due LIMIT ?",
            params![self.now, PROJECT, SETTLED],
            |r| Ok((r.get(0)?, (r.get(1)?, r.get(2)?))),
        )? {
            expired.entry(subscription).or_default().push(failure);
        }
        let mut full = FullTopics::new();
        for (seq, failures) in expired {
            let s = self.subscriptions("seq=?", seq)?.pop();
            let s = s.ok_or("a stored delivery has no subscription")?;
            self.fail(&s, failures, &mut full)?;
        }
        Ok(())
    }

    /// Removes the messages that are older than the retention, of the topics
    /// that the condition selects.
    pub fn trim(&self, condition: &str, value: &dyn rusqlite::ToSql) -> Result<()> {
        let topics: Vec<i64> = self.rows(
            &format!("SELECT DISTINCT topic FROM gcp_pubsub_messages WHERE {condition}"),
            [value],
            |r| r.get(0),
        )?;
        for topic in topics {
            for s in self.subscriptions("topic=?", topic)? {
                let gone = self.tx.execute(
                    "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message IN
                     (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND published<?)",
                    [s.seq, topic, s.horizon],
                )?;
                // An acknowledgment may have waited for that of a message that is gone.
                if gone > 0 {
                    self.advance(&s)?;
                }
            }
            self.collect(topic)?;
        }
        Ok(())
    }

    /// Makes outstanding messages available again, or moves them to the
    /// dead-letter topic after their last attempt. Each failure has its message and
    /// the time of the negative acknowledgment or of the deadline.
    fn fail(
        &self,
        s: &Subscription,
        mut failures: Vec<(i64, i64)>,
        full: &mut FullTopics,
    ) -> Result<()> {
        failures.sort_unstable();
        let (mut dead, mut oldest) = (Vec::new(), BTreeMap::<String, i64>::new());
        for (message, at) in failures {
            let released = self
                .tx
                .query_row(
                    "UPDATE gcp_pubsub_deliveries SET state='ready',failures=failures+1,lease=''
                     WHERE subscription=? AND message=? AND state='leased' RETURNING failures,
                     (SELECT ordering FROM gcp_pubsub_messages WHERE seq=message)",
                    [s.seq, message],
                    |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)),
                )
                .optional()?;
            let Some((count, ordering)) = released else {
                continue;
            };
            self.tx.execute(
                "UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?",
                [at + s.spec.backoff(count)?, s.seq, message],
            )?;
            if s.spec.enable_message_ordering && !ordering.is_empty() {
                oldest.entry(ordering).or_insert(message);
            }
            let policy = s.spec.dead_letter_policy.as_ref();
            if policy.is_some_and(|p| count >= p.max_delivery_attempts) {
                dead.push(message);
            }
        }
        // What follows a failed message under its key is delivered again after it,
        // even what was acknowledged meanwhile.
        for (ordering, first) in oldest {
            self.tx.execute(
                "UPDATE gcp_pubsub_deliveries SET state='ready',due=0,lease=''
                 WHERE subscription=? AND message>? AND state IN ('leased','held')
                 AND message IN (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND ordering=?)",
                params![s.seq, first, s.topic, ordering],
            )?;
        }
        if !dead.is_empty() && self.forward(s, &dead, full)? {
            self.advance(s)?;
            self.collect(s.topic)?;
        }
        Ok(())
    }

    /// Publishes messages to the dead-letter topic and removes them from the
    /// subscription. When the topic is gone or full, they stay.
    fn forward(&self, s: &Subscription, dead: &[i64], full: &mut FullTopics) -> Result<bool> {
        let policy = s.spec.dead_letter_policy.as_ref();
        let id = policy.and_then(|p| local_id("topics", &p.dead_letter_topic));
        let to = id.map(|id| self.find_topic("id", id)).transpose()?;
        let Some(to) = to.flatten().filter(|to| !full.contains(&to.seq)) else {
            return Ok(false);
        };
        let mut messages = Vec::with_capacity(dead.len());
        for message in dead {
            let (ordering, stored, data, published, failures) = self.tx.query_row(
                "SELECT m.ordering,m.attributes,m.data,m.published,d.failures FROM gcp_pubsub_messages m
                 JOIN gcp_pubsub_deliveries d ON d.message=m.seq WHERE d.subscription=? AND m.seq=?",
                [s.seq, *message],
                |r| {
                    let counts: (i64, i64) = (r.get(3)?, r.get(4)?);
                    Ok((r.get(0)?, r.get::<_, String>(1)?, r.get(2)?, counts.0, counts.1))
                },
            )?;
            let mut attributes = messages::attributes(&stored)?;
            for (name, value) in [
                ("DeliveryCount", failures.to_string()),
                ("Subscription", s.id.clone()),
                ("SubscriptionProject", PROJECT.to_string()),
                ("TopicPublishTime", stamp(published)),
            ] {
                attributes.insert(format!("CloudPubSubDeadLetterSource{name}"), value);
            }
            messages.push(Message {
                data,
                attributes: Some(attributes),
                ordering,
            });
        }
        let (moved, over) = self.store_fitting(&to, &messages)?;
        if over {
            full.insert(to.seq);
        }
        for message in &dead[..moved] {
            self.finish(s, *message)?;
        }
        Ok(moved > 0)
    }

    /// Records that a message is acknowledged.
    pub fn finish(&self, s: &Subscription, message: i64) -> Result<()> {
        self.tx.execute(
            if s.spec.retain_acked_messages {
                "UPDATE gcp_pubsub_deliveries SET state='acked',lease='' WHERE subscription=? AND message=?"
            } else {
                "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message=?"
            },
            [s.seq, message],
        )?;
        Ok(())
    }

    /// Processes the acknowledgments of an ordered subscription that waited for
    /// those of earlier messages with the same key.
    fn advance(&self, s: &Subscription) -> Result<()> {
        if !s.spec.enable_message_ordering {
            return Ok(());
        }
        let all: Vec<(i64, bool, String)> = self.rows(
            "SELECT d.message,d.state='held',m.ordering FROM gcp_pubsub_deliveries d
             JOIN gcp_pubsub_messages m ON m.seq=d.message
             WHERE d.subscription=? AND d.state<>'acked' ORDER BY d.message",
            [s.seq],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )?;
        for message in rules::released(all.iter().map(|(seq, held, key)| (*seq, *held, &**key))) {
            self.finish(s, message)?;
        }
        Ok(())
    }

    /// Hands out messages of a subscription until their deadline. Without one it
    /// says when a deadline or a wait ends, which can make one available.
    pub fn lease(
        &self,
        host: &dyn Host,
        id: &str,
        most: usize,
    ) -> Result<(Vec<Value>, Option<i64>)> {
        let s = self.used(id)?;
        s.attached()?;
        let ordered = s.spec.enable_message_ordering;
        let mut choice = rules::Choice::new(ordered, self.now, s.horizon, most);
        let mut statement = self.tx.prepare(
            "SELECT d.message,d.state='ready',d.due,m.published,m.bytes,m.ordering FROM gcp_pubsub_deliveries d
             JOIN gcp_pubsub_messages m ON m.seq=d.message
             WHERE d.subscription=? AND d.state<>'acked' ORDER BY d.message",
        )?;
        let mut rows = statement.query([s.seq])?;
        while let Some(row) = rows.next()? {
            let ordering: String = row.get(5)?;
            if !choice.take(&rules::Delivery {
                seq: row.get(0)?,
                ready: row.get(1)?,
                due: row.get(2)?,
                published: row.get(3)?,
                bytes: row.get(4)?,
                ordering: &ordering,
            }) {
                break;
            }
        }
        // The deadlines of other subscriptions count too: this one may read their
        // dead letters.
        let due: Option<i64> = self.tx.query_row(
            "SELECT min(due) FROM gcp_pubsub_deliveries WHERE state='leased'
             AND subscription IN (SELECT seq FROM gcp_pubsub_subscriptions WHERE project=?)",
            [PROJECT.get()],
            |r| r.get(0),
        )?;
        let soon = choice.soon.into_iter().chain(due).min();
        let deadline = self.now + s.spec.ack_deadline_seconds * 1000;
        let received = choice
            .chosen
            .iter()
            .map(|message| self.deliver(host, &s, *message, deadline))
            .collect::<Result<_>>()?;
        Ok((received, soon))
    }

    fn deliver(
        &self,
        host: &dyn Host,
        s: &Subscription,
        message: i64,
        deadline: i64,
    ) -> Result<Value> {
        let mut random = [0u8; 12];
        host.random(&mut random)?;
        let lease = URL_SAFE_NO_PAD.encode(random);
        let failures: i64 = self.tx.query_row(
            "UPDATE gcp_pubsub_deliveries SET state='leased',due=?,lease=?
             WHERE subscription=? AND message=? RETURNING failures",
            params![deadline, lease, s.seq, message],
            |r| r.get(0),
        )?;
        let (published, ordering, stored, data) = self.tx.query_row(
            "SELECT published,ordering,attributes,data FROM gcp_pubsub_messages WHERE seq=?",
            [message],
            |r| {
                let texts: (String, String) = (r.get(1)?, r.get(2)?);
                Ok((r.get(0)?, texts.0, texts.1, r.get::<_, Vec<u8>>(3)?))
            },
        )?;
        let mut shown = json!({"messageId": message.to_string(), "publishTime": stamp(published)});
        if !data.is_empty() {
            shown["data"] = STANDARD.encode(data).into();
        }
        let attributes = messages::attributes(&stored)?;
        if !attributes.is_empty() {
            shown["attributes"] = json!(attributes);
        }
        if !ordering.is_empty() {
            shown["orderingKey"] = ordering.into();
        }
        let id = [
            &s.seq.to_be_bytes()[..],
            &message.to_be_bytes(),
            lease.as_bytes(),
        ]
        .concat();
        let mut received = json!({"ackId": URL_SAFE_NO_PAD.encode(id), "message": shown});
        if s.spec.dead_letter_policy.is_some() {
            received["deliveryAttempt"] = (failures + 1).into();
        }
        Ok(received)
    }

    /// The deliveries that ack IDs still stand for, which they do until the
    /// deadline. Only a subscription with exactly-once delivery says which IDs were
    /// too late.
    fn current(&self, s: &Subscription, ids: &[&str], late: &mut Vec<String>) -> Result<Vec<i64>> {
        let mut current = Vec::new();
        for given in acknowledgments(s, ids)? {
            let leased = self.tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_pubsub_deliveries
                 WHERE subscription=? AND message=? AND lease=? AND state='leased' AND due>?)",
                params![s.seq, given.message, given.lease, self.now],
                |r| r.get(0),
            )?;
            if leased {
                current.push(given.message);
            } else if s.spec.enable_exactly_once_delivery {
                late.push(given.id.into());
            }
        }
        Ok(current)
    }

    pub fn acknowledge(&self, id: &str, body: &[u8], late: &mut Vec<String>) -> Result<Value> {
        const REQUEST: Fields = &[("ackIds", Kind::List(&Kind::Text))];
        const WHY: &str = "an acknowledgment has ackIds.";
        let given = decode(body, "AcknowledgeRequest", WHY, REQUEST)?;
        let s = self.used(id)?;
        for message in self.current(&s, &ack_ids(&given), late)? {
            if s.spec.enable_message_ordering {
                // The acknowledgment of a later message waits for the earlier ones of its key.
                self.tx.execute(
                    "UPDATE gcp_pubsub_deliveries SET state='held',lease='' WHERE subscription=? AND message=?",
                    [s.seq, message],
                )?;
            } else {
                self.finish(&s, message)?;
            }
        }
        self.advance(&s)?;
        self.collect(s.topic)?;
        Ok(json!({}))
    }

    pub fn change_deadline(&self, id: &str, body: &[u8], late: &mut Vec<String>) -> Result<Value> {
        const REQUEST: Fields = &[
            ("ackIds", Kind::List(&Kind::Text)),
            ("ackDeadlineSeconds", Kind::Int64),
        ];
        const WHY: &str = "a change of the deadline has ackIds and ackDeadlineSeconds.";
        let given = decode(body, "ModifyAckDeadlineRequest", WHY, REQUEST)?;
        let seconds = given.get("ackDeadlineSeconds").and_then(Value::as_i64);
        let seconds = seconds.unwrap_or(0);
        if !(0..=600).contains(&seconds) {
            return Err(wrong(
                "ModifyAckDeadlineRequest.ackDeadlineSeconds must be from 0 to 600.",
            ));
        }
        let s = self.used(id)?;
        let current = self.current(&s, &ack_ids(&given), late)?;
        if seconds == 0 {
            let failures = current.into_iter().map(|message| (message, self.now));
            self.fail(&s, failures.collect(), &mut FullTopics::new())?;
        } else {
            for message in current {
                self.tx.execute(
                    "UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?",
                    [self.now + seconds * 1000, s.seq, message],
                )?;
            }
        }
        self.collect(s.topic)?;
        Ok(json!({}))
    }
}
