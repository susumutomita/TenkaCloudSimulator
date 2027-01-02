//! A new archive.
use super::{Archive, DEFLATE, DESCRIPTOR, Entry, MAX_16, MAX_32, Result, fail, read::section};
use tenka_sim_rules::aws::deflate::{self, Level};

#[derive(Default)]
pub struct Writer {
    output: Vec<u8>,
    files: Vec<Entry>,
}

impl Writer {
    fn put(&mut self, numbers: &[(usize, u64)]) {
        for (length, number) in numbers {
            self.output
                .extend_from_slice(&number.to_le_bytes()[..*length]);
        }
    }

    fn begin(&mut self, mut file: Entry, sized: bool) -> Result<Entry> {
        file.offset = self.output.len() as i64;
        if file.name.len() as u64 > MAX_16 {
            return fail("zip: FileHeader.Name too long");
        }
        if file.extra.len() as u64 > MAX_16 {
            return fail("zip: FileHeader.Extra too long");
        }
        let sizes = if sized {
            [
                file.crc32.into(),
                file.compressed.min(MAX_32),
                file.uncompressed.min(MAX_32),
            ]
        } else {
            [0; 3]
        };
        self.put(&[
            (4, 0x0403_4b50),
            (2, file.reader.into()),
            (2, file.flags.into()),
            (2, file.method.into()),
            (2, file.time.into()),
            (2, file.date.into()),
            (4, sizes[0]),
            (4, sizes[1]),
            (4, sizes[2]),
            (2, file.name.len() as u64),
            (2, file.extra.len() as u64),
        ]);
        self.output.extend_from_slice(&file.name);
        self.output.extend_from_slice(&file.extra);
        Ok(file)
    }

    fn describe(&mut self, file: &Entry) {
        let length = if file.is_zip64() { 8 } else { 4 };
        self.put(&[
            (4, 0x0807_4b50),
            (4, file.crc32.into()),
            (length, file.compressed),
            (length, file.uncompressed),
        ]);
    }

    /// Adds a file without a time.
    pub fn create(&mut self, name: &[u8], content: &[u8]) -> Result {
        self.add(name, None, content)
    }

    /// Adds a file without a time that has these permissions in Unix.
    pub fn create_as(&mut self, name: &[u8], permissions: u16, content: &[u8]) -> Result {
        self.add(name, Some(permissions), content)
    }

    fn add(&mut self, name: &[u8], permissions: Option<u16>, content: &[u8]) -> Result {
        const UNIX: u16 = 3 << 8;
        const REGULAR: u32 = 0o100_000;
        let mut file = self.begin(
            Entry {
                creator: 20 | permissions.map_or(0, |_| UNIX),
                external: permissions.map_or(0, |mode| (REGULAR | u32::from(mode)) << 16),
                reader: 20,
                flags: DESCRIPTOR | unicode(name),
                method: DEFLATE,
                name: name.into(),
                ..Entry::default()
            },
            false,
        )?;
        let data = deflate::compress(content, Level::Archive);
        self.output.extend_from_slice(&data);
        file.crc32 = crc32fast::hash(content);
        file.compressed = data.len() as u64;
        file.uncompressed = content.len() as u64;
        if file.is_zip64() {
            file.reader = 45;
        }
        self.describe(&file);
        self.files.push(file);
        Ok(())
    }

    /// Takes a file from another archive as it is.
    pub fn copy(&mut self, archive: &Archive, file: &Entry) -> Result {
        let body = archive.body(file)?;
        let data = section(archive.source, body, file.compressed);
        let described = file.flags & DESCRIPTOR != 0;
        let file = self.begin(file.clone(), !described)?;
        if file.is_folder() {
            if !data.is_empty() {
                return fail("zip: write to directory");
            }
        } else {
            self.output.extend_from_slice(data);
            if described {
                self.describe(&file);
            }
        }
        self.files.push(file);
        Ok(())
    }

    pub fn finish(mut self) -> Vec<u8> {
        let start = self.output.len() as u64;
        let files = std::mem::take(&mut self.files);
        for mut file in files.iter().cloned() {
            let offset = file.offset as u64;
            let mut sizes = [file.compressed, file.uncompressed];
            if file.is_zip64() || offset >= MAX_32 {
                let mut more = Writer::default();
                more.put(&[
                    (2, 1),
                    (2, 24),
                    (8, file.uncompressed),
                    (8, file.compressed),
                    (8, offset),
                ]);
                file.extra.append(&mut more.output);
                sizes = [MAX_32; 2];
            }
            self.put(&[
                (4, 0x0201_4b50),
                (2, file.creator.into()),
                (2, file.reader.into()),
                (2, file.flags.into()),
                (2, file.method.into()),
                (2, file.time.into()),
                (2, file.date.into()),
                (4, file.crc32.into()),
                (4, sizes[0]),
                (4, sizes[1]),
                (2, file.name.len() as u64),
                (2, file.extra.len() as u64),
                (2, file.comment.len() as u64),
                (4, 0),
                (4, file.external.into()),
                (4, offset.min(MAX_32)),
            ]);
            self.output.extend_from_slice(&file.name);
            self.output.extend_from_slice(&file.extra);
            self.output.extend_from_slice(&file.comment);
        }
        let end = self.output.len() as u64;
        let (mut records, mut size, mut offset) = (files.len() as u64, end - start, start);
        if records >= MAX_16 || size >= MAX_32 || offset >= MAX_32 {
            self.put(&[
                (4, 0x0606_4b50),
                (8, 44),
                (2, 45),
                (2, 45),
                (4, 0),
                (4, 0),
                (8, records),
                (8, records),
                (8, size),
                (8, offset),
                (4, 0x0706_4b50),
                (4, 0),
                (8, end),
                (4, 1),
            ]);
            (records, size, offset) = (MAX_16, MAX_32, MAX_32);
        }
        self.put(&[
            (4, 0x0605_4b50),
            (4, 0),
            (2, records),
            (2, records),
            (4, size),
            (4, offset),
            (2, 0),
        ]);
        self.output
    }
}

/// The flag of a name that another encoding than UTF-8 would read differently.
fn unicode(name: &[u8]) -> u16 {
    let plain = |byte: &u8| matches!(byte, 0x20..=0x7d) && *byte != b'\\';
    if name.iter().all(plain) || std::str::from_utf8(name).is_err() {
        0
    } else {
        0x800
    }
}
