// Exercise the distribution on a disposable Windows runner with a fresh Chrome profile.
// The desktop app must be launched by Chrome through the registered Native Messaging host.
const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const http = require('node:http');
const path = require('node:path');
const { setTimeout: sleep } = require('node:timers/promises');
const { chromium } = require('playwright');

assert.equal(process.platform, 'win32');
assert.equal(process.env.RUNNER_ENVIRONMENT, 'github-hosted');
const profile = path.join(process.env.RUNNER_TEMP, 'velox-browser');
const extension = path.join(process.env.RUNNER_TEMP, 'velox-extension');
const origin = 'chrome-extension://jjdlcohoegcambfgdihjfgjkhlfejokk';
const key = path.join(process.env.APPDATA, 'velox-dm', 'api.token');
const payload = Buffer.alloc(12 * 1024 * 1024);
for (let i = 0; i < payload.length; i++) payload[i] = (i + Math.floor(i / 4096)) % 251;

const server = http.createServer((req, res) => {
  if (req.url === '/') {
    res.setHeader('Content-Type', 'text/html');
    return res.end('<a href="/sample.zip">Capture</a><a href="/browser.pdf">Fallback</a>');
  }
  if (req.url === '/expired/test.pdf') return res.writeHead(410).end();
  const size = req.url.endsWith('.pdf') ? 524288 : payload.length;
  const range = /^bytes=(\d+)-(\d*)$/.exec(req.headers.range || '');
  let offset = range ? Number(range[1]) : 0;
  const end = range?.[2] ? Number(range[2]) + 1 : size;
  if (range) res.setHeader('Content-Range', `bytes ${offset}-${end - 1}/${size}`);
  res.writeHead(range ? 206 : 200, {
    'Content-Length': end - offset,
    'Content-Disposition': 'attachment; filename="' + path.basename(req.url) + '"',
    'Content-Type': 'application/octet-stream',
    'Accept-Ranges': 'bytes',
    'Cache-Control': 'no-store',
    ETag: '"sample-v1"',
  });
  function send() {
    if (res.destroyed) return;
    const next = Math.min(end, offset + 8192);
    res.write(payload.subarray(offset, next));
    offset = next;
    if (offset < end) setTimeout(send, 15);
    else res.end();
  }
  send();
});

const passed = [];
async function waitFor(label, condition) {
  const deadline = Date.now() + 30000;
  while (!(await condition())) {
    if (Date.now() >= deadline) throw new Error('Timed out waiting for ' + label);
    await sleep(125);
  }
  passed.push(label);
  console.log('Verified', label);
}

async function test(context) {
  const worker = context.serviceWorkers()[0] || await context.waitForEvent('serviceworker');
  assert.equal(worker.url(), origin + '/background.js');
  const popup = await context.newPage();
  await popup.setViewportSize({ width: 420, height: 550 });
  await popup.goto(origin + '/popup.html');
  await waitFor('automatic desktop startup', async () =>
    (await popup.innerText('#statusDot')) === 'Connected' && fs.existsSync(key));
  const token = fs.readFileSync(key, 'utf8').trim();
  const state = async () => {
    const response = await fetch('http://127.0.0.1:6888/api/downloads', {
      headers: { Authorization: 'Bearer ' + token },
    });
    assert.equal(response.status, 200);
    return response.json();
  };
  const task = async name => (await state()).downloads?.find(t => t.filename === name);
  const [dashboard] = await Promise.all([
    context.waitForEvent('page'), popup.click('#openDashboardBtn'),
  ]);
  await dashboard.waitForSelector('#connDot.online');
  const side = await context.newPage();
  await side.goto(origin + '/sidepanel.html');
  await side.waitForSelector('#statusDot.online');
  assert.equal(await popup.isChecked('#interceptToggle'), false);
  await popup.bringToFront();
  await popup.check('#interceptToggle');
  await waitFor('opt-in', async () => (await state()).settings.interceptEnabled);

  const page = await context.newPage();
  const cdp = await context.newCDPSession(page);
  const folder = path.join(process.env.RUNNER_TEMP, 'browser-downloads');
  await cdp.send('Browser.setDownloadBehavior', { behavior: 'allow', downloadPath: folder });
  const url = 'http://127.0.0.1:' + server.address().port;
  await page.goto(url);
  await page.bringToFront();
  await page.click('a:first-child');
  const current = () => task('sample.zip');
  await waitFor('browser handoff', async () => (await current())?.downloaded > 0);
  await dashboard.bringToFront();
  await dashboard.click('[data-action=pause]');
  await waitFor('pause', async () => (await current()).status === 'paused');
  await dashboard.click('[data-speed-id]');
  await dashboard.click('[data-preset-kbps="500"]');
  await dashboard.click('[data-action=resume]');
  await waitFor('resume', async () => (await current()).status === 'downloading');
  const start = (await current()).downloaded;
  const before = Date.now();
  await sleep(1400);
  const delta = (await current()).downloaded - start;
  const bytesPerSecond = delta * 1000 / (Date.now() - before);
  assert(bytesPerSecond > 0 && bytesPerSecond < 790000, 'Unexpected transfer rate');
  await side.bringToFront();
  await side.click('[data-action=speed]');
  await side.click('[data-speed-preset="0"]');
  await waitFor('completed file', async () => (await current()).status === 'completed');
  assert(fs.readFileSync((await current()).targetPath).equals(payload));
  assert(!fs.existsSync(path.join(folder, 'sample.zip')), 'Duplicate Chrome download');

  await popup.bringToFront();
  await popup.uncheck('#interceptToggle');
  await waitFor('opt-out', async () => !(await state()).settings.interceptEnabled);
  await page.bringToFront();
  await page.click('a:last-child');
  const fallback = path.join(folder, 'browser.pdf');
  await waitFor('browser fallback', () => fs.existsSync(fallback));
  assert(fs.readFileSync(fallback).equals(payload.subarray(0, 524288)));
  assert.equal(await task('browser.pdf'), undefined);

  await popup.bringToFront();
  await popup.fill('#quickUrl', url + '/expired/test.pdf');
  await popup.press('#quickUrl', 'Enter');
  await waitFor('expired link', async () =>
    (await state()).downloads.some(t => t.status === 'link_expired'));
  await dashboard.bringToFront();
  await dashboard.click('[data-refresh-id]');
  await dashboard.fill('#refreshNewUrl', url + '/test.pdf');
  await dashboard.click('#manualRefreshForm button[type=submit]');
  await waitFor('recovery', async () =>
    (await state()).downloads.filter(t => t.status === 'completed').length === 2);
  const recovered = await task('test.pdf');
  assert(recovered && fs.readFileSync(recovered.targetPath).equals(payload.subarray(0, 524288)));
  await popup.bringToFront();
  await popup.click('#openSidepanelBtn');
  await waitFor('side panel invocation', () => popup.isClosed());

  const sha = file => createHash('sha256').update(fs.readFileSync(file)).digest('hex');
  fs.writeFileSync('windows-chrome.json', JSON.stringify({
    chrome: context.browser().version(), passed, bytesPerSecond,
    desktop: sha('dist/dlm-windows-amd64.exe'), extension: sha('dist/velox-extension.zip'),
  }, null, 2));
}

async function run() {
  assert(!fs.existsSync(key), 'Expected a clean runner');
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const context = await chromium.launchPersistentContext(profile, {
    headless: false,
    args: ['--disable-extensions-except=' + extension, '--load-extension=' + extension],
  });
  try {
    await test(context);
  } finally {
    await context.close();
  }
}

run().catch(error => {
  // Avoid logging dashboard URLs or authentication material from browser diagnostics.
  for (const line of error.message.split('\n').filter(line => line.includes('waiting for locator'))) {
    console.error(line.replace(/https?:\/\/\S+/g, '[URL]'));
  }
  console.error(error.message.split('\n')[0].replace(/https?:\/\/\S+/g, '[URL]'));
  process.exitCode = 1;
}).finally(() => server.close());
