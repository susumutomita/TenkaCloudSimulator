import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import test from 'node:test';
import {build} from 'esbuild';

const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir: fileURLToPath(new URL('..', import.meta.url)),
  entryPoints: ['src/iam.jsx'], bundle: true, platform: 'node', format: 'cjs', write: false,
  loader: {'.css': 'empty'}, external: ['react', 'react-dom', 'react/jsx-runtime'],
  define: {'process.env.NODE_ENV': '"production"'},
});
const module = {exports: {}};
Function('require', 'module', 'exports', outputFiles[0].text)(require, module, module.exports);
const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');

test('IAM Users is available from the stock roles table without choosing a role', () => {
  const markup = renderToStaticMarkup(createElement(module.exports.default, {
    request: () => assert.fail('Rendering must not request a role'),
    onSaving: () => {},
  }));
  assert.match(markup, /aria-label="IAM roles"/);
  const buttons = Array.from(markup.matchAll(/<button\b[^>]*>([\s\S]*?)<\/button>/g),
    ([, content]) => content.replace(/<[^>]*>/g, '').trim());
  assert.equal(buttons.filter(label => label === 'Users').length, 1);
});
