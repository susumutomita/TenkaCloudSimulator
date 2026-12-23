import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync, readdirSync} from 'node:fs';

const source = new URL('../../tools/console/src/', import.meta.url);

// tagAt returns the opening tag that starts at the index, with its attributes.
function tagAt(text, start) {
  for (let i = start, depth = 0; ; i++) {
    if ('{('.includes(text[i])) depth++;
    else if ('})'.includes(text[i])) depth--;
    else if (text[i] === '>' && depth === 0) return text.slice(start, i + 1);
  }
}

// unguarded lists the buttons in a form with their own action that also submit it.
function unguarded(text) {
  const other = tag => tag.includes('onClick') && !tag.includes('formAction');
  const named = [...text.matchAll(/const (\w+)\s*=\s*(?:\([^)]*\)\s*=>\s*)?<Button\b/g)]
    .filter(match => other(tagAt(text, match.index + match[0].length - '<Button'.length))).map(match => match[1]);
  return [...text.matchAll(/<form\b.*?<\/form>/gs)].flatMap(([form]) => [
    ...[...form.matchAll(/<Button\b/g)].map(match => tagAt(form, match.index)).filter(other),
    ...named.filter(name => new RegExp(`\\{${name}\\b`).test(form)),
  ]);
}

// Cloudscape buttons submit by default, and Enter in a field presses the first
// button that submits. Without formAction="none" on the others, it goes back.
test('a button in a form with its own action does not submit the form', () => {
  assert.deepEqual(unguarded('<form><Button onClick={() => go()}>Back</Button><Button formAction="submit">Save</Button></form>'), ['<Button onClick={() => go()}>']);
  assert.deepEqual(unguarded('const back = <Button onClick={go}>Back</Button>; <form>{back}</form>'), ['back']);
  const files = readdirSync(source).filter(name => name.endsWith('.jsx'));
  assert.ok(files.length > 100, String(files.length));
  assert.deepEqual(files.flatMap(name => unguarded(readFileSync(new URL(name, source), 'utf8')).map(tag => name + ': ' + tag)), []);
});
