import { el } from '../lib/dom';
import { icon, type IconName } from '../lib/icons';

export type ToastKind = 'success' | 'error' | 'info' | 'warn';

export interface ToastOptions {
  action?: { label: string; onClick: () => void };
  duration?: number;
}

const MAX_TOASTS = 4;
const DEFAULT_DURATION: Record<ToastKind, number> = { success: 3400, info: 4200, warn: 5200, error: 6400 };
const KIND_ICON: Record<ToastKind, IconName> = { success: 'check', error: 'alert', info: 'info', warn: 'alert' };

let region: HTMLElement | null = null;

export function initToasts(regionEl: HTMLElement | null): void {
  region = regionEl;
}

function removeToast(node: HTMLElement): void {
  if (!node.isConnected) return;
  node.classList.add('is-leaving');
  window.setTimeout(() => node.remove(), 200);
}

/** Shows a non-blocking toast. Message text is rendered as plain text. */
export function toast(message: string, kind: ToastKind = 'info', options: ToastOptions = {}): void {
  if (!region) region = document.getElementById('toast-region');
  if (!region) return;

  while (region.children.length >= MAX_TOASTS) {
    region.firstElementChild?.remove();
  }

  const node = el(
    'div',
    { class: `toast toast-${kind}`, attrs: { role: kind === 'error' ? 'alert' : 'status' } },
    el('span', { class: 'toast-icon' }, icon(KIND_ICON[kind], 16)),
    el('span', { class: 'toast-message', text: message }),
  );

  let timer: number | null = null;
  const schedule = (ms: number) => {
    if (timer !== null) window.clearTimeout(timer);
    timer = window.setTimeout(() => removeToast(node), ms);
  };

  if (options.action) {
    const action = options.action;
    node.appendChild(
      el('button', {
        class: 'toast-action',
        text: action.label,
        attrs: { type: 'button' },
        on: {
          click: () => {
            action.onClick();
            removeToast(node);
          },
        },
      }),
    );
  }

  node.appendChild(
    el('button', {
      class: 'toast-close',
      attrs: { type: 'button', 'aria-label': '关闭通知' },
      on: { click: () => removeToast(node) },
    }, icon('x', 14)),
  );

  region.appendChild(node);
  schedule(options.duration ?? DEFAULT_DURATION[kind]);

  // Keep toasts readable while hovered/focused.
  node.addEventListener('mouseenter', () => {
    if (timer !== null) window.clearTimeout(timer);
    timer = null;
  });
  node.addEventListener('mouseleave', () => schedule(1800));
}
