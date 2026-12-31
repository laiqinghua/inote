import { describe, expect, it } from 'vitest';
import { icon, ICON_NAMES_FOR_TEST } from './icons';

describe('icon()', () => {
  it('creates SVG-namespaced child shapes (not HTMLUnknownElement)', () => {
    const svg = icon('cloud', 20);
    expect(svg.namespaceURI).toBe('http://www.w3.org/2000/svg');
    const shapes = Array.from(svg.children);
    expect(shapes.length).toBeGreaterThan(0);
    for (const shape of shapes) {
      expect(shape.namespaceURI).toBe('http://www.w3.org/2000/svg');
      expect(shape.constructor.name).not.toContain('Unknown');
    }
  });

  it('renders every registered icon with at least one SVG child', () => {
    for (const name of ICON_NAMES_FOR_TEST) {
      const svg = icon(name);
      expect(svg.children.length, name).toBeGreaterThan(0);
      for (const child of Array.from(svg.children)) {
        expect(child.namespaceURI, name).toBe('http://www.w3.org/2000/svg');
      }
    }
  });

  it('is marked decorative and uses currentColor strokes', () => {
    const svg = icon('x');
    expect(svg.getAttribute('aria-hidden')).toBe('true');
    expect(svg.getAttribute('stroke')).toBe('currentColor');
    expect(svg.getAttribute('viewBox')).toBe('0 0 24 24');
  });
});
