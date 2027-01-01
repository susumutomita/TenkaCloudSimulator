//! The TAR archive that a worker unpacks, with the same bytes as the writer of
//! Go. Every entry belongs to nobody and has no time.

const BLOCK: usize = 512;
const NAME: usize = 100;
const PREFIX: usize = 155;

#[derive(Default)]
pub struct Writer(Vec<u8>);

fn octal(field: &mut [u8], value: u64) {
    let digits = format!("{value:0width$o}", width = field.len() - 1);
    field[..digits.len()].copy_from_slice(digits.as_bytes());
}

/// The prefix and the rest of a name that is too long for one field.
fn split(name: &str) -> Option<(&str, &str)> {
    if !name.is_ascii() {
        return None;
    }
    let end = match name.len() {
        length if length > PREFIX + 1 => PREFIX + 1,
        length => length - usize::from(name.ends_with('/')),
    };
    let (prefix, _) = name[..end].rsplit_once('/')?;
    let rest = &name[prefix.len() + 1..];
    (!prefix.is_empty() && !rest.is_empty() && rest.len() <= NAME).then_some((prefix, rest))
}

/// The record of a long name. Its length counts its own digits.
fn record(name: &str) -> String {
    let rest = format!(" path={name}\n");
    let mut size = rest.len();
    loop {
        let text = format!("{size}{rest}");
        if text.len() == size {
            return text;
        }
        size = text.len();
    }
}

struct Header<'a> {
    name: &'a str,
    prefix: &'a str,
    kind: u8,
    mode: u64,
    size: usize,
}

impl Writer {
    pub fn len(&self) -> usize {
        self.0.len()
    }

    fn header(&mut self, header: &Header<'_>) {
        let mut block = [0; BLOCK];
        let full = header.name.as_bytes();
        let name = &full[..full.len().min(NAME)];
        block[..name.len()].copy_from_slice(name);
        if name.len() < full.len() && name.ends_with(b"/") {
            // Some readers would take the cut name for a directory.
            let end = name.iter().rposition(|byte| *byte != b'/').unwrap_or(0);
            block[end + 1] = 0;
        }
        octal(&mut block[100..108], header.mode);
        octal(&mut block[108..116], 0);
        octal(&mut block[116..124], 0);
        octal(&mut block[124..136], header.size as u64);
        octal(&mut block[136..148], 0);
        block[156] = header.kind;
        block[257..265].copy_from_slice(b"ustar\x0000");
        if header.kind != b'x' {
            octal(&mut block[329..337], 0);
            octal(&mut block[337..345], 0);
        }
        block[345..345 + header.prefix.len()].copy_from_slice(header.prefix.as_bytes());
        block[148..156].fill(b' ');
        let sum = block.iter().map(|byte| u64::from(*byte)).sum();
        octal(&mut block[148..155], sum);
        block[154] = 0;
        self.0.extend_from_slice(&block);
    }

    fn data(&mut self, data: &[u8]) {
        self.0.extend_from_slice(data);
        self.0.resize(self.0.len().next_multiple_of(BLOCK), 0);
    }

    fn entry(&mut self, name: &str, kind: u8, mode: u64, data: &[u8]) {
        let fits = name.is_ascii() && name.len() <= NAME;
        let (prefix, rest) = match split(name) {
            Some(parts) if !fits => parts,
            _ => ("", name),
        };
        let ascii = name.chars().filter(char::is_ascii).collect::<String>();
        let rest = if !fits && prefix.is_empty() {
            let record = record(name);
            let (directory, file) = ascii.rsplit_once('/').unwrap_or(("", &ascii));
            let about = format!("{directory}/PaxHeaders.0/{file}");
            let about = about.trim_start_matches('/');
            self.header(&Header {
                name: about[..about.len().min(NAME)].trim_end_matches('/'),
                prefix: "",
                kind: b'x',
                mode: 0,
                size: record.len(),
            });
            self.data(record.as_bytes());
            &ascii
        } else {
            rest
        };
        self.header(&Header {
            name: rest,
            prefix,
            kind,
            mode,
            size: data.len(),
        });
        self.data(data);
    }

    pub fn file(&mut self, name: &str, data: &[u8]) {
        self.entry(name, b'0', 0o600, data);
    }

    pub fn directory(&mut self, name: &str) {
        self.entry(&format!("{name}/"), b'5', 0o700, &[]);
    }

    pub fn finish(mut self) -> Vec<u8> {
        self.0.resize(self.0.len() + 2 * BLOCK, 0);
        self.0
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use sha2::{Digest, Sha256};

    /// The digest is that of archive/tar for the same entries.
    #[test]
    fn the_archive_is_that_of_go() {
        let mut tar = Writer::default();
        tar.file("build.sh", b"set -e\n");
        tar.directory("src/empty");
        tar.file("src/a", &[7; 512]);
        tar.file(&format!("src/{}/{}", "d".repeat(90), "f".repeat(60)), b"1");
        tar.file(&format!("src/{}", "n".repeat(120)), b"2");
        tar.file("src/\u{65e5}\u{672c}/x", b"3");
        tar.directory(&format!("src/{}/{}", "e".repeat(95), "g".repeat(170)));
        let digest = Sha256::digest(tar.finish());
        let digest = digest.iter().map(|byte| format!("{byte:02x}"));
        assert_eq!(
            digest.collect::<String>(),
            "3a8cfc174b28d4bb7a54e2c7573189d767f025d051ea08d9a5988e48462f1250"
        );
    }
}
