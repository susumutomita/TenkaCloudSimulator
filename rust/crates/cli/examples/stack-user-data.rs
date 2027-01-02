//! cargo run -p tenkacloud-simulator --example stack-user-data -- STACK TEMPLATE [Parameter=Value ...]
//! Prints the script bytes only. It does not start a server or run the script.
use std::collections::BTreeMap;
use std::ffi::OsString;
use std::io::{self, Write};
use std::process::ExitCode;
use tenka_simulator::{NativeHost, stack_user_data};

const USAGE: &str = "usage: stack-user-data STACK TEMPLATE [Parameter=Value ...]";

fn main() -> ExitCode {
    let args = std::env::args_os().skip(1).collect::<Vec<_>>();
    match run(&args, io::stdout().lock()) {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            let _ = writeln!(io::stderr().lock(), "stack-user-data: {error}");
            ExitCode::FAILURE
        }
    }
}

#[expect(
    clippy::disallowed_methods,
    reason = "read the offline CLI's template file"
)]
fn run(args: &[OsString], mut output: impl Write) -> Result<(), String> {
    let [name, path, params @ ..] = args else {
        return Err(USAGE.into());
    };
    let bytes = std::fs::read(path).map_err(|error| {
        let path = path.to_string_lossy();
        match error.kind() {
            io::ErrorKind::NotFound => format!("open {path}: no such file or directory"),
            io::ErrorKind::PermissionDenied => format!("open {path}: permission denied"),
            io::ErrorKind::IsADirectory => format!("read {path}: is a directory"),
            _ => format!("open {path}: {error}"),
        }
    })?;
    let mut parameters = BTreeMap::new();
    for argument in params {
        let argument = argument.to_str().ok_or("invalid UTF-8 parameter")?;
        let (key, value) = argument.split_once('=').ok_or_else(|| {
            format!(
                "{} is not Parameter=Value",
                tenka_sim_rules::policy::quoted_key(argument)
            )
        })?;
        parameters.insert(key.into(), value.into());
    }
    let script = stack_user_data(
        &NativeHost::default(),
        name.to_str().ok_or("Use a valid stack name.")?,
        std::str::from_utf8(&bytes).map_err(|_| "Invalid YAML/JSON template.")?,
        &parameters,
    )?;
    output
        .write_all(&script)
        .and_then(|()| output.flush())
        .map_err(|e| e.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn template(body: &str) -> tempfile::NamedTempFile {
        let mut file = tempfile::NamedTempFile::new().unwrap();
        file.write_all(body.as_bytes()).unwrap();
        file
    }

    #[test]
    fn original_battle_template_uses_stack_name_and_last_parameter() {
        let body = include_str!(
            "../../../../internal/aws/testdata/hello-world-battle-original.yaml"
        )
        .replacen(
            "Environment=NAME_PREFIX=${NamePrefix}",
            "Environment=NAME_PREFIX=${NamePrefix}\n          Environment=STACK=${AWS::StackName}",
            1,
        );
        let file = template(&body);
        let args = [
            "board".into(),
            file.path().into(),
            "NamePrefix=ignored".into(),
            "NamePrefix=tc-hello-team".into(),
            "TenkaCloudAccountId=000000000000".into(),
            "ExternalId=external-id-1234".into(),
        ];
        let mut output = Vec::new();
        run(&args, &mut output).unwrap();
        let script = String::from_utf8(output).unwrap();
        assert!(script.starts_with("#!/bin/bash\n"));
        assert!(
            script.contains("Environment=NAME_PREFIX=tc-hello-team\nEnvironment=STACK=board\n")
        );
    }

    #[test]
    fn exact_bytes_including_equals_and_no_trailing_newline() {
        let file = template(
            r#"Parameters:
  Text: {Type: String}
Resources:
  Server:
    Type: AWS::EC2::Instance
    Properties:
      ImageId: ami-pinned
      InstanceType: t3.small
      IamInstanceProfile: local-profile
      SubnetId: subnet-local
      SecurityGroupIds: [sg-local]
      UserData:
        Fn::Base64: !Sub '${AWS::Region} ${Text}'
"#,
        );
        let mut output = Vec::new();
        run(
            &["board".into(), file.path().into(), "Text=a=b".into()],
            &mut output,
        )
        .unwrap();
        assert_eq!(output, b"ap-northeast-1 a=b");
        struct Buffered;
        impl Write for Buffered {
            fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
                Ok(bytes.len())
            }
            fn flush(&mut self) -> io::Result<()> {
                Err(io::Error::other("flush failed"))
            }
        }
        assert_eq!(
            run(
                &["board".into(), file.path().into(), "Text=a=b".into()],
                Buffered
            )
            .unwrap_err(),
            "flush failed"
        );
    }

    #[test]
    fn rejects_bad_arguments_and_online_parameters_without_output() {
        let mut out = Vec::new();
        assert_eq!(run(&[], &mut out).unwrap_err(), USAGE);
        let file = template(
            r#"Parameters:
  Image:
    Type: AWS::SSM::Parameter::Value<AWS::EC2::Image::Id>
    Default: /other/example
Resources:
  Bucket:
    Type: AWS::S3::Bucket
    Properties: {}
"#,
        );
        let mut args = vec!["board".into(), file.path().into(), "bad".into()];
        assert_eq!(
            run(&args, &mut out).unwrap_err(),
            "\"bad\" is not Parameter=Value"
        );
        args.pop();
        assert_eq!(
            run(&args, &mut out).unwrap_err(),
            "parameter Image reads /other/example, which is only known in a running simulator"
        );
        args.push("Image=/aws/service/ami-local".into());
        assert_eq!(
            run(&args, &mut out).unwrap_err(),
            "the template has no AWS::EC2::Instance with UserData"
        );
        args[0] = "1bad".into();
        assert_eq!(run(&args, &mut out).unwrap_err(), "Use a valid stack name.");
        assert!(out.is_empty());
    }
}
