//! What the container engine is told about the containers of one environment.
use super::hosted::{Hosted, Invocation};
use crate::ports::Image;
use std::collections::BTreeMap;
use tenka_sim_workload::agent::BUNDLE;

/// The user and the group of functions in Lambda.
const USER: &str = "993:990";
/// Memory in MiB beyond the function's own. The engine may have to translate the
/// instructions of another architecture, and counts /tmp.
const RESERVE: u64 = 256;
/// The program in the agent that runs an extension of another architecture.
pub const INTERPRETER: &str = "/codebuild/qemu";
pub const FIND_INTERPRETER: &str = r#"for file in "$TOOL-static" "$TOOL"; do
  [ -x "$file" ] && exec cp "$file" "${0%/output/*}/qemu"
done
exit 1
"#;

/// What the container runs, and the handler, which is the first word of the command.
/// An override replaces only its part.
pub fn line(function: &Hosted, image: &dyn Image) -> Result<(Vec<String>, String), &'static str> {
    let config = &function.config;
    let entry = config.entry_point.as_deref().unwrap_or(image.entrypoint());
    let command = config.command.as_deref().unwrap_or(image.command());
    let line = [entry, command].concat();
    if line.first().is_none_or(String::is_empty) {
        return Err("the container image has neither an ENTRYPOINT nor a CMD");
    }
    Ok((line, command.first().cloned().unwrap_or_default()))
}

/// The variables of the function. Lambda reserves the names of the last group, and the
/// function may choose the rest.
pub fn variables(
    function: &Hosted,
    event: &Invocation,
    endpoint: u16,
    runtime: u16,
) -> BTreeMap<String, String> {
    let (about, own) = (&function.about, &event.credentials);
    let endpoint = format!("https://127.0.0.1:{endpoint}");
    let runtime = format!("127.0.0.1:{runtime}");
    let memory = function.memory.to_string();
    let first = [
        ("TZ", ":UTC"),
        ("AWS_ENDPOINT_URL", &endpoint),
        ("AWS_EC2_METADATA_DISABLED", "true"),
        // The simulator reads whole requests, without checksum trailers.
        ("AWS_REQUEST_CHECKSUM_CALCULATION", "when_required"),
        ("AWS_RESPONSE_CHECKSUM_VALIDATION", "when_required"),
        ("AWS_CA_BUNDLE", BUNDLE),
        ("NODE_EXTRA_CA_CERTS", BUNDLE),
        ("SSL_CERT_FILE", BUNDLE),
        ("CURL_CA_BUNDLE", BUNDLE),
        ("REQUESTS_CA_BUNDLE", BUNDLE),
        ("GIT_SSL_CAINFO", BUNDLE),
    ];
    let last = [
        ("AWS_REGION", &*function.region),
        ("AWS_DEFAULT_REGION", &function.region),
        ("AWS_ACCESS_KEY_ID", &own.key),
        ("AWS_SECRET_ACCESS_KEY", &own.secret),
        ("AWS_SESSION_TOKEN", &own.token),
        ("AWS_LAMBDA_RUNTIME_API", &runtime),
        ("AWS_LAMBDA_INITIALIZATION_TYPE", "on-demand"),
        ("AWS_LAMBDA_FUNCTION_NAME", &about.name),
        ("AWS_LAMBDA_FUNCTION_VERSION", &about.version),
        ("AWS_LAMBDA_FUNCTION_MEMORY_SIZE", &memory),
        ("AWS_LAMBDA_LOG_GROUP_NAME", &event.group),
        ("AWS_LAMBDA_LOG_STREAM_NAME", &event.stream),
        ("LAMBDA_TASK_ROOT", "/var/task"),
        ("LAMBDA_RUNTIME_DIR", "/var/runtime"),
    ];
    let owned = |(name, value): (&str, &str)| (name.to_owned(), value.to_owned());
    let chosen = function.variables.clone();
    let first = first.into_iter().map(owned);
    first
        .chain(chosen)
        .chain(last.into_iter().map(owned))
        .collect()
}

/// Writes the variables as a file for the engine. A command line would show the values
/// to every user of this machine, and the environment of the engine's client would let
/// a function change how that client works.
pub fn file(variables: &BTreeMap<String, String>) -> Result<Vec<u8>, String> {
    let mut file = String::new();
    for (name, value) in variables {
        let plain = |byte: u8| byte.is_ascii_alphanumeric() || byte == b'_';
        if !name.bytes().all(plain)
            || name.starts_with(|c: char| c.is_ascii_digit())
            || name.is_empty()
        {
            return Err("the function has a variable with an invalid name".into());
        }
        if value.contains(['\r', '\n']) {
            return Err(format!(
                "the variable {name} has more than one line, which the container engine cannot take"
            ));
        }
        file += &format!("{name}={value}\n");
    }
    Ok(file.into_bytes())
}

fn words(text: &str) -> impl Iterator<Item = String> {
    text.split_ascii_whitespace().map(str::to_owned)
}

/// The container of the agent, which holds the network and the processes.
pub fn agent<'a>(
    name: &str,
    network: &str,
    image: &str,
    hosts: impl Iterator<Item = &'a str>,
    nowhere: &[String],
    source: &str,
) -> Vec<String> {
    let lead = |host: &str| ["--add-host".to_owned(), format!("{host}:127.0.0.1")];
    // The capability is for the port of HTTPS.
    words("run --interactive --rm --pull=never --name").chain([name.into()])
        .chain(["--network".into(), network.into()])
        .chain(words("--user 0 --read-only --cap-drop ALL --cap-add NET_BIND_SERVICE --security-opt no-new-privileges"))
        .chain(hosts.flat_map(lead))
        .chain(words("--volume /codebuild"))
        .chain(nowhere.iter().flat_map(|host| lead(host)))
        .chain(words("--entrypoint node")).chain([image.into(), "-e".into(), source.into()])
        .collect()
}

/// The function's own container. It joins the agent's, so that it ends with the agent.
pub fn code(
    name: &str,
    function: &Hosted,
    image: &dyn Image,
    line: &[String],
    variables: &str,
) -> Vec<String> {
    let memory = format!("{}m", function.memory + RESERVE);
    let (platform, size) = (image.architecture(), function.storage);
    let mut words: Vec<String> = words(&format!(
        "create --rm --pull=never --name {name}-code --platform linux/{platform} \
         --network container:{name} --pid container:{name} --volumes-from {name}:ro --read-only \
         --tmpfs /tmp:rw,exec,mode=1777,size={size}m --user {USER} --cap-drop ALL \
         --security-opt no-new-privileges --pids-limit 1024 --memory {memory} \
         --memory-swap {memory} --no-healthcheck --log-driver none --env-file"
    ))
    .collect();
    words.push(variables.into());
    if !function.config.working_directory.is_empty() {
        words.push(format!("--workdir={}", function.config.working_directory));
    }
    let (entry, rest) = line
        .split_first()
        .map_or(("", line), |(entry, rest)| (entry, rest));
    words.extend([format!("--entrypoint={entry}"), image.name()]);
    words.extend_from_slice(rest);
    words
}

#[test]
fn only_variables_of_one_line_go_to_the_engine() {
    let of = |name: &str, value: &str| file(&BTreeMap::from([(name.into(), value.into())]));
    assert_eq!(of("_a1", "x y=z"), Ok(b"_a1=x y=z\n".to_vec()));
    for (name, value) in [
        ("", ""),
        ("1a", ""),
        ("a-b", ""),
        ("a", "b\rc"),
        ("a", "b\nc"),
    ] {
        assert!(of(name, value).is_err(), "{name}={value}");
    }
}
