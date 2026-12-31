/* ---------------- tiny DOM helper ---------------- */

function h(tag, attrs, ...kids) {
  // svg must be created in the SVG namespace or the viewBox never applies
  const el = tag === 'svg' ? document.createElementNS(SVG_NS, tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.setAttribute('class', v); // SVG elements have read-only className
    else if (k === 'text') el.textContent = v;
    else if (k === 'value') el.value = v;
    else if (k === 'checked') el.checked = !!v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v);
  }
  for (const kid of kids.flat(Infinity)) {
    if (kid == null || kid === false) continue;
    el.append(kid.nodeType ? kid : document.createTextNode(kid));
  }
  return el;
}

const SVG_NS = 'http://www.w3.org/2000/svg';

// A trash-can delete button. 'del-tr' flips curve cards to the top-right,
// since the plot fills their bottom edge-to-edge)
function trashButton(title, onclick, cls) {
  const icon = h('svg', { class: 'trash-ico', viewBox: '0 0 16 16', width: '14', height: '14', 'aria-hidden': 'true' },
    svgEl('path', { d: 'M2.5 4h11M6 4V2.5h4V4M4 4l.8 9.3a1 1 0 0 0 1 .9h4.4a1 1 0 0 0 1-.9L12 4M6.5 6.5v5.5M9.5 6.5v5.5' }));
  return h('button', { class: cls, title, 'aria-label': title, onclick }, icon);
}

// A copy button, styled like the trash can
function copyButton(title, onclick, cls) {
  const icon = h('svg', { class: 'trash-ico', viewBox: '0 0 16 16', width: '14', height: '14', 'aria-hidden': 'true' },
    svgEl('path', { d: 'M10.5 2.5h-8v8M5.5 5.5h8v8h-8z' }));
  return h('button', { class: `${cls} copy`, title, 'aria-label': title, onclick }, icon);
}

// A free name for a duplicated card whose name is a config key (sources,
// curves): "name copy", "name copy 2", ...; empty names stay empty
const dupName = (base, taken) => {
  if (!base) return base;
  for (let i = 2; ; i++) {
    const n = i === 2 ? `${base} copy` : `${base} copy ${i - 1}`;
    if (!taken.includes(n)) return n;
  }
};

function svgEl(tag, attrs, text) {
  const el = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs || {})) el.setAttribute(k, v);
  if (text != null) el.textContent = text;
  return el;
}

/* ---------------- state ---------------- */

let model = null;   // the editable config, the shape the YAML emitter writes
let live = null;    // last /api/stream event (snapshot shape)
let sensors = { hwmon: [], gpus: [], powercap: [] };
let refs = { fans: [], curves: [] }; // live DOM handles, rebuilt by renderAll

const $ = (id) => document.getElementById(id);

/* ---------------- model <-> /api/state ---------------- */

function fromConfig(c) {
  const m = {
    updateMs: c['update-ms'] || 1000,
    sensorSamples: c['sensor-samples'] || 1,
    sources: [], curves: [], gpus: [], fans: [],
  };
  for (const [name, s] of Object.entries(c.sources || {})) {
    m.sources.push(s.kind === 0
      ? { name, kind: 'gpu', uuid: s['gpu-uuid'] || '', smoothing: s.smoothing || '', power: s.power || '' }
      : { name, kind: 'hwmon', hwmon: s.hwmon || '', file: s.file || '', smoothing: s.smoothing || '', power: s.power || '' });
  }
  const takeRanges = (in_) => (in_['temperature-ranges'] || []).map((r) => ({
    max: r.max, fan: r.fan, hyst: r.hysteresis || 0,
    up: r['hysteresis-up'] ?? null, down: r['hysteresis-down'] ?? null,
  }));
  for (const [name, g] of Object.entries(c.curves || {})) {
    m.curves.push({ name, curve: g.curve || 'step', gamma: g.gamma || 0, ranges: takeRanges(g) });
  }
  for (const g of c.gpus || []) {
    m.gpus.push({
      uuid: g.uuid || '', criticalTemp: g['critical-temp'] || 0,
      killProcesses: !!g['kill-processes'], limitPower: g['limit-power'] || 0,
    });
  }
  const used = new Set(m.curves.map((c) => c.name));
  let inlineN = 0;
  for (const f of c.fans || []) {
    const fan = {
      gpu: f.gpu || null, hwmon: f.hwmon || null, name: f.name || '',
      channelsText: (f.channels || []).join(', '),
      minFanSpeed: f['min-fan-speed'] || 0,
      fanOffsetText: (f['fan-offset'] || []).join(', '),
      minHoldS: f['min-hold-s'] || 0,
      inputs: [],
    };
    for (const in_ of f.inputs || []) {
      let curveRef = in_['curve-ref'] || '';
      if (!curveRef) {
        // create a curve-ref card from inline temperature ranges
        // written into the config after first apply
        let name;
        do { name = `inline-${inlineN++}`; } while (used.has(name));
        used.add(name);
        m.curves.push({ name, curve: in_.curve || 'step', gamma: in_.gamma || 0, ranges: takeRanges(in_) });
        curveRef = name;
      }
      fan.inputs.push({
        source: in_.source || '', curveRef,
        floorTemp: in_['floor-temperature'] || 0, minHoldW: in_['min-hold-w'] || 0,
      });
    }
    m.fans.push(fan);
  }
  return m;
}

/* ---------------- YAML emitter ---------------- */

// Quote a string scalar only when YAML would otherwise read it differently
// (empty, numeric-looking, bool/null-ish, or holding a character that starts
// or breaks a plain scalar). Double quotes are valid YAML and take JSON's
// escaping, so JSON.stringify is the quoter.
function yq(s) {
  s = String(s);
  if (s === '' || /^[\s-]|[\s]$/.test(s) || /[:\[\]{},#&*!|>'"%@`?]/.test(s) ||
      /^(true|false|null|yes|no|on|off|~)$/i.test(s) || !isNaN(Number(s))) {
    return JSON.stringify(s);
  }
  return s;
}

const intList = (text) =>
  String(text).split(',').map((s) => s.trim()).filter((s) => s !== '').map(Number);
const flow = (nums) => `[${nums.join(', ')}]`;

function toYAML(m) {
  const L = [];
  const p = (ind, s) => L.push('  '.repeat(ind) + s);
  p(0, `update-ms: ${m.updateMs}`);
  p(0, `sensor-samples: ${m.sensorSamples}`);

  if (m.sources.length) {
    p(0, 'sources:');
    for (const s of m.sources) {
      if (s.kind === 'gpu') {
        // The scalar address form is the only one that can say gpu:; smoothing
        // and power need nothing here (a GPU source supplies NVML board power).
        p(1, `${yq(s.name)}: ${yq('gpu:' + s.uuid)}`);
        continue;
      }
      p(1, `${yq(s.name)}:`);
      p(2, `hwmon: ${yq(s.hwmon)}`);
      p(2, `file: ${yq(s.file)}`);
      if (s.smoothing) p(2, `smoothing: ${yq(s.smoothing)}`);
      if (s.power) p(2, `power: ${yq(s.power)}`);
    }
  }

  if (m.curves.length) {
    p(0, 'curves:');
    for (const c of m.curves) {
      p(1, `${yq(c.name)}:`);
      p(2, 'temperature-ranges:');
      for (const r of c.ranges) {
        p(3, `- max: ${r.max}`);
        p(4, `fan: ${r.fan}`);
        if (r.hyst) p(4, `hysteresis: ${r.hyst}`);
        if (r.up != null) p(4, `hysteresis-up: ${r.up}`);
        if (r.down != null) p(4, `hysteresis-down: ${r.down}`);
      }
      p(2, `curve: ${c.curve || 'step'}`);
      if (c.gamma) p(2, `gamma: ${c.gamma}`);
    }
  }

  if (m.gpus.length) {
    p(0, 'gpus:');
    for (const g of m.gpus) {
      p(1, `- uuid: ${yq(g.uuid)}`);
      if (g.criticalTemp) p(2, `critical-temp: ${g.criticalTemp}`);
      if (g.killProcesses) p(2, 'kill-processes: true');
      if (g.limitPower) p(2, `limit-power: ${g.limitPower}`);
    }
  }

  p(0, 'fans:');
  for (const f of m.fans) {
    p(1, f.gpu != null ? `- gpu: ${yq(f.gpu)}` : `- hwmon: ${yq(f.hwmon)}`);
    if (f.name) p(2, `name: ${yq(f.name)}`);
    const chans = intList(f.channelsText);
    // A GPU item with no channels means all of the card's fans; an hwmon item
    // must name its pwmN channels (the daemon rejects it otherwise).
    if (f.gpu == null || chans.length) p(2, `channels: ${flow(chans)}`);
    if (f.minFanSpeed) p(2, `min-fan-speed: ${f.minFanSpeed}`);
    const offs = intList(f.fanOffsetText);
    if (offs.length) p(2, `fan-offset: ${flow(offs)}`);
    if (f.minHoldS) p(2, `min-hold-s: ${f.minHoldS}`);
    if (f.inputs.length) {
      p(2, 'inputs:');
      for (const in_ of f.inputs) {
        p(3, `- source: ${yq(in_.source)}`);
        if (in_.curveRef) p(4, `curve-ref: ${yq(in_.curveRef)}`);
        if (in_.floorTemp) p(4, `floor-temperature: ${in_.floorTemp}`);
        if (in_.minHoldW) p(4, `min-hold-w: ${in_.minHoldW}`);
      }
    }
  }
  return L.join('\n') + '\n';
}

/* ---------------- join key: input source -> snapshot row ---------------- */

// The snapshot's source-addrs identifies each source row by its address
// string; a named source formats to the same string the daemon's
// SourceSpec.describe() produces, and a bare address already is one.
function addrOf(in_, fan) {
  // An empty source on a GPU fan is the daemon's implicit gpu:<uuid> row
  // (validateFanInput defaults it); hwmon fans still need an explicit source.
  if (!in_.source.trim()) return fan && fan.gpu ? 'gpu:' + fan.gpu : '';
  const src = model.sources.find((s) => s.name === in_.source);
  if (src) return src.kind === 'gpu' ? 'gpu:' + src.uuid : src.hwmon + ':' + src.file;
  return in_.source;
}

/* ---------------- curve shape (the plot's copy of the daemon's maths) ---- */

function evalCurve(temp, ranges, curve, gamma) {
  if (!ranges.length) return 0;
  const rs = [...ranges].sort((a, b) => a.max - b.max);
  const last = rs[rs.length - 1];
  if (curve === 'step') {
    // Step mode's ranges are half-open [min, max), the last one +inf
    for (const r of rs) if (temp < r.max) return r.fan;
    return last.fan;
  }
  if (temp <= rs[0].max) return rs[0].fan;
  if (temp >= last.max) return last.fan;
  for (let i = 0; i < rs.length - 1; i++) {
    const lo = rs[i].max, hi = rs[i + 1].max;
    if (temp < hi) {
      const frac = (temp - lo) / (hi - lo);
      let e = frac;
      if (curve === 'scurve') e = frac * frac * (3 - 2 * frac);
      else if (curve === 'gcurve') e = Math.pow(frac, gamma > 0 ? gamma : 2);
      // unrounded: the plot wants the true shape; the daemon does the real rounding
      return rs[i].fan + e * (rs[i + 1].fan - rs[i].fan);
    }
  }
  return last.fan;
}

/* ---------------- rendering ---------------- */

function renderAll() {
  refs = { fans: [], curves: [] };
  renderHeader();
  renderDatalists();
  renderCurves();
  renderSources();
  renderGpus();
  renderFans();
  tagCards($('curves'), model.curves);
  tagCards($('sources'), model.sources);
  tagCards($('gpus'), model.gpus);
  tagCards($('fans'), model.fans);
  updateLive();
}

/* ----- reorder cards by dragging them within their grid ----- */

// grab a card by its body and drop it onto another card,
// the new order is what the YAML writes on the next apply
const DROP_IGNORE = 'input, select, button, textarea, [contenteditable], svg, table';
let draggedCard = null;
let dropMark = null; // the card currently showing the .drop-here landing line

function clearDropMark() {
  dropMark?.classList.remove('drop-here');
  dropMark = null;
}

// Cards render in model-array order, so the first N .card children of a box
// are its array items
function tagCards(box, arr) {
  const cards = box.querySelectorAll(':scope > .card');
  for (let i = 0; i < arr.length && i < cards.length; i++) {
    cards[i].draggable = true;
    cards[i].__arr = arr;
    cards[i].__item = arr[i];
  }
}

function initReorder(boxId) {
  const box = $(boxId);
  box.addEventListener('dragstart', (e) => {
    draggedCard = e.target.__arr && !e.target.closest(DROP_IGNORE) ? e.target : null;
    if (!draggedCard) return;
    // Blank the vacated slot
    const src = draggedCard;
    setTimeout(() => { if (draggedCard === src) src.classList.add('drag-src'); }, 0);
    e.dataTransfer.effectAllowed = 'move';
    e.dataTransfer.setData('text/plain', ''); // Firefox won't start a drag without data
  });
  box.addEventListener('dragover', (e) => {
    if (!draggedCard || draggedCard.parentNode !== box) return;
    e.preventDefault();
    const card = e.target.closest('.card');
    if (card === dropMark || card === draggedCard) return;
    clearDropMark();
    dropMark = card || null;
    card?.classList.add('drop-here');
  });
  // Leaving the grid entirely clears the line
  box.addEventListener('dragleave', (e) => {
    if (!box.contains(e.relatedTarget)) clearDropMark();
  });
  box.addEventListener('drop', (e) => {
    if (!draggedCard || draggedCard.parentNode !== box) return;
    e.preventDefault();
    const arr = draggedCard.__arr;
    const target = e.target.closest('.card');
    const from = arr.indexOf(draggedCard.__item);
    // drop onto a card of the same grid to take its slot, onto the box itself
    // or the trailing "+ add" card moves to the end
    const to = target?.__arr === arr ? arr.indexOf(target.__item) : arr.length;
    if (from >= 0 && to >= 0) arr.splice(to, 0, arr.splice(from, 1)[0]);
    draggedCard = null;
    clearDropMark();
    renderAll();
  });
  box.addEventListener('dragend', () => {
    draggedCard?.classList.remove('drag-src'); // Escape-cancel: no renderAll to wipe it
    draggedCard = null;
    clearDropMark();
  });
}

for (const id of ['curves', 'sources', 'gpus', 'fans']) initReorder(id);

function renderHeader() {
  $('update-ms').value = model.updateMs;
  $('sensor-samples').value = model.sensorSamples;
}

const fill = (id, values) => {
  const dl = $(id);
  dl.replaceChildren(...values.map((v) => h('option', { value: v })));
};

// The display file name for one of a device's temp inputs: the driver-published
// label (tempN_label) when that label names exactly one input of the device,
// else the tempN_input filename. The daemon resolves labels the same way
// (tempLabelN), so offering them here is safe.
function tempFileNames(d) {
  const labels = d['temp-labels'] || {};
  const counts = Object.values(labels)
    .reduce((m, l) => m.set(l, (m.get(l) || 0) + 1), new Map());
  return (d.temps || []).map((n) => {
    const label = labels[n];
    return label && counts.get(label) === 1 ? label : `temp${n}_input`;
  });
}

function renderDatalists() {
  fill('dl-hwmon', (sensors.hwmon || []).map((d) => (d.device ? `${d.name}@${d.device}` : d.name)).filter(Boolean));
  fill('dl-gpu', (sensors.gpus || []).map((g) => g.uuid));
  fill('dl-powercap', sensors.powercap || []);
  // Fan-input sources accept a named source OR a bare address, so the source
  // datalist offers every addressable hwmon device's temp inputs plus NVML
  // GPUs. A temp input shows its driver-published label (tempN_label) when
  // that label names exactly one input, else its filename.
  fill('dl-source', [
    ...model.sources.map((s) => s.name),
    ...(sensors.gpus || []).map((g) => `gpu:${g.uuid}`),
    ...(sensors.hwmon || []).flatMap((d) => {
      if (!d.name) return []; // nameless devices cannot be addressed from a config
      const prefix = `${d.name}${d.device ? '@' + d.device : ''}`;
      return tempFileNames(d).map((file) => `${prefix}:${file}`);
    }),
  ]);
  fill('dl-curve', model.curves.map((c) => c.name));
}

function numInput(value, min, max, onchange, step) {
  return h('input', {
    type: 'number', value, min: min ?? '', max: max ?? '', step: step ?? 1,
    oninput: (e) => { onchange(e.target.valueAsNumber || 0); },
  });
}

// A nullable number: empty means null (the daemon's "unset" pointers)
// 0 is kept as 0; explicit hysteresis-up: 0 is different from absent
function optNumInput(value, onchange) {
  return h('input', {
    type: 'number', min: 0, value: value ?? '',
    oninput: (e) => { onchange(e.target.value === '' ? null : Number(e.target.value)); },
  });
}

function textInput(value, attrs, oninput) {
  return h('input', { ...attrs, value, oninput: (e) => oninput(e.target.value) });
}

// A label bound to its control, the pair must wrap as one unit
const fld = (label, control) => h('span', { class: 'fld' }, h('label', {}, label), control);

/* ----- curve cards ----- */

function renderCurves() {
  const box = $('curves');
  box.replaceChildren(...model.curves.map(curveCard));
  if (!model.curves.length) box.append(h('p', { class: 'hint' }, 'No named curves.'));
}

function curveCard(curve) {
  const referers = [];
  model.fans.forEach((f, fi) => f.inputs.forEach((in_, ii) => {
    if (in_.curveRef === curve.name) referers.push(fanLabel(f, fi) + ` input ${ii}`);
  }));

  const plot = h('svg', { class: 'plot', viewBox: '0 0 360 190' });
  const dots = svgEl('g', {});
  plot.append(dots);
  const ref = { curve, plot, dots, path: null };
  refs.curves.push(ref);
  drawCurvePlot(ref); // initial draw

  const pointsTable = h('table', { class: 'points' });
  const redraw = () => drawCurvePlot(ref);

  const rebuildPoints = () => {
    // Hysteresis only applies in step mode; the other modes hide the columns
    const step = (curve.curve || 'step') === 'step';
    // 'compact' shrinks the table to its columns (instead of stretching the
    // two value columns across the whole card) and centers it, so the boxes
    // sit adjacent like they do in step mode
    pointsTable.className = 'points' + (step ? '' : ' compact');
    pointsTable.replaceChildren(
      h('tr', {}, h('td', { class: 'hint' }, 'max °C'), h('td', { class: 'hint' }, 'fan %'),
        ...(step ? [h('td', { class: 'hint' }, 'hyst'), h('td', { class: 'hint' }, 'hyst↑'),
          h('td', { class: 'hint' }, 'hyst↓')] : []),
        h('td', {})),
      ...curve.ranges.map((r, i) => pointRow(curve, r, i, redraw, step)),
    );
  };
  rebuildPoints();

  // left-click anywhere in the plot inserts a breakpoint at the clicked °C,
  // snapped to the fan% the curve already has there
  plot.addEventListener('click', (e) => {
    if (e.target.classList?.contains('pt')) return;
    const sc = plotScales(ref);
    const box = plot.getBoundingClientRect();
    const temp = Math.max(1, Math.min(125, Math.round(sc.invX((e.clientX - box.left) * (PLOT.w / box.width)))));
    if (curve.ranges.some((r) => r.max === temp)) return;
    const fan = Math.round(evalCurve(temp, curve.ranges, curve.curve, curve.gamma));
    const at = curve.ranges.findIndex((r) => r.max > temp);
    const point = { max: temp, fan, hyst: 0, up: null, down: null };
    if (at === -1) curve.ranges.push(point); else curve.ranges.splice(at, 0, point);
    rebuildPoints(); redraw();
  });

  // right-click a breakpoint dot to remove that point
  // the native menu is suppressed everywhere in the plot box
  plot.addEventListener('contextmenu', (e) => {
    e.preventDefault();
    if (!e.target.classList?.contains('pt')) return;
    const i = [...ref.dots.querySelectorAll('circle.pt')].indexOf(e.target);
    if (i < 0) return;
    ref.curve.ranges.splice(i, 1);
    renderAll();
  });

  const kindSelect = h('select', {
    onchange: (e) => {
      curve.curve = e.target.value;
      setGammaVisible(e.target.value === 'gcurve');
      rebuildPoints(); // step mode gets the hysteresis columns, the rest hide them
      redraw(); // resample the plot: the new mode changes the shape
    },
  }, ...['step', 'ramp', 'scurve', 'gcurve'].map((k) =>
    h('option', { value: k, selected: k === (curve.curve || 'step') }, k)));

  // gamma is a continuous exponent: step=0.1 so the spinner arrows move in 0.1 ticks;
  // min 0 because of the 0 default which is 2, both ends treat it that way
  const gammaInput = numInput(curve.gamma, 0, '', (v) => { curve.gamma = v; redraw(); }, '0.1');
  // gamma only means something for gcurve, so hide the whole field otherwise
  const gammaFld = fld('gamma', gammaInput);
  // invert: gamma → 1/gamma (0 counts as the default 2)
  const invertBtn = h('button', {
    class: 'tiny', title: 'invert: gamma → 1/gamma',
    onclick: () => {
      curve.gamma = Math.round(1000 / (curve.gamma > 0 ? curve.gamma : 2)) / 1000;
      gammaInput.value = curve.gamma;
      redraw();
    },
  }, '1/γ');
  const setGammaVisible = (visible) => { gammaFld.hidden = !visible; invertBtn.hidden = !visible; };
  setGammaVisible(curve.curve === 'gcurve');

  // the heading is the curve-ref, so a rename must follow into every
  // fan input's curve-ref
  const heading = h('h3', {
    contenteditable: 'plaintext-only', spellcheck: 'false', title: 'click to name this curve',
    oninput: () => {
      const old = curve.name, name = heading.textContent;
      if (name === old) return;
      curve.name = name;
      for (const f of model.fans) for (const in_ of f.inputs) if (in_.curveRef === old) in_.curveRef = name;
      for (const el of document.querySelectorAll('input[list="dl-curve"]')) if (el.value === old) el.value = name;
      fill('dl-curve', model.curves.map((c) => c.name));
    },
    onkeydown: (e) => { if (e.key === 'Enter') { e.preventDefault(); heading.blur(); } },
  }, curve.name);

  return h('div', { class: 'card curve-card' },
    heading,
    h('div', { class: 'row' },
      // type + gamma wraps as one unit: in gcurve mode gamma never sits
      // alone on its own row when type + gamma don't fit together
      h('span', { class: 'type-gamma' }, fld('type', kindSelect), gammaFld, invertBtn),
      copyButton('duplicate curve card', () => {
        const copy = structuredClone(curve);
        copy.name = dupName(curve.name, model.curves.map((c) => c.name));
        model.curves.splice(model.curves.indexOf(curve) + 1, 0, copy);
        renderAll();
      }, 'del del-tr'),
      trashButton('delete curve card', () => {
        if (referers.length && !confirm(`"${curve.name}" is referenced by ${referers.length} input(s). Delete anyway? (the inputs will fail validation until re-pointed)`)) return;
        model.curves.splice(model.curves.indexOf(curve), 1);
        renderAll();
      }, 'del del-tr')),
    // fixed-height well: rows added/removed by clicking the plot scroll inside
    // it instead of shoving the plot up and down
    h('div', { class: 'points-well' }, pointsTable),
    h('div', { class: 'row' },
      h('button', { class: 'tiny', onclick: () => { curve.ranges.push({ max: 90, fan: 50, hyst: 0, up: null, down: null }); rebuildPoints(); redraw(); } }, '+ point')),
    plot,
  );
}

function pointRow(curve, r, i, redraw, step) {
  const set = (key, min) => (v) => { r[key] = v; redraw(); };
  return h('tr', {},
    h('td', {}, numInput(r.max, 1, '', set('max', 1))),
    h('td', {}, numInput(r.fan, 0, 100, set('fan'))),
    ...(step ? [
      h('td', {}, numInput(r.hyst, 0, '', set('hyst'))),
      h('td', {}, optNumInput(r.up, (v) => { r.up = v; redraw(); })),
      h('td', {}, optNumInput(r.down, (v) => { r.down = v; redraw(); })),
    ] : []),
    h('td', {}, trashButton('remove point', () => { curve.ranges.splice(i, 1); renderAll(); }, 'danger tiny')),
  );
}

/* ----- source cards ----- */

const addSource = () => { model.sources.push({ name: '', kind: 'hwmon', hwmon: '', file: '', smoothing: '', power: '' }); renderAll(); };

function renderSources() {
  const box = $('sources');
  box.replaceChildren(...model.sources.map((src, i) => sourceCard(src, i)));
  box.append(h('div', { class: 'card' },
    h('p', { class: 'hint' }, 'Named sources can select temperature sensor sampling smoothing, and a RAPL domain. Entirely optional.'),
    h('button', { class: 'tiny', onclick: addSource }, '+ Source')));
}

function addCurve() {
  // unique name, seeded with one point so the plot and table start editable
  let n = model.curves.length + 1, name;
  do { name = `curve-${n++}`; } while (model.curves.some((c) => c.name === name));
  model.curves.push({ name, curve: 'step', gamma: 0, ranges: [{ max: 90, fan: 50, hyst: 0, up: null, down: null }] });
  renderAll();
}

function sourceCard(src, i) {
  const nameInput = textInput(src.name, { class: 'wide', placeholder: 'name (used by source: refs)' }, (v) => { src.name = v; });
  const kindSelect = h('select', {
    onchange: (e) => { src.kind = e.target.value; renderAll(); },
  },
    h('option', { value: 'hwmon', selected: src.kind === 'hwmon' }, 'hwmon'),
    h('option', { value: 'gpu', selected: src.kind === 'gpu' }, 'gpu'));

  let addrRow;
  if (src.kind === 'gpu') {
    addrRow = h('div', { class: 'row' },
      fld('GPU UUID', textInput(src.uuid, { class: 'wide', list: 'dl-gpu', placeholder: 'GPU-...' }, (v) => { src.uuid = v; })));
  } else {
    // A temp file only exists on its own device, so this card gets a private
    // datalist listing just the named device's temp inputs; it refills as the
    // device field is typed, making a device/file mismatch unselectable.
    const fileDl = h('datalist', { id: `dl-tf-${i}` });
    const fillTemps = () => {
      const dev = (sensors.hwmon || [])
        .find((d) => (d.device ? `${d.name}@${d.device}` : d.name) === (src.hwmon || '').trim());
      fileDl.replaceChildren(...(dev ? tempFileNames(dev) : []).map((v) => h('option', { value: v })));
    };
    fillTemps();
    addrRow = h('div', { class: 'row' },
      fld('device', textInput(src.hwmon, { class: 'wide', list: 'dl-hwmon', placeholder: 'name or name@device' }, (v) => { src.hwmon = v; fillTemps(); })),
      fld('temp file', textInput(src.file, { class: 'wide', list: `dl-tf-${i}`, placeholder: 'tempN_input or label' }, (v) => { src.file = v; })),
      fileDl);
  }
  const smoothing = h('select', { onchange: (e) => { src.smoothing = e.target.value; } },
    h('option', { value: '', selected: !src.smoothing }, 'default (median)'),
    h('option', { value: 'median', selected: src.smoothing === 'median' }, 'median'),
    h('option', { value: 'mean', selected: src.smoothing === 'mean' }, 'mean'));
  const power = textInput(src.power, { class: 'wide', list: 'dl-powercap', placeholder: 'powercap:<domain> (optional)' }, (v) => { src.power = v; });

  return h('div', { class: 'card' },
    h('h3', {}, 'Source'),
    h('div', { class: 'row' }, fld('name', nameInput), fld('type', kindSelect),
      ),
    addrRow,
    h('div', { class: 'row' }, fld('smoothing', smoothing), fld('power', power),
      copyButton('duplicate source card', () => {
        const copy = structuredClone(src);
        copy.name = dupName(src.name, model.sources.map((s) => s.name));
        model.sources.splice(model.sources.indexOf(src) + 1, 0, copy);
        renderAll();
      }, 'del'),
      trashButton('delete source card', () => { model.sources.splice(model.sources.indexOf(src), 1); renderAll(); }, 'del')),
  );
}

/* ----- GPU card actions ----- */

function renderGpus() {
  const box = $('gpus');
  box.replaceChildren(...model.gpus.map((g, i) => h('div', { class: 'card' },
    h('div', { class: 'row' },
      h('label', {}, 'GPU UUID'), textInput(g.uuid, { class: 'wide', list: 'dl-gpu' }, (v) => { g.uuid = v; })),
    h('div', { class: 'row' },
      h('label', {}, 'critical temp (°C)'), numInput(g.criticalTemp || '', 1, '', (v) => { g.criticalTemp = v; }),
      h('label', {}, 'power limit (W)'), numInput(g.limitPower || '', 0, '', (v) => { g.limitPower = v; }),
      h('label', {}, h('input', { type: 'checkbox', checked: g.killProcesses, onchange: (e) => { g.killProcesses = e.target.checked; } }), ' Terminate all GPU processes at critical temperature.'),
      copyButton('duplicate card', () => { model.gpus.splice(i + 1, 0, structuredClone(g)); renderAll(); }, 'del'),
      trashButton('delete card', () => { model.gpus.splice(i, 1); renderAll(); }, 'del')),
  )));
  box.append(h('div', { class: 'card' },
    h('p', { class: 'hint' }, 'Optional GPU settings.'),
    h('button', { class: 'tiny', onclick: () => { model.gpus.push({ uuid: '', criticalTemp: 0, killProcesses: false, limitPower: 0 }); renderAll(); } }, '+ GPU action')));
}

/* ----- per-source temperature colors ----- */

// never sent to the daemon, one color per source address, source's temp
// read-out on the fan card, and its dots on every curve plot share it
// persisted in localStorage across reloads
const tempColors = new Map();
try {
  for (const [k, v] of Object.entries(JSON.parse(localStorage.getItem('temp-colors') || '{}'))) tempColors.set(k, String(v));
} catch { /* corrupt store: start empty */ }
const persistTempColors = () => localStorage.setItem('temp-colors', JSON.stringify(Object.fromEntries(tempColors)));

// One hidden color input serves every read-out: the OS picker opens from the
// clicked read-out's user gesture, and each 'input' paints live.
const colorPicker = h('input', { type: 'color', class: 'color-picker', tabindex: '-1', 'aria-hidden': 'true' });
document.body.append(colorPicker);
let picking = null; // { addr, el } while the OS picker is open
colorPicker.addEventListener('input', () => {
  if (!picking) return;
  tempColors.set(picking.addr, colorPicker.value);
  persistTempColors();
  picking.el.style.color = colorPicker.value;
  for (const ref of refs.curves) updateCurveDots(ref);
});

function pickTempColor(addr, el) {
  picking = { addr, el };
  colorPicker.value = tempColors.get(addr)
    || getComputedStyle(document.documentElement).getPropertyValue('--accent').trim() || '#4fa3e3';
  // The OS panel anchors to the color input itself: park the hidden input
  // just below the clicked read-out so the picker drops down from it
  const r = el.getBoundingClientRect();
  Object.assign(colorPicker.style, {
    left: `${r.left}px`, top: `${r.bottom}px`,
    inlineSize: `${Math.max(r.width, 1)}px`, blockSize: `${Math.max(r.height, 1)}px`,
  });
  colorPicker.showPicker ? colorPicker.showPicker() : colorPicker.click();
}

/* ----- fan cards ----- */

function fanLabel(f, i) {
  const id = f.gpu != null ? `gpu ${f.gpu.slice(0, 12)}...` : `hwmon ${f.hwmon || '?'}`;
  return f.name ? `${f.name} (${id})` : `fans[${i}] ${id}`;
}

const addFan = () => { model.fans.push(newFan()); renderAll(); };

function renderFans() {
  const box = $('fans');
  box.replaceChildren(...model.fans.map(fanCard));
  box.append(h('div', { class: 'card' },
    h('p', { class: 'hint' }, 'Fan cards select the chip, channels, temperature sources and curves; max of all inputs is set as pwm%.  Drag cards to adjust the order.'),
    h('button', { class: 'tiny', onclick: addFan }, '+ Fan')));
}

function newFan() {
  return {
    gpu: null, hwmon: '', name: '', channelsText: '', minFanSpeed: 0,
    fanOffsetText: '', minHoldS: 0,
    inputs: [{ source: '', curveRef: '', floorTemp: 0, minHoldW: 0 }],
  };
}

function fanCard(fan, fanIdx) {
  // Identity: only devices with controllable fans; hwmon needs PWM channels,
  // a GPU needs fan-count > 0. The address is always a resolvable name;
  // hwmon devices get their @device discriminator when names clash.
  const identity = h('select', { onchange: (e) => setFanIdentity(fan, e.target) });
  const hwmonOpts = (sensors.hwmon || []).filter((d) => (d.channels || []).length).map((d) => {
    const value = d.device ? `${d.name}@${d.device}` : d.name;
    return h('option', { value, selected: fan.hwmon === value }, `${d.name}${d.device ? '@' + d.device : ''} (${d.dir})`);
  });
  const gpuOpts = (sensors.gpus || []).filter((g) => (g['fan-count'] || 0) > 0).map((g) =>
    h('option', { value: g.uuid, selected: fan.gpu === g.uuid }, `${g.name} (GPU ${g.index}, ${g['fan-count']} fan(s))`));
  identity.append(
    h('optgroup', { label: 'hwmon' }, ...hwmonOpts),
    h('optgroup', { label: 'gpu' }, ...gpuOpts),
  );
  if (fan.hwmon != null && !hwmonOpts.some((o) => o.value === fan.hwmon)) {
    identity.prepend(h('option', { value: fan.hwmon, selected: true }, fan.hwmon));
  }
  if (fan.gpu != null && !gpuOpts.some((o) => o.value === fan.gpu)) {
    identity.append(h('option', { value: fan.gpu, selected: true }, fan.gpu));
  }

  // Each temp read-out is the source's color-picker button (see pickTempColor)
  const tempEls = fan.inputs.map((in_) => h('button', {
    class: 'live-temp', type: 'button', title: 'pick a color for this source\u2019s readings',
    onclick: (e) => pickTempColor(addrOf(in_, fan), e.currentTarget),
  }, '-'));
  const speedEls = [], rpmEls = [];
  const chans = intList(fan.channelsText);
  // A GPU item with no channels names drives all of the card's fans: size the
  // speed readouts from the sensor enumeration when the model can't know.
  const gpu = (sensors.gpus || []).find((g) => g.uuid === fan.gpu);
  const nChans = chans.length || (fan.gpu != null ? (gpu ? gpu['fan-count'] : 0) : 0);
  // Live readings as a table: one enumerated row per fan channel, pwm and rpm
  // columns under their headers.
  // The row's fan id is the configured channels entry when given, else the
  // identity enumeration (NVML fan indices are 0-based, pwm numbers 1-based).
  const liveRows = [];
  for (let c = 0; c < nChans; c++) {
    const id = chans.length ? String(chans[c]) : (fan.gpu != null ? String(c) : String(c + 1));
    const speed = h('td', { class: 'num' }, '-');
    const rpm = h('td', { class: 'num' }, '-');
    speedEls.push(speed);
    rpmEls.push(rpm);
    liveRows.push(h('tr', {}, h('td', { class: 'hint' }, id), speed, rpm));
  }
  const liveTable = liveRows.length
    ? h('table', { class: 'mincols' },
        h('tr', {}, h('th', {}, 'fan'), h('th', {}, 'current pwm %'), h('th', {}, 'fan rpm')),
        ...liveRows)
    : null;
  const critBadge = h('span', { class: 'badge', title: 'emergency (critical-temp) cooling' }, 'critical');
  const floorBadge = h('span', { class: 'badge warn', title: 'left to driver/firmware control (below floor)' }, 'floor-auto');

  const inputsBox = h('div', {});
  const rebuildInputs = () => {
    inputsBox.replaceChildren(
      ...fan.inputs.map((in_, ii) => h('div', { class: 'subcard del-br' },
        h('div', { class: 'row' },
          fld('source', textInput(in_.source, { class: 'wide', list: 'dl-source', placeholder: 'source name or bare address' }, (v) => { in_.source = v; })),
          // NB: .subcard .fld is basis-0 (index.html) so this row never wraps
          tempEls[ii],
          trashButton('remove input', () => { fan.inputs.splice(ii, 1); renderAll(); }, 'del del-br')),
        h('div', { class: 'row' },
          fld('curve', textInput(in_.curveRef, { class: 'wide', list: 'dl-curve', placeholder: 'curve name' }, (v) => { in_.curveRef = v; }))),
        h('table', { class: 'mincols' },
          h('tr', {}, h('th', {}, 'floor temp'), h('th', {}, 'min hold')),
          h('tr', {},
            h('td', {}, numInput(in_.floorTemp || '', 0, '', (v) => { in_.floorTemp = v; }), h('span', { class: 'unit' }, '°C')),
            h('td', {}, numInput(in_.minHoldW || '', 0, '', (v) => { in_.minHoldW = v; }), h('span', { class: 'unit' }, 'W'))),
        ),
      )),
      h('button', { class: 'tiny', onclick: () => { fan.inputs.push({ source: '', curveRef: '', floorTemp: 0, minHoldW: 0 }); renderAll(); } }, '+ input'),
    );
  };
  rebuildInputs();

  const manualSpeed = h('input', { type: 'number', min: 0, max: 100, placeholder: '0-100' });
  const manualStatus = h('span', { class: 'hint' });
  const manual = async (release) => {
    const speed = release ? undefined : manualSpeed.valueAsNumber;
    if (!release && !(speed >= 0 && speed <= 100)) { manualStatus.textContent = 'speed must be 0-100'; return; }
    const body = release ? { fan: fanIdx } : { fan: fanIdx, speed };
    let r;
    try {
      r = await fetch('/api/fans/manual', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
      });
    } catch (err) {
      manualStatus.textContent = `cannot reach the daemon: ${err.message}`; manualStatus.className = 'err'; return;
    }
    if (r.ok) { manualStatus.textContent = release ? 'released: curve control resumes next cycle' : `override set to ${speed}%`; manualStatus.className = 'hint ok'; }
    else { manualStatus.textContent = (await r.json()).error || `HTTP ${r.status}`; manualStatus.className = 'err'; }
  };

  const ref = { fan: fanIdx, tempEls, speedEls, rpmEls, critBadge, floorBadge };
  refs.fans.push(ref);

  // The heading doubles as the fan label
  const heading = h('h3', {
    contenteditable: 'plaintext-only', spellcheck: 'false', title: 'click to name this fan',
    oninput: () => { fan.name = heading.textContent; },
    onkeydown: (e) => { if (e.key === 'Enter') { e.preventDefault(); heading.blur(); } },
  }, fan.name);
  return h('div', { class: 'card fan-card' },
    heading,
    h('div', { class: 'row' },
      fld('device', identity)),
    h('div', { class: 'row' },
      h('label', {}, 'status'), critBadge, floorBadge),
    h('div', { class: 'row paired' },
      fld('channels', textInput(fan.channelsText, { class: 'wide', placeholder: fan.gpu != null ? 'NVML fan indices (0-based, empty = all)' : '1-based pwmN numbers' }, (v) => { fan.channelsText = v; })),
      fld('fan offset', textInput(fan.fanOffsetText, { class: 'wide', placeholder: 'per-channel %, comma-separated' }, (v) => { fan.fanOffsetText = v; }))),
    h('table', { class: 'mincols' },
      h('tr', {}, h('th', {}, 'minimum pwm'), h('th', {}, 'minimum hold')),
      h('tr', {},
        h('td', {}, numInput(fan.minFanSpeed || '', 0, 100, (v) => { fan.minFanSpeed = v; }), h('span', { class: 'unit' }, '%')),
        h('td', {}, numInput(fan.minHoldS || '', 0, '', (v) => { fan.minHoldS = v; }), h('span', { class: 'unit' }, 'sec'))),
    ),
    inputsBox,
    liveTable,
    h('div', { class: 'row' },
      h('label', {}, 'manual override'), manualSpeed,
      h('button', { class: 'tiny', onclick: () => manual(false) }, 'Set'),
      h('button', { class: 'tiny', onclick: () => manual(true) }, 'Release'),
      manualStatus,
      copyButton('duplicate fan card', () => { model.fans.splice(fanIdx + 1, 0, structuredClone(fan)); renderAll(); }, 'del'),
      trashButton('delete fan card', () => { if (confirm(`Delete ${fanLabel(fan, fanIdx)}?`)) { model.fans.splice(fanIdx, 1); renderAll(); } }, 'del')),
  );
}

function setFanIdentity(fan, select) {
  // The option's optgroup says which key the value belongs under: gpu: UUID
  // or hwmon: name (possibly the name@device form).
  const opt = select.selectedOptions[0];
  const isGPU = opt && opt.parentElement.tagName === 'OPTGROUP' && opt.parentElement.label === 'gpu';
  fan.gpu = isGPU ? opt.value : null;
  fan.hwmon = isGPU ? null : opt.value;
  renderAll();
}

/* ----- live updates ----- */

function openStream() {
  const es = new EventSource('/api/stream');
  es.onopen = () => { $('status').textContent = 'streaming'; $('status').className = 'hint ok'; };
  es.onerror = () => { $('status').textContent = 'stream down: reconnecting...'; $('status').className = 'hint err'; };
  es.onmessage = (e) => {
    live = JSON.parse(e.data);
    updateLive();
  };
}

function updateLive() {
  if (!live || !model) return;
  const addrs = live['source-addrs'] || [];
  for (const ref of refs.fans) {
    const fan = model.fans[ref.fan];
    if (!fan) continue;
    fan.inputs.forEach((in_, ii) => {
      const addr = addrOf(in_, fan);
      const row = addrs.indexOf(addr);
      const el = ref.tempEls[ii];
      if (!el) return;
      el.textContent = row > 0 && (live.sampled || [])[row] ? `${live.temps[row]}°C` : '-';
      el.style.color = tempColors.get(addr) || '';
    });
    // Show prev-commanded, the value the daemon actually wrote to the wire:
    // offsets and floors apply only once the config is applied, and a manual
    // override writes its speed verbatim.
    const speeds = (live['prev-commanded'] || [])[ref.fan] || [];
    ref.speedEls.forEach((el, c) => {
      el.textContent = speeds[c] >= 0 ? `${speeds[c]}` : '-';
    });
    const rpms = (live['fan-rpms'] || [])[ref.fan] || [];
    ref.rpmEls.forEach((el, c) => {
      el.textContent = rpms[c] >= 0 ? `${rpms[c]}` : '-';
    });
    ref.critBadge.className = 'badge' + ((live['critical-active'] || [])[ref.fan] ? ' on' : '');
    ref.floorBadge.className = 'badge warn' + ((live['floor-auto'] || [])[ref.fan] ? ' on' : '');
  }
  for (const ref of refs.curves) updateCurveDots(ref);
}

/* ----- curve plot ----- */

const PLOT = { w: 360, h: 190, left: 30, right: 8, top: 8, bottom: 20 };

function plotScales(ref) {
  const { w, h, left, right, top, bottom } = PLOT;
  const maxTemp = Math.max(100, ...ref.curve.ranges.map((r) => r.max), 1);
  const xMax = Math.ceil((maxTemp + 5) / 10) * 10;
  const plotW = w - left - right, plotH = h - top - bottom;
  return {
    xMax, plotW, plotH,
    x: (t) => left + (t / xMax) * plotW,
    y: (v) => top + (1 - v / 100) * plotH,
    invX: (px) => ((px - left) / plotW) * xMax,
    invY: (px) => (1 - (px - top) / plotH) * 100,
  };
}

function drawCurvePlot(ref) {
  const { plot } = ref;
  const { w, h, left, right, top, bottom } = PLOT;
  // Never drop the dots group. The persistent dots keep their DOM position,
  // so each redraw's grid/path elements insert beneath them.
  for (const el of [...plot.childNodes]) if (el !== ref.dots) el.remove();
  const add = (el) => plot.insertBefore(el, ref.dots.parentNode === plot ? ref.dots : null);
  const s = plotScales(ref);

  for (const v of [0, 25, 50, 75, 100]) {
    add(svgEl('line', { class: 'grid', x1: left, x2: w - right, y1: s.y(v), y2: s.y(v) }));
    add(svgEl('text', { x: 4, y: s.y(v) + 3 }, `${v}%`));
  }
  const step = s.xMax <= 100 ? 20 : Math.ceil(s.xMax / 5 / 10) * 10;
  for (let t = 0; t <= s.xMax; t += step) {
    add(svgEl('line', { class: 'grid', x1: s.x(t), x2: s.x(t), y1: top, y2: h - bottom }));
    add(svgEl('text', { x: s.x(t) - 8, y: h - 6 }, `${t}°`));
  }

  // The shape: one sample per pixel column, so step-mode jumps read vertical.
  let d = '';
  for (let px = 0; px <= s.plotW; px++) {
    const t = Math.min(s.xMax, s.invX(left + px));
    const v = Math.max(0, Math.min(100, evalCurve(t, ref.curve.ranges, ref.curve.curve, ref.curve.gamma)));
    d += `${px ? 'L' : 'M'}${(left + px).toFixed(1)},${s.y(v).toFixed(1)}`;
  }
  add(svgEl('path', { class: 'curve', d }));
  if (ref.dots.parentNode !== plot) plot.append(ref.dots);

  // Draggable control points: x sets max °C (clamped between neighbours),
  // y sets fan %. The circles persist across redraws (a drag only repositions
  // them and re-samples the path), so the pointer capture survives the drag.
  let pts = [...ref.dots.querySelectorAll('circle.pt')];
  while (pts.length > ref.curve.ranges.length) pts.pop().remove();
  while (pts.length < ref.curve.ranges.length) {
    const dot = svgEl('circle', { class: 'pt', r: 5 });
    dot.addEventListener('pointerdown', (e) => {
      e.preventDefault();
      dot.setPointerCapture(e.pointerId);
    });
    dot.addEventListener('pointermove', (e) => {
      if (!(e.buttons & 1)) return;
      const i = [...ref.dots.querySelectorAll('circle.pt')].indexOf(dot);
      const r = ref.curve.ranges[i];
      // Rescale per move: dragging past 100°C widens the x domain, and the
      // closure's original scale would go stale.
      const sc = plotScales(ref);
      const box = plot.getBoundingClientRect();
      const scale = w / box.width;
      const temp = Math.round(sc.invX((e.clientX - box.left) * scale));
      const fanV = Math.round(Math.max(0, Math.min(100, sc.invY((e.clientY - box.top) * scale))));
      const lo = i > 0 ? ref.curve.ranges[i - 1].max + 1 : 0;
      // Right edge caps at 125°C
      const hi = i < ref.curve.ranges.length - 1 ? ref.curve.ranges[i + 1].max - 1 : 125;
      r.max = Math.max(lo, Math.min(hi, temp));
      r.fan = fanV;
      drawCurvePlot(ref);
    });
    dot.addEventListener('pointerup', () => renderAll()); // sync the points table
    ref.dots.append(dot);
    pts.push(dot);
  }
  pts.forEach((dot, i) => {
    const r = ref.curve.ranges[i];
    dot.setAttribute('cx', s.x(r.max));
    dot.setAttribute('cy', s.y(r.fan));
  });
}

function updateCurveDots(ref) {
  // Operating points: every sampled source whose inputs reference this curve.
  const wanted = new Set();
  for (const fan of model.fans) {
    for (const in_ of fan.inputs) {
      if (in_.curveRef === ref.curve.name) wanted.add(addrOf(in_, fan));
    }
  }
  const addrs = live ? live['source-addrs'] || [] : [];
  const pts = [];
  for (const addr of wanted) {
    const row = addrs.indexOf(addr);
    if (row > 0 && (live.sampled || [])[row]) pts.push({ t: live.temps[row], color: tempColors.get(addr) });
  }
  ref.dots.querySelectorAll('.op').forEach((el) => el.remove());
  const s = plotScales(ref);
  for (const { t, color } of pts) {
    const v = evalCurve(t, ref.curve.ranges, ref.curve.curve, ref.curve.gamma);
    const dot = svgEl('circle', { class: 'op', r: 4, cx: s.x(Math.min(t, s.xMax)), cy: s.y(v) });
    if (color) dot.style.fill = color; // inline: beats the .op stylesheet fill
    ref.dots.append(dot);
  }
}

/* ---------------- apply / boot ---------------- */

let bannerTimer = null;
function banner(text, cls) {
  $('banner').textContent = text || '';
  $('banner').className = cls || '';
  // The toast fades itself out after five seconds; a new message (including
  // the clear at the start of applyConfig) restarts the countdown.
  clearTimeout(bannerTimer);
  if (text) bannerTimer = setTimeout(() => banner(''), 5000);
}

async function applyConfig() {
  banner('');
  let r;
  try {
    r = await fetch('/api/config', {
      method: 'POST', headers: { 'Content-Type': 'application/x-yaml' }, body: toYAML(model),
    });
  } catch (err) {
    banner(`Cannot reach the daemon: ${err.message}`, 'err');
    return;
  }
  if (r.ok) {
    banner('Applied: new settings are live.', 'ok');
    await reload();
  } else {
    let msg = `HTTP ${r.status}`;
    try { msg = (await r.json()).error || msg; } catch { /* not JSON */ }
    banner(`Rejected: the old settings keep running:\n${msg}`, 'err');
  }
}

async function reload() {
  const r = await fetch('/api/state');
  if (!r.ok) throw new Error(`GET /api/state: HTTP ${r.status}`);
  const payload = await r.json();
  live = payload.state;
  model = fromConfig(payload.config);
  renderAll();
}

async function refreshSensors() {
  try {
    const r = await fetch('/api/sensors');
    if (r.ok) sensors = await r.json();
  } catch { /* the page still works off the config model alone */ }
  sensors = { hwmon: sensors.hwmon || [], gpus: sensors.gpus || [], powercap: sensors.powercap || [] };
}

/* Theme: follow the browser's light/dark setting (dark when it cannot be
   determined); the 💡 button pins an explicit choice in localStorage. */
const systemPrefersLight = () =>
  typeof matchMedia === 'function' && matchMedia('(prefers-color-scheme: light)').matches;
const followSystemTheme = () => {
  if (!localStorage.getItem('theme')) document.documentElement.dataset.theme = systemPrefersLight() ? 'light' : 'dark';
};
followSystemTheme();
matchMedia?.('(prefers-color-scheme: light)')?.addEventListener?.('change', followSystemTheme);
$('theme-toggle').addEventListener('click', () => {
  document.documentElement.dataset.theme =
    document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
  localStorage.setItem('theme', document.documentElement.dataset.theme);
});

$('add-curve').addEventListener('click', addCurve);
$('add-source').addEventListener('click', addSource);
$('add-fan').addEventListener('click', addFan);
$('apply').addEventListener('click', applyConfig);
$('apply-float').addEventListener('click', applyConfig); // same action, reachable from the bottom of a long page
$('update-ms').addEventListener('input', (e) => { model.updateMs = e.target.valueAsNumber || 0; });
$('sensor-samples').addEventListener('input', (e) => { model.sensorSamples = e.target.valueAsNumber || 0; });

(async function boot() {
  try {
    await refreshSensors();
    await reload();
    openStream();
  } catch (err) {
    banner(`Cannot reach the daemon: ${err.message}`, 'err');
  }
})();
