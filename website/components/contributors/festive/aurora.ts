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

// Paints a curtain of polar light into a canvas, one column at a time: a waving hem that glows, rays of
// uneven height above it, and folds of uneven brightness. It is drawn once; CSS then moves the finished
// picture, so a frame costs one composited layer.

type Tone = readonly [number, number, number];
type Curtain = {
  /** Colors along the bright lower edge, left to right. */
  hem: readonly string[];
  /** Colors the rays fade into high above. */
  crest: readonly string[];
  seed: number;
  wave: number;
  folds: number;
  fine: number;
  reach: number;
  strength: number;
  /** How much of their height the rays keep on the left, where the page's title stands. */
  quiet: number;
};

export const IRIS_CURTAINS: readonly Curtain[] = [
  {
    hem: ['#38bdf8', '#60a5fa', '#8da0ff', '#38bdf8', '#8da0ff', '#7dd3fc', '#38bdf8'],
    crest: ['#6366f1', '#8da0ff', '#c084fc', '#8da0ff', '#c084fc', '#818cf8'],
    seed: 5, wave: 0.12, folds: 22, fine: 110, reach: 0.8, strength: 1.45, quiet: 0.4,
  },
  {
    hem: ['#818cf8', '#c084fc', '#e879f9', '#a78bfa', '#8da0ff'],
    crest: ['#4f46e5', '#7c3aed', '#c084fc', '#4f46e5'],
    seed: 12, wave: 0.09, folds: 15, fine: 76, reach: 0.7, strength: 1.13, quiet: 0.36,
  },
];

const smooth = (t: number) => {
  const k = Math.min(1, Math.max(0, t));
  return k * k * (3 - 2 * k);
};

function ramp(colors: readonly string[]) {
  const stops = colors.map((color) => [1, 3, 5].map((i) => parseInt(color.slice(i, i + 2), 16)) as unknown as Tone);
  return (t: number): Tone => {
    const at = Math.min(0.9999, Math.max(0, t)) * (stops.length - 1);
    const [from, to] = [stops[Math.floor(at)], stops[Math.floor(at) + 1]];
    const mix = (i: 0 | 1 | 2) => Math.round(from[i] + (to[i] - from[i]) * (at % 1));
    return [mix(0), mix(1), mix(2)];
  };
}

/** Smooth noise between 0 and 1 that is the same for the same seed, so the sky never changes between visits. */
function noise(seed: number) {
  const value = (n: number) => {
    const s = Math.sin(n * 127.1 + seed * 311.7) * 43758.5453;
    return s - Math.floor(s);
  };
  return (t: number) => {
    const n = Math.floor(t);
    return value(n) + (value(n + 1) - value(n)) * smooth(t - n);
  };
}

export function paintCurtain(canvas: HTMLCanvasElement, { hem, crest, seed, wave, folds, fine, reach, strength, quiet }: Curtain) {
  const context = canvas.getContext('2d');
  if (!context) return;
  const { width, height } = canvas;
  const [low, high] = [ramp(hem), ramp(crest)];
  const rgba = ([r, g, b]: Tone, alpha: number) => `rgba(${r},${g},${b},${alpha.toFixed(3)})`;
  // A second, fainter pass hangs another fold of the same curtain behind the first.
  for (const pass of [0, 1]) {
    const n = noise(seed + pass * 7.3);
    const shift = pass * 0.37 + seed * 0.11;
    for (let x = 0; x < width; x++) {
      const u = x / width;
      const curve =
        Math.sin((u * 1.25 + shift) * Math.PI * 2) +
        0.42 * Math.sin((u * 3.1 + shift * 2) * Math.PI * 2) +
        0.16 * Math.sin((u * 7.3 + shift) * Math.PI * 2);
      const foot = (0.78 - pass * 0.1 + curve * wave) * height;
      const room = quiet + (1 - quiet) * smooth((u - 0.3) / 0.32);
      const tall = reach * (0.42 + 0.58 * n(u * folds * 0.8 + 40)) * (0.86 + 0.14 * n(u * fine + 90)) * room * height;
      const fold = 0.12 + 0.88 * n(u * folds) ** 1.9;
      const ray = 0.62 + 0.38 * n(u * fine);
      const edge = smooth(Math.min(1, u / 0.12, (1 - u) / 0.12));
      const light = Math.min(0.96, fold * ray * edge * strength * (pass ? 0.72 : 1));
      const [bright, faint] = [low(u), high(u)];
      const middle: Tone = [(bright[0] + faint[0]) >> 1, (bright[1] + faint[1]) >> 1, (bright[2] + faint[2]) >> 1];
      const top = foot - tall;
      const tail = height * 0.045;
      const hold = tall / (tall + tail);
      const paint = context.createLinearGradient(0, top, 0, foot + tail);
      paint.addColorStop(0, rgba(faint, 0));
      paint.addColorStop(hold * 0.34, rgba(faint, light * 0.26));
      paint.addColorStop(hold * 0.7, rgba(middle, light * 0.56));
      paint.addColorStop(hold * 0.95, rgba(bright, light));
      paint.addColorStop(hold, rgba(bright, light * 0.86));
      paint.addColorStop(1, rgba(bright, 0));
      context.fillStyle = paint;
      context.fillRect(x, top, 1, tall + tail);
    }
  }
}
