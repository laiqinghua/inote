// Static inline SVG icons (24x24 grid, 1.7px stroke). No icon fonts, no external requests.

const ICON_PATHS = {
  search: '<circle cx="11" cy="11" r="7"/><path d="M16.5 16.5 21 21"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  'panel-left': '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M9 4v16"/>',
  folder: '<path d="M3 7a2 2 0 0 1 2-2h3.6a2 2 0 0 1 1.6.8L11.5 7H19a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  inbox: '<path d="M4 13h4l1.5 2.5h5L16 13h4"/><path d="M5.5 5h13l1.5 8v4a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2v-4z"/>',
  notes: '<path d="M4 6h16M4 12h16M4 18h10"/>',
  hash: '<path d="M5 9h14M5 15h14M10 4 8 20M16 4l-2 16"/>',
  cloud: '<path d="M7 18a5 5 0 0 1-.9-9.92 6 6 0 0 1 11.7 1.42A4.25 4.25 0 0 1 17.25 18z"/>',
  'cloud-off': '<path d="M7 18a5 5 0 0 1-.9-9.92 6 6 0 0 1 11.7 1.42A4.25 4.25 0 0 1 17.25 18z"/><path d="M4 4l16 16"/>',
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/>',
  moon: '<path d="M20 14.5A8.5 8.5 0 0 1 9.5 4a8.5 8.5 0 1 0 10.5 10.5z"/>',
  monitor: '<rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4"/>',
  logout: '<path d="M9 4H6a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h3"/><path d="M16 17l5-5-5-5M21 12H9"/>',
  trash: '<path d="M4 7h16M9 7V5a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2M6 7l1 12a2 2 0 0 0 2 2h6a2 2 0 0 0 2-2l1-12M10 11v6M14 11v6"/>',
  check: '<path d="M5 12.5l4.5 4.5L19 7.5"/>',
  alert: '<path d="M12 4 3 20h18z"/><path d="M12 10v4.5"/><circle cx="12" cy="17" r=".6" fill="currentColor" stroke="none"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5"/><circle cx="12" cy="8" r=".6" fill="currentColor" stroke="none"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  eye: '<path d="M2 12s3.6-7 10-7 10 7 10 7-3.6 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
  'eye-off': '<path d="M3 3l18 18M10.6 5.2A10.8 10.8 0 0 1 12 5c6.4 0 10 7 10 7a17.6 17.6 0 0 1-3.2 4.1M6.5 6.6A17.2 17.2 0 0 0 2 12s3.6 7 10 7a10 10 0 0 0 4.5-1.05"/><path d="M9.9 9.9a3 3 0 0 0 4.2 4.2"/>',
  columns: '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M12 4v16"/>',
  pen: '<path d="M4 20h4L19 9a2.12 2.12 0 0 0-3-3L5 17z"/><path d="M14.5 7.5l3 3"/>',
  'book-open': '<path d="M2 5h6.5A3.5 3.5 0 0 1 12 8.5V20a3.5 3.5 0 0 0-3.5-3.5H2z"/><path d="M22 5h-6.5A3.5 3.5 0 0 0 12 8.5V20a3.5 3.5 0 0 1 3.5-3.5H22z"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-2.34 6.34"/><path d="M20 5v6h-6"/>',
  'arrow-left': '<path d="M19 12H5M11 6l-6 6 6 6"/>',
  'arrow-right': '<path d="M5 12h14M13 6l6 6-6 6"/>',
  'chevron-left': '<path d="M15 6l-6 6 6 6"/>',
  'chevron-right': '<path d="M9 6l6 6-6 6"/>',
  'chevron-down': '<path d="M6 9l6 6 6-6"/>',
  lock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>',
  file: '<path d="M6 3h8l4 4v14H6z"/><path d="M14 3v4h4M9 12h6M9 16h6"/>',
  'arrow-up': '<path d="M12 19V5M6 11l6-6 6 6"/>',
} as const;

export type IconName = keyof typeof ICON_PATHS;

/** All icon names (used by tests to check every glyph). */
export const ICON_NAMES_FOR_TEST = Object.keys(ICON_PATHS) as IconName[];

const SVG_NS = 'http://www.w3.org/2000/svg';

export function icon(name: IconName, size = 18): SVGSVGElement {
  const svg = document.createElementNS(SVG_NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.7');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('focusable', 'false');
  svg.classList.add('icon');
  // ICON_PATHS is a trusted constant defined above; never pass user input here.
  // Namespace-aware parsing is required because `<template>` content lives in
  // an HTML document: parsing there creates HTMLUnknownElements for <path>,
  // which render as invisible zero-size boxes inside an <svg>.
  const doc = new DOMParser().parseFromString(
    `<svg xmlns="http://www.w3.org/2000/svg">${ICON_PATHS[name]}</svg>`,
    'image/svg+xml',
  );
  const parsed = doc.documentElement;
  for (const child of Array.from(parsed.childNodes)) {
    svg.appendChild(document.importNode(child, true));
  }
  return svg;
}

/** Small cream-on-accent seal stamp used as the app mark. */
export function sealMark(extraClass = ''): HTMLSpanElement {
  const span = document.createElement('span');
  span.className = `seal${extraClass ? ` ${extraClass}` : ''}`;
  span.setAttribute('aria-hidden', 'true');
  span.textContent = '记';
  return span;
}
