/*
 * Copyright (c) 2026 OceanBase.
 * Adapted from oceanbase/powercontext (ad2c76df) for AIBrix contributors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Pixel snow on one canvas. Every flake is drawn into a small off-screen atlas when the theme changes,
// so a frame only clears the canvas and copies sprites: it creates no gradients, no text and no objects.

const CELL = 24;
const TAU = Math.PI * 2;
const REFERENCE_AREA = 1440 * 900;
const CAPACITY = 256;
/** How far from the pointer a flake is brushed aside. */
const BRUSH = 120;

const CRYSTAL_5 = ['..x..', 'x.o.x', '.o@o.', 'x.o.x', '..x..'];
const CRYSTAL_7 = ['x..x..x', '.o.o.o.', '..ooo..', 'xoo@oox', '..ooo..', '.o.o.o.', 'x..x..x'];
const STAR_9 = ['....x....', '.x..o..x.', '..x.o.x..', '...o@o...', 'xoo@@@oox', '...o@o...', '..x.o.x..', '.x..o..x.', '....x....'];
type Tones = Record<string, string>;
type Sprite = { rows: readonly string[]; unit: number; tones: 'speck' | 'plus' | 'crystal' };
const SPRITES: readonly Sprite[] = [
  { rows: ['x'], unit: 3, tones: 'speck' },
  { rows: ['.x.', 'x@x', '.x.'], unit: 2, tones: 'plus' },
  { rows: CRYSTAL_5, unit: 2, tones: 'crystal' },
  { rows: CRYSTAL_5, unit: 3, tones: 'crystal' },
  { rows: STAR_9, unit: 2, tones: 'crystal' },
  { rows: CRYSTAL_7, unit: 3, tones: 'crystal' },
];
// By day a crystal is a pure white heart in clear blue facets with a white rim of light, so it shows over
// blue sky and over bright snow alike. By night it is ice blue around white, with a soft glow.
const PALETTES: Record<'light' | 'dark', Record<Sprite['tones'], Tones> & { halos: readonly [color: string, blur: number][] }> = {
  light: {
    speck: { x: '#6ba3e6' },
    plus: { x: '#7cb2ee', '@': '#4279cc' },
    crystal: { x: '#7cb2ee', o: '#4279cc', '@': '#ffffff' },
    halos: [['rgb(45 96 180 / 0.2)', 2], ['rgb(255 255 255 / 0.85)', 2]],
  },
  dark: {
    speck: { x: '#8aa6dc' },
    plus: { x: '#7d98d0', '@': '#c3d6fb' },
    crystal: { x: '#86a8ea', o: '#cfe2ff', '@': '#ffffff' },
    halos: [['rgb(141 170 255 / 0.5)', 4]],
  },
};
// Far flakes are small, faint and slow; near ones are large, clear and quick. `margin` is the share kept
// to the sides of the page, where they pass beside the text instead of behind it.
const LAYERS = [
  { count: 84, sprites: [0, 0, 1], speed: [16, 26], wind: 8, sway: 10, margin: 0.2, light: [0.46, 0.7], dark: [0.34, 0.56] },
  { count: 36, sprites: [2, 3, 2], speed: [32, 46], wind: 13, sway: 18, margin: 0.45, light: [0.66, 0.88], dark: [0.52, 0.78] },
  { count: 16, sprites: [4, 5, 3], speed: [50, 66], wind: 17, sway: 24, margin: 0.65, light: [0.8, 1], dark: [0.66, 0.92] },
] as const;

function bake(dark: boolean, scale: number) {
  const atlas = document.createElement('canvas');
  atlas.width = SPRITES.length * CELL * scale;
  atlas.height = CELL * scale;
  const context = atlas.getContext('2d')!;
  context.scale(scale, scale);
  const palette = PALETTES[dark ? 'dark' : 'light'];
  SPRITES.forEach(({ rows, unit, tones }, index) => {
    const left = index * CELL + Math.round((CELL - rows[0].length * unit) / 2);
    const top = Math.round((CELL - rows.length * unit) / 2);
    const draw = () =>
      rows.forEach((row, y) =>
        Array.from(row).forEach((mark, x) => {
          if (mark === '.') return;
          context.fillStyle = palette[tones][mark];
          context.fillRect(left + x * unit, top + y * unit, unit, unit);
        }),
      );
    if (tones === 'crystal') {
      for (const [color, blur] of palette.halos) {
        context.shadowColor = color;
        context.shadowBlur = blur * scale;
        draw();
      }
      context.shadowColor = 'transparent';
    }
    draw();
  });
  return atlas;
}

const field = () => new Float32Array(CAPACITY);

/** Starts the snow on `canvas`, which covers the viewport, and returns a function that ends it for good. */
export function startSnowfall(canvas: HTMLCanvasElement) {
  const surface = canvas.getContext('2d');
  if (!surface) return () => {};
  const context = surface;
  const root = document.documentElement;
  const still = window.matchMedia('(prefers-reduced-motion: reduce)');
  const finePointer = window.matchMedia('(hover: hover) and (pointer: fine)');
  const density = () => Math.min(2, Math.max(1, Math.round(window.devicePixelRatio || 1)));

  const [x, y, speed, phase, period, shade, pushX, pushY] = [field(), field(), field(), field(), field(), field(), field(), field()];
  const sprite = new Uint8Array(CAPACITY);
  const layerOf = new Uint8Array(CAPACITY);
  const pointer = { x: -1e4, y: -1e4, travel: 0 };
  let dark = root.classList.contains('dark');
  let scale = density();
  let atlas = bake(dark, scale);
  let [width, height, count, clock, last, frame] = [0, 0, 0, 0, 0, 0];

  function place(i: number, margin: number) {
    if (width > 760 && Math.random() < margin) {
      const across = Math.random() * 0.32;
      x[i] = (across < 0.16 ? across : across + 0.68) * width;
    } else x[i] = Math.random() * width;
  }

  function fit() {
    const [nextWidth, nextHeight] = [window.innerWidth, window.innerHeight];
    if (nextWidth === width && nextHeight === height && canvas.width === width * scale) return;
    // Flakes already falling keep their place across a resize.
    for (let i = 0; width && i < count; i++) x[i] *= nextWidth / width;
    [width, height] = [nextWidth, nextHeight];
    canvas.width = width * scale;
    canvas.height = height * scale;
    context.imageSmoothingEnabled = false;
    const share = Math.min(1.7, Math.max(0.42, (width * height) / REFERENCE_AREA));
    let next = 0;
    LAYERS.forEach((layer, l) => {
      for (let n = 0; n < Math.round(layer.count * share) && next < CAPACITY; n++, next++) {
        layerOf[next] = l;
        sprite[next] = layer.sprites[n % layer.sprites.length];
        speed[next] = layer.speed[0] + Math.random() * (layer.speed[1] - layer.speed[0]);
        if (next < count) continue;
        phase[next] = Math.random() * TAU;
        period[next] = 7 + Math.random() * 6;
        shade[next] = Math.random();
        pushX[next] = pushY[next] = 0;
        y[next] = Math.random() * height;
        place(next, layer.margin);
      }
    });
    count = next;
  }

  function advance(seconds: number) {
    const calm = Math.exp(-seconds * 2.2);
    clock += seconds;
    for (let i = 0; i < count; i++) {
      const layer = LAYERS[layerOf[i]];
      const dx = x[i] - pointer.x;
      const dy = y[i] - pointer.y;
      const distance = Math.sqrt(dx * dx + dy * dy);
      if (distance < BRUSH) {
        const push = (1 - distance / BRUSH) ** 2 * 900 * seconds;
        pushX[i] += (dx / (distance + 1)) * push + pointer.travel * 0.28;
        pushY[i] += (dy / (distance + 1)) * push;
      }
      pushX[i] *= calm;
      pushY[i] *= calm;
      x[i] += (layer.wind + pushX[i]) * seconds;
      y[i] += (speed[i] + pushY[i]) * seconds;
      if (y[i] > height + CELL) {
        y[i] = -CELL;
        place(i, layer.margin);
      } else if (y[i] < -CELL * 2) y[i] = -CELL;
      if (x[i] > width + CELL * 2) x[i] = -CELL;
      else if (x[i] < -CELL * 2) x[i] = width + CELL;
    }
    pointer.travel *= 0.8;
  }

  function paint() {
    const size = CELL * scale;
    const [textLeft, textRight] = [(width - 1120) / 2, (width + 1120) / 2];
    context.clearRect(0, 0, canvas.width, canvas.height);
    for (let i = 0; i < count; i++) {
      const near = layerOf[i];
      const layer = LAYERS[near];
      const range = dark ? layer.dark : layer.light;
      const drift = x[i] + Math.sin((clock / period[i]) * TAU + phase[i]) * layer.sway;
      let alpha = range[0] + shade[i] * (range[1] - range[0]);
      if (still.matches) alpha *= 0.45;
      else {
        if (near && drift > textLeft && drift < textRight) alpha *= 0.65;
        // Now and then the heart of a crystal catches the light.
        if (near) alpha += Math.max(0, Math.sin(clock * 0.9 + phase[i])) ** 40 * 0.25;
      }
      context.globalAlpha = Math.min(1, alpha);
      context.drawImage(atlas, sprite[i] * size, 0, size, size, Math.round(drift - CELL / 2) * scale, Math.round(y[i] - CELL / 2) * scale, size, size);
    }
    context.globalAlpha = 1;
  }

  function tick(now: number) {
    matchScreen();
    advance(last ? Math.min((now - last) / 1000, 0.05) : 0);
    last = now;
    paint();
    frame = requestAnimationFrame(tick);
  }
  /** Runs while the tab is in view and motion is welcome; otherwise leaves one still picture. */
  function run() {
    cancelAnimationFrame(frame);
    frame = last = 0;
    paint();
    if (!still.matches && !document.hidden) frame = requestAnimationFrame(tick);
  }
  function resize() {
    matchScreen();
    fit();
    paint();
  }
  /** A window dragged to a screen of another density needs its sprites and canvas drawn again. */
  function matchScreen() {
    if (scale === density()) return;
    scale = density();
    atlas = bake(dark, scale);
    fit();
  }
  function brush(event: PointerEvent) {
    if (event.pointerType !== 'mouse') return;
    pointer.travel = pointer.x < -9e3 ? 0 : Math.max(-60, Math.min(60, event.clientX - pointer.x));
    [pointer.x, pointer.y] = [event.clientX, event.clientY];
  }
  function release() {
    pointer.x = pointer.y = -1e4;
  }
  // Repainting inside the observer puts the new colors on the canvas before the theme's reveal captures it.
  const theme = new MutationObserver(() => {
    if (dark === root.classList.contains('dark')) return;
    dark = !dark;
    atlas = bake(dark, scale);
    paint();
  });

  fit();
  run();
  theme.observe(root, { attributes: true, attributeFilter: ['class'] });
  window.addEventListener('resize', resize);
  document.addEventListener('visibilitychange', run);
  still.addEventListener('change', run);
  if (finePointer.matches) {
    window.addEventListener('pointermove', brush, { passive: true });
    root.addEventListener('pointerleave', release);
  }
  return () => {
    cancelAnimationFrame(frame);
    theme.disconnect();
    window.removeEventListener('resize', resize);
    document.removeEventListener('visibilitychange', run);
    still.removeEventListener('change', run);
    window.removeEventListener('pointermove', brush);
    root.removeEventListener('pointerleave', release);
    canvas.width = canvas.height = 0;
  };
}
