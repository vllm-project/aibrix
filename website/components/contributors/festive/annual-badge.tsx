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

import { commitCount, type AnnualStats, type LanguageKey } from '../types';
import { FESTIVE_ONLY, BadgeMark } from './card-details';
import styles from './festive.module.css';

/** The yearly badge as it appears beside a contributor's title, outside the metal card. */
export function AnnualBadge({ annual, lang }: { annual: AnnualStats; lang: LanguageKey }) {
  return (
    <span className={`${styles.badge} ${FESTIVE_ONLY}`} data-icon={annual.icon} title={lang === 'zh' ? '年度提交' : 'Commits in this year'}>
      <svg viewBox="0 0 14 14" width="13" height="13" aria-hidden="true">
        <BadgeMark icon={annual.icon} />
      </svg>
      <small>{annual.year}</small>
      <b>{commitCount(annual.count, lang)}</b>
    </span>
  );
}
