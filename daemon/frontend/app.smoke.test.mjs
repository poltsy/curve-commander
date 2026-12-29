// Smoke test for app.js: runs the real frontend boot path (refreshSensors →
// reload → renderAll → an SSE frame → updateLive) against stubbed DOM globals
// and asserts no script error escapes and the live readouts get filled. Catches
// the ReferenceError/typo class of bug that `node --check` cannot see.
//
// Run: node daemon/frontend/app.smoke.test.mjs
//
// No test framework on purpose: plain node:assert, no dependencies.

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const texts = []; // every textContent write, in order
const esInstances = [];

// A stub element that absorbs any property access, call, or assignment.
const makeEl = () => new Proxy(function () {}, {
  get(t, p) {
    if (p === Symbol.iterator) return [][Symbol.iterator].bind([]);
    return p in t ? t[p] : makeEl();
  },
  set(t, p, v) {
    if (p === 'textContent') texts.push(String(v));
    t[p] = v;
    return true;
  },
  apply: () => makeEl(),
  construct: () => makeEl(),
});

const sensorsPayload = {
  hwmon: [
    { dir: 'hwmon0', name: 'fakefan', device: '0000:00:18.3', channels: [1, 2, 3], temps: [1], 'temp-labels': { 1: 'Tctl' }, fans: [1, 2, 3] },
    // No device discriminator, two temps sharing one label: the source datalist
    // must fall back to the tempN_input filenames for the ambiguous label.
    { dir: 'hwmon1', name: 'ambig', device: '', channels: [], temps: [1, 3], 'temp-labels': { 1: 'X', 3: 'X' }, fans: [] },
  ],
  gpus: [{ index: 0, uuid: 'GPU-1', name: 'Fake Card', 'fan-count': 2, 'temp-c': 46, 'min-power-w': 100, 'max-power-w': 340, 'cur-power-w': 225, 'fan-rpms': [842, 885] }],
  powercap: [],
};
const statePayload = {
  config: {
    'update-ms': 1000,
    sources: {
      'nvidia_0': { kind: 0, 'gpu-uuid': 'GPU-1' },
      'chip': { kind: 1, hwmon: 'fakefan', file: 'temp1_input' },
    },
    curves: {},
    gpus: [{ uuid: 'GPU-1', 'critical-temp': 85, 'kill-processes': false, 'limit-power': 0 }],
    fans: [
      { gpu: 'GPU-1', name: '', channels: [], inputs: [{ source: 'nvidia_0', 'temperature-ranges': [{ max: 80, fan: 50 }] }] },
      { hwmon: 'fakefan@0000:00:18.3', name: '', channels: [1, 2, 3], inputs: [{ source: 'chip', 'temperature-ranges': [{ max: 80, fan: 50 }] }] },
    ],
  },
  state: null, // set below once the stream frame exists
};

const sandbox = {
  console,
  document: {
    getElementById: () => makeEl(),
    createElement: () => makeEl(),
    createElementNS: () => makeEl(),
    createTextNode: (t) => ({ nodeType: 3, textContent: String(t) }),
    body: makeEl(), // app.js appends its hidden color-picker input here
    documentElement: makeEl(),
  },
  localStorage: { getItem: () => null, setItem: () => {} },
  matchMedia: () => ({ matches: false, addEventListener: () => {} }),
  fetch: async (url) => ({
    ok: true, status: 200,
    json: async () => (url === '/api/sensors' ? sensorsPayload : statePayload),
  }),
  EventSource: class { constructor() { esInstances.push(this); } },
};
vm.createContext(sandbox);
vm.runInContext(readFileSync(new URL('./app.js', import.meta.url), 'utf8'), sandbox);

// Let the boot chain (refreshSensors → reload → renderAll) settle.
await new Promise((r) => setTimeout(r, 50));

assert.equal(esInstances.length, 1, 'boot should open the SSE stream');
assert.ok(!texts.some((t) => t.includes('Cannot reach the daemon')),
  `boot failed with a script error; textContent writes: ${JSON.stringify(texts)}`);

// A stream frame must fill the live cells: pwm %, rpm, and the temps.
const frame = {
  temps: [45, 46], sampled: [false, true],
  'prev-fan-speeds': [[50, 51], [50, 50, 50]],
  // command space differs from config space on purpose: the cells must show
  // prev-commanded (what is on the wire), not the config-space demand
  'prev-commanded': [[52, 53], [50, 50, 50]],
  'fan-rpms': [[842, 885], [900, 901, 902]],
  'critical-active': [false, false], 'floor-auto': [false, false],
  // addrOf maps a gpu source to 'gpu:<uuid>' and an hwmon one to '<name>:<file>'
  'source-addrs': ['', 'gpu:GPU-1', 'fakefan:temp1_input'],
};
texts.length = 0;
esInstances[0].onmessage({ data: JSON.stringify(frame) });

for (const want of ['52', '53', '842', '885', '900', '902', '46°C']) {
  assert.ok(texts.includes(want), `updateLive never wrote ${JSON.stringify(want)}; got ${JSON.stringify(texts)}`);
}

// Spaces and UTF-8 in fan/curve/source names: the emitter must write YAML
// the daemon reads back identically (TestLoadConfiguration_NamesWithSpacesAndUTF8
// pins the other end). Interior spaces stay a plain scalar; padded names get
// quoted so the spaces survive.
const yaml = sandbox.toYAML({
  updateMs: 5, sensorSamples: 1, sources: [], gpus: [], curves: [],
  fans: [{
    gpu: null, hwmon: 'fakefan', name: ' padded fan ', channelsText: '1',
    minFanSpeed: 0, fanOffsetText: '', minHoldS: 0,
    inputs: [{ source: 'my sensor \u{1F321}', curveRef: 'my curve \u{1F4C8}', floorTemp: 0, minHoldW: 0 }],
  }],
});
assert.ok(yaml.includes('- hwmon: fakefan'), 'toYAML lost the hwmon identity');
assert.ok(yaml.includes('name: " padded fan "'), `padded fan name not quoted: ${yaml}`);
assert.ok(yaml.includes('source: my sensor \u{1F321}'), `source name mangled: ${yaml}`);
assert.ok(yaml.includes('curve-ref: my curve \u{1F4C8}'), `curve-ref mangled: ${yaml}`);

console.log('app.js smoke test: ok');