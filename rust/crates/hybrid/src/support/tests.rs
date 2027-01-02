use super::{
    account::Account,
    setting::{PARAMETERS, SHIELD},
    *,
};
use crate::{
    Reply,
    failure::{EmulatorFailure, unanswered},
    ports::Settings,
    sign::Signature,
};
use serde_json::{Map, Value, json};
use std::{
    collections::BTreeMap,
    sync::MutexGuard,
    time::{Duration, Instant},
};

const OPERATOR: &str = "TCSIMOPERATOR";
const ROLE: &str = "ASIACALLER01";

/// An AWS Emulator with parameters and a Shield subscription.
#[derive(Default)]
struct Tide {
    /// By Region and name.
    parameters: BTreeMap<String, Map<String, Value>>,
    subscribed: bool,
    calls: Vec<String>,
    /// Operation to error code.
    refuse: BTreeMap<&'static str, &'static str>,
    /// The change about which a caller gets no answer.
    lost: &'static str,
    /// Nobody answers.
    away: bool,
    /// The parameter that a stack has created.
    stack: &'static str,
}

impl Tide {
    fn answer(&mut self, region: &str, operation: &str, input: &Value) -> Result<Value, &str> {
        self.calls.push(operation.into());
        if let Some(code) = self.refuse.get(operation) {
            return Err(code);
        }
        let text = |name: &str| input[name].as_str().unwrap_or_default();
        let name = text("Name");
        let name = name
            .rsplit_once(":parameter")
            .map_or(name, |(_, name)| name);
        let place = format!("{region}{name}");
        let present = self.parameters.get(&place).cloned();
        Ok(match operation {
            "AddTagsToResource" => json!({}),
            "PutParameter" => {
                if present.is_some() && input["Overwrite"] != true {
                    return Err("ParameterAlreadyExists");
                }
                let mut stored = present.unwrap_or_default();
                stored.insert("Tier".into(), "Standard".into());
                stored.extend(input.as_object().unwrap().clone());
                stored.insert("Name".into(), name.into());
                stored.remove("Overwrite");
                self.parameters.insert(place, stored);
                json!({"Version": 1})
            }
            "GetParameter" => json!({"Parameter": present.ok_or("ParameterNotFound")?}),
            "DescribeParameters" => {
                let name = input["ParameterFilters"][0]["Values"][0].as_str().unwrap();
                json!({"Parameters": [self.parameters[&format!("{region}{name}")]]})
            }
            "ListTagsForResource" => {
                let place = format!("{region}{}", text("ResourceId"));
                json!({"TagList": self.parameters[&place].get("Tags")})
            }
            "DeleteParameter" => {
                self.parameters.remove(&place).ok_or("ParameterNotFound")?;
                json!({})
            }
            "DeleteParameters" => {
                for name in input["Names"].as_array().unwrap() {
                    let place = format!("{region}{}", name.as_str().unwrap());
                    self.parameters.remove(&place);
                }
                json!({})
            }
            "GetSubscriptionState" => {
                json!({"SubscriptionState": if self.subscribed { "ACTIVE" } else { "INACTIVE" }})
            }
            "CreateSubscription" if self.subscribed => {
                return Err("ResourceAlreadyExistsException");
            }
            "CreateSubscription" | "DeleteSubscription" => {
                self.subscribed = operation == "CreateSubscription";
                json!({})
            }
            _ => panic!("unexpected operation {operation}"),
        })
    }
}

#[derive(Clone, Default)]
struct Emulated(Arc<Mutex<Tide>>);

impl Emulated {
    fn tide(&self) -> MutexGuard<'_, Tide> {
        self.0.lock().unwrap()
    }

    fn value(&self, name: &str) -> Option<String> {
        let tide = self.tide();
        let parameter = tide.parameters.get(&format!("us-east-1{name}"))?;
        Some(parameter["Value"].as_str()?.into())
    }
}

impl Account for Emulated {
    fn call(
        &self,
        ctx: &Ctx,
        region: &str,
        _service: &str,
        operation: &str,
        input: &Value,
    ) -> Result<Value> {
        ctx.check()?;
        let mut tide = self.tide();
        let gone = || Err(unanswered("the operation", "", 0).into());
        if tide.away {
            return gone();
        }
        let lost = tide.lost == operation;
        let answer = tide
            .answer(region, operation, input)
            .map_err(|code| EmulatorFailure {
                operation: operation.into(),
                code: code.into(),
                message: "refused spring-tide".into(),
                status: if code.starts_with("Internal") {
                    500
                } else {
                    400
                },
            });
        if lost { gone() } else { Ok(answer?) }
    }

    fn stack_of(&self, _ctx: &Ctx, setting: &Setting) -> String {
        let named = self.tide().stack == setting.name;
        if named {
            "harbor".into()
        } else {
            String::new()
        }
    }
}

struct Started {
    emulator: Emulated,
    settings: Arc<KeptSettings>,
}

fn ctx() -> Ctx {
    Ctx::lasting(Duration::from_secs(30))
}

impl Started {
    fn with(emulator: Emulated, directory: &Path, accompany: bool) -> Self {
        let mut support = Support::open(directory).unwrap();
        if accompany {
            support.accompany().unwrap();
        }
        let times = Times {
            wait: Duration::from_millis(300),
            retry: Duration::from_millis(20),
        };
        let account = Arc::new(emulator.clone());
        let settings = KeptSettings::new(support, account, &|_| true, ctx(), times).unwrap();
        Self { emulator, settings }
    }

    /// A start beside a new emulator whose settings are all there.
    fn next(directory: &Path) -> Self {
        let started = Self::with(Emulated::default(), directory, false);
        started.settings.kept.waits.wait(&ctx());
        started
    }

    /// The HTTP status of a request. Zero stands for a lost answer.
    fn ask(&self, caller: &str, operation: &str, input: Value) -> u16 {
        let service = if operation.ends_with("Subscription") {
            "shield"
        } else {
            "ssm"
        };
        let signature = Signature {
            key: caller.into(),
            date: String::new(),
            region: "us-east-1".into(),
            service: service.into(),
            headers: String::new(),
            mac: String::new(),
        };
        let prefix = if service == "ssm" { PARAMETERS } else { SHIELD };
        let target = format!("{prefix}{operation}");
        let body = input.to_string();
        let send = || {
            let answer = self
                .emulator
                .call(&ctx(), "us-east-1", service, operation, &input);
            let status = match answer {
                Ok(_) => 200,
                Err(error) => match EmulatorFailure::of(&error) {
                    Some(failure) => failure.status,
                    None => return Err(error),
                },
            };
            let mut reply = Reply::new(Vec::new());
            *reply.status_mut() = status.try_into().unwrap();
            Ok(reply)
        };
        self.settings
            .through(&ctx(), &signature, &target, body.as_bytes(), &send)
            .map_or(0, |reply| reply.status().as_u16())
    }

    fn put(&self, caller: &str, value: &str, overwrite: bool) -> u16 {
        let input = json!({"Name": "/tide/key", "Type": "SecureString", "Value": value, "Overwrite": overwrite});
        self.ask(caller, "PutParameter", input)
    }
}

fn directory() -> (tempfile::TempDir, PathBuf) {
    let parent = tempfile::tempdir().unwrap();
    let path = parent.path().join("support");
    (parent, path)
}

#[test]
fn settings_reach_the_next_emulator_and_no_file_shows_them() {
    let (_parent, path) = directory();
    let first = Started::next(&path);
    let secret = json!({"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide", "Description": "key", "Tags": [{"Key": "team", "Value": "harbor"}]});
    assert_eq!(first.ask(OPERATOR, "PutParameter", secret.clone()), 200);
    assert_eq!(first.put(OPERATOR, "neap-tide", true), 200);
    let old = json!({"Name": "/tide/old", "Type": "String", "Value": "x"});
    first.ask(OPERATOR, "PutParameter", old.clone());
    first.ask(OPERATOR, "DeleteParameter", json!({"Name": "/tide/old"}));
    let private =
        json!({"Name": "/tide/kms", "Type": "SecureString", "Value": "x", "KeyId": "alias/harbor"});
    first.ask(OPERATOR, "PutParameter", private);
    first.ask(OPERATOR, "CreateSubscription", json!({}));
    // A role keeps nothing, but what it changes must not come back.
    let own = json!({"Name": "/tide/own", "Type": "String", "Value": "x"});
    first.ask(ROLE, "PutParameter", own);
    assert_eq!(first.put(ROLE, "ebb-tide", true), 200);
    assert_eq!(first.ask(OPERATOR, "PutParameter", secret), 400);
    first.settings.close();
    for folder in [path.clone(), path.join("settings"), path.join("layers")] {
        assert!(is_private(&folder));
        for entry in std::fs::read_dir(folder).unwrap().flatten() {
            if entry.file_type().unwrap().is_file() {
                let data = std::fs::read(entry.path()).unwrap();
                let text = String::from_utf8_lossy(&data);
                assert!(!text.contains("tide") && !text.contains("SecureString"));
            }
        }
    }
    let second = Started::next(&path);
    let tide = second.emulator.tide();
    assert_eq!(
        tide.parameters.keys().collect::<Vec<_>>(),
        ["us-east-1/tide/key"]
    );
    let parameter = &tide.parameters["us-east-1/tide/key"];
    assert_eq!(parameter["Value"], "ebb-tide");
    assert_eq!(
        parameter["Tags"],
        json!([{"Key": "team", "Value": "harbor"}])
    );
    assert_eq!(parameter["Description"], "key");
    assert!(tide.subscribed);
}

/// A start of the emulator alone loses every setting, and nobody has deleted one.
#[test]
fn a_role_finds_the_settings_that_the_emulator_has_lost() {
    let names = |name: &str| json!({"Names": ["/tide/none", name]});
    let tags = json!({"ResourceType": "Parameter", "ResourceId": "/tide/key"});
    let keep = json!({"Name": "/tide/key", "Type": "SecureString", "Value": "placeholder"});
    let arn = "arn:aws:ssm:us-east-1:000000000000:parameter/tide/key";
    for (caller, operation, input, status, value, subscribed) in [
        (
            ROLE,
            "PutParameter",
            keep.clone(),
            400,
            Some("spring-tide"),
            true,
        ),
        (
            ROLE,
            "DeleteParameters",
            names("/tide/key"),
            200,
            None,
            true,
        ),
        (
            ROLE,
            "DeleteParameters",
            names(arn),
            200,
            Some("spring-tide"),
            true,
        ),
        (
            ROLE,
            "CreateSubscription",
            json!({}),
            400,
            Some("spring-tide"),
            true,
        ),
        (
            ROLE,
            "DeleteSubscription",
            json!({}),
            200,
            Some("spring-tide"),
            false,
        ),
        (
            OPERATOR,
            "PutParameter",
            keep,
            200,
            Some("placeholder"),
            true,
        ),
        (
            OPERATOR,
            "AddTagsToResource",
            tags,
            200,
            Some("spring-tide"),
            true,
        ),
    ] {
        let (_parent, path) = directory();
        let started = Started::next(&path);
        started.put(OPERATOR, "spring-tide", false);
        started.ask(OPERATOR, "CreateSubscription", json!({}));
        {
            let mut tide = started.emulator.tide();
            tide.parameters.clear();
            tide.subscribed = false;
        }
        assert_eq!(started.ask(caller, operation, input), status, "{operation}");
        started.settings.close();
        let next = Started::next(&path);
        assert_eq!(
            next.emulator.value("/tide/key").as_deref(),
            value,
            "{operation}"
        );
        assert_eq!(next.emulator.tide().subscribed, subscribed, "{operation}");
    }
}

/// The answer to a change can be lost, and the emulator can have another parameter.
#[test]
fn a_copy_is_neither_lost_nor_stale() {
    let delete = || json!({"Name": "/tide/key"});
    for (caller, operation, value) in [
        (OPERATOR, "PutParameter", Some("ebb-tide")),
        (OPERATOR, "DeleteParameter", None),
        (ROLE, "DeleteParameter", Some("spring-tide")),
    ] {
        let (_parent, path) = directory();
        let started = Started::next(&path);
        started.put(OPERATOR, "spring-tide", false);
        started.emulator.tide().lost = operation;
        let status = match operation {
            "PutParameter" => started.put(caller, "ebb-tide", true),
            _ => started.ask(caller, operation, delete()),
        };
        assert_eq!(status, 0);
        started.settings.close();
        let next = Started::next(&path);
        assert_eq!(
            next.emulator.value("/tide/key").as_deref(),
            value,
            "{operation}"
        );
    }
    // What went through the simulator is no parameter of somebody else, even if nobody
    // could read it back.
    let (_parent, path) = directory();
    let started = Started::next(&path);
    started.put(OPERATOR, "spring-tide", false);
    let describe = ("DescribeParameters", "ThrottlingException");
    started.emulator.tide().refuse.extend([describe]);
    assert_eq!(started.put(OPERATOR, "high-tide", true), 200);
    started.emulator.tide().refuse.clear();
    assert_eq!(started.put(ROLE, "neap-tide", true), 200);
    assert!(
        started
            .settings
            .kept
            .enter(&ctx())
            .unwrap()
            .state
            .unread
            .is_empty()
    );
    // A program that calls the emulator directly creates another one.
    let place = "us-east-1/tide/key";
    let mut other = started.emulator.tide().parameters[place].clone();
    other.insert("Value".into(), "placeholder".into());
    started
        .emulator
        .tide()
        .parameters
        .insert(place.into(), other);
    let tags = json!({"ResourceType": "Parameter", "ResourceId": "/tide/key"});
    assert_eq!(started.ask(ROLE, "AddTagsToResource", tags), 200);
    started.settings.close();
    let next = Started::next(&path);
    assert_eq!(
        next.emulator.value("/tide/key").as_deref(),
        Some("neap-tide")
    );
}

/// A program that sets up its own account knows nothing of an earlier start.
#[test]
fn a_parameter_of_an_earlier_start_gives_way_once() {
    let (_parent, path) = directory();
    let first = Started::next(&path);
    first.put(OPERATOR, "spring-tide", false);
    first.settings.close();
    let started = Started::with(Emulated::default(), &path, true);
    started.settings.kept.waits.wait(&ctx());
    assert!(started.emulator.tide().subscribed);
    assert_eq!(started.put(ROLE, "neap-tide", false), 400);
    for operation in ["DeleteParameter", "PutParameter"] {
        let code = (operation, "ThrottlingException");
        started.emulator.tide().refuse.extend([code]);
        assert_eq!(
            started.put(OPERATOR, "neap-tide", operation == "PutParameter"),
            400
        );
        started.emulator.tide().refuse.clear();
        assert_eq!(
            started.emulator.value("/tide/key").as_deref(),
            Some("spring-tide")
        );
    }
    started.emulator.tide().lost = "PutParameter";
    assert_eq!(started.put(OPERATOR, "neap-tide", false), 0);
    started.emulator.tide().lost = "";
    assert_eq!(started.put(OPERATOR, "neap-tide", false), 200);
    assert_eq!(
        started.emulator.value("/tide/key").as_deref(),
        Some("neap-tide")
    );
    assert_eq!(started.put(OPERATOR, "low-tide", false), 400);
}

#[test]
fn a_parameter_of_a_stack_is_not_kept() {
    let (_parent, path) = directory();
    let first = Started::next(&path);
    first.emulator.tide().stack = "/tide/key";
    assert_eq!(first.put(OPERATOR, "spring-tide", false), 200);
    first.settings.close();
    assert!(Started::next(&path).emulator.tide().parameters.is_empty());
}

#[test]
fn a_request_waits_for_an_emulator_that_answers_and_for_no_other() {
    let (_parent, path) = directory();
    let first = Started::next(&path);
    first.put(OPERATOR, "spring-tide", false);
    first.settings.close();
    let emulator = Emulated::default();
    emulator.tide().away = true;
    let started = Started::with(emulator, &path, false);
    let get = || started.ask(OPERATOR, "GetParameter", json!({"Name": "/tide/key"}));
    let began = Instant::now();
    assert_eq!((get(), get()), (0, 0));
    assert!(began.elapsed() < Duration::from_millis(250));
    {
        let mut tide = started.emulator.tide();
        tide.away = false;
        tide.refuse
            .extend([("PutParameter", "InternalErrorException")]);
        tide.calls.clear();
    }
    // It refuses for a while. The request waits, and then goes on without.
    assert_eq!(get(), 400);
    started.emulator.tide().refuse.clear();
    let end = Instant::now() + Duration::from_secs(10);
    while started.emulator.value("/tide/key").is_none() {
        assert!(Instant::now() < end, "the worker does not try again");
        started
            .settings
            .kept
            .waits
            .wait(&Ctx::lasting(Duration::from_millis(10)));
        std::thread::sleep(Duration::from_millis(5));
    }
    assert_eq!(get(), 200);
}

#[test]
fn a_directory_that_others_can_read_and_a_damaged_setting_stop_the_start() {
    use std::os::unix::fs::PermissionsExt;
    let text = |path: &Path| {
        let opened = Support::open(path).and_then(|support| support.settings.read());
        format!("{:#}", opened.unwrap_err())
    };
    assert_eq!(
        text(Path::new("support")),
        "--aws-support-dir must be an absolute path"
    );
    let (_parent, path) = directory();
    let started = Started::next(&path);
    started.ask(OPERATOR, "CreateSubscription", json!({}));
    started.settings.close();
    let file = path
        .join("settings")
        .join(Setting::subscription().id() + ".setting");
    let mut sealed = std::fs::read(&file).unwrap();
    *sealed.last_mut().unwrap() ^= 1;
    std::fs::write(&file, sealed).unwrap();
    assert!(
        text(&path).starts_with(
            "--aws-support-dir has a setting that settings.key does not open: settings/"
        )
    );
    std::fs::write(path.join("settings.key"), "short").unwrap();
    assert_eq!(text(&path), "--aws-support-dir has a damaged settings.key");
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o750)).unwrap();
    assert_eq!(
        text(&path),
        "--aws-support-dir must be a directory that only its owner can read"
    );
}
