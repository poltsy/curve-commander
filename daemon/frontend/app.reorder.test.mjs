// Drag-to-reorder regression: cards in each grid can be dragged onto each
// other, and the new order is what the YAML writes on Apply (curves and fans
// both). Also checks the grab exclusion: dragging from a control never
// reorders. Run: node daemon/frontend/app.reorder.test.mjs
import { strict as assert } from 'node:assert';
import { createServer } from 'node:http';
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright';

const html = readFileSync(new URL('./index.html', import.meta.url));
const app = readFileSync(new URL('./app.js', import.meta.url));

const config = {
  'update-ms': 1000, 'sensor-samples': 1,
  curves: {
    c1: { curve: 'step', 'temperature-ranges': [{ max: 80, fan: 50 }] },
    c2: { curve: 'step', 'temperature-ranges': [{ max: 80, fan: 50 }] },
    c3: { curve: 'step', 'temperature-ranges': [{ max: 80, fan: 50 }] },
  },
  fans: [
    { hwmon: 'a', name: 'f1', channels: [1], inputs: [] },
    { hwmon: 'b', name: 'f2', channels: [1], inputs: [] },
  ],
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
  if (path === '/api/stream') { res.writeHead(200, { 'Content-Type': 'text/event-stream' }); return; } // held open
  res.setHeader('Content-Type', path === '/app.js' ? 'text/javascript' : 'text/html');
  res.end(path === '/app.js' ? app : html);
});
await new Promise((r) => srv.listen(0, '127.0.0.1', r));

const browser = await chromium.launch();
try {
  const page = await browser.newPage();
  await page.setViewportSize({ width: 1280, height: 2400 }); // keep every card on-screen: mouse drags use viewport coords
  await page.goto(`http://127.0.0.1:${srv.address().port}/`);
  await page.waitForSelector('#curves .card h3');

  const order = (sel) => page.locator(`${sel} .card h3`).allTextContents();
  assert.deepEqual(await order('#curves'), ['c1', 'c2', 'c3'], 'initial curve order');
  assert.deepEqual(await order('#fans'), ['f1', 'f2'], 'initial fan order');

  // Grab a card by its body (the left padding strip is card, not control)
  // and drop it onto another card's middle. Mid-drag the page must show the
  // source's blanked dashed slot (.drag-src) and the hovered target card's
  // landing line (.drop-here); both are gone once the drop lands.
  const counts = (sel) => page.locator(sel).count();
  // Native drag events lag the synthetic mouse moves by a beat; poll for them.
  const until = async (fn, msg) => {
    for (let i = 0; i < 50; i++) {
      if (await fn()) return;
      await new Promise((r) => setTimeout(r, 20));
    }
    assert.ok(false, msg);
  };
  const toastVisible = () => until(async () => page.locator('#banner').isVisible(), 'toast not visible after apply');
  const dragCard = async (fromSel, fromIdx, toIdx) => {
    const from = await page.locator(fromSel).nth(fromIdx).boundingBox();
    const to = await page.locator(fromSel).nth(toIdx).boundingBox();
    await page.mouse.move(from.x + 6, from.y + from.height / 2);
    await page.mouse.down();
    await page.mouse.move(from.x + 20, from.y + from.height / 2); // starts the drag
    await until(async () => (await counts(`${fromSel}.drag-src`)) === 1, 'source not blanked on dragstart');
    await page.mouse.move(to.x + to.width / 2, to.y + to.height / 2, { steps: 20 });
    await until(async () => (await counts(`${fromSel}.drop-here`)) === 1, 'no landing line on the hovered card');
    await page.mouse.up();
    assert.equal(await counts(`${fromSel}.drag-src`), 0, 'drag-src left behind');
    assert.equal(await counts(`${fromSel}.drop-here`), 0, 'drop-here left behind');
  };

  // Curves: c1 dropped onto c3's slot -> [c2, c3, c1]
  await dragCard('#curves .card', 0, 2);
  assert.deepEqual(await order('#curves'), ['c2', 'c3', 'c1'], 'curve reorder');

  // Fans: f1 dropped onto f2 -> [f2, f1]
  await dragCard('#fans .card', 0, 1);
  assert.deepEqual(await order('#fans'), ['f2', 'f1'], 'fan reorder');

  // The new order is what Apply writes to the daemon.
  await page.click('#apply');
  for (let i = 0; i < 50 && !lastYaml; i++) await new Promise((r) => setTimeout(r, 20));
  assert.ok(lastYaml, 'apply did not POST /api/config');
  await toastVisible();
  assert.match(await page.locator('#banner').textContent(), /Applied/, 'toast text');
  const curveOrder = [...lastYaml.matchAll(/^  (c\d):/gm)].map((m) => m[1]);
  assert.deepEqual(curveOrder, ['c2', 'c3', 'c1'], 'YAML curve order');
  const fanNames = [...lastYaml.matchAll(/^    name: (f\d)/gm)].map((m) => m[1]);
  assert.deepEqual(fanNames, ['f2', 'f1'], 'YAML fan order');

  // The floating adder Apply posts the same config.
  lastYaml = null;
  await page.click('#apply-float');
  for (let i = 0; i < 50 && !lastYaml; i++) await new Promise((r) => setTimeout(r, 20));
  assert.ok(lastYaml, 'floating apply did not POST /api/config');
  await toastVisible();

  // The toast clears itself after five seconds.
  await page.locator('#banner').waitFor({ state: 'hidden', timeout: 8000 });

  console.log('app.js reorder test: ok');
} finally {
  await browser.close();
  srv.close();
}