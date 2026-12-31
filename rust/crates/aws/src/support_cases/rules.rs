//! Decisions over validated request values and counts read by the transaction.
#[derive(Debug, PartialEq)]
pub enum Error {
    AccessDeniedException,
    Invalid,
    CaseIdNotFound,
    Internal,
    UnknownOperationException,
    CaseCreationLimitExceeded,
    AttachmentSetIdNotFound,
    AttachmentSetExpired,
    AttachmentSetSizeLimitExceeded,
    AttachmentLimitExceeded,
    AttachmentIdNotFound,
}

pub fn case_fields<'a>(
    subject: &str,
    service: &str,
    language: &'a str,
    kind: &'a str,
) -> Result<(&'a str, &'a str), Error> {
    if !(1..=256).contains(&subject.chars().count())
        || !matches!(service, "" | "sentinel-report-incident")
    {
        return Err(Error::Invalid);
    }
    let language = match language {
        "" => "en",
        "ja" | "en" => language,
        _ => return Err(Error::Invalid),
    };
    let kind = match kind {
        "" => "technical",
        "technical" | "customer-service" => kind,
        _ => return Err(Error::Invalid),
    };
    Ok((language, kind))
}

pub fn case_capacity(count: i64) -> Result<(), Error> {
    if count >= 256 {
        Err(Error::CaseCreationLimitExceeded)
    } else {
        Ok(())
    }
}

pub fn communication(body: &str, count: i64) -> Result<(), Error> {
    if !(1..=8000).contains(&body.chars().count()) || count >= 4096 {
        Err(Error::Invalid)
    } else {
        Ok(())
    }
}

pub fn file(name: &str, size: usize) -> Result<(), Error> {
    if !(1..=255).contains(&name.chars().count()) {
        return Err(Error::Invalid);
    }
    if size > 64 << 10 {
        return Err(Error::AttachmentSetSizeLimitExceeded);
    }
    Ok(())
}

pub fn file_capacity(used: i64, additional: i64) -> Result<(), Error> {
    if used > (32 << 20) - additional {
        Err(Error::Invalid)
    } else {
        Ok(())
    }
}
pub fn set_capacity(active: i64) -> Result<(), Error> {
    if active >= 128 {
        Err(Error::AttachmentLimitExceeded)
    } else {
        Ok(())
    }
}
pub fn append_files(existing: i64, extra: usize) -> Result<(), Error> {
    if existing + extra as i64 > 3 {
        Err(Error::AttachmentSetSizeLimitExceeded)
    } else {
        Ok(())
    }
}

pub fn expiry(until: Option<i64>, now: i64) -> Result<i64, Error> {
    match until {
        None => Err(Error::AttachmentSetIdNotFound),
        Some(t) if t <= now => Err(Error::AttachmentSetExpired),
        Some(t) => Ok(t),
    }
}
