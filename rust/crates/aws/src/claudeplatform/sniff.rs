//! The type of a file that was sent without one, as http.DetectContentType
//! finds it. The result has no parameters.

/// A prefix, then the offset of more bytes that must follow.
type Signature = (&'static [u8], usize, &'static [u8], &'static str);

const SIGNATURES: &[Signature] = &[
    (b"%PDF-", 0, b"", "application/pdf"),
    (b"%!PS-Adobe-", 0, b"", "application/postscript"),
    (b"\xFE\xFF", 4, b"", "text/plain"),
    (b"\xFF\xFE", 4, b"", "text/plain"),
    (b"\xEF\xBB\xBF", 4, b"", "text/plain"),
    (b"\x00\x00\x01\x00", 0, b"", "image/x-icon"),
    (b"\x00\x00\x02\x00", 0, b"", "image/x-icon"),
    (b"BM", 0, b"", "image/bmp"),
    (b"GIF87a", 0, b"", "image/gif"),
    (b"GIF89a", 0, b"", "image/gif"),
    (b"RIFF", 8, b"WEBPVP", "image/webp"),
    (b"\x89PNG\r\n\x1A\n", 0, b"", "image/png"),
    (b"\xFF\xD8\xFF", 0, b"", "image/jpeg"),
    (b"FORM", 8, b"AIFF", "audio/aiff"),
    (b"ID3", 0, b"", "audio/mpeg"),
    (b"OggS\x00", 0, b"", "application/ogg"),
    (b"MThd\x00\x00\x00\x06", 0, b"", "audio/midi"),
    (b"RIFF", 8, b"AVI ", "video/avi"),
    (b"RIFF", 8, b"WAVE", "audio/wave"),
];

const LATER: &[Signature] = &[
    (b"\x1A\x45\xDF\xA3", 0, b"", "video/webm"),
    (b"", 34, b"LP", "application/vnd.ms-fontobject"),
    (b"\x00\x01\x00\x00", 0, b"", "font/ttf"),
    (b"OTTO", 0, b"", "font/otf"),
    (b"ttcf", 0, b"", "font/collection"),
    (b"wOFF", 0, b"", "font/woff"),
    (b"wOF2", 0, b"", "font/woff2"),
    (b"\x1F\x8B\x08", 0, b"", "application/x-gzip"),
    (b"PK\x03\x04", 0, b"", "application/zip"),
    (b"Rar!\x1A\x07\x00", 0, b"", "application/x-rar-compressed"),
    (
        b"Rar!\x1A\x07\x01\x00",
        0,
        b"",
        "application/x-rar-compressed",
    ),
    (b"\x00asm", 0, b"", "application/wasm"),
];

const TAGS: &[&str] = &[
    "<!DOCTYPE HTML",
    "<HTML",
    "<HEAD",
    "<SCRIPT",
    "<IFRAME",
    "<H1",
    "<DIV",
    "<FONT",
    "<TABLE",
    "<A",
    "<STYLE",
    "<TITLE",
    "<B",
    "<BODY",
    "<BR",
    "<P",
    "<!--",
];

fn html(text: &[u8]) -> bool {
    TAGS.iter().any(|tag| {
        text.get(..tag.len())
            .is_some_and(|start| start.eq_ignore_ascii_case(tag.as_bytes()))
            && matches!(text.get(tag.len()), Some(b' ' | b'>'))
    })
}

fn mp4(data: &[u8]) -> bool {
    let Some(&[a, b, c, d, b'f', b't', b'y', b'p']) = data.get(..8) else {
        return false;
    };
    let size = u32::from_be_bytes([a, b, c, d]) as usize;
    data.len() >= 12
        && data.len() >= size
        && size.is_multiple_of(4)
        && (8..size)
            .step_by(4)
            // Bytes 12 to 15 are the version number of the major brand.
            .any(|at| at != 12 && data[at..].starts_with(b"mp4"))
}

pub(super) fn content_type(content: &[u8]) -> &'static str {
    let data = &content[..content.len().min(512)];
    let blank = |b: &u8| matches!(b, b'\t' | b'\n' | b'\x0c' | b'\r' | b' ');
    let text = &data[data.iter().take_while(|b| blank(b)).count()..];
    let find = |table: &[Signature]| {
        table
            .iter()
            .find(|(start, at, more, _)| {
                data.starts_with(start) && data.get(*at..).is_some_and(|d| d.starts_with(more))
            })
            .map(|(.., kind)| *kind)
    };
    if html(text) {
        "text/html"
    } else if text.starts_with(b"<?xml") {
        "text/xml"
    } else if let Some(kind) = find(SIGNATURES) {
        kind
    } else if mp4(data) {
        "video/mp4"
    } else if let Some(kind) = find(LATER) {
        kind
    } else if text
        .iter()
        .any(|b| matches!(b, 0..=8 | 0x0b | 0x0e..=0x1a | 0x1c..=0x1f))
    {
        "application/octet-stream"
    } else {
        "text/plain"
    }
}
