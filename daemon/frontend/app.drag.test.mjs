// Drag-behaviour regression: dragging a curve point past its clamp limit sticks:
// drawCurvePlot's replaceChildren() detaches the dots group from the document,
// which releases pointer capture, so the point only tracks while the cursor
// hoveres it, and the uncaptured drag starts selecting page text.
// Run: node daemon/frontend/app.drag.test.mjs
import { strict as assert } from 'node:assert';
import { createServer } from 'node:http';
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright';

const html = readFileSync(new URL('./index.html', import.meta.url));
const app = readFileSync(new URL('./app.js', import.meta.url));

// A three-point step curve; the middle point starts at max 70 with clamps
// [41, 99] (neighbour max +- 1).
const config = {
  'update-ms': 1000, 'sensor-samples': 1,
  curves: { c1: { curve: 'step', 'temperature-ranges': [
    { max: 40, fan: 20 }, { max: 70, fan: 50 }, { max: 100, fan: 80 }] } },
};

const srv = createServer((req, res) => {
  const path = new URL(req.url, 'http://stub').pathname;
  if (path === '/api/sensors') { res.end(JSON.stringify({ hwmon: [], gpus: [], powercap: [] })); return; }
  if (path === '/api/state') { res.end(JSON.stringify({ config, state: {} })); return; }
  if (path === '/api/stream') { res.writeHead(200, { 'Content-Type': 'text/event-stream' }); return; } // held open
  res.setHeader('Content-Type', path === '/app.js' ? 'text/javascript' : 'text/html');
  res.end(path === '/app.js' ? app : html);
});
await new Promise((r) => srv.listen(0, '127.0.0.1', r));

const browser = await chromium.launch();
try {
  const page = await browser.newPage();
  await page.goto(`http://127.0.0.1:${srv.address().port}/`);
  await page.waitForSelector('circle.pt');
  const mid = page.locator('circle.pt').nth(1);
  assert.equal(await page.locator('circle.pt').count(), 3, 'expected three control points');

  const box = await mid.boundingBox();
  const startX = +await mid.getAttribute('cx');
  const cx = () => mid.getAttribute('cx').then(Number);
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();

  // Drag far past the right clamp (99°C): the point must stop at the limit
  await page.mouse.move(box.x + 3000, box.y, { steps: 30 });
  const clamped = await cx();
  assert.ok(clamped > startX, `point did not move right: cx ${clamped} vs ${startX}`);

  // and still follow back left past its original position
  await page.mouse.move(box.x - 500, box.y, { steps: 30 });
  const back = await cx();
  assert.ok(back < startX, `point stuck at the right clamp (cx ${back}): drag did not survive the limit`);

  // No page text selection from the drag.
  assert.equal(await page.evaluate(() => window.getSelection().toString()), '', 'drag selected page text');

  await page.mouse.up(); // pointerup → renderAll syncs the points table
  const maxInput = page.locator('table.points tr:nth-child(3) input').first();
  assert.equal(await maxInput.inputValue(), '41', 'points table did not sync after release');

  // The rightmost point caps dragging at 125°C
  const last = page.locator('circle.pt').nth(2);
  const lastBox = await last.boundingBox();
  await page.mouse.move(lastBox.x + lastBox.width / 2, lastBox.y + lastBox.height / 2);
  await page.mouse.down();
  await page.mouse.move(lastBox.x + 3000, lastBox.y, { steps: 30 });
  await page.mouse.up();
  const lastMax = page.locator('table.points tr:nth-child(4) input').first();
  assert.equal(await lastMax.inputValue(), '125', 'rightmost point escaped the 125°C cap');
  console.log('app.js drag test: ok');
} finally {
  await browser.close();
  srv.close();
}
