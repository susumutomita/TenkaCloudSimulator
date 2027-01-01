//! Which objects and files a deployment may name.
use alloc::{format, string::String, vec::Vec};

/// Files of a deployment besides the module of the simulator.
pub const MOST_FILES: usize = 63;
/// Bytes of all files. The runtime holds 1 MiB with the module of the simulator.
pub const MOST_BYTES: usize = (1 << 20) - (16 << 10);

/// The bytes of an escaped text, None when an escape is not correct.
pub fn unescape(raw: &str) -> Option<Vec<u8>> {
    let mut bytes = raw.bytes();
    let mut out = Vec::with_capacity(raw.len());
    while let Some(byte) = bytes.next() {
        out.push(if byte == b'%' {
            let mut digit = || char::from(bytes.next()?).to_digit(16);
            (digit()? * 16 + digit()?) as u8
        } else {
            byte
        });
    }
    Some(out)
}

/// The bucket and the object of a source URL.
pub fn object(url: &str) -> Result<(Vec<u8>, Vec<u8>), String> {
    let (address, fragment) = url.split_once('#').unwrap_or((url, ""));
    let (address, query) = address.split_once('?').unwrap_or((address, ""));
    let (scheme, rest) = address.split_once("://").unwrap_or_default();
    let (host, path) = rest.split_once('/').unwrap_or((rest, ""));
    let web = scheme.eq_ignore_ascii_case("https") || scheme.eq_ignore_ascii_case("http");
    let (bucket, object) = path.split_once('/').unwrap_or_default();
    let names = unescape(bucket).zip(unescape(object));
    match names.filter(|_| {
        web && host == "storage.googleapis.com"
            && fragment.is_empty()
            && query.is_empty()
            && unescape(path).is_some()
            && !url.bytes().any(|b| b.is_ascii_control())
    }) {
        None => Err(format!(
            "sourceUrl must be https://storage.googleapis.com/<bucket>/<object>: {url}"
        )),
        Some((bucket, object)) if bucket.is_empty() || object.is_empty() => {
            Err(format!("sourceUrl must name a bucket and an object: {url}"))
        }
        Some(names) => Ok(names),
    }
}

/// Whether a deployment may hold a file: a Python source below its own
/// directory that does not pass for a module of the simulator.
pub fn valid_path(path: &str) -> bool {
    path.ends_with(".py")
        && !path.starts_with("_tcsim")
        && !path.contains(['\\', '\0'])
        && path.split('/').all(|part| !matches!(part, "" | "." | ".."))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_source_is_an_object_of_cloud_storage() {
        let named = |url| object(url).map(|(b, o)| (b.to_vec(), o.to_vec()));
        let good = Ok((b"b".to_vec(), b"a b/main.py".to_vec()));
        assert_eq!(
            named("HTTPS://storage.googleapis.com/b/a%20b/main.py"),
            good
        );
        assert_eq!(
            named("http://storage.googleapis.com/b/a b%2Fmain.py?"),
            good
        );
        for (bad, why) in [
            ("", "must be"),
            ("gs://b/o", "must be"),
            ("https://storage.googleapis.com.example/b/o", "must be"),
            ("https://u@storage.googleapis.com/b/o", "must be"),
            ("https://storage.googleapis.com/b/o?x", "must be"),
            ("https://storage.googleapis.com/b/o#x", "must be"),
            ("https://storage.googleapis.com/b/%zz", "must be"),
            ("https://storage.googleapis.com", "must name"),
            ("https://storage.googleapis.com//o", "must name"),
            ("https://storage.googleapis.com/b/", "must name"),
        ] {
            assert!(named(bad).unwrap_err().contains(why), "{bad}");
        }
    }

    #[test]
    fn a_path_stays_in_the_deployment() {
        assert!(valid_path("main.py") && valid_path("lib/_tcsim/x.py"));
        for bad in [
            "main.txt",
            "/main.py",
            "a//b.py",
            "../main.py",
            "a\\b.py",
            "_tcsim_appengine.py",
            "_tcsim/x.py",
        ] {
            assert!(!valid_path(bad), "{bad}");
        }
    }
}
