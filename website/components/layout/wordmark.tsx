import type { SVGProps } from "react";

// Flight 05. Keep the full ascent of the X above the letter tops.
export function Wordmark({ accent = "var(--wordmark-blue)", ...props }: SVGProps<SVGSVGElement> & { accent?: string }) {
  return (
    <svg viewBox="-4 -87 831 220" fill="currentColor" fillRule="evenodd" {...props}>
      <path d="M0 100 105 0H136L168 100H139L116 19 34 100Z" />
      <path fill={accent} d="M59 87 78 70 123 70Z" />
      <g transform="matrix(1 0 -0.35 1 0 0)">
        <path d="M216 0H246V100H216Z" />
        <path transform="translate(261)" d="M0 0H103Q131 0 131 23Q131 40 114 48Q132 52 132 72Q132 100 100 100H0V39H90Q101 39 101 29Q101 20 90 20H0ZM30 58V80H91Q102 80 102 69Q102 58 91 58Z" />
        <path transform="translate(411)" d="M0 0H103Q131 0 131 28Q131 60 99 60H92C115 86 130 96 161 100Q107 120 60 60H30V100H0V40H90Q101 40 101 30Q101 20 90 20H0Z" />
        <path d="M583 0H613V100H583Z" />
      </g>
      <g transform="translate(637)">
        <path d="M0 0H36L64 30 41 44ZM69 73 90 57 131 100H95Z" />
        <path fill={accent} d="M-116 128C-28 102 128 18 186 -82C158 23 9 131 -116 128Z" />
      </g>
    </svg>
  );
}
