// Each row runs along an isometric diagonal. Draw the back blocks first.
const cells = Array.from({ length: 9 }, (_, index) => ({
  row: Math.floor(index / 3), col: index % 3,
})).sort((a,b) => a.row + a.col - b.row - b.col);

const paths = [
  "M107 56 230 123 230 157 352 224",
  "M42 116 138 168 138 206 301 295",
  "M4 198 88 244 143 244 264 310",
  "M-28 228 112 304 164 304 274 364",
  "M-4 440 106 380 106 351 233 281",
  "M16 485 172 400 172 374 242 336",
  "M108 512 226 448 226 423 322 370",
  "M200 554 299 500 299 459 348 432",
];

function Block({ lit }: { lit: boolean }) {
  return (
    <>
      <path d="M-48 0 0 26 0 78 -48 52Z" fill="url(#left)" />
      <path d="M48 0 0 26 0 78 48 52Z" fill="url(#right)" />
      <path d="M-48 0 0 -26 48 0 0 26Z" fill={lit ? "url(#ice)" : "url(#tile)"}/>
      <path d="M-48 0 0 26 48 0M0 26V78" stroke="#d1f6ff" strokeWidth="1.15" opacity=".92" />
      <path d="M-48 0V52L0 78 48 52V0L0 -26Z" stroke="#85cbff" strokeWidth=".9" />
      <path d="M-46 6 0 31 46 6M-46 46 0 71 46 46" stroke="#64caff" opacity=".4"/>
      <path d="M-48 0 0 26 0 78 -48 52ZM48 0 0 26 0 78 48 52Z" fill="url(#mesh)" opacity=".32"/>
      <path d="M-42 0 0 -22 42 0 0 22Z" stroke="white" strokeOpacity=".32" strokeWidth=".7"/>
      <path d="M-42 44l7 4m3 1.5 3 1.6M38 46l4 -2" stroke="#94efff" strokeWidth="2" />
      {lit && <path d="M-31 0 0 -17 31 0 0 17Z" fill="#c9faff" filter="url(#glimmer)" />}
    </>
  );
}

export function Cluster() {
  return (
    <svg className="hero-cluster" viewBox="0 0 720 560" fill="none" aria-hidden="true">
      <defs>
        <linearGradient id="left" x1="0" y1=".1" x2="1" y2=".7">
          <stop stopColor="#0940ab"/><stop offset=".55" stopColor="#1263ed"/><stop offset="1" stopColor="#239dff"/>
        </linearGradient>
        <linearGradient id="right" x1="0" y1="0" x2="1" y2=".65">
          <stop stopColor="#1176fc"/><stop offset=".48" stopColor="#0637a0"/><stop offset="1" stopColor="#061946"/>
        </linearGradient>
        <linearGradient id="tile" x1=".1" y1=".4" x2=".95" y2=".6">
          <stop stopColor="#1c62ef"/><stop offset=".65" stopColor="#429bff"/><stop offset="1" stopColor="#8bdeff"/>
        </linearGradient>
        <radialGradient id="ice">
          <stop stopColor="white"/><stop offset=".48" stopColor="#9eeaff"/><stop offset="1" stopColor="#2086ff"/>
        </radialGradient>
        <radialGradient id="bloom">
          <stop stopColor="#148aff" stopOpacity=".66"/><stop offset=".57" stopColor="#124cda" stopOpacity=".2"/>
          <stop offset="1" stopColor="#0a40c0" stopOpacity="0"/>
        </radialGradient>
        <linearGradient id="signal">
          <stop stopColor="#2754cd" stopOpacity="0"/><stop offset=".5" stopColor="#387ffe"/><stop offset="1" stopColor="#73e5ff"/>
        </linearGradient>
        <pattern id="mesh" width="4" height="4" patternUnits="userSpaceOnUse">
          <circle cx="2" cy="2" r=".6" fill="#a4ecff"/>
        </pattern>
        <pattern id="grid" width="100" height="54" patternUnits="userSpaceOnUse">
          <path d="M0 27 50 0 100 27 50 54Z" stroke="#528ffe" opacity=".3" strokeWidth=".65"/>
          <circle cx="50" cy="0" r="1.4" fill="#5dafff"/>
        </pattern>
        <filter id="glimmer" x="-100%" y="-100%" width="300%" height="300%">
          <feGaussianBlur stdDeviation="5"/>
        </filter>
        <g id="wires">
          {paths.map((line, i) => <g key={line}>
            <path d={line} stroke="url(#signal)" opacity=".62" strokeWidth="1"/>
            <path d={line} transform="translate(0 7)" stroke="url(#signal)" opacity=".34" strokeWidth=".8"/>
            <path className="packet" d={line} pathLength={100} stroke="#7bdcff" strokeWidth="2"
              style={{ animationDelay: -i * 1.13 + "s", animationDuration: (3 + i % 3) + "s" }}/>
          </g>)}
          {[[138,168],[88,244],[106,380],[172,400],[226,448],[230,123],[299,500]].map(([x,y]) =>
            <g key={x} transform={`translate(${x} ${y})`}>
              <circle r="7" fill="#168bff" filter="url(#glimmer)"/>
              <circle r="2.4" fill="#89e2ff" stroke="#3b82f6"/>
            </g>)}
        </g>
      </defs>
      <ellipse cx="360" cy="289" rx="355" ry="267" fill="url(#bloom)"/>
      <path className="art-grid" fill="url(#grid)" d="M0 0h720v560H0z"/>
      <use href="#wires"/><use href="#wires" transform="translate(720 17) scale(-1 1)"/>
      <g transform="translate(360 350)">
        {[56,32,9].map(y => <path key={y} transform={`translate(0 ${y})`} d="M-196 0 0 -106 196 0 0 106Z"
          stroke="#3888ff" strokeWidth="1" strokeOpacity=".62" fill="#0a3b98" fillOpacity=".18"/>)}
        <path d="M-188 0 0 -102 188 0 0 102Z" stroke="#87dbff" strokeWidth="4" filter="url(#glimmer)"/>
        <path d="M-188 0 0 -102 188 0 0 102Z" stroke="#61cfff" strokeWidth="1.5" fill="#134fad" fillOpacity=".35"/>
      </g>
      <g className="hovering">
        {[2,1,0].map(level =>
          <g key={level} transform={`translate(360 ${93 + level * 74})`}>
            {cells.map(({row, col}) => {
              const center = row === 1 && col === 1;
              const lift = center && level === 0 ? 20 : 0;
              return (
                <g key={row * 3 + col} transform={`translate(${(row-col)*55} ${(row+col)*30-lift})`}>
                  <Block lit={center || (row === 2 && col === 2 && level === 1)} />
                </g>
              );
            })}
            <path d="M-158 52 0 138 158 52" stroke="#45beff" strokeWidth="4" filter="url(#glimmer)"/>
          </g>
        )}
      </g>
    </svg>
  );
}
