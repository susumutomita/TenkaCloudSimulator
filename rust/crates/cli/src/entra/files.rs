//! The files that one run writes to its own new directory, and their removal.
use super::{
    Result, also,
    private::{Entry, PrivateDirectory, split},
};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, MutexGuard, PoisonError},
};
use tenka_simulator::{Host, NativeHost};

pub(crate) const LOGIN_CODE: &str = "login-code";

/// Only the contents decide which file is one of this run. A name, a time and
/// even the identity of a file can pass to another one. A regular file with the
/// same name and the same contents counts, whoever put it there.
pub(crate) struct RunFiles {
    root: PrivateDirectory,
    written: Mutex<BTreeMap<String, Vec<u8>>>,
}

type Written = BTreeMap<String, Vec<u8>>;

impl RunFiles {
    pub(crate) fn new(root: PrivateDirectory) -> Self {
        Self {
            root,
            written: Mutex::default(),
        }
    }

    fn written(&self) -> MutexGuard<'_, Written> {
        self.written.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub(crate) fn write(&self, name: &str, contents: &str) -> Result {
        self.write_to(&mut self.written(), name, contents)
    }

    // What cannot be removed at once after a failure stays for the end.
    fn write_to(&self, written: &mut Written, name: &str, contents: &str) -> Result {
        let result = self.root.create(name, contents.as_bytes());
        let length = match result {
            Ok(()) => contents.len(),
            Err(None) => return Err("could not create local SAML setup fixture file".into()),
            Err(Some(length)) => length,
        };
        written.insert(name.to_owned(), contents.as_bytes()[..length].to_vec());
        if result.is_err() {
            let _ = self.drop_file(written, name);
            return Err("could not save local SAML setup fixture file".into());
        }
        Ok(())
    }

    fn owns(&self, written: &Written, name: &str) -> bool {
        let Some(contents) = written.get(name) else {
            return false;
        };
        // The size keeps a large file of somebody else out of the memory.
        self.root
            .look(name)
            .ok()
            .filter(|entry| entry.kind().is_file() && entry.size() == contents.len() as u64)
            .and_then(|entry| self.root.read(name, &entry, contents.len()))
            .is_some_and(|current| current == *contents)
    }

    // Leaves anything else that is there under this name, and reports it.
    fn drop_file(&self, written: &mut Written, name: &str) -> Result {
        if !self.root.is_free(name)
            && (!self.owns(written, name) || self.root.remove_file(name).is_err())
        {
            return Err(format!(
                "could not remove {name} from the private directory"
            ));
        }
        written.remove(name);
        Ok(())
    }

    pub(crate) fn remove(&self) -> Result {
        let mut written = self.written();
        let names: Vec<String> = written.keys().cloned().collect();
        let mut result = Ok(());
        for name in names {
            result = also(result, self.drop_file(&mut written, &name));
        }
        result
    }

    /// Replaces only the code of this run. The owner of the browser never sees a
    /// part of a code.
    pub(crate) fn publish_code(&self, code: &str) -> Result {
        let mut random = [0; 16];
        NativeHost::default().random(&mut random)?;
        let next = format!(".login-code-{:032x}", u128::from_be_bytes(random));
        let mut written = self.written();
        self.write_to(&mut written, &next, &format!("{code}\n"))?;
        self.install(&mut written, &next)
    }

    fn install(&self, written: &mut Written, next: &str) -> Result {
        let published = written.contains_key(LOGIN_CODE);
        if published && !self.owns(written, LOGIN_CODE)
            || !published && !self.root.is_free(LOGIN_CODE)
        {
            let _ = self.drop_file(written, next);
            return Err("local sign-in code file ownership changed".into());
        }
        if !self.root.look(next).is_ok_and(|entry| entry.is_private())
            || !self.owns(written, next)
            || self.root.rename(next, LOGIN_CODE).is_err()
        {
            let _ = self.drop_file(written, next);
            return Err("could not publish a fresh local sign-in code".into());
        }
        if let Some(contents) = written.remove(next) {
            written.insert(LOGIN_CODE.into(), contents);
        }
        Ok(())
    }
}

/// A new private directory for the files of one run.
pub(crate) struct Workspace {
    parent: PrivateDirectory,
    name: String,
    made: Entry,
    pub(crate) files: Arc<RunFiles>,
}

pub(crate) enum Refused {
    /// The name is in use, or nothing can be made there.
    NotNew,
    /// Somebody else changed the directory at the same moment.
    NotOwn,
}

/// What is left of a directory at the end of a run.
pub(crate) enum Leftover {
    /// Another directory has this name now.
    Replaced,
    /// For example, because a file of somebody else is in it.
    Kept(rustix::io::Errno),
}

impl Workspace {
    pub(crate) fn new(parent: PrivateDirectory, name: &str) -> std::result::Result<Self, Refused> {
        parent.make(name).map_err(|_| Refused::NotNew)?;
        let root = parent.enter(name).map_err(|_| Refused::NotOwn)?;
        let made = root.itself().map_err(|_| Refused::NotOwn)?;
        if !made.is_private() || !parent.look(name).is_ok_and(|seen| seen.is_same(&made)) {
            return Err(Refused::NotOwn);
        }
        Ok(Self {
            parent,
            name: name.to_owned(),
            made,
            files: Arc::new(RunFiles::new(root)),
        })
    }

    /// The directory of a sign-in fixture.
    pub(crate) fn fixture(path: &str) -> Result<Self> {
        let (parent, name) = split(path);
        let parent = PrivateDirectory::existing(parent)
            .ok_or("local SAML setup requires an existing private directory")?;
        Self::fixture_in(parent, name)
    }

    pub(crate) fn fixture_in(parent: PrivateDirectory, name: &str) -> Result<Self> {
        Self::new(parent, name).map_err(|refused| {
            match refused {
                Refused::NotNew => "local SAML setup fixture directory must be new and private",
                Refused::NotOwn => {
                    "could not confirm ownership of local SAML setup fixture directory"
                }
            }
            .into()
        })
    }

    /// Removes the files of this run and then the directory, if nothing else is
    /// in it.
    pub(crate) fn remove(self) -> (Result, std::result::Result<(), Leftover>) {
        let files = self.files.remove();
        // The directory is still open, so no other one can have its identity.
        let same = self
            .parent
            .look(&self.name)
            .is_ok_and(|current| current.is_same(&self.made));
        let directory = if same {
            self.parent
                .remove_directory(&self.name)
                .map_err(Leftover::Kept)
        } else {
            Err(Leftover::Replaced)
        };
        (files, directory)
    }

    pub(crate) fn remove_fixture(self) -> Result {
        let (files, directory) = self.remove();
        let directory =
            directory.map_err(|_| "could not remove private local SSO state".to_owned());
        also(files, directory)
    }
}

#[cfg(test)]
#[expect(
    clippy::disallowed_methods,
    reason = "test only the contents of a fresh temporary directory"
)]
mod tests {
    use super::{super::private::for_test, *};
    use std::{
        fs,
        os::unix::fs::{PermissionsExt, symlink},
        path::PathBuf,
    };

    #[test]
    fn a_parent_is_private_and_reached_through_no_link() {
        let (_parent, path, _) = for_test();
        let inner = path.join("inner");
        fs::create_dir(&inner).unwrap();
        symlink(&path, path.join("link")).unwrap();
        let exact = |path: &str| PrivateDirectory::exact(path).is_some();
        let existing = |path: &str| PrivateDirectory::existing(path).is_some();
        let text = |path: PathBuf| path.to_str().unwrap().to_owned();
        let mode = |mode| fs::set_permissions(&inner, PermissionsExt::from_mode(mode)).unwrap();
        mode(0o700);
        assert!(exact(&text(inner.clone())));
        assert!(!exact(&text(path.join("link/inner"))) && !existing(&text(path.join("link"))));
        assert!(existing(&text(path.join("link/inner"))));
        for detour in ["inner/", "inner/.", "inner/../inner", "./inner", "/inner"] {
            assert!(!exact(&format!("{}/{detour}", path.display())), "{detour}");
        }
        mode(0o500);
        assert!(!exact(&text(inner.clone())) && existing(&text(inner.clone())));
        mode(0o750);
        assert!(!exact(&text(inner.clone())) && !existing(&text(inner.clone())));
        assert!(!exact("inner") && !exact("") && !exact(&text(path.join("absent"))));
    }

    #[test]
    fn a_new_code_replaces_only_the_code_of_this_run() {
        type Change = fn(&std::path::Path);
        let changes: [(&str, Change, Option<&str>); 4] = [
            (
                "replaced",
                |d| fs::write(d.join(LOGIN_CODE), "other").unwrap(),
                Some("other"),
            ),
            (
                "linked",
                |d| {
                    fs::rename(d.join(LOGIN_CODE), d.join("target")).unwrap();
                    symlink("target", d.join(LOGIN_CODE)).unwrap();
                },
                Some("first\n"),
            ),
            (
                "deleted",
                |d| fs::remove_file(d.join(LOGIN_CODE)).unwrap(),
                None,
            ),
            (
                "a directory",
                |d| {
                    fs::remove_file(d.join(LOGIN_CODE)).unwrap();
                    fs::create_dir(d.join(LOGIN_CODE)).unwrap();
                },
                None,
            ),
        ];
        for (name, change, left) in changes {
            let (_parent, path, root) = for_test();
            let files = RunFiles::new(root);
            files.publish_code("zero").unwrap();
            files.publish_code("first").unwrap();
            let code = path.join(LOGIN_CODE);
            assert_eq!(fs::read_to_string(&code).unwrap(), "first\n");
            assert_eq!(code.metadata().unwrap().permissions().mode() & 0o777, 0o600);
            change(&path);
            let refused = files.publish_code("second").unwrap_err();
            assert!(refused.contains("ownership changed"), "{name}");
            assert_eq!(fs::read_to_string(&code).ok().as_deref(), left, "{name}");
            let hidden = fs::read_dir(&path).unwrap().filter(|entry| {
                entry
                    .as_ref()
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .starts_with('.')
            });
            assert_eq!(hidden.count(), 0, "{name}");
        }
    }

    #[test]
    fn the_end_of_a_run_keeps_what_somebody_else_wrote() {
        let (_parent, path, root) = for_test();
        let start = |name| {
            let workspace = Workspace::fixture_in(root.again().unwrap(), name).unwrap();
            workspace.files.write("one", "1").unwrap();
            workspace.files.write("two", "2").unwrap();
            assert!(workspace.files.write("two", "3").is_err());
            workspace
        };
        let run = start("run");
        assert!(Workspace::fixture_in(root.again().unwrap(), "run").is_err());
        fs::remove_file(path.join("run/one")).unwrap();
        run.remove_fixture().unwrap();
        assert!(!path.join("run").exists());

        let run = start("run");
        fs::write(path.join("run/two"), "other").unwrap();
        let (files, directory) = run.remove();
        assert!(files.unwrap_err().contains("could not remove two from"));
        assert!(matches!(directory, Err(Leftover::Kept(_))));
        assert!(!path.join("run/one").exists());
        assert_eq!(fs::read_to_string(path.join("run/two")).unwrap(), "other");

        let moved = start("moved");
        fs::rename(path.join("moved"), path.join("elsewhere")).unwrap();
        fs::create_dir(path.join("moved")).unwrap();
        let (files, directory) = moved.remove();
        assert!(files.is_ok() && matches!(directory, Err(Leftover::Replaced)));
        assert!(path.join("moved").exists());
        assert_eq!(fs::read_dir(path.join("elsewhere")).unwrap().count(), 0);
    }
}
