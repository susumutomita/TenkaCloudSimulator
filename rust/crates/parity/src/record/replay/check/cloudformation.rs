//! Bind a generation only at CreateStack. Repeated reads, deletion history
//! and the typed SQLite rows must retain the exact original event IDs and
//! timestamps, even when a different runtime reopens the database.
use super::{routing::field, *};
use crate::record::replay::request;

type Dates = (f64, f64);
type Pair = (String, String);

#[derive(Default)]
pub(super) struct Stacks {
    creates: BTreeMap<String, Dates>,
    deletes: BTreeMap<String, Dates>,
    created: BTreeMap<String, Pair>,
    events: BTreeMap<String, Pair>,
    parameters: BTreeMap<String, (i128, i128)>,
    completed: BTreeMap<String, (i128, i128)>,
}

fn stack(xml: &str, denied: bool) -> Result<&str> {
    let arn = if denied {
        field(xml, "Message")?
            .strip_prefix("Identity policy does not allow cloudformation:CreateStack on ")
            .and_then(|s| s.strip_suffix('.'))
            .context("unexpected stack denial")?
    } else {
        field(xml, "StackId")?
    };
    let (name, uuid) = arn
        .strip_prefix("arn:aws:cloudformation:us-east-1:000000000000:stack/")
        .and_then(|s| s.split_once('/'))
        .context("missing stack ARN")?;
    ensure!(
        !name.is_empty()
            && UUID.is_match(uuid)
            && uuid.as_bytes()[14] == b'4'
            && matches!(uuid.as_bytes()[19], b'8' | b'9' | b'a' | b'b'),
        "invalid generated stack ID"
    );
    Ok(arn)
}

fn nanos(raw: &str) -> Result<i128> {
    let value = OffsetDateTime::parse(raw, &Rfc3339)?;
    ensure!(
        raw.ends_with('Z') && value.format(&Rfc3339)? == raw,
        "invalid event timestamp"
    );
    Ok(value.unix_timestamp_nanos())
}

fn checked(raw: &str, anchor: f64) -> Result<i128> {
    let ns = nanos(raw)?;
    let second = ns.div_euclid(1_000_000_000) as f64;
    ensure!(
        (anchor - 1.0..=anchor).contains(&second),
        "timestamp outside stack mutation"
    );
    Ok(ns)
}

fn uuid(arn: &str) -> Result<&str> {
    arn.rsplit_once('/').map(|(_, id)| id).context("stack ID")
}

impl Check<'_> {
    pub(super) fn stack_xml(
        &mut self,
        path: &str,
        op: &str,
        e: &Exchange,
        x: &str,
        y: &str,
    ) -> Result<()> {
        let current = *self
            .clock
            .dates
            .last()
            .context("missing CloudFormation Date")?;
        let mut expected = x.to_owned();
        match (op, e.status) {
            ("cloudformation:CreateStack", 200 | 403) => {
                let a = stack(x, e.status == 403)?;
                let b = stack(y, e.status == 403)?;
                let old = uuid(a)?;
                self.id(path, old, uuid(b)?, !self.ids.forward.contains_key(old));
                if e.status == 200 {
                    ensure!(
                        self.stacks.creates.insert(a.into(), current).is_none(),
                        "stack ID reused"
                    );
                }
            }
            ("cloudformation:DeleteStack", 200) => {
                let body = request::text(&e.request.body)?;
                let name = body
                    .split('&')
                    .find_map(|s| s.strip_prefix("StackName="))
                    .context("missing stack selector")?;
                let arn = self
                    .stacks
                    .creates
                    .keys()
                    .find(|s| s.rsplit('/').next().is_some_and(|id| name.ends_with(id)))
                    .context("unknown deleted generation")?;
                ensure!(
                    self.stacks.deletes.insert(arn.clone(), current).is_none(),
                    "stack deleted twice"
                );
            }
            ("cloudformation:DescribeStacks", 200) if x.contains("<StackId>") => {
                let arn = stack(x, false)?;
                let (a, b) = (field(x, "CreationTime")?, field(y, "CreationTime")?);
                let &(d1, d2) = self
                    .stacks
                    .creates
                    .get(arn)
                    .context("unknown stack generation")?;
                ensure!(
                    a.len() == 20 && b.len() == 20,
                    "invalid stack date precision"
                );
                checked(a, d1)?;
                checked(b, d2)?;
                let pair = (a.to_owned(), b.to_owned());
                if *self
                    .stacks
                    .created
                    .entry(arn.into())
                    .or_insert_with(|| pair.clone())
                    != pair
                {
                    self.diff(path);
                }
                self.time(&format!("{path}/CreationTime"), date(a)?, date(b)?);
                expected = expected.replacen(a, b, 1);
            }
            ("cloudformation:DescribeStackEvents", 200) => {
                expected = self.stack_events(path, x, y)?;
            }
            _ => {}
        }
        if self.replace(&expected) != y {
            self.diff(path)
        } else if x != y {
            self.note("bound-stack", path);
        }
        Ok(())
    }

    fn stack_events(&mut self, path: &str, x: &str, y: &str) -> Result<String> {
        let mut a = x.split("<member>");
        let mut b = y.split("<member>");
        let mut out = a.next().context("stack events")?.to_owned();
        let _ = b.next();
        let mut later = None;
        for old in a {
            let new = b.next().context("missing event")?;
            let arn = field(old, "StackId")?;
            let id = field(old, "EventId")?;
            let mapped = field(new, "EventId")?;
            let status = field(old, "ResourceStatus")?;
            let mutation = if status.starts_with("CREATE_") {
                &self.stacks.creates
            } else {
                &self.stacks.deletes
            };
            let &(d1, d2) = mutation.get(arn).context("unknown stack mutation")?;
            let (t, u) = (field(old, "Timestamp")?, field(new, "Timestamp")?);
            let times = (checked(t, d1)?, checked(u, d2)?);
            if let Some((a, b)) = later
                && (times.0 > a || times.1 > b)
            {
                self.diff(path);
            }
            later = Some(times);
            self.id(path, id, mapped, HEX.is_match(id) && HEX.is_match(mapped));
            let pair = (t.to_owned(), u.to_owned());
            if *self
                .stacks
                .events
                .entry(id.into())
                .or_insert_with(|| pair.clone())
                != pair
            {
                self.diff(path)
            }
            if field(old, "ResourceType")? == "AWS::SSM::Parameter" {
                let name = field(old, "PhysicalResourceId")?;
                match status {
                    "CREATE_IN_PROGRESS" => {
                        self.stacks.parameters.insert(name.into(), times);
                    }
                    "CREATE_COMPLETE" => {
                        self.stacks.completed.insert(name.into(), times);
                    }
                    _ => {}
                }
            }
            self.time(&format!("{path}/Timestamp"), date(t)?, date(u)?);
            out.push_str("<member>");
            out.push_str(&old.replacen(t, u, 1));
        }
        ensure!(b.next().is_none(), "extra stack event");
        Ok(out)
    }
}

fn in_window(cell: &Value, start: i128, finish: i128) -> bool {
    let Some(bits) = cell["real"].as_u64() else {
        return false;
    };
    let value = f64::from_bits(bits);
    let millis = (value * 1000.0).round() as i128;
    value == millis as f64 / 1000.0
        && (start.div_euclid(1_000_000)..=finish.div_euclid(1_000_000)).contains(&millis)
}

impl Check<'_> {
    pub(in super::super) fn stack_row(
        &mut self,
        path: &str,
        table: &str,
        columns: &[String],
        left: &[Value],
        right: &[Value],
    ) -> Result<bool> {
        if self.stacks.creates.is_empty() {
            return Ok(false);
        }
        let text = |i: usize| left[i]["text"].as_str().context("missing stack text");
        let mut expected = left.to_vec();
        match table {
            "aws_cfn_stacks" => {
                ensure!(
                    columns == ["region", "name", "id", "document"],
                    "stack schema changed"
                );
                let id = text(2)?;
                let (a, b) = self
                    .stacks
                    .created
                    .get(id)
                    .context("unseen stack creation")?;
                let raw = text(3)?;
                let doc: Value = serde_json::from_str(raw)?;
                ensure!(
                    doc["ID"] == id && doc["Created"].as_str() == Some(a.as_str()),
                    "stack receipt changed"
                );
                expected[2] = json!({"text":self.replace(id)});
                let created = |s: &str| format!(r#""Created":"{s}""#);
                let mapped = self.replace(&raw.replacen(&created(a), &created(b), 1));
                expected[3] = json!({"text":mapped});
            }
            "aws_cfn_events" => {
                ensure!(
                    columns
                        == [
                            "sequence",
                            "event_id",
                            "stack_id",
                            "logical_id",
                            "physical_id",
                            "resource_type",
                            "timestamp",
                            "status",
                            "reason"
                        ],
                    "stack event schema changed"
                );
                let (a, b) = self
                    .stacks
                    .events
                    .get(text(1)?)
                    .context("unseen stack event")?;
                ensure!(a == text(6)?, "stored event timestamp changed");
                for i in [1, 2, 4] {
                    expected[i] = json!({"text":self.replace(text(i)?)});
                }
                expected[6] = json!({"text":b});
            }
            "aws_cfn_event_history" | "aws_cfn_ownership" => {
                let i = columns
                    .iter()
                    .position(|s| s == "stack_id")
                    .context("stack ID column")?;
                ensure!(
                    self.stacks.creates.contains_key(text(i)?),
                    "orphan stack row"
                );
                expected[i] = json!({"text":self.replace(text(i)?)});
            }
            "aws_ssm_parameters" => {
                ensure!(
                    columns
                        == [
                            "region",
                            "name",
                            "type",
                            "value",
                            "description",
                            "version",
                            "modified"
                        ],
                    "stack parameter schema changed"
                );
                let name = text(1)?;
                let start = self
                    .stacks
                    .parameters
                    .get(name)
                    .context("unseen stack parameter")?;
                let finish = self
                    .stacks
                    .completed
                    .get(name)
                    .context("incomplete parameter")?;
                if in_window(&left[6], start.0, finish.0) && in_window(&right[6], start.1, finish.1)
                {
                    expected[6] = right[6].clone();
                } else {
                    self.diff(&format!("{path}/modified"));
                }
            }
            _ => return Ok(false),
        }
        if expected != right {
            self.diff(path)
        } else if left != right {
            self.note("bound-stack", path)
        }
        Ok(true)
    }
}

#[test]
fn event_precision_and_stack_generation() -> Result<()> {
    let start = checked("2025-01-01T00:00:00.123000001Z", 1735689600.)?;
    let end = checked("2025-01-01T00:00:00.124Z", 1735689601.)?;
    let cell = |n: f64| json!({"real":n.to_bits()});
    assert!(in_window(&cell(1735689600.123), start, end));
    assert!(!in_window(&cell(1735689600.1234), start, end));
    assert!(!in_window(&cell(1735689600.125), start, end));
    assert!(nanos("2025-01-01T00:00:00.1230Z").is_err());
    assert!(checked("2025-01-01T00:00:00Z", 1735689602.).is_err());
    let xml = "<StackId>arn:aws:cloudformation:us-east-1:000000000000:stack/parity-blue/12345678-1234-4234-8234-123456789abc</StackId>";
    assert!(stack(xml, false).is_ok());
    assert!(stack(&xml.replace("-4234-", "-1234-"), false).is_err());
    Ok(())
}
