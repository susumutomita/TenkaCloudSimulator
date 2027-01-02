// Adapted from susumutomita/TenkaCloud 61dacd6e (Apache-2.0).
// Bind the build step to the Simulator archives and verify both inputs.
//! Give the browser's WebAssembly engine the same memory and execution limits as wasmi.
//! Run once when building a page, never on the visitor's device.

use std::io::{Read, Write};

use flate2::Compression;
use flate2::read::GzDecoder;
use flate2::write::GzEncoder;
use sha2::{Digest, Sha256};
const INTERPRETER: &[u8] =
    include_bytes!("../../../../internal/workload/python/assets/python.wasm.gz");
const LIBRARY: &[u8] = include_bytes!("../../../../internal/workload/python/assets/stdlib.zip");
const MEMORY_BYTES: usize = 128 << 20;
use walrus::ir::{BinaryOp, Call, InstrSeqId, Loop, Value, VisitorMut, dfs_pre_order_mut};
use walrus::{ConstExpr, FunctionBuilder, FunctionId, Module, ValType};

/// Stay inside WebAssembly for most iterations. A loop that never calls WASI must still stop.
fn counter(module: &mut Module) -> FunctionId {
    const INTERVAL: i32 = 65_536;
    let ty = module.types.add(&[], &[]);
    let (check, _) = module.add_import_func("host", "check", ty);
    let initial = ConstExpr::Value(Value::I32(INTERVAL));
    let left = module.globals.add_local(ValType::I32, true, false, initial);
    let mut count = FunctionBuilder::new(&mut module.types, &[], &[]);
    count
        .func_body()
        .global_get(left)
        .i32_const(1)
        .binop(BinaryOp::I32Sub)
        .global_set(left)
        .global_get(left)
        .i32_const(0)
        .binop(BinaryOp::I32Eq)
        .if_else(
            None,
            |expired| {
                expired.i32_const(INTERVAL).global_set(left).call(check);
            },
            |_| {},
        );
    count.finish(Vec::new(), &mut module.funcs)
}

#[derive(Default)]
struct Loops(Vec<InstrSeqId>);

impl VisitorMut for Loops {
    fn visit_loop_mut(&mut self, body: &mut Loop) {
        self.0.push(body.seq);
    }
}

fn limit(module: &mut Module) -> Result<(), &'static str> {
    if module.memories.len() != 1 {
        return Err("CPython must have a single memory.");
    }
    let memory = module.memories.iter_mut().next().ok_or("Missing memory.")?;
    memory.maximum = Some((MEMORY_BYTES / 65_536) as u64);
    let func = counter(module);
    for (_, body) in module.funcs.iter_local_mut() {
        let mut loops = Loops::default();
        dfs_pre_order_mut(&mut loops, body, body.entry_block());
        for id in loops.0 {
            body.block_mut(id)
                .instrs
                .insert(0, (Call { func }.into(), Default::default()));
        }
    }
    Ok(())
}

fn main() -> anyhow::Result<()> {
    anyhow::ensure!(
        format!("{:x}", Sha256::digest(INTERPRETER))
            == "6e637be0e159d1430239aa86573c665bd142af43d571b238e6aa43496df5dd72"
    );
    anyhow::ensure!(
        format!("{:x}", Sha256::digest(LIBRARY))
            == "de337b9c877d29c3f52630f4754e13d1e33a59ae59e12471b57cf1445fcfc40b"
    );
    let mut wasm = Vec::new();
    GzDecoder::new(INTERPRETER).read_to_end(&mut wasm)?;
    let mut module = Module::from_buffer(&wasm)?;
    limit(&mut module).map_err(anyhow::Error::msg)?;
    let mut packed = GzEncoder::new(Vec::new(), Compression::best());
    let output = module.emit_wasm();
    anyhow::ensure!(
        format!("{:x}", Sha256::digest(&output))
            == "0ca92c5cf67a599f997abc34d1f72ea4a96102da5f22fee92ad0179dfb11c0dc"
    );
    packed.write_all(&output)?;
    std::io::stdout().lock().write_all(&packed.finish()?)?;
    Ok(())
}

#[test]
fn a_loop_without_system_calls_still_stops() -> anyhow::Result<()> {
    let mut module = Module::default();
    let memory = module.memories.add_local(false, false, 1, None, None);
    module.exports.add("memory", memory);
    let mut spin = FunctionBuilder::new(&mut module.types, &[], &[]);
    spin.func_body().loop_(None, |body| {
        body.br(body.id());
    });
    let spin = spin.finish(Vec::new(), &mut module.funcs);
    module.exports.add("spin", spin);
    limit(&mut module).map_err(anyhow::Error::msg)?;

    // Fuel also terminates this test if a future change omits a check.
    let mut config = wasmtime::Config::new();
    config.consume_fuel(true);
    let engine = wasmtime::Engine::new(&config)?;
    let module = wasmtime::Module::new(&engine, module.emit_wasm())?;
    let mut linker = wasmtime::Linker::new(&engine);
    linker.func_wrap("host", "check", || -> wasmtime::Result<()> {
        Err(wasmtime::Error::msg("deadline"))
    })?;
    let mut store = wasmtime::Store::new(&engine, ());
    store.set_fuel(10_000_000)?;
    let instance = linker.instantiate(&mut store, &module)?;
    let memory = instance
        .get_memory(&mut store, "memory")
        .ok_or_else(|| anyhow::anyhow!("Missing memory."))?;
    assert_eq!(memory.ty(&store).maximum(), Some(2048));
    let spin = instance.get_typed_func::<(), ()>(&mut store, "spin")?;
    let error = spin.call(&mut store, ()).expect_err("A loop must stop.");
    assert_eq!(error.root_cause().to_string(), "deadline");
    Ok(())
}
