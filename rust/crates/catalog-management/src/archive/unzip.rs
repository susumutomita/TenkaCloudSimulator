//! A reader that takes the archives that Go's reader takes. Everything stays in
//! memory: no path of an archive reaches the host.
use super::{CENTRAL, DEFLATED, DESCRIPTOR, END, LOCAL, STREAMED, sum};
use flate2::{Decompress, FlushDecompress, Status};

const END64: &[u8] = b"PK\x06\x06";
const LOCATOR64: &[u8] = b"PK\x06\x07";
const ENCRYPTED: u16 = 1;
const STORED: u16 = 0;

fn word(data: &[u8], at: usize) -> Option<u16> {
    Some(u16::from_le_bytes(*data.get(at..)?.first_chunk()?))
}
fn long(data: &[u8], at: usize) -> Option<u32> {
    Some(u32::from_le_bytes(*data.get(at..)?.first_chunk()?))
}
fn huge(data: &[u8], at: usize) -> Option<u64> {
    Some(u64::from_le_bytes(*data.get(at..)?.first_chunk()?))
}

/// An entry of an archive as its directory describes it.
pub(crate) struct Entry {
    pub name: Vec<u8>,
    pub encrypted: bool,
    /// Neither a link nor a device nor a folder.
    pub regular: bool,
    /// The size that the directory states.
    pub size: u64,
    streamed: bool,
    method: u16,
    crc: u32,
    packed: u64,
    offset: u64,
}

/// Why there is no further entry.
enum Stop {
    /// Something else follows.
    Other,
    /// The data has ended.
    Ended,
}

impl Entry {
    /// The entry at a place of the directory, and the place after it.
    fn read(data: &[u8], at: usize) -> Result<(Self, usize), Stop> {
        if at >= data.len() {
            return Err(Stop::Ended);
        }
        Self::parse(data, at).ok_or(Stop::Other)
    }

    fn parse(data: &[u8], at: usize) -> Option<(Self, usize)> {
        let header = data.get(at..at.checked_add(46)?)?;
        if !header.starts_with(CENTRAL) {
            return None;
        }
        let lengths = [28, 30, 32].map(|at| word(header, at).unwrap_or_default());
        let [name, extra, comment] = lengths.map(usize::from);
        let end = at + 46 + name + extra + comment;
        let rest = data.get(at + 46..end)?;
        let name = rest[..name].to_vec();
        let mut entry = Self {
            encrypted: word(header, 8)? & ENCRYPTED != 0,
            streamed: word(header, 8)? & STREAMED != 0,
            method: word(header, 10)?,
            crc: long(header, 16)?,
            packed: long(header, 20)?.into(),
            size: long(header, 24)?.into(),
            offset: long(header, 42)?.into(),
            regular: regular(word(header, 4)? >> 8, long(header, 38)?)
                && name.last() != Some(&b'/'),
            name,
        };
        entry.extend(&rest[entry.name.len()..][..extra])?;
        Some((entry, end))
    }

    /// Take the sizes of the zip64 field in place of the largest ones.
    fn extend(&mut self, mut extra: &[u8]) -> Option<()> {
        const FULL: u64 = u32::MAX as u64;
        while let (Some(tag), Some(length)) = (word(extra, 0), word(extra, 2)) {
            let Some(mut field) = extra.get(4..4 + usize::from(length)) else {
                break;
            };
            extra = &extra[4 + field.len()..];
            if tag != 1 {
                continue;
            }
            for value in [&mut self.size, &mut self.packed, &mut self.offset] {
                if *value == FULL {
                    *value = huge(field, 0)?;
                    field = &field[8..];
                }
            }
        }
        Some(())
    }

    /// The content, if it is what the directory states.
    pub(crate) fn content(&self, data: &[u8]) -> Option<Vec<u8>> {
        let start = usize::try_from(self.offset).ok()?;
        let header = data.get(start..)?.get(..30)?;
        if !header.starts_with(LOCAL) {
            return None;
        }
        let names = usize::from(word(header, 26)?) + usize::from(word(header, 28)?);
        let start = start + 30 + names;
        let end = start.checked_add(usize::try_from(self.packed).ok()?)?;
        let packed = data.get(start..end.min(data.len()).max(start))?;
        let size = usize::try_from(self.size).ok()?;
        let content = match self.method {
            STORED => packed.to_vec(),
            DEFLATED => {
                let mut content = Vec::with_capacity(size + 1);
                let mut state = Decompress::new(false);
                let status = state.decompress_vec(packed, &mut content, FlushDecompress::Finish);
                if !matches!(status, Ok(Status::StreamEnd)) {
                    return None;
                }
                content
            }
            _ => return None,
        };
        let same = sum(&content) == self.crc;
        let right = if self.streamed {
            let sums = data.get(end..)?;
            let at = if sums.starts_with(DESCRIPTOR) { 4 } else { 0 };
            sums.len() >= at + 12 && long(sums, at)? == self.crc && same
        } else {
            self.crc == 0 || same
        };
        (content.len() == size && right).then_some(content)
    }
}

/// What the attributes say about a file, by the system that wrote them.
fn regular(system: u16, attributes: u32) -> bool {
    match system {
        // Unix and macOS
        3 | 19 => !matches!(attributes >> 28, 0x1 | 0x2 | 0x4 | 0x6 | 0xa | 0xc),
        // MS-DOS, NTFS and VFAT
        0 | 11 | 14 => attributes & 0x10 == 0,
        _ => true,
    }
}

/// Where the directory ends: its records, its size and its offset.
struct End {
    at: usize,
    records: u64,
    size: u64,
    offset: u64,
}

/// The last end record that is complete.
fn end(data: &[u8]) -> Option<End> {
    let mut at = None;
    for length in [1024, 65 * 1024] {
        let start = data.len().saturating_sub(length);
        let tail = &data[start..];
        let last = tail.len().checked_sub(22)?;
        if let Some(found) = (0..=last).rev().find(|&at| tail[at..].starts_with(END)) {
            // An archive with a cut comment is none.
            if found + 22 + usize::from(word(tail, found + 20)?) <= tail.len() {
                at = Some(start + found);
                break;
            }
        }
        if start == 0 {
            break;
        }
    }
    let at = at?;
    let mut out = End {
        at,
        records: word(data, at + 10)?.into(),
        size: long(data, at + 12)?.into(),
        offset: long(data, at + 16)?.into(),
    };
    let full = out.records == 0xffff || out.size == 0xffff_ffff || out.offset == 0xffff_ffff;
    let locator = at.checked_sub(20).map(|at| &data[at..]);
    if full
        && let Some(locator) = locator.filter(|one| one.starts_with(LOCATOR64))
        && long(locator, 4)? == 0
        && long(locator, 16)? == 1
    {
        let at = usize::try_from(huge(locator, 8)?).ok()?;
        let record = data.get(at..)?.get(..56)?;
        if !record.starts_with(END64) {
            return None;
        }
        out = End {
            at,
            records: huge(record, 32)?,
            size: huge(record, 40)?,
            offset: huge(record, 48)?,
        };
    }
    Some(out)
}

/// The entries of an archive, or nothing for data that is none.
pub(crate) fn unzip(data: &[u8]) -> Option<Vec<Entry>> {
    let end = end(data)?;
    let (size, offset) = (
        i64::try_from(end.size).ok()?,
        i64::try_from(end.offset).ok()?,
    );
    // Data in front of the archive moves all of its offsets.
    let mut base = i64::try_from(end.at)
        .ok()?
        .checked_sub(size)?
        .checked_sub(offset)?;
    usize::try_from(base + offset)
        .ok()
        .filter(|&at| at < data.len())?;
    if base > 0 && Entry::read(data, usize::try_from(offset).ok()?).is_ok() {
        base = 0;
    }
    let mut at = usize::try_from(base + offset).ok()?;
    let mut entries = Vec::new();
    let stopped = loop {
        match Entry::read(data, at) {
            Ok((mut entry, next)) => {
                // Such an entry is listed, but it has no content.
                entry.offset = entry.offset.checked_add_signed(base).unwrap_or(u64::MAX);
                entries.push(entry);
                at = next;
            }
            Err(stop) => break stop,
        }
    };
    // The count holds 16 bits only.
    let complete = entries.len() as u16 == end.records as u16;
    (complete && matches!(stopped, Stop::Other)).then_some(entries)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::archive::{Part, zip};

    #[test]
    fn an_archive_is_read_as_it_was_written() {
        let time = time::macros::datetime!(2026-11-06 12:34:57 UTC);
        let text = "line of text\n".repeat(5000);
        let parts = [("a b.txt", text.as_bytes()), ("資料.bin", &[0, 1, 2][..])];
        let parts = parts.map(|(name, data)| Part {
            name,
            data,
            modified: Some(time),
        });
        let data = zip(&parts).unwrap();
        for data in [data.clone(), [b"front".as_slice(), &data].concat()] {
            let entries = unzip(&data).unwrap();
            assert_eq!(entries.len(), 2);
            for (entry, part) in entries.iter().zip(&parts) {
                assert!(entry.regular && !entry.encrypted);
                assert_eq!(entry.name, part.name.as_bytes());
                assert_eq!(entry.content(&data).unwrap(), part.data);
            }
        }
        assert!(unzip(&data[..data.len() - 1]).is_none());
        let mut changed = data;
        changed[30 + 7 + 9 + 20] ^= 1;
        assert!(unzip(&changed).unwrap()[0].content(&changed).is_none());
        for (system, attributes, file) in [
            (3, 0o100644 << 16, true),
            (3, 0o120777 << 16, false),
            (3, 0o040755 << 16, false),
            (0, 0x10, false),
            (0, 0x20, true),
        ] {
            assert_eq!(regular(system, attributes), file);
        }
    }
}
