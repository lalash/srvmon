// A small dependency-free colour picker: saturation/value square, hue bar,
// RGB and hex fields, and the Material Design 500 swatches.

export const MATERIAL_SWATCHES = [
  '#f44336', '#e91e63', '#9c27b0', '#673ab7', '#3f51b5', '#2196f3', '#03a9f4',
  '#00bcd4', '#009688', '#4caf50', '#8bc34a', '#cddc39', '#ffeb3b', '#ffc107',
  '#ff9800', '#ff5722', '#795548', '#9e9e9e', '#607d8b',
];

const HEX = /^#?([0-9a-f]{6})$/i;

function clamp(value, min, max) {
  return Math.min(max, Math.max(min, value));
}

function hexToRgb(hex) {
  const match = HEX.exec(hex || '');
  if (!match) return null;
  const n = parseInt(match[1], 16);
  return { r: (n >> 16) & 255, g: (n >> 8) & 255, b: n & 255 };
}

function rgbToHex({ r, g, b }) {
  return `#${[r, g, b].map((v) => Math.round(v).toString(16).padStart(2, '0')).join('')}`;
}

function rgbToHsv({ r, g, b }) {
  const rn = r / 255;
  const gn = g / 255;
  const bn = b / 255;
  const max = Math.max(rn, gn, bn);
  const delta = max - Math.min(rn, gn, bn);
  let h = 0;
  if (delta) {
    if (max === rn) h = ((gn - bn) / delta) % 6;
    else if (max === gn) h = (bn - rn) / delta + 2;
    else h = (rn - gn) / delta + 4;
    h = (h * 60 + 360) % 360;
  }
  return { h, s: max ? delta / max : 0, v: max };
}

function hsvToRgb({ h, s, v }) {
  const c = v * s;
  const x = c * (1 - Math.abs(((h / 60) % 2) - 1));
  const m = v - c;
  const [r, g, b] = h < 60 ? [c, x, 0] : h < 120 ? [x, c, 0] : h < 180 ? [0, c, x]
    : h < 240 ? [0, x, c] : h < 300 ? [x, 0, c] : [c, 0, x];
  return { r: (r + m) * 255, g: (g + m) * 255, b: (b + m) * 255 };
}

// Follows the pointer from a press until release, reporting the position as
// 0..1 fractions of the element's box.
function track(element, onMove) {
  element.addEventListener('pointerdown', (event) => {
    event.preventDefault();
    element.setPointerCapture(event.pointerId);
    const report = (e) => {
      const box = element.getBoundingClientRect();
      onMove(clamp((e.clientX - box.left) / box.width, 0, 1), clamp((e.clientY - box.top) / box.height, 0, 1));
    };
    report(event);
    const stop = () => {
      element.removeEventListener('pointermove', report);
      element.removeEventListener('pointerup', stop);
      element.removeEventListener('pointercancel', stop);
    };
    element.addEventListener('pointermove', report);
    element.addEventListener('pointerup', stop);
    element.addEventListener('pointercancel', stop);
  });
}

// Opens the picker under anchor. onChange gets "#rrggbb" while the colour is
// being chosen, or "" for "no colour"; the picker closes on an outside click.
export function openColorPicker(anchor, initial, labels, onChange) {
  document.querySelectorAll('.cp-pop').forEach((node) => node.remove());

  let hsv = rgbToHsv(hexToRgb(initial) || { r: 33, g: 150, b: 243 });
  const pop = document.createElement('div');
  pop.className = 'cp-pop';
  pop.dir = 'ltr';
  pop.innerHTML = `
    <div class="cp-top">
      <div class="cp-sv" data-cp="sv"><span class="cp-sv-white"></span><span class="cp-sv-black"></span><span class="cp-knob" data-cp="svKnob"></span></div>
      <div class="cp-hue" data-cp="hue"><span class="cp-hue-knob" data-cp="hueKnob"></span></div>
      <div class="cp-rgb">
        ${['r', 'g', 'b'].map((key) => `<label>${key.toUpperCase()}<input data-cp="${key}" inputmode="numeric" maxlength="3"></label>`).join('')}
      </div>
    </div>
    <div class="cp-mid">
      <span class="cp-preview" data-cp="preview"></span>
      <label class="cp-hex">HEX<span>#<input data-cp="hex" maxlength="6" spellcheck="false"></span></label>
    </div>
    <div class="cp-swatches">
      ${MATERIAL_SWATCHES.map((hex) => `<button type="button" class="cp-swatch" data-swatch="${hex}" style="background:${hex}" title="${hex}"></button>`).join('')}
    </div>
    <div class="cp-foot">
      <button type="button" class="btn small" data-cp="none">${labels.none}</button>
      <button type="button" class="btn small primary" data-cp="done">${labels.done}</button>
    </div>`;

  const part = (name) => pop.querySelector(`[data-cp="${name}"]`);
  const box = anchor.getBoundingClientRect();
  document.body.appendChild(pop);
  const width = pop.offsetWidth;
  pop.style.left = `${clamp(box.left, 8, window.innerWidth - width - 8)}px`;
  const below = box.bottom + 6;
  pop.style.top = `${below + pop.offsetHeight > window.innerHeight - 8 ? Math.max(8, box.top - pop.offsetHeight - 6) : below}px`;

  let opened = false;
  const paint = (skip) => {
    const rgb = hsvToRgb(hsv);
    const hex = rgbToHex(rgb);
    part('sv').style.background = rgbToHex(hsvToRgb({ h: hsv.h, s: 1, v: 1 }));
    part('svKnob').style.left = `${hsv.s * 100}%`;
    part('svKnob').style.top = `${(1 - hsv.v) * 100}%`;
    part('hueKnob').style.top = `${(hsv.h / 360) * 100}%`;
    part('preview').style.background = hex;
    for (const key of ['r', 'g', 'b']) if (skip !== key) part(key).value = Math.round(rgb[key]);
    if (skip !== 'hex') part('hex').value = hex.slice(1);
    pop.querySelectorAll('[data-swatch]').forEach((node) => node.classList.toggle('active', node.dataset.swatch === hex));
    // Opening the picker alone must not colour a server that had none.
    if (opened) onChange(hex);
  };

  track(part('sv'), (x, y) => { hsv = { ...hsv, s: x, v: 1 - y }; paint(); });
  track(part('hue'), (_, y) => { hsv = { ...hsv, h: Math.min(359.9, y * 360) }; paint(); });

  for (const key of ['r', 'g', 'b']) {
    part(key).addEventListener('input', () => {
      const rgb = hsvToRgb(hsv);
      rgb[key] = clamp(Number(part(key).value.replace(/\D/g, '')) || 0, 0, 255);
      hsv = rgbToHsv(rgb);
      paint(key);
    });
  }
  part('hex').addEventListener('input', () => {
    const rgb = hexToRgb(part('hex').value.trim());
    if (rgb) {
      hsv = rgbToHsv(rgb);
      paint('hex');
    }
  });
  pop.querySelectorAll('[data-swatch]').forEach((node) => {
    node.addEventListener('click', () => { hsv = rgbToHsv(hexToRgb(node.dataset.swatch)); paint(); });
  });

  const close = () => {
    pop.remove();
    document.removeEventListener('pointerdown', outside, true);
  };
  const outside = (event) => {
    if (!pop.contains(event.target) && !anchor.contains(event.target)) close();
  };
  part('none').addEventListener('click', () => { onChange(''); close(); });
  part('done').addEventListener('click', close);
  document.addEventListener('pointerdown', outside, true);

  paint();
  opened = true;
  return close;
}
