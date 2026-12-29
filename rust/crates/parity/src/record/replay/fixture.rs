//! A local, pipe-only adapter to the same SDK and X.509 library used by the
//! existing Python fixtures. No keys or request bodies in argv, logs or reports.
use std::io::{BufRead, BufReader, Write};
use std::process::{ChildStdin, ChildStdout, Command, Stdio};

use anyhow::{Context, Result, ensure};
use serde_json::Value;

use crate::simulator::Process;

pub(super) struct Sdk {
    _process: Process,
    input: ChildStdin,
    output: BufReader<ChildStdout>,
}

impl Sdk {
    pub fn start() -> Result<Self> {
        let mut process = Process(
            Command::new("python3")
                .args(["-I", "-u", "-c", include_str!("fixture.py")])
                .env_clear()
                .env("PATH", std::env::var_os("PATH").context("Python PATH")?)
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .spawn()?,
        );
        let input = process.0.stdin.take().context("SDK input")?;
        let output = BufReader::new(process.0.stdout.take().context("SDK output")?);
        Ok(Self {
            _process: process,
            input,
            output,
        })
    }

    pub fn call(&mut self, request: Value) -> Result<Value> {
        serde_json::to_writer(&mut self.input, &request)?;
        self.input.write_all(b"\n")?;
        self.input.flush()?;
        let mut result = String::new();
        ensure!(
            self.output.read_line(&mut result)? > 0,
            "fixture helper stopped; check e2e Python dependencies"
        );
        let value: Value = serde_json::from_str(&result)?;
        ensure!(
            !value.is_null(),
            "fixture helper rejected {}",
            request["action"]
        );
        Ok(value)
    }
}
