// Test the same offline Cargo metadata available to an embedding application.
// No manifest parser, dependency resolution or extra Wasm download is needed.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';

export function checkProfile(feature, services) {
  const { packages } = JSON.parse(execFileSync('cargo', [
    'metadata', '--format-version=1', '--locked', '--offline', '--no-deps',
  ], { cwd: new URL('../', import.meta.url) }));
  const browser = packages.find(p => p.name === 'tenka-sim-browser');
  const profiles = browser.metadata.tenka.browser;
  assert.deepEqual(Object.keys(profiles).sort(), Object.keys(browser.features).sort());
  const provided = new Set();
  const seen = new Set();
  let python;
  function include(key) {
    if (seen.has(key)) return;
    seen.add(key);
    const { service, requires, lazyPython } = profiles[key];
    assert.equal(key, 'aws-' + service);
    provided.add(service);
    for (const dependency of requires) provided.add(dependency);
    for (const edge of browser.features[key]) {
      if (!edge.includes('/')) include(edge);
    }
    if (lazyPython) {
      assert.equal(python, undefined);
      // The separately built CI host must match what consumers are told to build.
      assert.equal(lazyPython.feature, 'browser-host');
      const host = packages.find(p => p.name === lazyPython.package);
      assert.ok(Object.hasOwn(host.features, lazyPython.feature));
      // Cargo declares a normal library. Only the browser build adds cdylib.
      const target = host.targets.find(t => t.kind.includes('lib'));
      assert.equal(lazyPython.crateType, 'cdylib');
      python = { module: target.name, assets: lazyPython.assets };
    }
  }
  include(feature);
  assert.deepEqual([...provided].sort(), Object.keys(services).sort());
  return python;
}
