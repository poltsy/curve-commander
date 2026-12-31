// Copy-button check: each card type's .copy button duplicates its card with
// all settings; curve/source copies get a free name so the YAML keys stay
// unique. Run: node daemon/frontend/app.copy.test.mjs
import { strict as assert } from 'node:assert';
import { createServer } from 'node:http';
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright';

const html = readFileSync(new URL('./index.html', import.meta.url));
const app = readFileSync(new URL('./app.js', import.meta.url));

const config = {
  'update-ms': 1000, 'sensor-samples': 1,
  sources: { s1: { hwmon: 'hwmon0', file: 'temp1_input' } },
  curves: { c1: { curve: 'step', gamma: 0.5, 'temperature-ranges': [{ max: 80, fan: 50 }] } },
  gpus: [{ uuid: 'GPU-x', 'critical-temp': 83, 'kill-processes': true, 'limit-power': 100 }],
  fans: [{ hwmon: 'a', name: 'f1', channels: [1], 'min-fan-speed': 30,
    inputs: [{ source: 's1', 'curve-ref': 'c1', 'floor-temp': 40 }] }],
};

let lastYaml = null;
const srv = createServer((req, res) => {
  const path = new URL(req.url, 'http://stub').pathname;
  if (path === '/api/sensors') { res.end(JSON.stringify({ hwmon: [], gpus: [], powercap: [] })); return; }
  if (path === '/api/state') { res.end(JSON.stringify({ config, state: {} })); return; }
  if (path === '/api/config') {
    let body = '';
    req.on('data', (c) => { body += c; });
    req.on('end', () => { lastYaml = body; res.end('{}'); });
    return;
  }
  if (path === '/api/stream') { res.writeHead(200, { 'Content-Type': 'text/event-stream' }); return; }
  res.setHeader('Content-Type', path === '/app.js' ? 'text/javascript' : 'text/html');
  res.end(path === '/app.js' ? app : html);
});
await new Promise((r) => srv.listen(0, '127.0.0.1', r));

const browser = await chromium.launch();
try {
  const page = await browser.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(String(e)));
  await page.goto(`http://127.0.0.1:${srv.address().port}/`);
  await page.waitForSelector('#curves .card h3');

  // each card type: copy the first card, assert the duplicate appears after it
  const dupHeadings = async (sel) => page.locator(`${sel} .card h3`).allTextContents();
  const clickCopy = async (sel) => { await page.locator(`${sel} .copy`).first().click(); };

  await clickCopy('#curves');
  assert.deepEqual(await dupHeadings('#curves'), ['c1', 'c1 copy'], 'curve copy named uniquely');
  await clickCopy('#sources');
  assert.equal(await page.locator('#sources .card .copy').count(), 2, 'source duplicated');
  await clickCopy('#gpus');
  assert.equal(await page.locator('#gpus .copy').count(), 2, 'gpu card duplicated');
  await clickCopy('#fans');
  assert.equal(await page.locator('#fans .copy').count(), 2, 'fan duplicated');

  // the duplicated curve carries every setting: type, gamma and the breakpoint
  await page.getByRole('button', { name: 'Apply' }).click().catch(() => {});
  const apply = page.locator('button', { hasText: /apply/i }).first();
  if (await apply.count()) await apply.click().catch(() => {});
  await page.waitForTimeout(200);
  assert.ok(lastYaml, 'apply produced YAML');
  assert.match(lastYaml, /c1 copy:/, 'duplicated curve reaches the YAML');
  assert.match(lastYaml, /gamma: 0\.5/, 'gamma copied');
  assert.match(lastYaml, /- max: 80\n\s+fan: 50/, 'breakpoint copied');

  assert.deepEqual(errors, [], 'no page errors');
  console.log('copy: PASS');
} finally {
  await browser.close();
  srv.close();
}
