//! The caller selects the scope and service, independently of the command.
//! No request lifetime is attached to an accepted operation.
use super::{
    Deadline, Error, Key, MAX_WIRE_MILLIS, OBSERVATION_TIMEOUT, Result,
    scope::{Scope, valid_name},
    wire::{Binding, Snapshot},
};
use crate::probeclock::Clock;
use serde::{Deserialize, Deserializer, Serialize, de::Error as _};

#[cfg(test)]
mod tests;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Command {
    #[serde(deserialize_with = "integer")]
    pub version: i64,
    pub command: String,
    pub binding: Binding,
    pub service: String,
    pub key: String,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "present"
    )]
    pub deadline: Option<CommandDeadline>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub struct CommandDeadline {
    pub domain: String,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "time_field"
    )]
    pub epoch_ms: Option<i64>,
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "time_field"
    )]
    pub ticks_ms: Option<i64>,
}

// Go's Decoder.Token reads JSON numbers as binary64. Retain its treatment
// of integral decimal and exponent spellings, without accepting strings.
fn integer<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<i64, D::Error> {
    let raw = <&serde_json::value::RawValue>::deserialize(d)?;
    let n = raw.get().parse::<f64>().map_err(D::Error::custom)?;
    if !(1.0..=MAX_WIRE_MILLIS as f64).contains(&n) || n.trunc() != n {
        return Err(D::Error::custom("invalid command number"));
    }
    Ok(n as i64)
}
fn time_field<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<Option<i64>, D::Error> {
    integer(d).map(Some)
}
// Presence is distinct from JSON null, including on read commands.
fn present<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Option<CommandDeadline>, D::Error> {
    CommandDeadline::deserialize(d).map(Some)
}

fn nonzero_hex<const N: usize>(s: &str) -> Result<[u8; N]> {
    if s.len() != 2 * N
        || !s.bytes().all(|b| matches!(b,b'0'..=b'9' | b'a'..=b'f'))
        || s.bytes().all(|b| b == b'0')
    {
        return Err(Error::Config);
    }
    let mut bytes = [0; N];
    for (index, out) in bytes.iter_mut().enumerate() {
        *out = u8::from_str_radix(&s[index * 2..index * 2 + 2], 16).map_err(|_| Error::Config)?;
    }
    Ok(bytes)
}

pub fn decode(data: &[u8]) -> Result<Command> {
    parse(data, 1).map(|(c, _)| c)
}
pub fn decode_v2(data: &[u8]) -> Result<Command> {
    parse(data, 2).map(|(c, _)| c)
}

fn parse(data: &[u8], version: i64) -> Result<(Command, Key)> {
    // Derived struct visitors reject duplicate members (including escaped
    // duplicates). Require objects explicitly: serde structs also accept
    // positional arrays, which are never part of this protocol.
    if data.is_empty() || data.len() > 2048 || !objects_only(data) {
        return Err(Error::Config);
    }
    let cmd: Command = serde_json::from_slice(data).map_err(|_| Error::Config)?;
    if cmd.version != version || !valid_name(&cmd.service) {
        return Err(Error::Config);
    }
    let binding = &cmd.binding;
    for identity in [
        &binding.owner,
        &binding.deployment,
        &binding.lease,
        &binding.backend_incarnation,
    ] {
        nonzero_hex::<32>(identity)?;
    }
    let key = nonzero_hex::<16>(&cmd.key)?;
    match (cmd.command.as_str(), &cmd.deadline) {
        ("start", Some(d))
            if valid_name(&d.domain)
                && matches!(
                    (version, d.epoch_ms, d.ticks_ms),
                    (1, Some(_), None) | (2, None, Some(_))
                ) => {}
        ("read", None) => (),
        _ => return Err(Error::Config),
    }
    Ok((cmd, key))
}

fn objects_only(data: &[u8]) -> bool {
    // No valid field name or value may contain a literal '['. Escaped
    // occurrences are also rejected by the field grammar after decoding.
    !data.contains(&b'[')
}

#[derive(Clone, Debug)]
pub struct CommandClock {
    pub domain: String,
    pub valid_from_ms: i64,
    pub valid_until_ms: i64,
}

enum Source<'a> {
    Unix(CommandClock, &'a (dyn Fn() -> i64 + Sync)),
    Monotonic(&'a Clock),
}
pub struct Dispatcher<'a> {
    scope: &'a Scope,
    service: String,
    binding: Binding,
    source: Source<'a>,
}
impl<'a> Dispatcher<'a> {
    /// now_ms must come from the provider's qualified Unix clock.
    pub fn new(
        scope: &'a Scope,
        service: &str,
        clock: CommandClock,
        now_ms: &'a (dyn Fn() -> i64 + Sync),
    ) -> Result<Self> {
        if !valid_name(&clock.domain)
            || clock.valid_from_ms < 1
            || clock.valid_until_ms <= clock.valid_from_ms
            || clock.valid_until_ms > MAX_WIRE_MILLIS
        {
            return Err(Error::Config);
        }
        Self::bind(scope, service, Source::Unix(clock, now_ms))
    }

    pub fn new_v2(scope: &'a Scope, service: &str, clock: &'a Clock) -> Result<Self> {
        Self::bind(scope, service, Source::Monotonic(clock))
    }

    fn bind(scope: &'a Scope, service: &str, source: Source<'a>) -> Result<Self> {
        scope.service(service).ok_or(Error::Config)?;
        Ok(Self {
            scope,
            service: service.into(),
            binding: scope.binding().into(),
            source,
        })
    }

    /// None means unknown. Neither a missing snapshot nor an error certifies
    /// that work was never performed or that it can safely be repeated.
    pub fn dispatch(&self, data: &[u8]) -> Result<Option<Snapshot>> {
        let (version, domain) = match &self.source {
            Source::Unix(c, _) => (1, c.domain.as_str()),
            Source::Monotonic(c) => (2, c.domain()),
        };
        let (cmd, key) = parse(data, version)?;
        if self.binding != cmd.binding || self.service != cmd.service {
            return Err(Error::Binding);
        }
        if let Some(deadline) = cmd.deadline {
            if deadline.domain != domain {
                return Err(Error::Config);
            }
            // Discovery of a duplicate must precede clock checks. A target
            // check under the registry lock still guards against key reuse.
            let admission = if let Some(retained) = self.scope.snapshot(key)? {
                if retained.service.name != self.service {
                    return Err(Error::Binding);
                }
                None
            } else {
                Some(self.qualify(deadline)?)
            };
            self.scope.start(admission, key, &self.service)?;
        }
        match self.source {
            Source::Unix(..) => self.scope.wire_snapshot(key),
            Source::Monotonic(c) => self.scope.wire_snapshot_v2(key, c),
        }
    }

    fn qualify(&self, deadline: CommandDeadline) -> Result<Deadline> {
        match &self.source {
            Source::Unix(c, read) => {
                let end = deadline.epoch_ms.ok_or(Error::Config)?;
                if !(c.valid_from_ms..c.valid_until_ms).contains(&read()) || end > c.valid_until_ms
                {
                    return Err(Error::Config);
                }
                if read() >= end {
                    return Err(Error::Deadline);
                }
                Ok(Deadline::Epoch(end))
            }
            Source::Monotonic(c) => {
                let end = deadline.ticks_ms.ok_or(Error::Config)?;
                let now = c.now_ms();
                if end <= now {
                    return Err(Error::Deadline);
                }
                if end - now > OBSERVATION_TIMEOUT.as_millis() as i64 {
                    return Err(Error::Config);
                }
                Ok(Deadline::Monotonic(
                    c.time_at(end).map_err(|_| Error::Config)?,
                ))
            }
        }
    }
}
