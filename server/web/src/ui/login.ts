import { api } from '../lib/api';
import { el, setChildren } from '../lib/dom';
import { ApiError, friendlyError } from '../lib/errors';
import { icon, sealMark } from '../lib/icons';
import { cycleTheme, getThemePref, onThemeChange, THEME_ICONS, THEME_LABELS } from './theme';

export interface LoginScreenOptions {
  notice?: string | null;
  initialError?: string | null;
  onAuthenticated: () => void;
}

let activeLogin: { destroy(): void } | null = null;

/** Tears down the login screen (timers/listeners) when leaving it. */
export function destroyLoginScreen(): void {
  activeLogin?.destroy();
  activeLogin = null;
}

/** Renders the token login screen into `root`. */
export function renderLoginScreen(root: HTMLElement, options: LoginScreenOptions): void {
  activeLogin?.destroy();

  let submitting = false;
  let lockActive = false;
  let lockedUntil = 0;
  let lockTimer: number | null = null;
  let lockEndTimeout: number | null = null;
  let destroyed = false;

  const errorEl = el('div', { class: 'login-error', attrs: { role: 'alert', hidden: true } });
  const errorText = el('span', { class: 'login-error-text' });
  errorEl.appendChild(icon('alert', 16));
  errorEl.appendChild(errorText);

  const input = el('input', {
    class: 'token-input',
    id: 'login-token',
    type: 'password',
    placeholder: '输入访问令牌',
    attrs: {
      autocomplete: 'current-password',
      autocapitalize: 'off',
      autocorrect: 'off',
      spellcheck: 'false',
      'aria-describedby': 'login-error-text login-hint',
      'data-testid': 'token-input',
    },
  });

  const toggleBtn = el('button', {
    class: 'icon-btn token-toggle',
    type: 'button',
    attrs: { 'aria-label': '显示令牌', 'aria-pressed': 'false' },
  }, icon('eye', 18));

  const showError = (message: string | null): void => {
    if (message) {
      errorText.textContent = message;
      errorEl.hidden = false;
    } else {
      errorText.textContent = '';
      errorEl.hidden = true;
    }
  };
  errorText.id = 'login-error-text';

  const submitLabel = el('span', { class: 'btn-label', text: '进入笔记本' });
  const submitBtn = el(
    'button',
    { class: 'btn btn-primary btn-lg login-submit', type: 'submit', attrs: { 'data-testid': 'login-submit' } },
    submitLabel,
    el('span', { class: 'btn-arrow', attrs: { 'aria-hidden': 'true' } }, icon('arrow-right', 16)),
    el('span', { class: 'btn-spinner', attrs: { 'aria-hidden': 'true' } }),
  );

  const syncSubmit = (): void => {
    submitBtn.disabled = submitting || lockActive;
    submitBtn.classList.toggle('is-busy', submitting);
    submitBtn.setAttribute('aria-busy', submitting ? 'true' : 'false');
    if (submitting) submitLabel.textContent = '正在验证…';
    else if (lockActive) submitLabel.textContent = `请等待 ${Math.max(1, Math.ceil((lockedUntil - Date.now()) / 1000))} 秒`;
    else submitLabel.textContent = '进入笔记本';
  };

  const stopLock = (): void => {
    lockActive = false;
    if (lockTimer !== null) {
      window.clearInterval(lockTimer);
      lockTimer = null;
    }
    if (lockEndTimeout !== null) {
      window.clearTimeout(lockEndTimeout);
      lockEndTimeout = null;
    }
    showError(null);
    syncSubmit();
  };

  const startLock = (seconds: number): void => {
    lockActive = true;
    lockedUntil = Date.now() + Math.max(1, seconds) * 1000;
    if (lockTimer !== null) window.clearInterval(lockTimer);
    if (lockEndTimeout !== null) window.clearTimeout(lockEndTimeout);
    const tick = () => {
      if (destroyed || !lockActive) return;
      const remain = Math.ceil((lockedUntil - Date.now()) / 1000);
      if (remain <= 0) {
        stopLock();
        return;
      }
      showError(`尝试次数过多，请在 ${remain} 秒后重试。`);
      syncSubmit();
    };
    tick();
    lockTimer = window.setInterval(tick, 250);
    lockEndTimeout = window.setTimeout(tick, seconds * 1000 + 30);
  };

  const handleFailure = (err: unknown): void => {
    if (err instanceof ApiError) {
      if (err.status === 401) {
        showError('访问令牌不正确，请检查后重试。');
        input.focus();
        input.select();
        return;
      }
      if (err.status === 429) {
        startLock(err.retryAfter ?? 60);
        return;
      }
      if (err.status === 403) {
        showError('请求被拒绝，请刷新页面后重试。');
        return;
      }
      if (err.status === 400 || err.status === 413) {
        showError(err.code === 'validation_failed' ? '访问令牌不能为空。' : '请求格式有误，请刷新页面后重试。');
        return;
      }
    }
    showError(friendlyError(err));
  };

  const onSubmit = async (event: SubmitEvent): Promise<void> => {
    event.preventDefault();
    if (submitting || lockActive) return;
    const token = input.value;
    if (token.trim() === '') {
      showError('请输入访问令牌。');
      input.focus();
      return;
    }
    submitting = true;
    showError(null);
    syncSubmit();
    try {
      await api.login(token);
    } catch (err) {
      submitting = false;
      if (destroyed) return;
      handleFailure(err);
      syncSubmit();
      return;
    }
    submitting = false;
    if (destroyed) return;
    destroy();
    options.onAuthenticated();
  };

  toggleBtn.addEventListener('click', () => {
    const visible = input.type === 'text';
    input.type = visible ? 'password' : 'text';
    toggleBtn.setAttribute('aria-label', visible ? '显示令牌' : '隐藏令牌');
    toggleBtn.setAttribute('aria-pressed', visible ? 'false' : 'true');
    setChildren(toggleBtn, icon(visible ? 'eye' : 'eye-off', 18));
    input.focus();
  });

  input.addEventListener('input', () => {
    if (!lockActive) showError(null);
  });

  const lockIcon = el('span', { class: 'token-field-icon', attrs: { 'aria-hidden': 'true' } }, icon('lock', 17));
  const tokenField = el('div', { class: 'token-field' }, lockIcon, input, toggleBtn);

  const themeBtn = el('button', {
    class: 'icon-btn login-theme',
    type: 'button',
    attrs: { 'aria-label': '切换外观', title: '切换外观' },
  });
  const syncThemeBtn = (): void => {
    const pref = getThemePref();
    setChildren(themeBtn, icon(THEME_ICONS[pref], 17), el('span', { class: 'login-theme-label', text: THEME_LABELS[pref] }));
    themeBtn.setAttribute('title', `外观：${THEME_LABELS[pref]}（点击切换）`);
  };
  themeBtn.addEventListener('click', () => {
    cycleTheme();
  });
  const unsubscribeTheme = onThemeChange(syncThemeBtn);
  syncThemeBtn();

  const noticeEl = options.notice
    ? el('div', { class: 'login-notice', attrs: { role: 'status' } }, icon('info', 16), el('span', { text: options.notice }))
    : null;

  const form = el(
    'form',
    { class: 'login-card', attrs: { novalidate: 'novalidate', 'aria-labelledby': 'login-title' } },
    el('span', { class: 'login-card-seal' }, sealMark()),
    el('h1', { class: 'login-title', id: 'login-title', text: '欢迎回来' }),
    el('p', { class: 'login-sub', text: '输入访问令牌，打开你的笔记本。' }),
    noticeEl,
    el('label', { class: 'field-label', for: 'login-token', text: '访问令牌' }),
    tokenField,
    errorEl,
    submitBtn,
    el(
      'p',
      { class: 'login-hint', id: 'login-hint' },
      icon('lock', 13),
      el('span', { text: '令牌只用于换取本次会话，不会保存在浏览器中。' }),
    ),
  );
  form.addEventListener('submit', (event) => void onSubmit(event));

  const hero = el(
    'section',
    { class: 'login-hero', attrs: { 'aria-label': 'inote 介绍' } },
    el(
      'div',
      { class: 'login-brand' },
      sealMark(),
      el('span', { class: 'brand-word', text: 'inote' }),
      el('span', { class: 'brand-tag', text: '笔记' }),
    ),
    el(
      'div',
      { class: 'login-hero-copy' },
      el('p', { class: 'login-eyebrow', text: '书写 · 留存 · 回望' }),
      el('p', { class: 'login-headline' }, '把想法，', el('br'), el('span', { class: 'headline-em', text: '安静地记下来' }), el('i', { class: 'headline-dot', text: '。' })),
      el('p', { class: 'login-lead' }, 'Markdown 书写，多端同步，自动备份。', el('br'), '一个只属于你的笔记本。'),
    ),
    el(
      'div',
      { class: 'login-paper', attrs: { 'aria-hidden': 'true' } },
      el(
        'div',
        { class: 'paper-sheet' },
        el('div', { class: 'paper-kicker', text: '今日 · 摘录' }),
        el('div', { class: 'paper-title', text: '慢下来，才能听见' }),
        el('div', { class: 'paper-rule' }),
        el('div', { class: 'paper-quote' }, el('span', { class: 'paper-bar' }), '写作不是把想清楚的东西记下来，而是借由写作把它想清楚。'),
        el('div', { class: 'paper-tasks' },
          el('span', { class: 'paper-task is-done' }, el('i'), '整理本周读书笔记'),
          el('span', { class: 'paper-task' }, el('i'), '写下三个还没想明白的问题'),
        ),
      ),
    ),
    el(
      'p',
      { class: 'login-hero-foot' },
      icon('lock', 13),
      el('span', { text: '内容保存在你自己的服务器上，不经过任何第三方。' }),
    ),
  );

  const panel = el(
    'section',
    { class: 'login-panel' },
    themeBtn,
    form,
  );

  const screen = el('div', { class: 'login' }, hero, panel);
  root.replaceChildren(screen);

  if (options.initialError) showError(options.initialError);
  syncSubmit();

  // Avoid stealing focus on small screens where the on-screen keyboard would cover the hero.
  if (window.innerWidth >= 720) input.focus({ preventScroll: true });

  const destroy = (): void => {
    if (destroyed) return;
    destroyed = true;
    if (lockTimer !== null) window.clearInterval(lockTimer);
    if (lockEndTimeout !== null) window.clearTimeout(lockEndTimeout);
    unsubscribeTheme();
  };

  activeLogin = { destroy };
}
