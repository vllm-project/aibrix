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

// A contributor seal is a small engraving with no lettering, drawn from one of ten archetypes: a
// flower, an astrolabe, a vortex, a gyroscope, a crystal, ripples, a constellation, a harmonic ribbon,
// a compass or a crest. Some are closed figures and some are open lines. All of them carry the same
// signature: a small core, and forty ticks that spell out the commit hash. Everything is derived from
// one seed string, normally `commit:<sha>` of the contributor's first commit, so the same seed always
// draws the same seal. Contributors who share a first commit append their login
// (`commit:<sha>:<login>`) and get different seals of it.

export const SEAL_FAMILIES = [
  'petal',
  'astrolabe',
  'vortex',
  'gyro',
  'crystal',
  'ripple',
  'constellation',
  'ribbon',
  'compass',
  'crest',
] as const;
export type SealFamily = (typeof SEAL_FAMILIES)[number];

/** No coordinate of a seal lies farther than this from its center. */
export const SEAL_OUTER = 118;
/** Only the core lies within this radius. */
export const SEAL_CORE = 11;

/**
 * What a mark is drawn in; the card gives each role its color for the current theme. `main` and
 * `second` are the figure, `hub` the ring it may spring from, `hash` the forty ticks, `core` the mark
 * at the center and `aux` the fine registration marks around the seal.
 */
export type SealInk = 'main' | 'second' | 'hub' | 'hash' | 'core' | 'aux';
/** Paths use absolute `M`/`L`/`Z` commands only. `face` asks for the enclosed area to be frosted. */
export type SealStroke = { d: string; width: number; ink: SealInk; face?: boolean };
export type SealDot = { x: number; y: number; r: number; ink: SealInk };
export type Seal = {
  family: SealFamily;
  /** How many times the figure repeats around its center, or how many parts it has. */
  fold: number;
  strokes: SealStroke[];
  /** Solid marks placed on vertices, crossings or line ends of the figure. */
  dots: SealDot[];
};

type Point = [number, number];

const FIELD_OUT = 106;
// With the hash ring at the center the figure starts outside it; with the hash set out on a
// vernier arc beyond the figure, lines may come in almost to the core.
const DIAL = { hash: 15.5, hub: 26.5, field: 29 };
const VERNIER = { hash: 109, seat: 14, field: 17 };
const FRAME = 116;
const TAU = 2 * Math.PI;

function fnv1a(text: string) {
  let hash = 0x811c9dc5;
  for (const byte of new TextEncoder().encode(text)) hash = Math.imul(hash ^ byte, 0x01000193);
  return hash >>> 0;
}

function mulberry32(state: number) {
  return () => {
    state = (state + 0x6d2b79f5) | 0;
    let t = Math.imul(state ^ (state >>> 15), 1 | state);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const lerp = (from: number, to: number, t: number) => from + (to - from) * t;
const polar = (r: number, angle: number): Point => [r * Math.cos(angle), r * Math.sin(angle)];
const format = (value: number) => String(Math.round(value * 100) / 100);
const range = (count: number) => Array.from({ length: count }, (_, i) => i);

function trace(points: Point[], closed = true) {
  return 'M' + points.map(([x, y]) => format(x) + ' ' + format(y)).join('L') + (closed ? 'Z' : '');
}
const line = (from: Point, to: Point) => trace([from, to], false);
/** A closed curve given in polar form, sampled finely enough to read as smooth at card size. */
const loop = (radius: (angle: number) => number, rotation: number, samples: number) =>
  trace(range(samples).map((i) => polar(radius((TAU * i) / samples), (TAU * i) / samples + rotation)));
/** An open arc of a circle around the center. */
const arc = (r: number, from: number, to: number) =>
  trace(
    range(Math.max(3, Math.ceil(Math.abs(to - from) * 12)) + 1).map((i, _, all) => polar(r, lerp(from, to, i / (all.length - 1)))),
    false,
  );

export function contributorSeal(seed: string): Seal {
  const random = mulberry32(fnv1a(seed));
  const pick = <T>(values: readonly T[]) => values[Math.floor(random() * values.length)];
  const between = (from: number, to: number) => lerp(from, to, random());

  const family = pick(SEAL_FAMILIES);
  const strokes: SealStroke[] = [];
  const dots: SealDot[] = [];
  const main = (d: string, face = false, width = 1.45) => strokes.push({ d, width, ink: 'main', face });
  const second = (d: string, width = 0.9) => strokes.push({ d, width, ink: 'second' });
  const mark = (point: Point, ink: SealInk = 'main', r = 1.9) =>
    dots.push({ x: Number(format(point[0])), y: Number(format(point[1])), r, ink });
  const marked = random() < 0.6;
  const R = FIELD_OUT;
  // Open figures may set the hash out on a vernier arc and grow from the core itself.
  const vernier = family === 'astrolabe' || ((family === 'ripple' || family === 'constellation') && random() < 0.5);
  const IN = vernier ? VERNIER.field : DIAL.field;
  let fold: number;
  let hub = false;

  if (family === 'petal') {
    // Pointed lancet petals springing from the hub, each with a midrib, and a ring of shorter petals between them.
    fold = pick([5, 6, 7, 8, 9]);
    hub = true;
    const step = TAU / fold;
    const rotation = -Math.PI / 2 + (random() < 0.5 ? step / 2 : 0);
    const base = pick([0.55, 0.8, 1.1]);
    const taper = pick([1.15, 1.4]);
    // Few petals are kept slender, so a five-petalled flower stays taut instead of filling out.
    const spread = between(0.62, 0.92) * (fold > 6 ? 1 : 0.76);
    // Half-width along the petal, at most 1: it leaves the hub at an angle and closes to a fine point at the tip.
    const swell = (t: number) => (t ** base * (1 - t) ** taper) / ((base ** base * taper ** taper) / (base + taper) ** (base + taper));
    const petal = (tip: number, angle: number, width: number) => {
      const side = (sign: number) =>
        range(33).map((k) => {
          const r = lerp(IN, tip, k / 32);
          return polar(r, angle + (sign * width * swell(k / 32)) / r);
        });
      return trace([...side(1), ...side(-1).reverse().slice(1, -1)]);
    };
    const girth = (tip: number) => spread * Math.sin(Math.PI / fold) * lerp(IN, tip, 0.5);
    const reach = R * between(0.56, 0.68);
    main(range(fold).map((i) => petal(R, rotation + step * i, girth(R))).join(''), true);
    second(range(fold).map((i) => petal(reach, rotation + step * (i + 0.5), girth(reach) * 0.9)).join(''));
    // The midrib lies inside the petal and stops short of both its base and its tip.
    second(range(fold).map((i) => line(polar(lerp(IN, R, 0.2), rotation + step * i), polar(lerp(IN, R, 0.7), rotation + step * i))).join(''), 0.8);
    if (marked) for (const i of range(fold)) mark(polar(reach, rotation + step * (i + 0.5)), 'second');
  } else if (family === 'astrolabe') {
    // Open arcs of different radius and sweep, a run of graduations, and sight lines laid across them.
    fold = pick([4, 5, 6]);
    const radii = range(fold).map((i) => lerp(IN + 12, R, (i + between(0.15, 0.85)) / fold));
    const arcs = radii.map((r, i) => {
      const from = between(0, TAU);
      return { r, from, to: from + between(1.7, 4.4), bold: i % 2 === (fold > 4 ? 0 : 1) };
    });
    main(arcs.filter((a) => a.bold).map((a) => arc(a.r, a.from, a.to)).join(''));
    second(arcs.filter((a) => !a.bold).map((a) => arc(a.r, a.from, a.to)).join(''));
    for (const a of arcs.filter((a) => a.bold)) {
      mark(polar(a.r, a.from));
      mark(polar(a.r, a.to));
    }
    // Graduations stand on the outside of one of the lighter arcs.
    const scale = arcs.find((a) => !a.bold)!;
    const ticks = Math.round(((scale.to - scale.from) * scale.r) / 7);
    second(
      range(ticks + 1).map((i) => {
        const angle = lerp(scale.from, scale.to, i / ticks);
        return line(polar(scale.r, angle), polar(scale.r + (i % 5 ? 2.6 : 4.6), angle));
      }).join(''),
      0.8,
    );
    // Each sight line runs from rim to rim and passes beside the core, never through it.
    const tilt = between(0, Math.PI);
    second(
      range(pick([2, 3])).map((i, _, all) => {
        const angle = tilt + (Math.PI * i) / all.length + between(-0.2, 0.2);
        const miss = between(0.2, 0.55) * (i % 2 ? 1 : -1);
        return line(polar(R, angle + miss), polar(R, angle + Math.PI - miss));
      }).join(''),
      0.8,
    );
  } else if (family === 'vortex') {
    // Open spiral arms unwinding from the hub, with a finer set winding the other way between them.
    fold = pick([3, 4, 5, 6]);
    hub = true;
    const step = TAU / fold;
    const rotation = between(0, step);
    const turn = between(0.55, 1.15) * Math.PI * pick([1, -1]);
    const spiral = (from: number, to: number, start: number, sweep: number) =>
      trace(range(65).map((k) => polar(from * (to / from) ** (k / 64), start + (sweep * k) / 64)), false);
    main(range(fold).map((i) => spiral(IN + 1, R, rotation + step * i, turn)).join(''));
    const reach = R * between(0.58, 0.72);
    second(range(fold).map((i) => spiral(IN + 1, reach, rotation + step * (i + 0.5), -turn * 0.7)).join(''));
    if (marked) for (const i of range(fold)) mark(polar(R, rotation + step * i + turn));
  } else if (family === 'gyro') {
    // Rings tilted in space and seen at an angle, like the gimbals of a gyroscope, with beads riding on them.
    fold = pick([3, 4, 5]);
    hub = random() < 0.5;
    const node = between(0, Math.PI);
    const rings = range(fold).map((i) => ({
      // A ring leaning further away shows a slimmer ellipse.
      short: between(IN + 3, IN + 34),
      tilt: node + (Math.PI * i) / fold + between(-0.16, 0.16),
    }));
    const point = (ring: (typeof rings)[number], t: number): Point => {
      const [x, y] = [R * Math.cos(t), ring.short * Math.sin(t)];
      return [x * Math.cos(ring.tilt) - y * Math.sin(ring.tilt), x * Math.sin(ring.tilt) + y * Math.cos(ring.tilt)];
    };
    const ellipse = (ring: (typeof rings)[number]) => trace(range(96).map((k) => point(ring, (TAU * k) / 96)));
    main(rings.filter((_, i) => i % 2 === 0).map(ellipse).join(''));
    second(rings.filter((_, i) => i % 2 === 1).map(ellipse).join(''), 1.1);
    for (const ring of rings.slice(0, pick([2, 3]))) mark(point(ring, between(0, TAU)), 'main', 2.4);
    // The equator is an open line, broken where it would cross the dial.
    const level = node + between(0.35, 0.75);
    second([0, Math.PI].map((side) => line(polar(IN + 4, level + side), polar(R * 0.94, level + side))).join(''), 0.8);
  } else if (family === 'crystal') {
    // A faceted solid seen straight down its axis: an outer and an inner outline joined edge to edge.
    fold = pick([3, 4, 6, 8]);
    const step = TAU / fold;
    const rotation = -Math.PI / 2 + (random() < 0.5 ? step / 2 : 0);
    const twisted = random() < 0.6;
    const inner = Math.max(R * between(0.5, 0.62), (IN + 2) / Math.cos(Math.PI / fold));
    const rim = range(fold).map((i) => polar(R, rotation + step * i));
    const table = range(fold).map((i) => polar(inner, rotation + step * (i + (twisted ? 0.5 : 0))));
    main(trace(rim) + trace(table), true);
    // Twisted, every table corner meets two rim corners and the facets are triangles; straight, they are trapezia.
    second(
      range(fold).map((i) => line(table[i], rim[i]) + (twisted ? line(table[i], rim[(i + 1) % fold]) : '')).join(''),
    );
    if (marked) for (const corner of rim) mark(corner);
  } else if (family === 'ripple') {
    // Fans of open arcs spreading from the center, as from stones in raked gravel, with fine axes between them.
    fold = pick([2, 3, 4]);
    const step = TAU / fold;
    const rotation = pick([0, -Math.PI / 2, step / 2]);
    const waves = pick([5, 6, 7]);
    const narrow = between(0.16, 0.26) * step;
    const wide = between(0.34, 0.44) * step;
    const fan = (bold: boolean) =>
      range(fold)
        .flatMap((i) =>
          range(waves)
            .filter((j) => (j % 2 === 0) === bold)
            .map((j) => {
              const half = lerp(narrow, wide, j / (waves - 1));
              return arc(lerp(IN + 6, R, j / (waves - 1)), rotation + step * i - half, rotation + step * i + half);
            }),
        )
        .join('');
    main(fan(true));
    second(fan(false));
    second(range(fold).map((i) => line(polar(IN + 4, rotation + step * (i + 0.5)), polar(R * 0.9, rotation + step * (i + 0.5)))).join(''), 0.8);
  } else if (family === 'constellation') {
    // Stars at two radii joined into a chain, with a few links and rays left open, like a chart of memories.
    fold = pick([5, 6, 7, 8, 9]);
    const step = TAU / fold;
    const rotation = -Math.PI / 2 + (random() < 0.5 ? step / 2 : 0);
    const far = range(fold).map((i) => polar(R * 0.9, rotation + step * i));
    const near = range(fold).map((i) => polar(R * between(0.44, 0.6), rotation + step * (i + 0.5)));
    // The chain leaves out one link, so the figure is a path rather than a ring.
    const gap = Math.floor(random() * fold);
    main(
      range(fold).map((i) => line(far[i], near[i]) + (i === gap ? '' : line(near[i], far[(i + 1) % fold]))).join(''),
      false,
      1.2,
    );
    const skip = pick([1, 2]);
    second(range(fold).filter((i) => i % 2 === 0 || fold % 2 === 1).map((i) => line(near[i], near[(i + skip) % fold])).join(''), 0.8);
    second(range(fold).filter((i) => i % 2 === 0).map((i) => line(far[i], polar(R * 1.0, rotation + step * i))).join(''), 0.8);
    for (const star of far) mark(star, 'main', 2.6);
    for (const star of near) mark(star, 'second', 1.9);
  } else if (family === 'ribbon') {
    // A single strand that takes several turns to close, its radius swinging in a simple harmonic ratio.
    const [lobes, turns] = pick([[3, 2], [4, 3], [5, 2], [5, 3], [5, 4], [7, 2], [7, 3]] as const);
    fold = lobes;
    const rotation = between(0, TAU);
    // Some ribbons are drawn inside a rounded square instead of a circle.
    const squared = random() < 0.4;
    const shape = (angle: number) => (squared ? 1 / (Math.cos(angle) ** 4 + Math.sin(angle) ** 4) ** 0.25 / 2 ** 0.25 : 1);
    const floor = (IN + 2) / (squared ? 0.84 : 1);
    const strand = (inner: number, phase: number) =>
      trace(
        range(turns * 200).map((k) => {
          const angle = (TAU * k) / 200;
          const r = (inner + R) / 2 + ((R - inner) / 2) * Math.cos((lobes / turns) * angle + phase);
          return polar(r * shape(angle), angle + rotation);
        }),
      );
    main(strand(floor, 0), true);
    second(strand(lerp(floor, R, between(0.45, 0.6)), Math.PI));
  } else if (family === 'compass') {
    // Long and short needles with a broken ring of arcs between them.
    fold = pick([4, 5, 6, 7, 8, 10, 12]);
    hub = true;
    const step = TAU / fold;
    const rotation = -Math.PI / 2 + (random() < 0.5 ? step / 2 : 0);
    const waist = between(0.34, 0.5);
    const girth = between(0.16, 0.26) * Math.min(step, 1);
    const needle = (tip: number, angle: number, width: number) =>
      trace([
        polar(IN + 1, angle),
        polar(lerp(IN + 1, tip, waist), angle - width),
        polar(tip, angle),
        polar(lerp(IN + 1, tip, waist), angle + width),
      ]);
    const short = R * between(0.6, 0.74);
    main(range(fold).map((i) => needle(R, rotation + step * i, girth)).join(''), true);
    second(range(fold).map((i) => needle(short, rotation + step * (i + 0.5), girth * 0.7)).join(''));
    // Each arc spans the gap between two long needles and stops short of both.
    const ring = R * between(0.8, 0.9);
    second(range(fold).map((i) => arc(ring, rotation + step * (i + 0.2), rotation + step * (i + 0.8))).join(''));
    if (marked) for (const i of range(fold)) mark(polar(short, rotation + step * (i + 0.5)), 'second');
  } else {
    // Open chevrons nested along each axis, like the wings of a crest, with a short spine between them.
    fold = pick([3, 4, 6, 8]);
    hub = true;
    const step = TAU / fold;
    const rotation = -Math.PI / 2 + (random() < 0.5 ? step / 2 : 0);
    const span = between(0.5, 0.8) * (step / 2);
    const drop = between(16, 26);
    const pitch = between(13, 18);
    const chevron = (tip: number, angle: number) =>
      trace([polar(tip - drop, angle - span), polar(tip, angle), polar(tip - drop, angle + span)], false);
    const rows = Math.min(4, Math.floor((R - drop - IN - 4) / pitch) + 1);
    main(range(fold).flatMap((i) => [0, 1].map((row) => chevron(R - pitch * row, rotation + step * i))).join(''));
    second(
      range(fold).flatMap((i) => range(rows).slice(2).map((row) => chevron(R - pitch * row, rotation + step * i))).join(''),
    );
    second(range(fold).map((i) => line(polar(IN + 3, rotation + step * (i + 0.5)), polar(R * between(0.5, 0.5), rotation + step * (i + 0.5)))).join(''), 0.8);
    if (marked) for (const i of range(fold)) mark(polar(R, rotation + step * i));
  }

  // Hash: one tick per hex digit, read clockwise. A commit seed is written out literally; other seeds
  // get digits from the PRNG. On a dial the ticks ring the core; on a vernier they run along an arc
  // beyond the figure, over a fine baseline.
  const sha = sealOrigin(seed).sha;
  const digits = sha ? Array.from(sha, (digit) => parseInt(digit, 16)) : range(40).map(() => Math.floor(random() * 16));
  const sweep = vernier ? { from: pick([-0.9, -0.1, 0.7, 1.5]) * Math.PI, span: 0.72 * Math.PI } : { from: -Math.PI / 2, span: TAU };
  const base = vernier ? VERNIER.hash : DIAL.hash;
  if (hub && !vernier) strokes.push({ d: loop(() => DIAL.hub, 0, 72), width: 0.8, ink: 'hub' });
  if (vernier) {
    strokes.push({ d: loop(() => VERNIER.seat, 0, 48), width: 0.8, ink: 'hub' });
    strokes.push({ d: arc(base - 1.6, sweep.from, sweep.from + sweep.span), width: 0.5, ink: 'aux' });
  }
  strokes.push({
    d: digits
      .map((digit, i) => {
        const angle = sweep.from + (sweep.span * i) / (vernier ? digits.length - 1 : digits.length);
        return line(polar(base, angle), polar(base + 1.6 + (4.4 * digit) / 15, angle));
      })
      .join(''),
    width: vernier ? 0.8 : 0.9,
    ink: 'hash',
  });

  // Core: a small mark at the very center, one of five.
  const ring = (r: number) => loop(() => r, 0, 48);
  const gon = (sides: number, r: number, turn: number) => trace(range(sides).map((i) => polar(r, turn + (TAU * i) / sides)));
  strokes.push({
    d:
      ring(10) +
      pick([
        ring(5.2),
        range(4).map((i) => line(polar(2.6, (TAU * i) / 4), polar(7.4, (TAU * i) / 4))).join(''),
        gon(4, 7.6, 0) + gon(4, 7.6, Math.PI / 4),
        gon(4, 7.4, 0) + ring(2.4),
        gon(3, 7.6, -Math.PI / 2),
      ]),
    width: 1.2,
    ink: 'core',
  });

  // Registration marks around the seal: none, four arcs, four corner crosses or a pair of brackets.
  // A vernier already occupies the rim, so it takes none.
  const frame = vernier ? 'none' : pick(['none', 'arcs', 'crosses', 'brackets'] as const);
  const quarter = (i: number) => Math.PI / 4 + (TAU * i) / 4;
  if (frame === 'arcs') {
    strokes.push({ d: range(4).map((i) => arc(FRAME, quarter(i) - 1.185, quarter(i) - 0.385)).join(''), width: 0.5, ink: 'aux' });
  } else if (frame === 'crosses') {
    strokes.push({
      d: range(4)
        .map((i) => line(polar(FRAME - 6, quarter(i)), polar(FRAME, quarter(i))) + arc(FRAME - 3, quarter(i) - 0.035, quarter(i) + 0.035))
        .join(''),
      width: 0.6,
      ink: 'aux',
    });
  } else if (frame === 'brackets') {
    const lean = pick([0, 1]);
    strokes.push({ d: [lean, lean + 2].map((i) => arc(FRAME, quarter(i) - 0.5, quarter(i) + 0.5)).join(''), width: 0.5, ink: 'aux' });
  }

  return { family, fold, strokes, dots };
}

function sealOrigin(seed: string) {
  const [kind, id = ''] = seed.split(':');
  return { kind, id, sha: kind === 'commit' && /^[0-9a-f]{40}$/i.test(id) ? id.toLowerCase() : undefined };
}

/** The record a seal comes from as printed on the card: `6c16fa7`, `PR #123`, `ISSUE #12`, or nothing. */
export function sealMark(seed: string) {
  const { kind, id, sha } = sealOrigin(seed);
  if (sha) return sha.slice(0, 7);
  if (kind === 'pull' && id) return `PR #${id}`;
  if (kind === 'issue' && id) return `ISSUE #${id}`;
  return '';
}
