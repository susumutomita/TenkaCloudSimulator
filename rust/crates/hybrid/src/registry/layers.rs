//! The layers that are too large for the registry of the AWS Emulator. The emulator
//! gets a small mark in place of each, so it still decides who may store and read a
//! layer, and in which repository it is. A manifest that names such a layer names the
//! mark in the emulator and has another digest there. Clients of the registry see
//! neither.
//!
//! The files have no name in the file system, so they end with the process.
#![expect(
    clippy::disallowed_types,
    reason = "the unnamed files of a native host"
)]
use crate::sign::hex;
use hmac::{Hmac, KeyInit, Mac};
use regex::bytes::{Captures, Regex};
use serde::de::{Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use sha2::{Digest, Sha256};
use std::{
    collections::HashMap,
    fmt,
    fs::File,
    sync::{Arc, LazyLock, Mutex, MutexGuard, PoisonError},
};

/// The largest layer that the registry of the AWS Emulator takes.
pub const EMULATOR_LAYER: u64 = 128 << 20;
/// The most that all larger layers may have together. The uncompressed image of a
/// Lambda function may have 10 GiB.
pub const ROOM: u64 = 10 << 30;

static DIGEST: LazyLock<Regex> =
    LazyLock::new(|| Regex::new("sha256:[0-9a-f]{64}").expect("the pattern is valid"));

pub fn digest_of(content: &[u8]) -> String {
    format!("sha256:{}", hex(&Sha256::digest(content)))
}

/// The digests that differ in the emulator, in both directions.
#[derive(Default)]
struct Names {
    /// The one in the emulator by the one of clients.
    marks: HashMap<String, String>,
    layers: HashMap<String, String>,
}

impl Names {
    fn add(&mut self, client: &str, emulator: &str) {
        self.marks.insert(client.into(), emulator.into());
        self.layers.insert(emulator.into(), client.into());
    }

    fn remove(&mut self, client: &str) {
        if let Some(emulator) = self.marks.remove(client) {
            self.layers.remove(&emulator);
        }
    }

    /// Replaces them. A digest always has the same length.
    fn replace(&self, text: &[u8], to: To) -> Vec<u8> {
        let names = match to {
            To::Emulator => &self.marks,
            To::Client => &self.layers,
        };
        if names.is_empty() {
            return text.into();
        }
        let other = |found: &Captures<'_>| {
            let digest = &found[0];
            let text = std::str::from_utf8(digest).unwrap_or_default();
            names
                .get(text)
                .map_or_else(|| digest.to_vec(), |other| other.clone().into_bytes())
        };
        DIGEST.replace_all(text, other).into_owned()
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum To {
    Emulator,
    Client,
}

#[derive(Clone)]
pub struct LargeLayer {
    pub file: Arc<File>,
    pub size: u64,
    /// How many uploads the emulator accepted or still decides about.
    stored: usize,
}

#[derive(Default)]
struct State {
    files: HashMap<String, LargeLayer>,
    used: u64,
    names: Names,
}

pub struct LargeLayers {
    state: Mutex<State>,
    /// Signs every mark. Whoever stores a mark in a repository can read the layer
    /// there, so nobody may be able to write one from the digest of a layer. The
    /// registry also returns marks, so the key is in none of them.
    key: [u8; 32],
}

/// There is no room for another layer.
#[derive(Debug, PartialEq, Eq)]
pub struct Full;

impl LargeLayers {
    pub fn new() -> anyhow::Result<Self> {
        let mut key = [0; 32];
        openssl::rand::rand_bytes(&mut key)?;
        Ok(Self {
            state: Mutex::default(),
            key,
        })
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// What the emulator stores in place of a layer.
    pub fn mark(&self, digest: &str, size: u64) -> Vec<u8> {
        let mut proof = Hmac::<Sha256>::new_from_slice(&self.key).expect("a key of any length");
        proof.update(format!("{digest} {size}").as_bytes());
        let proof = hex(&proof.finalize().into_bytes());
        format!(r#"{{"TenkaLayer":"{digest}","Size":{size},"Proof":"{proof}"}}"#).into_bytes()
    }

    /// Takes over the file of a layer, unless there is one or no room.
    pub fn keep(&self, file: File, digest: &str, size: u64) -> Result<(), Full> {
        let mut state = self.state();
        if let Some(layer) = state.files.get_mut(digest) {
            layer.stored += 1;
            return Ok(());
        }
        if state.used + size > ROOM {
            return Err(Full);
        }
        state.used += size;
        let mark = digest_of(&self.mark(digest, size));
        state.names.add(digest, &mark);
        let layer = LargeLayer {
            file: Arc::new(file),
            size,
            stored: 1,
        };
        state.files.insert(digest.into(), layer);
        Ok(())
    }

    /// Gives a layer up that the emulator did not accept.
    pub fn refused(&self, digest: &str) {
        let mut state = self.state();
        let Some(layer) = state.files.get_mut(digest) else {
            return;
        };
        layer.stored -= 1;
        if layer.stored > 0 {
            return;
        }
        let size = layer.size;
        state.files.remove(digest);
        state.names.remove(digest);
        state.used -= size;
    }

    pub fn is_idle(&self) -> bool {
        self.state().files.is_empty()
    }

    pub fn find(&self, digest: &str) -> Option<LargeLayer> {
        self.state().files.get(digest).cloned()
    }

    pub fn named(&self, text: &[u8], to: To) -> Vec<u8> {
        self.state().names.replace(text, to)
    }

    pub fn named_text(&self, text: &str, to: To) -> String {
        // A digest in place of another one leaves the rest as it is.
        String::from_utf8(self.named(text.as_bytes(), to)).unwrap_or_else(|_| text.into())
    }

    /// The text of a manifest in the emulator. It keeps the digest of the subject.
    /// Docker sends an image and the attestation about it at the same time, and a
    /// registry takes a manifest whose subject it does not have. So the attestation has
    /// the same text and digest in every repository, whoever is first.
    pub fn stored(&self, manifest: &[u8]) -> Vec<u8> {
        let (mut text, mut done) = (Vec::new(), 0);
        for (start, end) in subjects(manifest) {
            text.extend(self.named(&manifest[done..start], To::Emulator));
            text.extend_from_slice(&manifest[start..end]);
            done = end;
        }
        text.extend(self.named(&manifest[done..], To::Emulator));
        text
    }

    /// Whether a digest is that of a manifest, for clients or in the emulator, whose
    /// API tells the second one.
    pub fn means(&self, digest: &str, manifest: &[u8]) -> bool {
        self.named_text(digest, To::Client) == digest_of(manifest)
    }

    /// Remembers the two digests of a manifest, unless the emulator has the text of the
    /// client.
    pub fn same(&self, client: &[u8], emulator: &[u8]) {
        if client != emulator {
            let (client, emulator) = (digest_of(client), digest_of(emulator));
            self.state().names.add(&client, &emulator);
        }
    }
}

/// Where the values of `subject` in the object of a manifest are. What follows the
/// first fault has none, because the emulator refuses the manifest.
fn subjects(manifest: &[u8]) -> Vec<(usize, usize)> {
    struct Members<'a>(&'a str, &'a mut Vec<(usize, usize)>);
    impl<'de> Visitor<'de> for Members<'de> {
        type Value = ();

        fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            f.write_str("an object")
        }

        fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<(), A::Error> {
            while let Some(name) = map.next_key::<String>()? {
                let value = map.next_value::<&RawValue>()?.get();
                if name == "subject" {
                    // The value is a part of the text.
                    let start = value.as_ptr() as usize - self.0.as_ptr() as usize;
                    self.1.push((start, start + value.len()));
                }
            }
            Ok(())
        }
    }
    let mut found = Vec::new();
    if let Ok(text) = std::str::from_utf8(manifest) {
        let mut reader = serde_json::Deserializer::from_str(text);
        let _ = reader.deserialize_map(Members(text, &mut found));
    }
    found
}

#[test]
fn a_manifest_keeps_the_digest_of_its_subject() {
    let layers = LargeLayers::new().unwrap();
    let digest = digest_of(b"tide");
    let mark = digest_of(&layers.mark(&digest, 4));
    layers.state().names.add(&digest, &mark);
    for (text, want) in [
        (
            r#"{"subject":{"a":"D"},"b":"D","subject":"D"}"#,
            r#"{"subject":{"a":"D"},"b":"M","subject":"D"}"#,
        ),
        (r#"{"b":{"subject":"D"}}"#, r#"{"b":{"subject":"M"}}"#),
        (r#"{"subject":"D"#, r#"{"subject":"M"#),
        (r#"["D"]"#, r#"["M"]"#),
        ("", ""),
    ] {
        let fill = |text: &str| text.replace('D', &digest).replace('M', &mark);
        let stored = layers.stored(fill(text).as_bytes());
        assert_eq!(String::from_utf8(stored).unwrap(), fill(want), "{text}");
    }
}

#[test]
fn large_layers_have_a_limit() {
    let layers = LargeLayers::new().unwrap();
    let keep = |digest: &str, size| layers.keep(tempfile::tempfile().unwrap(), digest, size);
    assert_eq!(keep("a", ROOM - 1), Ok(()));
    assert_eq!(keep("a", ROOM - 1), Ok(()));
    assert_eq!(keep("b", 1), Ok(()));
    assert_eq!(keep("c", 1), Err(Full));
    layers.refused("b");
    layers.refused("a"); // Another upload of the same layer stays.
    assert_eq!(keep("c", 1), Ok(()));
    let state = layers.state();
    assert_eq!((state.files.len(), state.names.marks.len()), (2, 2));
    assert_eq!((state.names.layers.len(), state.used), (2, ROOM));
}
