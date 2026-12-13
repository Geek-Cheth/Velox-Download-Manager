const test = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { createHash } = require('node:crypto');
const path = require('node:path');
const { Script } = require('node:vm');

const read = file => readFileSync(path.join(__dirname, '..', file), 'utf8');
const manifest = JSON.parse(read('extension/manifest.json'));

test('unpacked extension ID matches the desktop browser registration', () => {
  const hash = createHash('sha256').update(Buffer.from(manifest.key, 'base64')).digest('hex');
  const id = hash.slice(0, 32).replace(/./g, digit => 'abcdefghijklmnop'[parseInt(digit, 16)]);
  const registration = read('daemon/internal/nativehost/protocol.go');
  assert.match(registration, new RegExp(`DefaultExtensionID\\s+= "${id}"`));
  assert.ok(!manifest.permissions.includes('downloads.ui'));
});

const dashboard = 'daemon/internal/ui/static';
for (const [html, js] of [
  [`${dashboard}/index.html`, `${dashboard}/app.js`],
  [`extension/${manifest.action.default_popup}`, 'extension/popup.js'],
  [`extension/${manifest.side_panel.default_path}`, 'extension/popup.js'],
]) {
  test(`${html} has one document and all required controls`, () => {
    const page = read(html);
    const script = read(js);
    new Script(script, { filename: js });
    assert.equal(page.match(/<!doctype html>/gi)?.length, 1);
    assert.equal(page.match(/<script /g)?.length, 1);
    const ids = Array.from(page.matchAll(/\bid="([^"]+)"/g), match => match[1]);
    const unique = new Set(ids);
    assert.equal(unique.size, ids.length);
    const refs = js.endsWith('/popup.js')
      ? script.matchAll(/\bel\.(\w+)/g)
      : script.matchAll(/(?:getElementById|openModal|closeModal)\('([^']+)'\)/g);
    for (const [, id] of refs) assert.ok(unique.has(id), `missing #${id}`);
    for (const [, id] of page.matchAll(/(?:aria-labelledby|aria-describedby|for|data-close-modal)="([^"]+)"/g)) {
      assert.ok(unique.has(id), `unresolved reference to #${id}`);
    }
  });
}
