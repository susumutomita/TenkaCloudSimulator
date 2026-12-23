// Drives the real module of a console panel without a browser. The panel is
// compiled from its source with esbuild; React's hooks are replaced by a small
// store kept across renders, and Cloudscape components by named stubs. A
// render returns the element tree the panel built, in which a test finds a
// component by name and calls the props the panel gave it, as a user would.
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';

const require = createRequire(import.meta.url);

function stub(name) {
  const component = () => null;
  component.displayName = name;
  return component;
}

// loadPanel compiles entry (a path under tools/console) and returns a mount
// function: mount(props) renders the panel once, runs its effects, and
// returns {render, find, settle}.
export async function loadPanel(entry) {
  const {outputFiles} = await build({
    absWorkingDir: fileURLToPath(new URL('..', import.meta.url)),
    entryPoints: [entry], bundle: true, platform: 'node', format: 'cjs', write: false,
    loader: {'.css': 'empty'}, external: ['react', 'react-dom', 'react/jsx-runtime', '@cloudscape-design/*'],
  });
  const slots = [], effects = [];
  let index = 0;
  const React = {
    createElement: (type, props, ...children) => type?.name === 'SelectableTable' ? type(props) : ({type, props: {...props, children: children.length > 1 ? children : children[0]}}),
    createContext: value => ({value, Provider: stub('Provider')}),
    useContext: context => context.value,
    useState(initial) {
      const i = index++;
      if (!slots[i]) slots[i] = {value: typeof initial === 'function' ? initial() : initial};
      const slot = slots[i];
      return [slot.value, next => {slot.value = typeof next === 'function' ? next(slot.value) : next;}];
    },
    useRef(initial) {
      const i = index++;
      if (!slots[i]) slots[i] = {current: initial};
      return slots[i];
    },
    useCallback: callback => (index++, callback),
    useMemo: make => (index++, make()),
    useEffect(effect, deps) {
      const i = index++;
      const previous = slots[i];
      if (!previous || !deps || deps.some((dep, k) => dep !== previous.deps[k])) {
        slots[i] = {deps};
        effects.push(effect);
      }
    },
    Fragment: stub('Fragment'),
  };
  React.default = React;
  const load = name => {
    if (name === 'react') return React;
    if (name.startsWith('@cloudscape-design/')) return {__esModule: true, default: stub(name.split('/').pop())};
    return require(name);
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', outputFiles[0].text)(load, module, module.exports);
  const View = module.exports.default;
  return function mount(props) {
    const render = () => {
      index = 0;
      const tree = View(props);
      for (const effect of effects.splice(0)) effect();
      return tree;
    };
    return {render, find, settle: () => new Promise(setImmediate)};
  };
}

// find returns the elements of a stubbed component, by name, in a tree.
export function find(tree, name) {
  const found = [];
  const walk = node => {
    if (Array.isArray(node)) {node.forEach(walk); return;}
    if (!node || typeof node !== 'object' || !('props' in node)) return;
    if (node.type?.displayName === name) found.push(node);
    for (const value of Object.values(node.props || {})) walk(value);
  };
  walk(tree);
  return found;
}

// text joins the strings of an element's children.
export function text(node) {
  if (node === null || node === undefined || typeof node === 'boolean') return '';
  if (typeof node !== 'object') return String(node);
  if (Array.isArray(node)) return node.map(text).join('');
  return text(node.props?.children);
}
