const symbols = {
  gateway: (
    <>
      <path d="M8 24h5C25 24 20 9 31 9h6" stroke="var(--icon-sky)" strokeWidth="6"/>
      <path d="M8 24h5c12 0 7 15 18 15h6" stroke="var(--icon-blue)" strokeWidth="6"/>
      <path d="M8 24h29" stroke="var(--icon-base)" strokeWidth="6"/>
      <circle cx="8" cy="24" r="6" fill="var(--icon-deep)"/>
      <circle cx="38" cy="9" r="5" fill="var(--icon-sky)"/>
      <circle cx="38" cy="24" r="5" fill="var(--icon-base)"/>
      <circle cx="38" cy="39" r="5" fill="var(--icon-blue)"/>
    </>
  ),
  autoscaling: (
    <>
      <rect x="4" y="27" width="10" height="15" rx="3" fill="var(--icon-sky)"/>
      <rect x="19" y="18" width="10" height="24" rx="3" fill="var(--icon-blue)"/>
      <rect x="34" y="6" width="10" height="36" rx="3" fill="var(--icon-base)"/>
      <path d="M5 19 18 6M8 6h10v10" stroke="var(--icon-base)" strokeWidth="3.8"/>
    </>
  ),
  cache: (
    <>
      <path d="M5 23v10c0 5 9 9 19 9s19-4 19-9V23Z" fill="var(--icon-base)"/>
      <path d="M5 14v9c0 5 9 9 19 9s19-4 19-9v-9Z" fill="var(--icon-blue)"/>
      <ellipse cx="24" cy="14" rx="19" ry="8" fill="var(--icon-sky)"/>
      <path d="M24 13v20m-6-6 6 6 6-6" stroke="white" strokeWidth="3.4"/>
    </>
  ),
  "pd-disaggregation": (
    <>
      <rect x="4" y="6" width="23" height="14" rx="4" fill="var(--icon-base)"/>
      <rect x="9" y="10" width="2.8" height="6" rx="1.4" fill="white"/>
      <rect x="14.5" y="10" width="2.8" height="6" rx="1.4" fill="white"/>
      <rect x="20" y="10" width="2.8" height="6" rx="1.4" fill="white"/>
      <path d="M32 13h2a6 6 0 0 1 6 6v6m-5-5 5 5 5-5" stroke="var(--icon-blue)" strokeWidth="2.7"/>
      <rect x="4" y="30" width="8" height="10" rx="2.4" fill="var(--icon-deep)"/>
      <rect x="14.8" y="30" width="8" height="10" rx="2.4" fill="var(--icon-base)"/>
      <rect x="25.6" y="30" width="8" height="10" rx="2.4" fill="var(--icon-blue)"/>
      <rect x="36.4" y="30" width="8" height="10" rx="2.4" fill="var(--icon-sky)"/>
    </>
  ),
  lora: (
    <>
      <path d="M4 31 24 21 44 31 24 42Z" fill="var(--icon-deep)"/>
      <path d="M4 22 24 12 44 22 24 33Z" fill="var(--icon-blue)"/>
      <path d="M4 13 24 3 44 13 24 24Z" fill="var(--icon-sky)"/>
      <path d="M18 13 24 10 30 13 24 16Z" fill="white"/>
    </>
  ),
  omni: (
    <>
      <rect x="4" y="6" width="27" height="27" rx="7" fill="var(--icon-sky)"/>
      <circle cx="12" cy="14" r="3" fill="white"/>
      <path d="M4 28l9-9 14 14H10q-6 0-6-5Z" fill="var(--icon-blue)"/>
      <circle cx="31" cy="29" r="14" fill="var(--icon-base)"/>
      <path d="M27 22 38 29 27 36Z" fill="white"/>
    </>
  ),
};

export function FeatureIcon({ name }: { name: keyof typeof symbols }) {
  return (
    <svg className="feature-icon" aria-hidden="true" width="36" height="36" viewBox="0 0 48 48"
      fill="none" strokeLinecap="round" strokeLinejoin="round">
      {symbols[name]}
    </svg>
  );
}
