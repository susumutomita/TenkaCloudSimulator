//! Engagement plans and what an engagement still has to do, as values.
use serde::{Deserialize, Serialize};
use tenka_sim_aws_catalog::{
    attach::{Checked, fault, text},
    dispatch::Fields,
    raw::{self, Raw},
    store::Row,
    value::{Failure, stamp},
};
use time::OffsetDateTime;

/// Documented quotas.
const STAGES: usize = 10;
const TARGETS: usize = 10;
/// The pages that one engagement may have, those of later stages included:
/// as many as the quotas give one contact.
const STEPS: usize = 100;

/// Private members of a document. The projection onto official shapes drops
/// them.
pub(super) const CODE: &str = "simulatorCode";
pub(super) const PROGRESS: &str = "simulatorProgress";
pub(super) const DUE: &str = "simulatorDue";
/// The end of the state and its pages that are still to come, for the limits
/// of a Region.
pub(super) const ENDS: &str = "simulatorEnds";
pub(super) const LEFT: &str = "simulatorLeft";

pub(super) fn refuse(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}

/// One target of a stage: a channel, or a contact whose acknowledgement may
/// end the escalation.
#[derive(Debug, PartialEq)]
pub(super) struct Target<'a> {
    pub arn: &'a str,
    pub contact: bool,
    pub essential: bool,
}

fn items<'a>(fields: &'a Fields, key: &str) -> &'a [Raw] {
    match fields.get(key) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}

fn object(value: Option<&Raw>) -> Option<&Fields> {
    match value {
        Some(Raw::Object(fields)) => Some(fields),
        _ => None,
    }
}

pub(super) fn stages(document: &Fields) -> impl Iterator<Item = &Fields> {
    object(document.get("Plan"))
        .map_or(&[][..], |plan| items(plan, "Stages"))
        .iter()
        .filter_map(|stage| object(Some(stage)))
}

/// A stage engages a target once, however often it names it.
pub(super) fn targets(stage: &Fields) -> Vec<Target<'_>> {
    let mut out: Vec<Target<'_>> = Vec::new();
    for item in items(stage, "Targets") {
        let Some(target) = object(Some(item)) else {
            continue;
        };
        let next = if let Some(info) = object(target.get("ContactTargetInfo")) {
            Target {
                arn: text(info, "ContactId"),
                contact: true,
                essential: info.get("IsEssential") == Some(&Raw::Bool(true)),
            }
        } else if let Some(info) = object(target.get("ChannelTargetInfo")) {
            Target {
                arn: text(info, "ContactChannelId"),
                contact: false,
                essential: false,
            }
        } else {
            continue;
        };
        match out.iter_mut().find(|known| known.arn == next.arn) {
            Some(known) => known.essential |= next.essential,
            None => out.push(next),
        }
    }
    out
}

fn minutes(stage: &Fields) -> i64 {
    match stage.get("DurationInMinutes") {
        Some(Raw::Number(minutes)) => minutes.parse::<f64>().unwrap_or_default() as i64,
        _ => 0,
    }
}

/// The plan of a request, before any read.
pub(super) fn shape(input: &mut Fields) -> Checked {
    if text(input, "Type") == "ONCALL_SCHEDULE" {
        return Err(refuse(
            "The simulator has no rotations; create a contact of type PERSONAL or ESCALATION.",
        ));
    }
    if object(input.get("Plan")).is_some_and(|plan| !items(plan, "RotationIds").is_empty()) {
        return Err(refuse("The simulator has no rotations; omit RotationIds."));
    }
    if stages(input).count() > STAGES {
        return Err(fault(
            "limit",
            "",
            format!("A plan has at most {STAGES} stages."),
        ));
    }
    for stage in stages(input) {
        let targets = items(stage, "Targets");
        if targets
            .iter()
            .any(|target| object(Some(target)).map_or(0, |target| target.len()) != 1)
        {
            return Err(refuse(
                "A target has either ChannelTargetInfo or ContactTargetInfo.",
            ));
        }
        if minutes(stage) == 0 && targets.is_empty() {
            return Err(refuse(
                "DurationInMinutes can only be 0 if the stage has a target.",
            ));
        }
    }
    Ok(())
}

/// Every target exists and suits the type of the contact. `find` reads the
/// resource of an ARN.
pub(super) fn check<E: From<Failure>>(
    contact: &Row,
    find: impl Fn(&str) -> Result<Option<Row>, E>,
) -> Result<(), E> {
    let escalation = text(&contact.document, "Type") == "ESCALATION";
    for stage in stages(&contact.document) {
        let targets = targets(stage);
        if !escalation && targets.len() > TARGETS {
            return Err(fault(
                "limit",
                "",
                format!("A stage has at most {TARGETS} contact channels."),
            )
            .into());
        }
        for Target {
            arn,
            contact: person,
            ..
        } in targets
        {
            if person != escalation {
                return Err(refuse("A PERSONAL contact engages its contact channels, and an ESCALATION plan engages contacts.").into());
            }
            let found = find(arn)?.filter(|found| found.region == contact.region);
            let suits = found.is_some_and(|found| {
                if escalation {
                    found.kind == super::CONTACT && text(&found.document, "Type") == "PERSONAL"
                } else {
                    found.kind == super::CHANNEL && found.parent == contact.id
                }
            });
            if !suits {
                let wanted = if escalation {
                    "PERSONAL contact of this Region"
                } else {
                    "contact channel of this contact"
                };
                return Err(refuse(format!("The plan names {arn}, which is no {wanted}.")).into());
            }
        }
    }
    State::planned(contact, 0, find)?;
    Ok(())
}

/// A phone number is + and 8 to 15 digits, and an email address has one @.
pub(super) fn address(channel: &str, address: Option<&Raw>) -> Checked {
    let text = object(address).map_or("", |address| text(address, "SimpleAddress"));
    let part = |part: &str| {
        !part.is_empty()
            && !part
                .chars()
                .any(|c| matches!(c, '@' | ' ' | '\t' | '\n' | '\r' | '\u{c}'))
    };
    let valid = if channel == "EMAIL" {
        text.split_once('@')
            .is_some_and(|(name, domain)| part(name) && part(domain))
    } else {
        text.strip_prefix('+').is_some_and(|number| {
            (8..=15).contains(&number.len())
                && number.bytes().all(|digit| digit.is_ascii_digit())
                && !number.starts_with('0')
        })
    };
    if valid {
        return Ok(());
    }
    Err(refuse(format!(
        "SimpleAddress is no valid address of a channel of type {channel}."
    )))
}

pub(super) fn time(ms: i64) -> String {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_or_else(|_| String::new(), stamp::format)
}

/// A page that is still to come, in milliseconds of the engine clock.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub(super) struct Step {
    pub at: i64,
    pub channel: String,
}

/// The plan of one contact as an engagement works through it. The stage is
/// that of the escalation plan, or -1 for a contact that was engaged itself.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub(super) struct Track {
    pub contact: String,
    pub stage: i64,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub essential: bool,
    pub start: i64,
    pub end: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub steps: Vec<Step>,
}

/// What an engagement still has to do, as its document keeps it. The end is
/// that of the stages of the escalation plan.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub(super) struct State {
    pub end: i64,
    pub tracks: Option<Vec<Track>>,
}

/// A page that is due, with the contact and the stage that it belongs to.
pub(super) struct Due {
    pub step: Step,
    pub contact: String,
    pub stage: i64,
}

impl Track {
    fn of(contact: &Row, stage: i64, essential: bool, start: i64) -> Self {
        let mut track = Self {
            contact: contact.arn.clone(),
            stage,
            essential,
            start,
            end: start,
            steps: Vec::new(),
        };
        for stage in stages(&contact.document) {
            track.steps.extend(targets(stage).iter().map(|target| Step {
                at: track.end,
                channel: target.arn.into(),
            }));
            track.end += minutes(stage) * 60_000;
        }
        track
    }
}

impl State {
    /// All stages of an engagement that starts now. The plans of its contacts
    /// may have grown since this one was stored.
    pub fn planned<E: From<Failure>>(
        contact: &Row,
        now: i64,
        find: impl Fn(&str) -> Result<Option<Row>, E>,
    ) -> Result<Self, E> {
        if text(&contact.document, "Type") != "ESCALATION" {
            return Ok(Self {
                end: now,
                tracks: Some(vec![Track::of(contact, -1, false, now)]),
            });
        }
        let mut state = Self {
            end: now,
            tracks: None,
        };
        let mut size = 0;
        for (at, stage) in stages(&contact.document).enumerate() {
            for target in targets(stage) {
                // A deleted contact stays in the plans that name it.
                let Some(person) = find(target.arn)? else {
                    continue;
                };
                let track = Track::of(&person, at as i64, target.essential, state.end);
                size += track.steps.len().max(1);
                if size > STEPS {
                    return Err(refuse(format!(
                        "The simulator engages at most {STEPS} contact channels in all stages of one plan, those of its contacts included."
                    ))
                    .into());
                }
                state.tracks.get_or_insert_default().push(track);
            }
            state.end += minutes(stage) * 60_000;
        }
        Ok(state)
    }

    pub fn load(engagement: &Fields) -> Option<Self> {
        serde_json::from_str(text(engagement, PROGRESS)).ok()
    }

    fn tracks(&self) -> &[Track] {
        self.tracks.as_deref().unwrap_or_default()
    }

    pub fn ends(&self) -> i64 {
        self.tracks()
            .iter()
            .fold(self.end, |end, track| end.max(track.end))
    }

    pub fn pages(&self) -> usize {
        self.tracks().iter().map(|track| track.steps.len()).sum()
    }

    pub fn over(&self, engagement: &Fields, now: i64) -> bool {
        stopped(engagement) || self.ends() <= now
    }

    /// Take the pages that are due until now, in the order of their time.
    pub fn due(&mut self, now: i64) -> Vec<Due> {
        let mut due = Vec::new();
        for track in self.tracks.iter_mut().flatten() {
            let (ready, later) = std::mem::take(&mut track.steps)
                .into_iter()
                .partition(|step| step.at <= now);
            let ready: Vec<Step> = ready;
            track.steps = later;
            due.extend(ready.into_iter().map(|step| Due {
                step,
                contact: track.contact.clone(),
                stage: track.stage,
            }));
        }
        due.sort_by_key(|page| page.step.at);
        due
    }

    /// A contact read a page: its stages end, and so do the later stages of
    /// the plan that marked the contact as essential.
    pub fn acknowledged(&mut self, contact: &str, now: i64) {
        let mut stops = false;
        for track in self.tracks.iter_mut().flatten() {
            if track.contact == contact {
                stops |= track.essential && track.start <= now;
                track.steps = Vec::new();
                track.end = track.end.min(now);
            }
        }
        if stops {
            self.end = self.end.min(now);
            if let Some(tracks) = &mut self.tracks {
                tracks.retain(|track| track.start <= now);
            }
        }
    }

    /// Keep the state in the document, with the time of its next page and,
    /// once nothing is left at now, the time at which the engagement ended.
    pub fn save(&self, document: &mut Fields, now: i64) -> Result<(), Failure> {
        let text =
            serde_json::to_string(self).map_err(|_| tenka_sim_aws_catalog::attach::internal())?;
        let number = |n: i64| Raw::Number(n.to_string());
        document.insert(PROGRESS.into(), Raw::String(raw::escape(&text)));
        document.insert(ENDS.into(), number(self.ends()));
        document.insert(LEFT.into(), Raw::Number(self.pages().to_string()));
        document.remove(DUE);
        let steps = self.tracks().iter().flat_map(|track| &track.steps);
        if let Some(due) = steps.map(|step| step.at).min() {
            document.insert(DUE.into(), number(due));
        }
        if !stopped(document) && self.ends() <= now {
            document.insert("StopTime".into(), Raw::String(time(self.ends())));
        }
        Ok(())
    }
}

pub(super) fn stopped(engagement: &Fields) -> bool {
    !matches!(engagement.get("StopTime"), None | Some(Raw::Null))
}
