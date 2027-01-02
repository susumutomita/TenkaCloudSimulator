//! The directory of an archive, and its files.
use super::{
    DEFLATE, DESCRIPTOR, END, Entry, FORMAT, MAX_16, MAX_32, Result, STORE, TRUNCATED, fail,
};
use flate2::read::DeflateDecoder;
use std::io::{ErrorKind, Read};

/// Numbers in the order in which they are in an archive.
struct Bytes<'a>(&'a [u8]);

impl<'a> Bytes<'a> {
    fn take(&mut self, length: usize) -> Option<&'a [u8]> {
        let (taken, rest) = self.0.split_at_checked(length)?;
        self.0 = rest;
        Some(taken)
    }

    fn number(&mut self, length: usize) -> Option<u64> {
        let bytes = self.take(length)?;
        Some(
            bytes
                .iter()
                .rev()
                .fold(0, |value, byte| value << 8 | u64::from(*byte)),
        )
    }

    fn u16(&mut self) -> Option<u16> {
        self.number(2).map(|value| value as u16)
    }

    fn u32(&mut self) -> Option<u32> {
        self.number(4).map(|value| value as u32)
    }

    fn u64(&mut self) -> Option<u64> {
        self.number(8)
    }

    /// Like `io.ReadFull`.
    fn full(&mut self, length: usize) -> Result<&'a [u8]> {
        let text = if self.0.is_empty() { END } else { TRUNCATED };
        self.take(length).ok_or_else(|| text.into())
    }
}

/// Like `ReadAt`, which wants all bytes.
fn read_at(archive: &[u8], offset: i64, length: usize) -> Result<Bytes<'_>> {
    let Ok(start) = usize::try_from(offset) else {
        return fail("bytes.Reader.ReadAt: negative offset");
    };
    let rest = archive.get(start..).unwrap_or_default();
    match rest.get(..length) {
        Some(bytes) => Ok(Bytes(bytes)),
        None => fail(END),
    }
}

/// Like a section of a file, which ends where the file does.
pub(super) fn section(archive: &[u8], offset: i64, length: u64) -> &[u8] {
    let (Ok(start), Ok(length)) = (usize::try_from(offset), i64::try_from(length)) else {
        return &[];
    };
    let rest = archive.get(start..).unwrap_or_default();
    &rest[..rest.len().min(length as usize)]
}

pub struct Archive<'a> {
    pub(super) source: &'a [u8],
    pub files: Vec<Entry>,
}

struct Directory {
    records: u64,
    size: u64,
    offset: u64,
}

impl<'a> Archive<'a> {
    pub fn new(source: &'a [u8]) -> Result<Self> {
        let (directory, base) = find_directory(source)?;
        let start = base.wrapping_add(directory.offset as i64);
        let mut bytes = Bytes(section(source, start, source.len() as u64));
        let mut files = Vec::new();
        // The number of files is the last 16 bits of it. So read headers until one is
        // bad, and report that only if the number is wrong.
        let last = loop {
            match read_header(&mut bytes) {
                Ok(mut file) => {
                    file.offset = file.offset.wrapping_add(base);
                    files.push(file);
                }
                Err(error) if error == FORMAT || error == TRUNCATED => break error,
                Err(error) => return Err(error),
            }
        };
        if files.len() as u16 != directory.records as u16 {
            return Err(last);
        }
        Ok(Self { source, files })
    }

    pub(super) fn body(&self, file: &Entry) -> Result<i64> {
        let mut header = read_at(self.source, file.offset, 30)?;
        if header.u32() != Some(0x0403_4b50) {
            return fail(FORMAT);
        }
        header.take(22);
        let lengths = header.u16().zip(header.u16());
        let (name, extra) = lengths.ok_or(FORMAT)?;
        Ok(file
            .offset
            .wrapping_add(30 + i64::from(name) + i64::from(extra)))
    }

    /// The content of a file, with its size and its checksum compared.
    pub fn open(&self, file: &Entry) -> Result<Vec<u8>> {
        self.read(file, u64::MAX).map(Option::unwrap_or_default)
    }

    /// The content of a file, unless it has more than `most` bytes.
    pub fn read(&self, file: &Entry, most: u64) -> Result<Option<Vec<u8>>> {
        let body = self.body(file)?;
        if file.is_folder() {
            return if file.uncompressed == 0 {
                Ok(Some(Vec::new()))
            } else {
                fail(FORMAT)
            };
        }
        let data = section(self.source, body, file.compressed);
        let mut content = Vec::new();
        let limit = file.uncompressed.min(most).saturating_add(1);
        let failed = match file.method {
            STORE => data.take(limit).read_to_end(&mut content).err(),
            DEFLATE => {
                let mut decoder = DeflateDecoder::new(data).take(limit);
                let failed = decoder.read_to_end(&mut content).err();
                failed.map(|error| match error.kind() {
                    ErrorKind::UnexpectedEof => error,
                    _ => std::io::Error::other(format!(
                        "flate: corrupt input before offset {}",
                        decoder.get_ref().total_in()
                    )),
                })
            }
            _ => return fail("zip: unsupported compression algorithm"),
        };
        if content.len() as u64 > file.uncompressed {
            return fail(FORMAT);
        }
        if content.len() as u64 > most {
            return Ok(None);
        }
        if let Some(error) = failed {
            return Err(match error.kind() {
                ErrorKind::UnexpectedEof => TRUNCATED.into(),
                _ => error.to_string(),
            });
        }
        if content.len() as u64 != file.uncompressed {
            return fail(TRUNCATED);
        }
        let sum = crc32fast::hash(&content);
        if file.flags & DESCRIPTOR != 0 {
            let after = body.wrapping_add(file.compressed as i64);
            let mut descriptor = Bytes(section(self.source, after, 16));
            let mut stated = descriptor.full(4).map_err(|_| TRUNCATED)?;
            if stated == [0x50, 0x4b, 7, 8] {
                stated = descriptor.full(12).map_err(|_| TRUNCATED)?;
            } else {
                descriptor.full(8).map_err(|_| TRUNCATED)?;
            }
            if Bytes(stated).u32() != Some(file.crc32) || sum != file.crc32 {
                return fail("zip: checksum error");
            }
        } else if file.crc32 != 0 && sum != file.crc32 {
            return fail("zip: checksum error");
        }
        Ok(Some(content))
    }
}

fn find_directory(archive: &[u8]) -> Result<(Directory, i64)> {
    let size = archive.len();
    let mut found = None;
    for length in [1024, 65 * 1024] {
        let start = size.saturating_sub(length);
        found = find_end(&archive[start..]).map(|at| start + at);
        if found.is_some() || start == 0 {
            break;
        }
    }
    let mut end = found.ok_or(FORMAT)?;
    let mut bytes = Bytes(&archive[end + 10..]);
    let fields = (|| {
        let directory = Directory {
            records: bytes.number(2)?,
            size: bytes.number(4)?,
            offset: bytes.number(4)?,
        };
        Some((directory, usize::from(bytes.u16()?)))
    })();
    let (mut directory, comment) = fields.ok_or(FORMAT)?;
    if comment > bytes.0.len() {
        return fail("zip: invalid comment length");
    }
    // Go compares the size with the largest number of 16 bits, too.
    let is_zip64 =
        directory.records == MAX_16 || directory.size == MAX_16 || directory.offset == MAX_32;
    if is_zip64 && let Some(at) = find_zip64_end(archive, end)? {
        let mut bytes = read_at(archive, at, 56)?;
        if bytes.u32() != Some(0x0606_4b50) {
            return fail(FORMAT);
        }
        bytes.take(28);
        let mut next = || bytes.u64().ok_or(FORMAT);
        directory = Directory {
            records: next()?,
            size: next()?,
            offset: next()?,
        };
        end = at as usize;
    }
    if directory.size > i64::MAX as u64 || directory.offset > i64::MAX as u64 {
        return fail(FORMAT);
    }
    let base = (end as i64)
        .wrapping_sub(directory.size as i64)
        .wrapping_sub(directory.offset as i64);
    let start = base.wrapping_add(directory.offset as i64);
    if start < 0 || start >= size as i64 {
        return fail(FORMAT);
    }
    // Some archives state a wrong place, which would be right without anything before
    // the archive.
    let plain = section(archive, directory.offset as i64, size as u64);
    let base = if base > 0 && read_header(&mut Bytes(plain)).is_ok() {
        0
    } else {
        base
    };
    Ok((directory, base))
}

fn find_end(block: &[u8]) -> Option<usize> {
    let last = block.len().checked_sub(22)?;
    let at = (0..=last)
        .rev()
        .find(|at| block[*at..].starts_with(&[0x50, 0x4b, 5, 6]))?;
    let comment = Bytes(&block[at + 20..]).u16()?;
    (usize::from(comment) + 22 + at <= block.len()).then_some(at)
}

/// Where the end of a directory with larger numbers begins, if there is one.
fn find_zip64_end(archive: &[u8], end: usize) -> Result<Option<i64>> {
    let Some(at) = end.checked_sub(20) else {
        return Ok(None);
    };
    let mut bytes = read_at(archive, at as i64, 20)?;
    let found = bytes.u32() == Some(0x0706_4b50) && bytes.u32() == Some(0);
    let place = bytes.u64().filter(|_| found);
    let one = bytes.u32() == Some(1);
    Ok(place
        .filter(|_| one)
        .map(|at| at as i64)
        .filter(|at| *at >= 0))
}

fn read_header(bytes: &mut Bytes) -> Result<Entry> {
    let mut header = Bytes(bytes.full(46)?);
    if header.u32() != Some(0x0201_4b50) {
        return fail(FORMAT);
    }
    let fields = (|| {
        let mut file = Entry {
            creator: header.u16()?,
            reader: header.u16()?,
            flags: header.u16()?,
            method: header.u16()?,
            time: header.u16()?,
            date: header.u16()?,
            crc32: header.u32()?,
            compressed: header.number(4)?,
            uncompressed: header.number(4)?,
            ..Entry::default()
        };
        let lengths = [header.u16()?, header.u16()?, header.u16()?].map(usize::from);
        header.take(4)?;
        file.external = header.u32()?;
        file.offset = i64::from(header.u32()?);
        Some((file, lengths))
    })();
    let (mut file, [name, extra, comment]) = fields.ok_or(FORMAT)?;
    let texts = match name + extra + comment {
        0 => &[],
        length => bytes.full(length)?,
    };
    file.name = texts[..name].into();
    file.extra = texts[name..name + extra].into();
    file.comment = texts[name + extra..].into();
    read_sizes(&mut file)?;
    Ok(file)
}

/// Takes the numbers that have no room in the header itself.
fn read_sizes(file: &mut Entry) -> Result {
    let mut uncompressed = file.uncompressed == MAX_32;
    let mut compressed = file.compressed == MAX_32;
    let mut offset = file.offset == MAX_32 as i64;
    let extra = std::mem::take(&mut file.extra);
    let mut fields = Bytes(&extra);
    while let (Some(tag), Some(length)) = (fields.u16(), fields.u16())
        && let Some(field) = fields.take(length.into())
    {
        if tag != 1 {
            continue;
        }
        let mut field = Bytes(field);
        if std::mem::take(&mut uncompressed) {
            file.uncompressed = field.u64().ok_or(FORMAT)?;
        }
        if std::mem::take(&mut compressed) {
            file.compressed = field.u64().ok_or(FORMAT)?;
        }
        if std::mem::take(&mut offset) {
            file.offset = field.u64().ok_or(FORMAT)? as i64;
        }
    }
    file.extra = extra;
    if compressed || offset {
        return fail(FORMAT);
    }
    Ok(())
}
