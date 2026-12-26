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

// Pixel drawings, one character per pixel. Runs of one tone become one path, so a drawing costs a
// handful of nodes however large it is.

type Layer = { tone: string; d: string };

function layers(rows: readonly string[]): Layer[] {
  const paths = new Map<string, string>();
  rows.forEach((row, y) => {
    for (const { 0: run, 1: tone, index: x } of row.matchAll(/([^.])\1*/g)) {
      paths.set(tone, `${paths.get(tone) ?? ''}M${x} ${y}h${run.length}v1h-${run.length}z`);
    }
  });
  return [...paths].map(([tone, d]) => ({ tone, d }));
}

function Pixels({ art, fill }: { art: Layer[]; fill: Record<string, string> }) {
  return art.map(({ tone, d }) => <path key={tone} d={d} fill={fill[tone]} />);
}

// The slant is drawn into the grid: turning a straight hat would leave its pixels ragged. The brim and
// the pompom carry a cool outline of their own, so the hat holds its shape on a white portrait.
const HAT = layers([
  '.......KKKKKK......',
  '.....KKHHRRRRKK....',
  '....KHHHRRRRRRDK...',
  '...KHHRRRRRRRRRDK..',
  '...KHRRRRRRRRRRRDK.',
  '..KHRRRRRRRRDKRRDK.',
  '..KHRRRRRRRDK.KRDK.',
  '.KHRRRRRRRRDK.oooo.',
  '.oooRRRRRRRDKoWWWWo',
  'oWWWoooRRRRDKoWWWSo',
  'oWWWWWWoooDDKoSWSSo',
  'oSWWWWGGBGGoooooo..',
  '.oSSWWWGBGWWWo.....',
  '..oooSSWWWWWSo.....',
  '.....ooSSSSSo......',
  '.......ooooo.......',
]);
const HAT_FILL = { K: '#6b1420', H: '#e8656b', R: '#c4323a', D: '#93202a', o: '#8c9dc4', W: '#ffffff', S: '#cfdaf0', G: '#2f7a5c', B: '#d6323c' };
export const HAT_SIZE = { width: 19, height: 16 };
export const HAT_SYMBOL = 'aibrix-pixel-santa-hat';

/** The hat itself, one unit to a pixel, to be placed inside an SVG. */
export function PixelHat() {
  return <Pixels art={HAT} fill={HAT_FILL} />;
}

/**
 * The page's one copy of the hat for the directory cards to reference. It is sized to nothing rather
 * than hidden with `display: none`, which would stop some browsers from drawing the references.
 */
export function PixelHatSprite() {
  return (
    <svg width="0" height="0" style={{ position: 'absolute', overflow: 'hidden' }} aria-hidden="true" focusable="false">
      <symbol id={HAT_SYMBOL} viewBox={`0 0 ${HAT_SIZE.width} ${HAT_SIZE.height}`} shapeRendering="crispEdges">
        <PixelHat />
      </symbol>
    </svg>
  );
}

const SNOWMAN = layers([
  '........oooo.......',
  '.......oTTTTo......',
  '.......oTTTTo......',
  '.....rRRRRRRRr.....',
  '....rRRRRRRRRRr....',
  '...oTTTTTTTTTTTo...',
  '...oTTTTTTTTTTSo...',
  '...KHWWWWWWWWWSK...',
  '...KHWWEWWWEWWSK...',
  '...KWWWWNNNWWWSK...',
  '....KWWWWWWWWSK....',
  '....RRRRRRRRRRr....',
  'A..KRRRRRRRRRrrK..A',
  '.AKHWWWWWWRRrWWSKA.',
  '..KHWWWWWWRRrWWSK..',
  '..KHWWWWWEWRRWWSK..',
  '.KHWWWWWWWWWWWWWSK.',
  '.KHWWWWWWEWWWWWWSK.',
  '.KWWWWWWWWWWWWWSSK.',
  '.KSWWWWWWWWWWWSSSK.',
  '..KSSWWWWWWWSSSSK..',
  '...KKKKKKKKKKKKK...',
]);
const ORB = layers([
  '..KKKKK..',
  '.KHHWWWK.',
  'KHHWWWWWK',
  'KHWWCWWWK',
  'KWWCCCWSK',
  'KWWWCWWSK',
  'KWWWWWSSK',
  '.KWWSSSK.',
  '..KKKKK..',
]);
// These stand on the page itself, so their tones come from its stylesheet and follow the theme.
const SCENE_FILL = Object.fromEntries(
  Object.entries({
    K: 'line', o: 'line', H: 'light', T: 'light', W: 'body', S: 'shade', R: 'scarf', r: 'scarf-line', E: 'ink', N: 'nose', A: 'twig', C: 'core',
  }).map(([tone, name]) => [tone, `var(--pixel-${name})`]),
);

export function PixelSnowman({ className }: { className?: string }) {
  return (
    <svg className={className} viewBox="0 0 19 22" shapeRendering="crispEdges">
      <Pixels art={SNOWMAN} fill={SCENE_FILL} />
    </svg>
  );
}

export function PixelOrb({ className }: { className?: string }) {
  return (
    <svg className={className} viewBox="0 0 9 9" shapeRendering="crispEdges">
      <Pixels art={ORB} fill={SCENE_FILL} />
    </svg>
  );
}

/** A low bank of snow in five steps; mirrored by the stylesheet on the right. */
export function PixelBank({ className }: { className?: string }) {
  return (
    <svg className={className} viewBox="0 0 40 5" preserveAspectRatio="xMinYMax meet" shapeRendering="crispEdges">
      <path d="M0 0h20v1h7v1h6v1h4v1h3v1H0z" fill="var(--pixel-snow)" />
      <path d="M0 0h20v1H0zM20 1h7v1h-7zM27 2h6v1h-6zM33 3h4v1h-4zM37 4h3v1h-3z" fill="var(--pixel-snow-top)" />
    </svg>
  );
}
