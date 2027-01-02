//! ZIP32 emission matching archive/zip's streaming file headers. Edits use
//! the validated central directory and copy compressed siblings verbatim.
//! Only in-memory offsets are used; no archive path touches the host.
use std::borrow::Cow;
use tenka_sim_python::package::MAX_CODE_BYTES;
use tenka_sim_rules::aws::deflate::{Level, compress};
use time::{Date, Duration, Month};

const INVALID: &str = "zip: not a valid zip file";
const FULL: &str = "Updated ZIP exceeds 256 KiB.";
type Result<T> = std::result::Result<T, &'static str>;
fn word(b: &[u8], i: usize) -> usize {
    usize::from(u16::from_le_bytes([b[i], b[i + 1]]))
}
fn long(b: &[u8], i: usize) -> usize {
    u32::from_le_bytes(b[i..i + 4].try_into().unwrap()) as usize
}
fn put16(b: &mut [u8], i: usize, n: usize) {
    b[i..i + 2].copy_from_slice(&(n as u16).to_le_bytes());
}
fn put32(b: &mut [u8], i: usize, n: usize) {
    b[i..i + 4].copy_from_slice(&(n as u32).to_le_bytes());
}

fn modified(header: &mut [u8], mut extra: &[u8]) -> Result<u32> {
    // A zero DOS date normalizes to 1979-11-30, as in time.Date.
    let date = word(header, 14);
    let clock = word(header, 12);
    let month = (date >> 5) & 15;
    let year = 1980 + (date >> 9) as i32 + (month as i32 - 1).div_euclid(12);
    let month = Month::try_from(((month + 11) % 12 + 1) as u8).map_err(|_| INVALID)?;
    let day = Date::from_calendar_date(year, month, 1).map_err(|_| INVALID)?;
    let seconds = (clock >> 11) * 3600 + ((clock >> 5) & 63) * 60 + (clock & 31) * 2;
    let local =
        day.midnight() + Duration::days((date & 31) as i64 - 1) + Duration::seconds(seconds as i64);
    let dos = local.assume_utc().unix_timestamp();
    let mut unix = dos;
    while extra.len() >= 4 {
        let n = word(extra, 2);
        let Some(field) = extra.get(4..4 + n) else {
            break;
        };
        match word(extra, 0) {
            0x5455 if n >= 5 && field[0] & 1 != 0 => unix = long(field, 1) as i64,
            0x5855 | 0x000d if n >= 8 => unix = long(field, 4) as i64,
            0x000a if n >= 4 => {
                let mut attributes = &field[4..];
                while attributes.len() >= 4 {
                    let size = word(attributes, 2);
                    let Some(data) = attributes.get(4..4 + size) else {
                        break;
                    };
                    if word(attributes, 0) == 1 && size == 24 {
                        let ticks = i64::from_le_bytes(data[..8].try_into().unwrap());
                        unix = ticks.div_euclid(10_000_000) - 11_644_473_600;
                    }
                    attributes = &attributes[4 + size..];
                }
            }
            _ => {}
        }
        extra = &extra[4 + n..];
    }
    // Extended timestamps are absolute. Go infers the DOS timezone
    // from the closest fifteen-minute offset within UTC-12 to UTC+14.
    let delta = dos - unix;
    let offset = (delta + 450 * delta.signum()) / 900 * 900;
    let offset = if (-43200..=50400).contains(&offset) && (date != 0 || clock != 0) {
        offset
    } else {
        0
    };
    let local = time::OffsetDateTime::from_unix_timestamp(unix + offset).map_err(|_| INVALID)?;
    let date = ((local.year() - 1980) as u16) << 9
        | ((local.month() as u16) << 5)
        | u16::from(local.day());
    put16(header, 14, date.into());
    put16(
        header,
        12,
        (local.hour() as usize) << 11
            | (local.minute() as usize) << 5
            | usize::from(local.second() / 2),
    );
    Ok(unix as u32)
}

#[derive(Default)]
struct Writer {
    local: Vec<u8>,
    central: Vec<u8>,
    count: usize,
}

impl Writer {
    fn entry(
        &mut self,
        mut header: [u8; 46],
        name: &[u8],
        mut extra: Vec<u8>,
        comment: &[u8],
        data: &[u8],
        replace: Option<&[u8]>,
    ) -> Result<()> {
        let mut content = Cow::Borrowed(data);
        if let Some(source) = replace {
            if !data.is_empty() || word(&header, 6) != 0 {
                let unix = modified(&mut header, &extra)?;
                extra.extend([0x55, 0x54, 5, 0, 1]);
                extra.extend(unix.to_le_bytes());
            }
            header[4] = 20;
            put16(&mut header, 6, 20);
            header[8] |= 8;
            content = match word(&header, 10) {
                0 => Cow::Borrowed(source),
                8 => Cow::Owned(compress(source, Level::Archive)),
                _ => return Err("zip: unsupported compression algorithm"),
            };
            put32(&mut header, 16, crc32fast::hash(source) as usize);
            put32(&mut header, 20, content.len());
            put32(&mut header, 24, source.len());
        }
        if extra.len() > 65535 {
            return Err("zip: FileHeader.Extra too long");
        }
        if self.local.len() + content.len() + name.len() + extra.len() > MAX_CODE_BYTES {
            return Err(FULL);
        }
        header[..4].copy_from_slice(b"PK\x01\x02");
        put16(&mut header, 28, name.len());
        put16(&mut header, 30, extra.len());
        put32(&mut header, 34, 0);
        put32(&mut header, 42, self.local.len());
        self.central.extend(header);
        self.central.extend(name);
        self.central.extend(&extra);
        self.central.extend(comment);
        let descriptor = header[8] & 8 != 0;
        self.local.extend(b"PK\x03\x04");
        self.local.extend(&header[6..16]);
        if descriptor {
            self.local.extend([0; 12]);
        } else {
            self.local.extend(&header[16..28]);
        }
        self.local.extend(&header[28..32]);
        self.local.extend(name);
        self.local.extend(extra);
        self.local.extend(content.as_ref());
        if descriptor && !name.ends_with(b"/") {
            self.local.extend(b"PK\x07\x08");
            self.local.extend(&header[16..28]);
        }
        self.count += 1;
        Ok(())
    }
    fn finish(mut self, comment: &[u8]) -> Result<Vec<u8>> {
        let mut end = [0u8; 22];
        end[..4].copy_from_slice(b"PK\x05\x06");
        put16(&mut end, 8, self.count);
        put16(&mut end, 10, self.count);
        put32(&mut end, 12, self.central.len());
        put32(&mut end, 16, self.local.len());
        put16(&mut end, 20, comment.len());
        self.local.extend(self.central);
        self.local.extend(end);
        self.local.extend(comment);
        if self.local.len() > MAX_CODE_BYTES {
            return Err(FULL);
        }
        Ok(self.local)
    }
}

#[cfg(any(test, not(target_family = "wasm"), feature = "browser-stack"))]
pub(super) fn inline(source: &str) -> Result<Vec<u8>> {
    let mut writer = Writer::default();
    let mut header = [0; 46];
    header[10] = 8;
    writer.entry(
        header,
        b"index.py",
        Vec::new(),
        &[],
        &[],
        Some(source.as_bytes()),
    )?;
    writer.finish(&[])
}

// ZIP64 sources can still represent tiny files. Normalize saturated
// directory offsets and sizes before writing the bounded ZIP32 result.
fn bounded_number(data: &[u8], offset: usize) -> Result<usize> {
    let n = u64::from_le_bytes(
        data.get(offset..offset + 8)
            .ok_or(INVALID)?
            .try_into()
            .unwrap(),
    );
    if n > MAX_CODE_BYTES as u64 {
        return Err(INVALID);
    }
    Ok(n as usize)
}
fn normalize_sizes(h: &mut [u8], mut extra: &[u8]) -> Result<()> {
    while extra.len() >= 4 {
        let size = word(extra, 2);
        let Some(field) = extra.get(4..4 + size) else {
            break;
        };
        if word(extra, 0) == 1 {
            let mut i = 0;
            for key in [24, 20, 42] {
                if long(h, key) == u32::MAX as usize {
                    let n =
                        u64::from_le_bytes(field.get(i..i + 8).ok_or(INVALID)?.try_into().unwrap());
                    if n > tenka_sim_python::package::MAX_EXPANDED_BYTES as u64 {
                        return Err(INVALID);
                    }
                    put32(h, key, n as usize);
                    i += 8;
                }
            }
            break;
        }
        extra = &extra[4 + size..];
    }
    Ok(())
}
pub(super) fn replace(code: &[u8], path: &str, source: &str) -> Result<Vec<u8>> {
    let mut writer = Writer::default();
    let end = code
        .windows(22)
        .rposition(|w| w.starts_with(b"PK\x05\x06"))
        .ok_or(INVALID)?;
    let footer = &code[end..];
    let comment = footer.get(22..22 + word(footer, 20)).ok_or(INVALID)?;
    let (last, count, len, relative) = if end >= 20 && code[end - 20..].starts_with(b"PK\x06\x07") {
        let last = bounded_number(code, end - 12)?;
        let record = code.get(last..last + 56).ok_or(INVALID)?;
        if !record.starts_with(b"PK\x06\x06") {
            return Err(INVALID);
        }
        (
            last,
            bounded_number(record, 32)?,
            bounded_number(record, 40)?,
            bounded_number(record, 48)?,
        )
    } else {
        (end, word(footer, 10), long(footer, 12), long(footer, 16))
    };
    let mut pos = last.checked_sub(len).ok_or(INVALID)?;
    let base = pos.checked_sub(relative).ok_or(INVALID)?;
    let mut replaced = false;
    for _ in 0..count {
        let mut h: [u8; 46] = code.get(pos..pos + 46).ok_or(INVALID)?.try_into().unwrap();
        if !h.starts_with(b"PK\x01\x02") {
            return Err(INVALID);
        }
        pos += 46;
        let name = code.get(pos..pos + word(&h, 28)).ok_or(INVALID)?;
        pos += name.len();
        let extra = code.get(pos..pos + word(&h, 30)).ok_or(INVALID)?;
        pos += extra.len();
        let note = code.get(pos..pos + word(&h, 32)).ok_or(INVALID)?;
        pos += note.len();
        normalize_sizes(&mut h, extra)?;
        let start = base
            .checked_add(long(&h, 42))
            .filter(|&n| n <= code.len())
            .ok_or(INVALID)?;
        let local = code.get(start..start + 30).ok_or(INVALID)?;
        let data = start + 30 + word(local, 26) + word(local, 28);
        let raw = code
            .get(data..data.checked_add(long(&h, 20)).ok_or(INVALID)?)
            .ok_or(INVALID)?;
        let target = name == path.as_bytes();
        replaced |= target;
        writer.entry(
            h,
            name,
            extra.into(),
            note,
            raw,
            target.then_some(source.as_bytes()),
        )?;
    }
    if !replaced {
        return Err("Handler source is missing.");
    }
    writer.finish(comment)
}
