import { api } from '../lib/api';
import { el, focusableWithin, setChildren } from '../lib/dom';
import { ApiError, friendlyError } from '../lib/errors';
import {
  ellipsizeMiddle,
  formatBytes,
  formatDateTimeCN,
  formatDuration,
  formatIntervalSeconds,
  formatRelativeTime,
  formatRetention,
} from '../lib/format';
import { icon, type IconName } from '../lib/icons';
import { toast } from './toast';
import type { BackupRun, BackupsResponse } from '../lib/types';

const POLL_MS = 1000;

const TRIGGER_LABEL: Record<string, string> = {
  manual: '手动备份',
  scheduled: '定时备份',
  startup: '启动补发',
  cli: '命令行备份',
};

interface DrawerEls {
  backdrop: HTMLElement;
  drawer: HTMLElement;
  body: HTMLElement;
  closeBtn: HTMLButtonElement;
}

function statusMeta(status: string): { label: string; icon: IconName | null; tone: string } {
  if (status === 'succeeded') return { label: '成功', icon: 'check', tone: 'ok' };
  if (status === 'failed') return { label: '失败', icon: 'alert', tone: 'fail' };
  return { label: '进行中', icon: null, tone: 'running' };
}

/**
 * Slide-over panel for S3 backups. Polls a running backup every ~1s until it finishes,
 * and stops polling when the panel closes, the user logs out, or the run ends.
 */
export class BackupsPanel {
  private readonly mount: HTMLElement;
  private readonly getS3Feature: () => boolean;
  private isOpen = false;
  private epoch = 0;
  private els: DrawerEls | null = null;
  private lastFocus: HTMLElement | null = null;
  private data: BackupsResponse | null = null;
  private loading = false;
  private loadError: string | null = null;
  private starting = false;
  private pollRunId: string | null = null;
  private pollTimer: number | null = null;
  private pollFailures = 0;

  constructor(mount: HTMLElement, getS3Feature: () => boolean) {
    this.mount = mount;
    this.getS3Feature = getS3Feature;
  }

  get open(): boolean {
    return this.isOpen;
  }

  openPanel(): void {
    if (this.isOpen) return;
    this.isOpen = true;
    this.epoch += 1;
    this.lastFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    this.buildShell();
    document.body.classList.add('overlay-open');
    document.addEventListener('keydown', this.onKeydown, true);
    this.els?.closeBtn.focus({ preventScroll: true });
    void this.load(true);
  }

  close(): void {
    if (!this.isOpen) return;
    this.isOpen = false;
    this.epoch += 1;
    this.stopPolling();
    document.removeEventListener('keydown', this.onKeydown, true);
    document.body.classList.remove('overlay-open');
    this.els?.backdrop.remove();
    this.els = null;
    if (this.lastFocus && this.lastFocus.isConnected) {
      this.lastFocus.focus({ preventScroll: true });
    }
    this.lastFocus = null;
  }

  /** Called on logout / session expiry: stop polling immediately and drop state. */
  reset(): void {
    this.close();
    this.data = null;
    this.loadError = null;
    this.loading = false;
    this.starting = false;
  }

  private buildShell(): void {
    const titleId = 'backups-title';
    const body = el('div', { class: 'drawer-body', attrs: { 'data-testid': 'backups-body' } });
    const closeBtn = el('button', {
      class: 'icon-btn drawer-close',
      type: 'button',
      attrs: { 'aria-label': '关闭备份面板', 'data-focus-key': 'close' },
      on: { click: () => this.close() },
    }, icon('x', 18));

    const drawer = el(
      'aside',
      {
        class: 'drawer',
        attrs: { role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': titleId, 'data-testid': 'backups-drawer' },
      },
      el(
        'header',
        { class: 'drawer-head' },
        el('span', { class: 'drawer-head-icon', attrs: { 'aria-hidden': 'true' } }, icon('cloud', 20)),
        el(
          'div',
          { class: 'drawer-heading' },
          el('h2', { class: 'drawer-title', id: titleId, text: '备份与恢复' }),
          el('p', { class: 'drawer-sub', text: 'S3 快照 · 自动保留 · 异地安心' }),
        ),
        closeBtn,
      ),
      body,
    );
    const backdrop = el('div', {
      class: 'drawer-backdrop',
      on: {
        mousedown: (event: Event) => {
          if (event.target === backdrop) this.close();
        },
      },
    }, drawer);

    this.els = { backdrop, drawer, body, closeBtn };
    this.mount.replaceChildren(backdrop);
    this.render();
  }

  private onKeydown = (event: KeyboardEvent): void => {
    if (!this.isOpen || !this.els) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      this.close();
      return;
    }
    if (event.key !== 'Tab') return;
    const focusables = focusableWithin(this.els.drawer);
    if (focusables.length === 0) return;
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    if (event.shiftKey) {
      if (active === first || !this.els.drawer.contains(active)) {
        event.preventDefault();
        last.focus();
      }
    } else if (active === last) {
      event.preventDefault();
      first.focus();
    }
  };

  private get effectiveEnabled(): boolean {
    return Boolean(this.data?.enabled) && this.getS3Feature();
  }

  private async load(showSkeleton: boolean): Promise<void> {
    const epoch = this.epoch;
    if (showSkeleton) {
      this.loading = true;
      this.loadError = null;
      this.render();
    }
    try {
      const data = await api.getBackups(20);
      if (!this.isOpen || epoch !== this.epoch) return;
      this.data = data;
      this.loading = false;
      this.loadError = null;
      this.render();
      const running = data.items.find((run) => run.status === 'running');
      if (running) this.startPolling(running.id);
    } catch (err) {
      if (!this.isOpen || epoch !== this.epoch) return;
      this.loading = false;
      if (err instanceof ApiError && err.status === 401) return;
      this.loadError = friendlyError(err);
      this.render();
    }
  }

  private upsertRun(run: BackupRun): void {
    if (!this.data) return;
    const rest = this.data.items.filter((item) => item.id !== run.id);
    const items = [run, ...rest];
    items.sort((a, b) => Date.parse(b.started_at) - Date.parse(a.started_at));
    this.data.items = items;
  }

  private startPolling(runId: string): void {
    if (this.pollRunId === runId && this.pollTimer !== null) return;
    this.clearPollTimer();
    this.pollRunId = runId;
    this.pollFailures = 0;
    this.schedulePoll(600);
  }

  private schedulePoll(delay: number): void {
    this.clearPollTimer();
    const epoch = this.epoch;
    this.pollTimer = window.setTimeout(() => void this.pollOnce(epoch), delay);
  }

  private clearPollTimer(): void {
    if (this.pollTimer !== null) {
      window.clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private stopPolling(): void {
    this.clearPollTimer();
    this.pollRunId = null;
    this.pollFailures = 0;
  }

  private async pollOnce(epoch: number): Promise<void> {
    this.pollTimer = null;
    const runId = this.pollRunId;
    if (!this.isOpen || epoch !== this.epoch || !runId) return;
    if (document.hidden) {
      this.schedulePoll(POLL_MS);
      return;
    }
    try {
      const run = await api.getBackup(runId);
      if (!this.isOpen || epoch !== this.epoch || this.pollRunId !== runId) return;
      this.pollFailures = 0;
      this.upsertRun(run);
      if (run.status === 'running') {
        this.render();
        this.schedulePoll(POLL_MS);
        return;
      }
      this.pollRunId = null;
      this.render();
      this.announceFinished(run);
      void this.load(false);
    } catch (err) {
      if (!this.isOpen || epoch !== this.epoch || this.pollRunId !== runId) return;
      if (err instanceof ApiError && err.status === 401) return;
      if (err instanceof ApiError && err.status === 404) {
        this.pollRunId = null;
        void this.load(false);
        return;
      }
      this.pollFailures += 1;
      this.schedulePoll(Math.min(5000, POLL_MS * (1 + this.pollFailures)));
    }
  }

  private announceFinished(run: BackupRun): void {
    if (run.status === 'succeeded') {
      const cleaned = run.deleted_objects > 0 ? `，已清理 ${run.deleted_objects} 个旧备份` : '';
      toast(`备份完成，已上传 ${formatBytes(run.size_bytes)}${cleaned}。`, 'success');
    } else {
      toast(`备份失败：${run.message || '服务器未能完成上传'}`, 'error');
    }
  }

  private async triggerRun(): Promise<void> {
    if (this.starting || this.pollRunId) return;
    this.starting = true;
    this.render();
    const epoch = this.epoch;
    try {
      const { run } = await api.runBackup();
      if (!this.isOpen || epoch !== this.epoch) return;
      this.starting = false;
      this.upsertRun(run);
      this.render();
      this.startPolling(run.id);
    } catch (err) {
      if (!this.isOpen || epoch !== this.epoch) {
        this.starting = false;
        return;
      }
      this.starting = false;
      if (err instanceof ApiError && err.status === 401) return;
      if (err instanceof ApiError && err.status === 409) {
        toast('已有备份任务正在进行，正在为你查看进度。', 'info');
        this.render();
        void this.load(false);
        return;
      }
      if (err instanceof ApiError && (err.code === 'backup_disabled' || (err.status === 503 && err.code === 'backup_disabled'))) {
        if (this.data) this.data.enabled = false;
        this.render();
        toast(friendlyError(err), 'warn');
        return;
      }
      this.render();
      toast(friendlyError(err), 'error');
    }
  }

  // ---- rendering ----

  private render(): void {
    const els = this.els;
    if (!els) return;
    const active = document.activeElement;
    const focusKey = active instanceof HTMLElement && els.body.contains(active) ? active.dataset.focusKey : undefined;
    const scrollTop = els.body.scrollTop;

    const children: Node[] = [];

    if (this.loading && !this.data) {
      children.push(this.renderSkeleton());
    } else if (this.loadError && !this.data) {
      children.push(
        el(
          'div',
          { class: 'state-box state-box-error', attrs: { role: 'alert' } },
          el('span', { class: 'state-icon', attrs: { 'aria-hidden': 'true' } }, icon('alert', 22)),
          el('h3', { class: 'state-title', text: '无法读取备份信息' }),
          el('p', { class: 'state-desc', text: this.loadError }),
          el('button', {
            class: 'btn btn-secondary',
            type: 'button',
            attrs: { 'data-focus-key': 'retry-load' },
            on: { click: () => void this.load(true) },
          }, icon('refresh', 15), el('span', { text: '重试' })),
        ),
      );
    } else if (this.data) {
      children.push(...this.renderContent(this.data));
    }

    setChildren(els.body, ...children);
    els.body.scrollTop = scrollTop;

    if (focusKey) {
      const target = els.body.querySelector<HTMLElement>(`[data-focus-key="${focusKey}"]`);
      if (target && !(target as HTMLButtonElement).disabled) target.focus({ preventScroll: true });
    }
  }

  private renderSkeleton(): HTMLElement {
    return el(
      'div',
      { class: 'bk-skeleton', attrs: { 'aria-label': '正在读取备份信息', role: 'status' } },
      el('div', { class: 'sk sk-block' }),
      el('div', { class: 'sk sk-block sk-short' }),
      el('div', { class: 'sk sk-row' }),
      el('div', { class: 'sk sk-row' }),
      el('div', { class: 'sk sk-row' }),
    );
  }

  private renderContent(data: BackupsResponse): Node[] {
    const enabled = this.effectiveEnabled;
    const running = data.items.find((run) => run.status === 'running');
    const lastSuccess = data.items.find((run) => run.status === 'succeeded');
    const busy = this.starting || Boolean(this.pollRunId) || Boolean(running);
    const nodes: Node[] = [];

    // Status card
    const statusRows: Node[] = [];
    if (enabled) {
      statusRows.push(
        el('div', { class: 'bk-fact' }, el('dt', { text: '备份间隔' }), el('dd', { text: formatIntervalSeconds(data.interval_seconds) })),
        el('div', { class: 'bk-fact' }, el('dt', { text: '保留策略' }), el('dd', { text: formatRetention(data.retention) })),
        el(
          'div',
          { class: 'bk-fact' },
          el('dt', { text: '最近成功' }),
          el(
            'dd',
            {},
            lastSuccess ? formatDateTimeCN(lastSuccess.finished_at ?? lastSuccess.started_at) : '尚无成功记录',
            lastSuccess
              ? el('span', { class: 'bk-fact-sub', text: ` · ${formatRelativeTime(lastSuccess.finished_at ?? lastSuccess.started_at)}` })
              : null,
          ),
        ),
      );
    }

    nodes.push(
      el(
        'section',
        { class: `bk-status${enabled ? '' : ' is-disabled'}`, attrs: { 'aria-label': '备份状态' } },
        el(
          'div',
          { class: 'bk-status-head' },
          el('span', { class: `bk-status-icon${enabled ? '' : ' is-off'}`, attrs: { 'aria-hidden': 'true' } }, icon(enabled ? 'cloud' : 'cloud-off', 22)),
          el(
            'div',
            { class: 'bk-status-text' },
            el('h3', { class: 'bk-status-title', text: enabled ? '自动备份已开启' : '自动备份未启用' }),
            el('p', {
              class: 'bk-status-desc',
              text: enabled
                ? '笔记数据库会按间隔生成一致性快照并上传到 S3，旧快照按保留策略自动清理。'
                : 'S3 尚未配置，备份功能暂不可用。你的笔记仍正常保存在服务器上。',
            }),
          ),
        ),
        enabled ? el('dl', { class: 'bk-facts' }, ...statusRows) : this.renderDisabledCallout(),
      ),
    );

    // Action row
    let triggerLabel = '立即备份';
    if (this.pollRunId || running) triggerLabel = '备份进行中…';
    else if (this.starting) triggerLabel = '正在启动…';
    const triggerBtn = el(
      'button',
      {
        class: 'btn btn-primary bk-trigger',
        type: 'button',
        attrs: { 'data-focus-key': 'trigger', 'data-testid': 'backup-trigger', 'aria-busy': busy ? 'true' : 'false' },
        disabled: !enabled || busy,
        on: { click: () => void this.triggerRun() },
      },
      icon('cloud', 16),
      el('span', { class: 'btn-label', text: triggerLabel }),
      el('span', { class: 'btn-spinner', attrs: { 'aria-hidden': 'true' } }),
    );

    nodes.push(
      el(
        'div',
        { class: 'bk-actions' },
        triggerBtn,
        el('p', {
          class: 'bk-actions-hint',
          text: enabled
            ? busy
              ? '备份正在后台执行，完成后会自动刷新记录。'
              : '备份在后台执行，随时可以关闭此面板。'
            : '在服务器配置 S3 后即可手动或定时备份。',
        }),
      ),
    );

    // History
    const historyChildren: Node[] = [];
    if (data.items.length === 0) {
      historyChildren.push(
        el(
          'div',
          { class: 'bk-empty' },
          el('span', { class: 'bk-empty-icon', attrs: { 'aria-hidden': 'true' } }, icon('inbox', 24)),
          el('p', { class: 'bk-empty-title', text: '还没有备份记录' }),
          el('p', {
            class: 'bk-empty-desc',
            text: enabled ? '点击「立即备份」，创建第一份快照。' : '配置 S3 并完成首次备份后，记录会显示在这里。',
          }),
        ),
      );
    } else {
      historyChildren.push(el('ul', { class: 'bk-list' }, ...data.items.map((run) => this.renderRun(run))));
    }

    nodes.push(
      el(
        'section',
        { class: 'bk-history', attrs: { 'aria-label': '备份记录' } },
        el(
          'div',
          { class: 'bk-section-head' },
          el('h3', { class: 'bk-section-title', text: '备份记录' }),
          elapsedLabel(data.items.length, '条'),
        ),
        ...historyChildren,
      ),
    );

    nodes.push(
      el(
        'p',
        { class: 'bk-footnote' },
        icon('info', 14),
        el('span', { text: '如需从备份恢复，请在服务器上停止 inote 后使用命令行恢复工具完成。' }),
      ),
    );

    return nodes;
  }

  private renderDisabledCallout(): HTMLElement {
    return el(
      'div',
      { class: 'bk-callout' },
      el('p', {}, '在服务器上配置 S3 相关环境变量（存储桶、访问密钥、区域等）并重启 inote 后，自动备份与手动备份即可使用。'),
      el('p', { class: 'bk-callout-muted', text: '为安全起见，网页端不会显示任何密钥信息，也不能在网页中配置 S3。' }),
    );
  }

  private renderRun(run: BackupRun): HTMLElement {
    const meta = statusMeta(run.status);
    const badge = el(
      'span',
      { class: `bk-badge bk-badge-${meta.tone}` },
      meta.icon ? icon(meta.icon, 13) : el('span', { class: 'spinner spinner-sm', attrs: { 'aria-hidden': 'true' } }),
      el('span', { text: meta.label }),
    );

    const details: string[] = [];
    if (run.status === 'running') {
      details.push(`开始于 ${formatDateTimeCN(run.started_at)}`);
    } else {
      const duration = formatDuration(run.started_at, run.finished_at);
      if (duration) details.push(`用时 ${duration}`);
      if (run.status === 'succeeded') details.push(`大小 ${formatBytes(run.size_bytes)}`);
      details.push(formatDateTimeCN(run.finished_at ?? run.started_at));
    }

    const children: Node[] = [
      el(
        'div',
        { class: 'bk-run-top' },
        badge,
        el('span', { class: 'bk-run-trigger', text: TRIGGER_LABEL[run.trigger] ?? run.trigger }),
        el('time', {
          class: 'bk-run-when',
          text: formatRelativeTime(run.started_at),
          attrs: { datetime: run.started_at, title: formatDateTimeCN(run.started_at) },
        }),
      ),
      el('p', { class: 'bk-run-meta', text: details.join(' · ') }),
    ];

    if (run.status === 'succeeded' && run.object_key) {
      children.push(
        el(
          'p',
          { class: 'bk-run-key', attrs: { title: run.object_key } },
          icon('file', 13),
          el('code', { text: ellipsizeMiddle(run.object_key, 52) }),
        ),
      );
    }

    if (run.message) {
      children.push(el('p', { class: `bk-run-msg${run.status === 'failed' ? ' is-error' : ''}`, text: run.message }));
    }
    if (run.status === 'succeeded' && run.deleted_objects > 0) {
      children.push(el('p', { class: 'bk-run-clean', text: `已按保留策略清理 ${run.deleted_objects} 个旧备份` }));
    }

    return el('li', { class: `bk-run bk-run-${meta.tone}`, dataset: { runId: run.id, status: run.status } }, ...children);
  }
}

function elapsedLabel(count: number, unit: string): HTMLElement {
  return el('span', { class: 'bk-count', text: `${count} ${unit}` });
}
