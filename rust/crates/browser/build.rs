//! SQLite's four documented WebAssembly host imports. Keep all other
//! undefined symbols as link errors.
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "Cargo linker configuration"
)]
fn main() {
    if std::env::var("CARGO_CFG_TARGET_ARCH").as_deref() == Ok("wasm32") {
        let path = std::path::PathBuf::from(std::env::var_os("OUT_DIR").unwrap()).join("imports");
        std::fs::write(
            &path,
            "sqlite_wasm_now_ms\nsqlite_wasm_sleep\nsqlite_wasm_random\nsqlite_wasm_tz_offset\n",
        )
        .unwrap();
        println!(
            "cargo:rustc-link-arg-cdylib=--allow-undefined-file={}",
            path.display()
        );
    }
}
