/**
 * Hand-rolled inline SVG icons (no icon library — keeps the embedded bundle
 * small). All icons are 16×16 viewBox, currentColor strokes, 1.5px width.
 */

interface IconProps {
  className?: string;
}

const base = {
  width: 16,
  height: 16,
  viewBox: '0 0 16 16',
  fill: 'none',
  stroke: 'currentColor',
  strokeWidth: 1.5,
  strokeLinecap: 'round' as const,
  strokeLinejoin: 'round' as const,
};

export const IconServer = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <rect x="2" y="2.5" width="12" height="4.5" rx="1" />
    <rect x="2" y="9" width="12" height="4.5" rx="1" />
    <path d="M4.5 4.75h.01M4.5 11.25h.01" />
  </svg>
);

export const IconLayers = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M8 1.8 14.5 5 8 8.2 1.5 5 8 1.8Z" />
    <path d="m1.5 8 6.5 3.2L14.5 8" />
    <path d="m1.5 11 6.5 3.2L14.5 11" />
  </svg>
);

export const IconCpu = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <rect x="4.5" y="4.5" width="7" height="7" rx="1" />
    <path d="M6.5 1.5v2M9.5 1.5v2M6.5 12.5v2M9.5 12.5v2M1.5 6.5h2M1.5 9.5h2M12.5 6.5h2M12.5 9.5h2" />
  </svg>
);

export const IconNetwork = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <circle cx="8" cy="3" r="1.6" />
    <circle cx="3" cy="12.5" r="1.6" />
    <circle cx="13" cy="12.5" r="1.6" />
    <path d="M8 4.6v3.2m0 0-3.9 3.4M8 7.8l3.9 3.4" />
  </svg>
);

export const IconGit = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <circle cx="4.5" cy="3.5" r="1.8" />
    <circle cx="4.5" cy="12.5" r="1.8" />
    <circle cx="11.5" cy="8" r="1.8" />
    <path d="M4.5 5.3v5.4M6.2 4.2l3.7 2.7" />
  </svg>
);

export const IconCopy = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <rect x="5.5" y="5.5" width="8" height="8" rx="1.2" />
    <path d="M10.5 3.2V3a1.5 1.5 0 0 0-1.5-1.5H3.5A1.5 1.5 0 0 0 2 3v5.5A1.5 1.5 0 0 0 3.5 10h.3" />
  </svg>
);

export const IconCheck = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="m2.5 8.5 3.5 3.5 7.5-8" />
  </svg>
);

export const IconX = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="m3.5 3.5 9 9M12.5 3.5l-9 9" />
  </svg>
);

export const IconMenu = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M2 4h12M2 8h12M2 12h12" />
  </svg>
);

export const IconPlus = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M8 2.5v11M2.5 8h11" />
  </svg>
);

export const IconRefresh = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M13.5 8a5.5 5.5 0 1 1-1.6-3.9M13.5 1.5v3h-3" />
  </svg>
);

export const IconPause = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M5.5 3v10M10.5 3v10" />
  </svg>
);

export const IconPlay = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M5 3.2v9.6L13 8 5 3.2Z" />
  </svg>
);

export const IconTrash = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M2.5 4h11M6 4V2.5h4V4M4 4l.7 9.5h6.6L12 4M6.5 6.8v4M9.5 6.8v4" />
  </svg>
);

export const IconPlayCircle = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <circle cx="8" cy="8" r="6.3" />
    <path d="M6.6 5.4 10.6 8l-4 2.6V5.4Z" />
  </svg>
);

export const IconKey = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <circle cx="5" cy="10.5" r="2.8" />
    <path d="m7.2 8.4 6-6M11 4.6l1.8 1.8M9.2 6.4l1.6 1.6" />
  </svg>
);

export const IconAlert = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M8 1.8 15 13.5H1L8 1.8Z" />
    <path d="M8 6.2v3.4M8 11.6h.01" />
  </svg>
);

export const IconStar = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="m8 1.8 1.9 3.9 4.3.6-3.1 3 .7 4.3L8 11.6l-3.8 2 .7-4.3-3.1-3 4.3-.6L8 1.8Z" />
  </svg>
);

export const IconArrowLeft = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M13.5 8h-11M6.5 4 2.5 8l4 4" />
  </svg>
);

export const IconChevronRight = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="m6 3.5 4.5 4.5L6 12.5" />
  </svg>
);

export const IconPin = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <path d="M9.5 1.8 14.2 6.5l-2.3.6-3.6 3.6-.6 3-4.8-4.8 3-.6L9.5 4.7l0-2.9Z" transform="rotate(0)" />
    <path d="m4.5 11.5-2.7 2.7" />
  </svg>
);

export const IconTerminal = ({ className }: IconProps) => (
  <svg {...base} className={className} aria-hidden>
    <rect x="1.8" y="2.8" width="12.4" height="10.4" rx="1.4" />
    <path d="m4.5 6 2 2-2 2M8.5 10h3" />
  </svg>
);