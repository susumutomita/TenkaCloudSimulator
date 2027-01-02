//! The artifacts of a build: which files of the container the buildspec
//! selects, and how they are stored in Amazon S3.
use super::{Host, Run, script::SOURCE, source::EXPANDED};
use crate::{
    agent::File,
    failure::{Failure, Result},
    front::OBJECT,
};
use md5::Md5;
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    io::{Cursor, Read, Write},
};
use tar::EntryType;
use tenka_sim_aws_catalog::{attach::text, raw::Raw};
use tenka_sim_catalog_compute::codebuild::container::{pattern::Location, spec::Artifacts};
use zip::{CompressionMethod, ZipWriter, write::SimpleFileOptions};

/// The shortest path that means the same, as path.Clean gives it.
fn clean(path: &str) -> String {
    let rooted = path.starts_with('/');
    let mut names: Vec<&str> = Vec::new();
    for name in path.split('/') {
        match name {
            "" | "." => {}
            ".." if names.last().is_some_and(|last| *last != "..") => {
                names.pop();
            }
            ".." if rooted => {}
            name => names.push(name),
        }
    }
    match (rooted, names.join("/")) {
        (true, path) => format!("/{path}"),
        (false, path) if path.is_empty() => ".".into(),
        (false, path) => path,
    }
}

/// The locations of a buildspec.
struct Choice {
    files: Vec<Location>,
    exclude: Vec<Location>,
    base: Location,
    /// The directories of the base directory.
    depth: usize,
    discard: bool,
}

impl Choice {
    fn new(spec: &Artifacts) -> Self {
        let locations = |list: &[String]| list.iter().map(|text| Location::new(text)).collect();
        let base = clean(&spec.base);
        Self {
            files: locations(&spec.files),
            exclude: locations(&spec.exclude),
            depth: if base == "." {
                0
            } else {
                base.matches('/').count() + 1
            },
            base: Location::new(&base),
            discard: spec.discard,
        }
    }

    /// The name of the artifact that a file of the source directory is.
    fn select(&self, name: &str) -> Option<String> {
        let mut name = name;
        if self.depth > 0 {
            let (end, _) = name.match_indices('/').nth(self.depth - 1)?;
            if !self.base.matches(&name[..end]) {
                return None;
            }
            name = &name[end + 1..];
        }
        let any = |list: &[Location]| list.iter().any(|location| location.matches(name));
        if !any(&self.files) || any(&self.exclude) {
            return None;
        }
        if self.discard {
            name = name.rsplit('/').next().unwrap_or(name);
        }
        Some(name.into())
    }
}

/// An artifact whose content belongs to the file `origin`.
struct Selected {
    name: String,
    mode: u32,
    origin: String,
}

#[derive(Default)]
struct Contents {
    files: BTreeMap<String, Vec<u8>>,
    held: usize,
}

fn too_large() -> Failure {
    Failure::client(
        "the artifacts are larger than the simulator limits of 256 MiB for a file and 1 GiB together",
    )
}

impl Contents {
    /// Visit the files of a TAR archive and keep those that `want` needs.
    fn collect(
        &mut self,
        stream: &mut dyn Read,
        mut want: impl FnMut(&str, &tar::Entry<'_, &mut dyn Read>) -> Result<bool>,
    ) -> Result<()> {
        let broken = |_| Failure::from("cannot read the files of the build container");
        let mut archive = tar::Archive::new(stream);
        for entry in archive.entries().map_err(broken)? {
            let entry = entry.map_err(broken)?;
            let name = clean(&String::from_utf8_lossy(&entry.path_bytes()));
            if !want(&name, &entry)? {
                continue;
            }
            let mut data = Vec::new();
            entry
                .take(OBJECT as u64 + 1)
                .read_to_end(&mut data)
                .map_err(broken)?;
            self.held += data.len();
            if data.len() > OBJECT || self.held > EXPANDED {
                return Err(too_large());
            }
            self.files.insert(name, data);
        }
        Ok(())
    }
}

fn regular(kind: EntryType) -> bool {
    matches!(kind, EntryType::Regular | EntryType::Continuous)
}

/// Choose the regular files that the locations select.
fn choose(choice: &Choice, stream: &mut dyn Read) -> Result<(Vec<Selected>, Contents)> {
    let (mut selected, mut contents) = (Vec::new(), Contents::default());
    let mut seen = BTreeSet::new();
    contents.collect(stream, |origin, entry| {
        // The archive has a file with two names once. The second name is a link.
        let kind = entry.header().entry_type();
        let link = kind == EntryType::Link;
        if !regular(kind) && !link {
            return Ok(false);
        }
        let Some(name) = choice.select(origin) else {
            return Ok(false);
        };
        if !seen.insert(name.clone()) {
            return Err(Failure::client(format!(
                "two artifacts have the name {name}"
            )));
        }
        let target = entry.link_name_bytes().filter(|_| link);
        selected.push(Selected {
            name,
            mode: entry.header().mode().unwrap_or(0o644),
            origin: target.map_or_else(
                || origin.to_owned(),
                |target| clean(&String::from_utf8_lossy(&target)),
            ),
        });
        Ok(!link)
    })?;
    Ok((selected, contents))
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}

fn archive(files: &[File]) -> Result<Vec<u8>> {
    let pack = || -> zip::result::ZipResult<Vec<u8>> {
        let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
        for file in files {
            let options = SimpleFileOptions::default()
                .compression_method(CompressionMethod::Deflated)
                .unix_permissions(file.mode & 0o777);
            writer.start_file(file.path.as_str(), options)?;
            writer.write_all(&file.data)?;
        }
        Ok(writer.finish()?.into_inner())
    };
    let data = pack().map_err(|e| e.to_string())?;
    if data.len() > OBJECT {
        return Err(Failure::client(
            "the artifact is larger than the simulator limit of 256 MiB",
        ));
    }
    Ok(data)
}

impl<H: Host> Run<H> {
    /// Store the artifacts that the buildspec names in Amazon S3.
    pub(super) async fn upload(&mut self) -> Result<()> {
        let pipeline = self.job.pipeline.clone();
        let output = pipeline.as_ref().filter(|p| !p.output.is_empty());
        if self.job.artifacts.is_none() && output.is_none() {
            return Ok(());
        }
        let target = self.job.artifacts.clone().unwrap_or_default();
        let Some(spec) = self.spec()?.artifacts.clone() else {
            return Err(Failure::client(if pipeline.is_some() {
                "the action has an output artifact, and the buildspec names no artifacts"
            } else {
                "the project stores artifacts, and the buildspec names none"
            }));
        };
        let mut name = text(&target, "name").to_owned();
        if target.get("overrideArtifactName") == Some(&Raw::Bool(true)) && !spec.name.is_empty() {
            name = self.evaluate(&spec.name.replace('"', "\\\"")).await?;
        }
        if name.is_empty() {
            name.clone_from(&self.build.project);
        }
        let files = self.collect(&spec).await?;
        if files.is_empty() {
            return Err(Failure::client("no matching artifact paths found"));
        }
        if let Some(pipeline) = pipeline {
            return self.pack(files, &pipeline.bucket, &pipeline.output).await;
        }
        let uuid = match text(&target, "namespaceType") {
            "BUILD_ID" => self.build.id.split_once(':').map_or("", |(_, uuid)| uuid),
            _ => "",
        };
        let key = [text(&target, "path"), uuid, &name]
            .map(|part| part.trim_matches('/'))
            .into_iter()
            .filter(|part| !part.is_empty())
            .collect::<Vec<_>>()
            .join("/");
        let bucket = text(&target, "location");
        if text(&target, "packaging") == "ZIP" {
            return self.pack(files, bucket, &key).await;
        }
        self.locate(bucket, &key);
        let metadata = BTreeMap::from([("codebuild-buildarn", self.arn.clone())]);
        for file in files {
            let key = format!("{key}/{}", file.path);
            let key = key.strip_prefix('/').unwrap_or(&key);
            self.host.store(bucket, key, &file.data, &metadata).await?;
        }
        Ok(())
    }

    fn locate(&mut self, bucket: &str, key: &str) {
        let location = format!("arn:aws:s3:::{bucket}/{key}");
        self.state.artifacts = BTreeMap::from([("location".into(), location)]);
    }

    /// Store the artifacts as one ZIP archive.
    async fn pack(&mut self, files: Vec<File>, bucket: &str, key: &str) -> Result<()> {
        self.locate(bucket, key);
        let pack = move || {
            archive(&files).map(|data| {
                let (sha, md5) = (
                    hex(&Sha256::digest(&data)),
                    hex(&<Md5 as md5::Digest>::digest(&data)),
                );
                (data, sha, md5)
            })
        };
        let (data, sha, md5) = tokio::task::spawn_blocking(pack)
            .await
            .map_err(|e| e.to_string())??;
        self.state.artifacts.insert("sha256sum".into(), sha.clone());
        self.state.artifacts.insert("md5sum".into(), md5.clone());
        let metadata = BTreeMap::from([
            ("codebuild-buildarn", self.arn.clone()),
            ("codebuild-content-sha256", sha),
            ("codebuild-content-md5", md5),
        ]);
        self.host.store(bucket, key, &data, &metadata).await
    }

    async fn collect(&self, spec: &Artifacts) -> Result<Vec<File>> {
        let choice = Choice::new(spec);
        let first = move |stream: &mut dyn Read| choose(&choice, stream);
        let (selected, mut contents) = self.host.files(SOURCE, first).await?;
        // The first name of a file may be no artifact. Then its content is
        // still missing.
        let missing: BTreeSet<String> = selected
            .iter()
            .filter(|file| !contents.files.contains_key(&file.origin))
            .map(|file| file.origin.clone())
            .collect();
        if !missing.is_empty() {
            let second = move |stream: &mut dyn Read| {
                contents.collect(stream, |name, entry| {
                    Ok(missing.contains(name) && regular(entry.header().entry_type()))
                })?;
                Ok(contents)
            };
            contents = self.host.files(SOURCE, second).await?;
        }
        let (mut total, mut files) = (0, Vec::new());
        for file in selected {
            let Some(data) = contents.files.get(&file.origin) else {
                continue; // The link leads to no regular file.
            };
            total += data.len();
            if total > EXPANDED {
                return Err(too_large());
            }
            files.push(File {
                path: file.name,
                mode: file.mode,
                data: data.clone(),
                ..File::default()
            });
        }
        Ok(files)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn tree() -> Vec<u8> {
        let mut archive = tar::Builder::new(Vec::new());
        let mut add = |name: &str, kind: EntryType, link: &str, data: &[u8]| {
            let mut header = tar::Header::new_gnu();
            header.set_entry_type(kind);
            header.set_mode(0o755);
            header.set_size(data.len() as u64);
            if link.is_empty() {
                archive.append_data(&mut header, name, data).unwrap();
            } else {
                archive.append_link(&mut header, name, link).unwrap();
            }
        };
        add("./", EntryType::Directory, "", b"");
        add("./hidden", EntryType::Regular, "", b"shared");
        add("./dist/app.js", EntryType::Regular, "", b"app");
        add("./dist/css/app.css", EntryType::Regular, "", b"css");
        add("./dist/twin", EntryType::Link, "./hidden", b"");
        add("./dist/soft", EntryType::Symlink, "app.js", b"");
        archive.into_inner().unwrap()
    }

    fn chosen(spec: &Artifacts) -> Result<String> {
        let mut data = &*tree();
        let (selected, _) = choose(&Choice::new(spec), &mut data)?;
        let names = selected.iter().map(|f| format!("{}<{}", f.name, f.origin));
        Ok(names.collect::<Vec<_>>().join(" "))
    }

    #[test]
    fn locations_select_regular_files_and_second_names() {
        let list = |items: &[&str]| items.iter().map(ToString::to_string).collect();
        let mut spec = Artifacts {
            files: list(&["**/*"]),
            exclude: list(&["**/*.css"]),
            base: "./dist/".into(),
            ..Artifacts::default()
        };
        assert_eq!(chosen(&spec).unwrap(), "app.js<dist/app.js twin<hidden");
        spec.base = "d*".into();
        assert_eq!(chosen(&spec).unwrap(), "app.js<dist/app.js twin<hidden");
        spec = Artifacts {
            files: list(&["dist/**/*"]),
            discard: true,
            ..Artifacts::default()
        };
        assert_eq!(
            chosen(&spec).unwrap(),
            "app.js<dist/app.js app.css<dist/css/app.css twin<hidden"
        );
        assert_eq!((&*clean("a/../../b/./"), &*clean("/../a")), ("../b", "/a"));
    }
}
