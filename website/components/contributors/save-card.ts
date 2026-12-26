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

// SVG images used as canvas sources cannot load external resources. Embed each
// card asset first and remove motion from the illustrated tool.
async function inlineAsset(href: string) {
  const url = new URL(href, location.href);
  if (url.origin !== location.origin && url.origin !== 'https://avatars.githubusercontent.com') throw new Error('Unexpected card asset origin');
  const response = await fetch(url);
  if (!response.ok) throw new Error('Could not load card asset');
  let blob = await response.blob();
  if (url.pathname.endsWith('.svg')) {
    const svg = new DOMParser().parseFromString(await blob.text(), 'image/svg+xml');
    svg.querySelectorAll('style').forEach((style) => style.remove());
    blob = new Blob([new XMLSerializer().serializeToString(svg)], { type: 'image/svg+xml' });
  }
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(reader.error);
    reader.readAsDataURL(blob);
  });
}

// A saved image cannot reach the page's stylesheets, so the web fonts the card is set in travel inside it.
async function embeddedFonts(families: Set<string>) {
  const rules: string[] = [];
  for (const sheet of Array.from(document.styleSheets)) {
    let cssRules: CSSRuleList;
    try {
      cssRules = sheet.cssRules;
    } catch {
      continue;
    }
    for (const rule of Array.from(cssRules)) {
      if (!(rule instanceof CSSFontFaceRule)) continue;
      const family = rule.style.getPropertyValue('font-family').replace(/["']/g, '').trim();
      const source = /url\(["']?([^"')]+)["']?\)/.exec(rule.style.getPropertyValue('src'));
      if (!families.has(family) || !source) continue;
      const data = await inlineAsset(new URL(source[1], sheet.href ?? location.href).href);
      rules.push(rule.cssText.replace(/src:[^;]+;/, `src: url("${data}");`));
    }
  }
  return rules.join('\n');
}

export async function saveCard(container: HTMLElement, login: string) {
  const assets = new Map<string, Promise<string>>();
  const dark = document.documentElement.classList.contains('dark');
  const canvas = document.createElement('canvas');
  canvas.width = 1200;
  canvas.height = 1440;
  const ctx = canvas.getContext('2d');
  if (!ctx) throw new Error('Canvas is unavailable');
  ctx.fillStyle = dark ? '#0a0d16' : '#f8f7f4';
  ctx.fillRect(0, 0, canvas.width, canvas.height);
  // Each face carries a light and a dark casting; the one on show is the one to save.
  const faces = Array.from(container.querySelectorAll<SVGSVGElement>('.card-face svg[role="img"]')).filter(
    (face) => face.getClientRects().length,
  );
  if (faces.length !== 2) throw new Error('Both card faces are required');
  const families = new Set<string>();
  const clones = faces.map((face) => {
    const clone = face.cloneNode(true) as SVGSVGElement;
    // Font stacks reach the card through page variables; write out what they resolve to.
    const styled = [face, ...Array.from(face.querySelectorAll<SVGElement>('[style]'))];
    const copies = [clone, ...Array.from(clone.querySelectorAll<SVGElement>('[style]'))];
    styled.forEach((element, i) => {
      const { fontFamily, fontVariantNumeric } = getComputedStyle(element);
      for (const family of fontFamily.split(',')) families.add(family.replace(/["']/g, '').trim());
      copies[i].removeAttribute('style');
      copies[i].setAttribute('font-family', fontFamily);
      if (fontVariantNumeric !== 'normal') copies[i].setAttribute('style', `font-variant-numeric: ${fontVariantNumeric}`);
    });
    return clone;
  });
  const fonts = await embeddedFonts(families);
  for (const [i, clone] of clones.entries()) {
    if (fonts) {
      const style = document.createElementNS('http://www.w3.org/2000/svg', 'style');
      style.textContent = fonts;
      clone.prepend(style);
    }
    await Promise.all(
      Array.from(clone.querySelectorAll('image'), async (image) => {
        const href = image.getAttribute('href')!;
        let asset = assets.get(href);
        if (!asset) {
          asset = inlineAsset(href);
          assets.set(href, asset);
        }
        image.setAttribute('href', await asset);
      }),
    );
    const blob = new Blob([new XMLSerializer().serializeToString(clone)], { type: 'image/svg+xml' });
    const url = URL.createObjectURL(blob);
    try {
      const img = new Image();
      img.src = url;
      await img.decode();
      ctx.drawImage(img, 48, 64 + i * 680, 1104, 624);
    } finally {
      URL.revokeObjectURL(url);
    }
  }
  const blob = await new Promise<Blob>((resolve, reject) =>
    canvas.toBlob((png) => (png ? resolve(png) : reject(new Error('Could not encode PNG'))), 'image/png'),
  );
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = `AIBrix-${login}.png`;
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 30000);
}
