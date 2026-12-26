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
// The seasonal look of the contributor pages. This one flag takes it down everywhere: the pages then
// render no switch, no decoration and no inline script.
export const FESTIVE_CHRISTMAS_ENABLED = true;
export const FESTIVE_STORAGE_KEY = 'aibrix-xmas-2026';
/** Query parameters that decide a single visit, for example `?xmas=0`. The first one present wins. */
export const FESTIVE_PARAMETERS = ['xmas', 'christmas'] as const;

/**
 * Whether a visit shows the Christmas look: the site flag first, then the address, then what the
 * visitor chose before, then on. Reading the address never changes the saved choice.
 */
export function resolveFestive({
  enabled = FESTIVE_CHRISTMAS_ENABLED,
  search = '',
  stored = null,
}: {
  enabled?: boolean;
  search?: string;
  stored?: string | null;
}) {
  if (!enabled) return false;
  const query = new URLSearchParams(search);
  for (const name of FESTIVE_PARAMETERS) {
    const value = query.get(name);
    if (value === '1' || value === '0') return value === '1';
  }
  return stored !== 'off';
}

/** The same address without the parameters above, so a choice made on the page survives a reload. */
export function withoutFestiveParameters(href: string) {
  const url = new URL(href);
  for (const name of FESTIVE_PARAMETERS) url.searchParams.delete(name);
  return url.pathname + url.search + url.hash;
}

/**
 * Runs before the first paint and hides the server-rendered decoration for a visitor who turned it
 * off. It mirrors `resolveFestive`, which cannot be imported into an inline script.
 */
export const festiveScript = `(()=>{let q=new URLSearchParams(location.search),v=null;for(const n of ${JSON.stringify(
  FESTIVE_PARAMETERS,
)}){const p=q.get(n);if(v===null&&(p==='1'||p==='0'))v=p==='1'}if(v===null)try{v=localStorage.getItem(${JSON.stringify(
  FESTIVE_STORAGE_KEY,
)})!=='off'}catch{v=true}document.documentElement.dataset.xmas=v?'on':'off'})()`;
