import { el, focusableWithin } from '../lib/dom';
import { icon, type IconName } from '../lib/icons';

export interface DialogAction {
  value: string;
  label: string;
  variant?: 'primary' | 'secondary' | 'danger' | 'ghost';
  autofocus?: boolean;
}

export interface DialogContext {
  /** Extra body container for custom content. */
  readonly contentEl: HTMLElement;
  close(): void;
  setBusy(active: boolean, busyValue?: string): void;
  setError(message: string | null): void;
  setDescription(text: string): void;
  readonly isOpen: boolean;
}

export interface DialogOptions {
  title: string;
  description?: string;
  icon?: IconName;
  tone?: 'default' | 'danger' | 'warn';
  dismissible?: boolean;
  actions: DialogAction[];
  content?: (ctx: DialogContext) => Node | null;
  onAction: (value: string, ctx: DialogContext) => void | Promise<void>;
  onClose?: () => void;
}

export interface DialogHandle {
  close(): void;
  readonly element: HTMLElement;
  readonly isOpen: boolean;
}

let dialogSeq = 0;

/**
 * Accessible modal dialog with focus trap, busy state, and inline error display.
 * Throwing from `onAction` (e.g. `throw new Error('…')`) keeps the dialog open and shows the message.
 */
export function openDialog(options: DialogOptions): DialogHandle {
  const root = document.getElementById('modal-root') ?? document.body;
  const seq = ++dialogSeq;
  const titleId = `dialog-title-${seq}`;
  const descId = `dialog-desc-${seq}`;
  const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;

  let isOpen = true;
  let busy = false;

  const descriptionEl = el('p', { class: 'dialog-desc', id: descId, text: options.description ?? '' });
  if (!options.description) descriptionEl.hidden = true;

  const errorEl = el('div', { class: 'dialog-error', attrs: { role: 'alert', hidden: true } });
  const contentEl = el('div', { class: 'dialog-body' });
  const footerEl = el('footer', { class: 'dialog-foot' });

  const dialogEl = el('div', {
    class: `dialog${options.tone && options.tone !== 'default' ? ` dialog-${options.tone}` : ''}`,
    attrs: { role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': titleId, 'aria-describedby': descId, tabindex: '-1' },
  });

  const backdrop = el('div', { class: 'dialog-backdrop' }, dialogEl);

  const buttons: Array<{ action: DialogAction; node: HTMLButtonElement; labelEl: HTMLSpanElement }> = [];

  const setError = (message: string | null): void => {
    if (message) {
      errorEl.textContent = message;
      errorEl.hidden = false;
    } else {
      errorEl.textContent = '';
      errorEl.hidden = true;
    }
  };

  const setBusy = (active: boolean, busyValue?: string): void => {
    busy = active;
    for (const entry of buttons) {
      entry.node.disabled = active;
      entry.node.classList.toggle('is-busy', active && entry.action.value === busyValue);
      entry.node.setAttribute('aria-busy', active && entry.action.value === busyValue ? 'true' : 'false');
    }
    dialogEl.setAttribute('aria-busy', active ? 'true' : 'false');
  };

  const close = (): void => {
    if (!isOpen) return;
    isOpen = false;
    document.removeEventListener('keydown', onKeydown, true);
    backdrop.remove();
    if (previousFocus && previousFocus.isConnected) {
      previousFocus.focus({ preventScroll: true });
    }
    options.onClose?.();
  };

  const ctx: DialogContext = {
    contentEl,
    close,
    setBusy,
    setError,
    setDescription(text: string) {
      descriptionEl.textContent = text;
      descriptionEl.hidden = !text;
    },
    get isOpen() {
      return isOpen;
    },
  };

  const runAction = async (action: DialogAction): Promise<void> => {
    if (busy || !isOpen) return;
    setError(null);
    setBusy(true, action.value);
    try {
      await options.onAction(action.value, ctx);
    } catch (err) {
      if (isOpen) {
        setError(err instanceof Error && err.message ? err.message : '操作失败，请稍后重试。');
      }
    } finally {
      if (isOpen) setBusy(false);
    }
  };

  const headerChildren: Array<Node | string> = [];
  if (options.icon) {
    headerChildren.push(el('span', { class: 'dialog-icon', attrs: { 'aria-hidden': 'true' } }, icon(options.icon, 20)));
  }
  headerChildren.push(el('div', { class: 'dialog-heading' }, el('h2', { class: 'dialog-title', id: titleId, text: options.title }), descriptionEl));

  const head = el('header', { class: 'dialog-head' }, ...headerChildren);
  if (options.dismissible !== false) {
    head.appendChild(
      el('button', {
        class: 'icon-btn dialog-x',
        attrs: { type: 'button', 'aria-label': '关闭对话框' },
        on: { click: () => { if (!busy) close(); } },
      }, icon('x', 18)),
    );
  }
  dialogEl.appendChild(head);
  dialogEl.appendChild(contentEl);

  const custom = options.content?.(ctx);
  if (custom) contentEl.appendChild(custom);

  dialogEl.appendChild(errorEl);
  dialogEl.appendChild(footerEl);

  for (const action of options.actions) {
    const labelEl = el('span', { class: 'btn-label', text: action.label });
    const button = el(
      'button',
      {
        class: `btn btn-${action.variant ?? 'secondary'}`,
        attrs: { type: 'button', 'data-action': action.value },
        on: { click: () => void runAction(action) },
      },
      labelEl,
      el('span', { class: 'btn-spinner', attrs: { 'aria-hidden': 'true' } }),
    );
    buttons.push({ action, node: button, labelEl });
    footerEl.appendChild(button);
  }

  const onKeydown = (event: KeyboardEvent): void => {
    if (!isOpen) return;
    if (event.key === 'Escape') {
      if (options.dismissible !== false && !busy) {
        event.preventDefault();
        event.stopPropagation();
        close();
      }
      return;
    }
    if (event.key !== 'Tab') return;
    const focusables = focusableWithin(dialogEl);
    if (focusables.length === 0) {
      event.preventDefault();
      dialogEl.focus();
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    if (event.shiftKey) {
      if (active === first || active === dialogEl || !dialogEl.contains(active)) {
        event.preventDefault();
        last.focus();
      }
    } else if (active === last) {
      event.preventDefault();
      first.focus();
    }
  };

  backdrop.addEventListener('mousedown', (event) => {
    if (event.target === backdrop && options.dismissible !== false && !busy) close();
  });
  document.addEventListener('keydown', onKeydown, true);

  root.appendChild(backdrop);

  // Initial focus: explicit autofocus action → first focusable in custom content → first action → dialog.
  const autofocusButton = buttons.find((entry) => entry.action.autofocus);
  if (autofocusButton) {
    autofocusButton.node.focus({ preventScroll: true });
  } else {
    const bodyFocusable = focusableWithin(contentEl)[0];
    if (bodyFocusable) bodyFocusable.focus({ preventScroll: true });
    else if (buttons[0]) buttons[0].node.focus({ preventScroll: true });
    else dialogEl.focus({ preventScroll: true });
  }

  return {
    close,
    get element() {
      return dialogEl;
    },
    get isOpen() {
      return isOpen;
    },
  };
}

/** Shows a simple informational dialog with a single "知道了" action. */
export function openInfoDialog(opts: { title: string; description: string; icon?: IconName; tone?: 'default' | 'danger' | 'warn' }): DialogHandle {
  return openDialog({
    title: opts.title,
    description: opts.description,
    icon: opts.icon ?? 'info',
    tone: opts.tone ?? 'default',
    dismissible: true,
    actions: [{ value: 'ok', label: '知道了', variant: 'primary', autofocus: true }],
    onAction: (_value, ctx) => ctx.close(),
  });
}

/** Two-button confirmation dialog; resolves true when confirmed. */
export function confirmDialog(opts: {
  title: string;
  description: string;
  confirmLabel: string;
  cancelLabel?: string;
  danger?: boolean;
  icon?: IconName;
}): Promise<boolean> {
  return new Promise((resolve) => {
    let confirmed = false;
    openDialog({
      title: opts.title,
      description: opts.description,
      icon: opts.icon ?? 'alert',
      tone: opts.danger ? 'danger' : 'default',
      dismissible: true,
      // Safe default focus: the cancel button.
      actions: [
        { value: 'cancel', label: opts.cancelLabel ?? '取消', variant: 'secondary', autofocus: true },
        { value: 'confirm', label: opts.confirmLabel, variant: opts.danger ? 'danger' : 'primary' },
      ],
      onAction: (value, ctx) => {
        confirmed = value === 'confirm';
        ctx.close();
      },
      onClose: () => resolve(confirmed),
    });
  });
}
