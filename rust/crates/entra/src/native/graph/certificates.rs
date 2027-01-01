//! Signing certificates of an enterprise application. Only public data
//! crosses the API. A key lives with the active owner of the directory and
//! never in its database.
use super::{
    State,
    answer::{FULL, Fields, INVALID, Item, Outcome, UNAVAILABLE, ok},
    applications::{App, timestamp, years_later},
    hex,
    json::object,
};
use crate::signing::{self, SigningKey};
use std::sync::Arc;
use tenka_sim_rules::{
    entra::directory::{self, MAX_CERTIFICATES},
    policy::equal_fold,
};

const SECOND: i128 = 1_000_000_000;

#[derive(Clone)]
pub(super) struct Certificate {
    pub key: SigningKey,
    pub der: Vec<u8>,
    name: String,
    /// SHA-1 of the certificate. It identifies the certificate and has no part
    /// in a signature.
    thumbprint_bytes: [u8; 20],
    pub thumbprint: String,
    sign_id: String,
    verify_id: String,
    /// The period in seconds since 1970.
    start: i128,
    end: i128,
    /// The same period in the form of Graph.
    period: [String; 2],
}

impl Certificate {
    pub fn valid(&self, now: i128) -> bool {
        directory::in_period(now, self.start * SECOND, self.end * SECOND)
    }

    /// One of the two key credentials of a certificate. Only the one that
    /// verifies has public data.
    pub fn fields(&self, verify: bool, data: bool) -> Fields {
        let [start, end] = &self.period;
        let (usage, kind, id) = if verify {
            ("Verify", "AsymmetricX509Cert", &self.verify_id)
        } else {
            ("Sign", "X509CertAndPassword", &self.sign_id)
        };
        let key = if verify && data {
            Item::bytes(&self.der)
        } else {
            Item::Null
        };
        Fields::from([
            ("displayName", (&self.name).into()),
            ("customKeyIdentifier", Item::bytes(&self.thumbprint_bytes)),
            ("startDateTime", start.into()),
            ("endDateTime", end.into()),
            ("keyId", id.into()),
            ("type", kind.into()),
            ("usage", usage.into()),
            ("key", key),
        ])
    }
}

/// The name of a new certificate and the wanted end of its period.
fn wanted(body: &str) -> Option<(String, Option<i128>)> {
    let values =
        object(body, &["displayName", "endDateTime"]).or_else(|| object(body, &["displayName"]))?;
    let name = values.field("displayName");
    name.strip_prefix("CN=")
        .filter(|common| !common.trim().is_empty())?;
    let end = match values.find("endDateTime") {
        Some(_) => Some(instant(&values.field("endDateTime"))?),
        None => None,
    };
    Some((name, end))
}

/// An RFC 3339 time in nanoseconds since 1970. An hour can have one digit, and
/// a comma can come before the fraction.
fn instant(text: &str) -> Option<i128> {
    let number = |text: &str, max: i32| {
        let digits = !text.is_empty() && text.bytes().all(|b| b.is_ascii_digit());
        let value = digits.then(|| text.parse::<i32>().ok())??;
        (value <= max).then_some(value)
    };
    let two = |text: &str, max| (text.len() == 2).then(|| number(text, max))?;
    let (date, time) = text.split_once('T')?;
    let (year, date) = date.split_at_checked(4)?;
    let (month, day) = date.strip_prefix('-')?.split_once('-')?;
    let month = time::Month::try_from(u8::try_from(two(month, 12)?).ok()?).ok()?;
    let day = u8::try_from(two(day, 31)?).ok()?;
    let date = time::Date::from_calendar_date(number(year, 9999)?, month, day).ok()?;
    let (hour, time) = time.split_once(':')?;
    let (minute, time) = time.split_once(':')?;
    let (second, mut rest) = time.split_at_checked(2)?;
    let hour = (hour.len() <= 2).then(|| number(hour, 23))??;
    let seconds = (hour * 60 + two(minute, 59)?) * 60 + two(second, 59)?;
    let mut nanos = 0;
    if let Some(fraction) = rest.strip_prefix(['.', ',']) {
        let digits = fraction
            .find(|c: char| !c.is_ascii_digit())
            .unwrap_or(fraction.len());
        let used = &fraction[..digits.min(9)];
        nanos = format!("{used:0<9}").parse::<i128>().ok()?;
        rest = (digits > 0).then_some(&fraction[digits..])?;
    }
    let offset = match rest.split_at_checked(1)? {
        ("Z", "") => 0,
        (sign @ ("+" | "-"), zone) => {
            let (hours, minutes) = zone.split_once(':')?;
            let offset = (two(hours, 24)? * 60 + two(minutes, 60)?) * 60;
            if sign == "-" { -offset } else { offset }
        }
        _ => return None,
    };
    let midnight = date.midnight().assume_utc().unix_timestamp_nanos();
    Some(midnight + i128::from(seconds - offset) * SECOND + nanos)
}

impl State {
    /// The caller found the service principal.
    pub(super) fn issue_certificate(&mut self, principal: &str, body: &str) -> Outcome {
        let (name, wanted) = wanted(body).ok_or(INVALID)?;
        let now = self.now();
        let latest = years_later(now, 3)?;
        let (start, end) =
            directory::period(now, wanted.unwrap_or(latest), latest).ok_or(INVALID)?;
        let ids = [self.id()?, self.id()?];
        let app = self.principal_mut(principal).ok_or(UNAVAILABLE)?;
        let live = |certificate: &Arc<Certificate>| now < certificate.end * SECOND;
        app.certificates.retain(live);
        app.preferred = app.preferred.take().filter(live);
        if app.certificates.len() >= MAX_CERTIFICATES {
            return Err(FULL);
        }
        let seconds = |time: i128| i64::try_from(time).map_err(|_| UNAVAILABLE);
        let common = name.strip_prefix("CN=").unwrap_or_default();
        let (key, der) =
            signing::create(common, seconds(start)?, seconds(end)?).map_err(|_| UNAVAILABLE)?;
        // Creating a key takes time. Another owner can have come meanwhile.
        if !self.current() {
            return Err(UNAVAILABLE);
        }
        let thumbprint_bytes = openssl::sha::sha1(&der);
        let [sign_id, verify_id] = ids;
        let certificate = Certificate {
            key,
            der,
            name,
            thumbprint_bytes,
            thumbprint: hex(&thumbprint_bytes).to_ascii_uppercase(),
            sign_id,
            verify_id,
            start,
            end,
            period: [timestamp(start)?, timestamp(end)?],
        };
        let mut fields = certificate.fields(true, true);
        fields.insert("thumbprint", (&certificate.thumbprint).into());
        let app = self.principal_mut(principal).ok_or(UNAVAILABLE)?;
        app.certificates.push(Arc::new(certificate));
        ok(fields)
    }
}

/// Selects a certificate for signing. Repeating the current choice changes
/// nothing. Every other choice is a new one, also of an earlier certificate,
/// and retires the signers of the previous one.
pub(super) fn select(app: &mut App, thumbprint: &str, now: i128) -> bool {
    let Some(found) = app
        .certificates
        .iter()
        .find(|c| equal_fold(&c.thumbprint, thumbprint) && c.valid(now))
    else {
        return false;
    };
    let same = |current: &Arc<Certificate>| current.sign_id == found.sign_id;
    if !app.preferred.as_ref().is_some_and(same) {
        app.preferred = Some(Arc::new(found.as_ref().clone()));
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn times_have_the_form_of_rfc_3339() {
        let base = instant("2026-05-04T03:02:01Z").unwrap();
        for (text, later) in [
            ("2026-05-04T3:02:01Z", 0),
            ("2026-05-04T03:02:01.5Z", 500_000_000),
            ("2026-05-04T03:02:01,0000000019Z", 1),
            ("2026-05-04T05:02:01+02:00", 0),
            ("2026-05-03T03:02:01-24:00", 0),
        ] {
            assert_eq!(instant(text), Some(base + later), "{text}");
        }
        for refused in [
            "",
            "2026-05-04",
            "2026-02-29T03:02:01Z",
            "2026-05-04T24:02:01Z",
            "2026-05-04T003:02:01Z",
            "2026-05-04T03:02:60Z",
            "2026-05-04T03:02:01",
            "2026-05-04T03:02:01.Z",
            "2026-05-04T03:02:01z",
            "2026-05-04T03:02:01Zx",
            "2026-05-04T03:02:01+2:00",
            "2026-5-04T03:02:01Z",
            "+026-05-04T03:02:01Z",
        ] {
            assert_eq!(instant(refused), None, "{refused}");
        }
    }
}
