import { api } from '../lib/api';
import { debounce, type Debounced } from '../lib/debounce';
import { el, isMacPlatform, setChildren, type Child } from '../lib/dom';
import { ApiError, friendlyError, isAbortError } from '../lib/errors';
import { cloneDraft, conflictCopyTitle, type Draft } from '../lib/draft';
import {
  displayTitle,
  formatDateTimeCN,
  formatRelativeTime,
  formatSavedStamp,
  makeSnippet,
} from '../lib/format';
import { icon, sealMark, type IconName } from '../lib/icons';
import { countWords, renderMarkdown } from '../lib/markdown';
import { FALLBACK_LIMITS, type CreateNotePayload, type Facets, type Limits, type Meta, type Note } from '../lib/types';
import { EditorSession, type ConflictInfo, type SaveState, type SessionApi } from '../state/editor-session';
import { BackupsPanel } from './backups';
import { createMarkdownEditor, type MarkdownEditorHandle } from './codemirror';
import { openDialog, type DialogHandle } from './dialog';
import { cycleTheme, getThemePref, onThemeChange, THEME_ICONS, THEME_LABELS } from './theme';
import { toast } from './toast';

type ViewMode = 'edit' | 'split' | 'preview';
type MobilePane = 'list' | 'editor';

export interface RecoveryDraft {
  note: Note;
  draft: Draft;
}

export interface WorkspaceOptions {
  initialRecovery?: RecoveryDraft | null;
  onExit: (reason: 'logout' | 'expired', recovery: RecoveryDraft | null) => void;
}

interface WorkspaceEls {
  workspace: HTMLDivElement;
  scrim: HTMLDivElement;
  sidebar: HTMLElement;
  foldersList: HTMLDivElement;
  tagsList: HTMLDivElement;
  folderCount: HTMLSpanElement;
  tagCount: HTMLSpanElement;
  navAll: HTMLButtonElement;
  navUncat: HTMLButtonElement;
  allCount: HTMLSpanElement;
  sidebarToggle: HTMLButtonElement;
  sidebarClose: HTMLButtonElement;
  backupsBtn: HTMLButtonElement;
  themeBtn: HTMLButtonElement;
  logoutBtn: HTMLButtonElement;
  searchInput: HTMLInputElement;
  searchClear: HTMLButtonElement;
  searchShortcut: HTMLElement;
  newNoteBtn: HTMLButtonElement;
  summaryLabel: HTMLSpanElement;
  summaryCount: HTMLSpanElement;
  clearFiltersBtn: HTMLButtonElement;
  noteList: HTMLDivElement;
  listFoot: HTMLDivElement;
  editorEmpty: HTMLDivElement;
  emptyNewBtn: HTMLButtonElement;
  editorShell: HTMLDivElement;
  mobileBackBtn: HTMLButtonElement;
  titleInput: HTMLInputElement;
  deleteBtn: HTMLButtonElement;
  folderInput: HTMLInputElement;
  folderDatalist: HTMLDataListElement;
  tagField: HTMLDivElement;
  tagChips: HTMLSpanElement;
  tagInput: HTMLInputElement;
  wordCount: HTMLSpanElement;
  savePill: HTMLButtonElement;
  savePillText: HTMLSpanElement;
  savePillIcon: HTMLSpanElement;
  saveLive: HTMLSpanElement;
  saveBanner: HTMLDivElement;
  bannerText: HTMLSpanElement;
  bannerAction: HTMLButtonElement;
  modeButtons: HTMLButtonElement[];
  editorBody: HTMLDivElement;
  editorMount: HTMLDivElement;
  previewPane: HTMLElement;
  previewArticle: HTMLElement;
}

const VIEW_MODE_KEY = 'inote.viewMode';
/** Split view needs ~640px per pane, so it only activates when the editor can be at least this wide. */
const SPLIT_MIN_WIDTH = 1280;
const MOBILE_MAX_WIDTH = 859;
/** Below this width the sidebar becomes an overlay drawer instead of a grid column. */
const SIDEBAR_OVERLAY_MAX_WIDTH = 1179;

const SESSION_API: SessionApi = {
  updateNote: (id, payload) => api.updateNote(id, payload),
  createNote: (payload) => api.createNote(payload),
  getNote: (id) => api.getNote(id),
};

function readInitialViewMode(): ViewMode {
  try {
    const stored = localStorage.getItem(VIEW_MODE_KEY);
    if (stored === 'edit' || stored === 'split' || stored === 'preview') return stored;
  } catch {
    // ignore storage errors
  }
  return 'edit';
}

function normalizeTagToken(raw: string): string {
  return raw.trim().replace(/^#+/, '').trim();
}

/**
 * The three-pane writing workspace: sidebar filters, note list, and the editor/preview hero.
 * Owns all list/facet fetching, note selection, editor session lifecycle, dialogs and shortcuts.
 */
export class Workspace {
  private readonly root: HTMLElement;
  private readonly opts: WorkspaceOptions;
  private els!: WorkspaceEls;
  private readonly backups: BackupsPanel;

  private meta: Meta | null = null;
  private limits: Limits = { ...FALLBACK_LIMITS };
  private facets: Facets = { folders: [], tags: [] };
  private facetsError = false;
  private facetsSeq = 0;

  private filter: { q: string; folder: string | null; tag: string | null } = { q: '', folder: null, tag: null };
  private items: Note[] = [];
  private total = 0;
  private allTotal: number | null = null;
  private listLoading = false;
  private listRefreshing = false;
  private listLoadingMore = false;
  private listError: string | null = null;
  private listSeq = 0;
  private listAbort: AbortController | null = null;

  private session: EditorSession | null = null;
  private conflictDialog: DialogHandle | null = null;
  private viewMode: ViewMode = readInitialViewMode();
  private sidebarOpen = typeof window !== 'undefined' && window.innerWidth > SIDEBAR_OVERLAY_MAX_WIDTH;
  private mobileSidebarOpen = false;
  private switching = false;
  private queuedSelect: string | null = null;
  private loggingOut = false;
  private destroyed = false;
  private exited = false;

  private editor!: MarkdownEditorHandle;
  private readonly previewDebounced: Debounced<[]>;
  private readonly searchDebounced: Debounced<[]>;
  private readonly refreshListSoon: Debounced<[]>;
  private readonly mediaMobile: MediaQueryList;
  private readonly mediaNarrow: MediaQueryList;
  private readonly mediaWide: MediaQueryList;
  private readonly teardown: Array<() => void> = [];
  private themeUnsubscribe: (() => void) | null = null;
  private initialRecovery: RecoveryDraft | null;

  constructor(root: HTMLElement, opts: WorkspaceOptions) {
    this.root = root;
    this.opts = opts;
    this.initialRecovery = opts.initialRecovery ?? null;
    this.mediaMobile = window.matchMedia(`(max-width: ${MOBILE_MAX_WIDTH}px)`);
    this.mediaNarrow = window.matchMedia(`(max-width: ${SPLIT_MIN_WIDTH - 1}px)`);
    this.mediaWide = window.matchMedia(`(min-width: ${SIDEBAR_OVERLAY_MAX_WIDTH + 1}px)`);
    this.backups = new BackupsPanel(document.getElementById('modal-root') ?? document.body, () => this.meta?.features.s3_backup !== false);

    this.previewDebounced = debounce(() => {
      if (this.session && !this.destroyed) this.renderPreview(this.session.draft.body, false);
    }, 180);
    this.searchDebounced = debounce(() => {
      if (this.destroyed) return;
      const q = this.els.searchInput.value.trim();
      if (q === this.filter.q) return;
      this.filter.q = q;
      this.reloadList();
      this.renderSidebar();
    }, 200);
    this.refreshListSoon = debounce(() => {
      if (this.destroyed) return;
      void this.fetchList({});
      void this.fetchFacets();
    }, 600);
  }

  // ---------------------------------------------------------------------------
  // Lifecycle
  // ---------------------------------------------------------------------------

  async mount(): Promise<void> {
    this.buildDom();
    this.bindEvents();
    this.renderSidebar();
    this.listLoading = true;
    this.renderList();
    this.applyViewMode();
    this.updateThemeButton();
    this.updateSaveStatus();

    const metaPromise = api
      .getMeta()
      .then((meta) => {
        if (this.destroyed) return;
        this.meta = meta;
        this.limits = { ...FALLBACK_LIMITS, ...(meta.limits ?? {}) };
        this.applyLimitsToInputs();
      })
      .catch((err: unknown) => {
        if (isAbortError(err) || this.destroyed) return;
        if (err instanceof ApiError && err.status === 401) return;
        // Non-fatal: keep fallback limits; the workspace still works.
      });

    await Promise.allSettled([metaPromise, this.fetchFacets(), this.fetchList({ reset: true })]);
    if (this.destroyed) return;

    if (this.initialRecovery) {
      const recovery = this.initialRecovery;
      this.initialRecovery = null;
      await this.tryRecover(recovery);
    } else if (!this.session && this.items.length > 0) {
      this.openEditor(this.items[0]);
    }
  }

  /** Stops timers/listeners and removes the workspace DOM. Safe to call multiple times. */
  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.listAbort?.abort();
    this.previewDebounced.cancel();
    this.searchDebounced.cancel();
    this.refreshListSoon.cancel();
    this.conflictDialog?.close();
    this.conflictDialog = null;
    this.session?.dispose();
    this.session = null;
    this.backups.reset();
    this.themeUnsubscribe?.();
    this.themeUnsubscribe = null;
    for (const off of this.teardown.splice(0)) off();
    try {
      this.editor?.destroy();
    } catch {
      // EditorView may already be torn down with the DOM.
    }
    this.els?.workspace.remove();
    document.body.classList.remove('overlay-open', 'app-ready');
  }

  /** Captures an unsaved draft (for session-expiry recovery). */
  captureRecovery(): RecoveryDraft | null {
    const session = this.session;
    if (!session) return null;
    if (!session.dirty && !session.saving && !session.conflict) return null;
    return { note: session.note, draft: cloneDraft(session.draft) };
  }

  private exit(reason: 'logout' | 'expired', recovery: RecoveryDraft | null): void {
    if (this.exited) return;
    this.exited = true;
    this.opts.onExit(reason, recovery);
  }

  // ---------------------------------------------------------------------------
  // DOM construction
  // ---------------------------------------------------------------------------

  private buildDom(): void {
    const modKey = isMacPlatform() ? '⌘' : 'Ctrl+';

    // ---- Sidebar ----
    const navAllCount = el('span', { class: 'nav-count' });
    const navAll = el(
      'button',
      { class: 'nav-row', type: 'button', dataset: { nav: 'all' } },
      icon('notes', 17),
      el('span', { class: 'nav-label', text: '全部笔记' }),
      navAllCount,
    );
    const navUncat = el(
      'button',
      { class: 'nav-row', type: 'button', dataset: { nav: 'uncategorized' } },
      icon('inbox', 17),
      el('span', { class: 'nav-label', text: '未分类' }),
    );

    const folderCount = el('span', { class: 'side-heading-count' });
    const foldersList = el('div', { class: 'side-list' });
    const tagCount = el('span', { class: 'side-heading-count' });
    const tagsList = el('div', { class: 'side-list' });

    const sidebarClose = el(
      'button',
      { class: 'icon-btn sidebar-close', type: 'button', attrs: { 'aria-label': '收起侧边栏', title: '收起侧边栏' } },
      icon('chevron-left', 18),
    );

    const backupsBtn = el(
      'button',
      { class: 'side-foot-btn', type: 'button', dataset: { action: 'backups' }, attrs: { 'data-testid': 'open-backups' } },
      icon('cloud', 17),
      el('span', { class: 'side-foot-label', text: '云端备份' }),
    );
    const themeBtn = el('button', { class: 'side-foot-btn', type: 'button', attrs: { 'aria-label': '切换外观' } });
    const logoutBtn = el(
      'button',
      { class: 'side-foot-btn side-foot-danger', type: 'button', attrs: { 'data-testid': 'logout' } },
      icon('logout', 17),
      el('span', { class: 'side-foot-label', text: '退出登录' }),
    );

    const sidebar = el(
      'aside',
      { class: 'sidebar', attrs: { 'aria-label': '侧边栏' } },
      el(
        'header',
        { class: 'brand' },
        sealMark(),
        el('div', { class: 'brand-text' }, el('span', { class: 'brand-word', text: 'inote' }), el('span', { class: 'brand-tag', text: '笔记' })),
        sidebarClose,
      ),
      el('nav', { class: 'side-nav', attrs: { 'aria-label': '笔记筛选' } }, navAll, navUncat),
      el(
        'div',
        { class: 'side-scroll' },
        el(
          'section',
          { class: 'side-section', attrs: { 'aria-label': '文件夹' } },
          el('h3', { class: 'side-heading' }, el('span', { text: '文件夹' }), folderCount),
          foldersList,
        ),
        el(
          'section',
          { class: 'side-section', attrs: { 'aria-label': '标签' } },
          el('h3', { class: 'side-heading' }, el('span', { text: '标签' }), tagCount),
          tagsList,
        ),
      ),
      el('footer', { class: 'side-foot' }, backupsBtn, themeBtn, logoutBtn),
    );

    const scrim = el('div', { class: 'scrim', attrs: { 'aria-hidden': 'true' } });

    // ---- List pane ----
    const searchInput = el('input', {
      class: 'search-input',
      type: 'text',
      placeholder: '搜索标题与正文…',
      attrs: {
        'aria-label': '搜索笔记',
        autocomplete: 'off',
        autocorrect: 'off',
        autocapitalize: 'off',
        spellcheck: 'false',
        enterkeyhint: 'search',
        'data-testid': 'search-input',
      },
    });
    const searchClear = el(
      'button',
      { class: 'icon-btn search-clear', type: 'button', attrs: { 'aria-label': '清除搜索', hidden: true } },
      icon('x', 14),
    );
    const searchShortcut = el('kbd', { class: 'search-kbd', text: `${modKey}K`, attrs: { 'aria-hidden': 'true' } });
    const searchBox = el(
      'div',
      { class: 'search-box', attrs: { role: 'search' } },
      el('span', { class: 'search-icon', attrs: { 'aria-hidden': 'true' } }, icon('search', 16)),
      searchInput,
      searchClear,
      searchShortcut,
    );

    const sidebarToggle = el(
      'button',
      { class: 'icon-btn sidebar-toggle', type: 'button', attrs: { 'aria-label': '显示或隐藏侧边栏', title: '显示或隐藏侧边栏', 'aria-expanded': 'true' } },
      icon('panel-left', 18),
    );

    const summaryLabel = el('span', { class: 'summary-label', text: '全部笔记' });
    const summaryCount = el('span', { class: 'summary-count' });
    const clearFiltersBtn = el(
      'button',
      { class: 'icon-btn clear-filters', type: 'button', attrs: { 'aria-label': '清除搜索与筛选', title: '清除搜索与筛选', hidden: true } },
      icon('x', 13),
    );
    const newNoteBtn = el(
      'button',
      { class: 'btn btn-primary btn-new', type: 'button', attrs: { title: `新建笔记（${modKey}N）`, 'data-testid': 'new-note' } },
      icon('plus', 15),
      el('span', { class: 'btn-label', text: '新建' }),
    );

    const noteList = el('div', { class: 'note-list', attrs: { 'data-testid': 'note-list' } });
    const listFoot = el('div', { class: 'list-foot' });

    const listPane = el(
      'section',
      { class: 'list-pane', attrs: { 'aria-label': '笔记列表' } },
      el(
        'header',
        { class: 'list-head' },
        el('div', { class: 'list-head-row' }, sidebarToggle, searchBox),
        el(
          'div',
          { class: 'list-head-row list-head-sub' },
          el('div', { class: 'list-summary', attrs: { 'aria-live': 'polite' } }, summaryLabel, summaryCount, clearFiltersBtn),
          newNoteBtn,
        ),
      ),
      noteList,
      listFoot,
    );

    // ---- Editor pane ----
    const emptyNewBtn = el(
      'button',
      { class: 'btn btn-primary btn-lg', type: 'button' },
      icon('plus', 16),
      el('span', { class: 'btn-label', text: '新建笔记' }),
    );
    const editorEmpty = el(
      'div',
      { class: 'editor-empty' },
      el('div', { class: 'editor-empty-inner' },
        sealMark('seal-ghost'),
        el('h2', { class: 'empty-title', text: '从左侧选择一篇笔记' }),
        el('p', { class: 'empty-desc', text: '或者，现在就开始写一篇新的。' }),
        emptyNewBtn,
        el('p', { class: 'empty-keys' }, el('kbd', { text: `${modKey}N` }), ' 新建 ', el('span', { class: 'empty-dot', text: '·' }), ' ', el('kbd', { text: `${modKey}S` }), ' 保存 ', el('span', { class: 'empty-dot', text: '·' }), ' ', el('kbd', { text: `${modKey}K` }), ' 搜索'),
      ),
    );

    const mobileBackBtn = el(
      'button',
      { class: 'icon-btn mobile-back', type: 'button', attrs: { 'aria-label': '返回笔记列表', title: '返回列表' } },
      icon('arrow-left', 18),
    );
    const titleInput = el('input', {
      class: 'title-input',
      type: 'text',
      placeholder: '未命名笔记',
      attrs: {
        'aria-label': '笔记标题',
        autocomplete: 'off',
        autocorrect: 'off',
        autocapitalize: 'off',
        spellcheck: 'false',
        'data-testid': 'title-input',
      },
    });
    const deleteBtn = el(
      'button',
      { class: 'icon-btn editor-delete', type: 'button', attrs: { 'aria-label': '删除笔记', title: '删除这篇笔记', 'data-testid': 'delete-note' } },
      icon('trash', 17),
    );

    const modeDefs: Array<{ mode: ViewMode; label: string; icon: IconName }> = [
      { mode: 'edit', label: '编辑', icon: 'pen' },
      { mode: 'split', label: '分栏', icon: 'columns' },
      { mode: 'preview', label: '预览', icon: 'book-open' },
    ];
    const modeButtons = modeDefs.map((def) =>
      el(
        'button',
        {
          class: 'seg-btn',
          type: 'button',
          dataset: { mode: def.mode },
          attrs: { 'aria-label': `切换到${def.label}模式`, title: `${def.label}模式`, 'aria-pressed': 'false', 'data-testid': `mode-${def.mode}` },
        },
        icon(def.icon, 15),
        el('span', { class: 'seg-label', text: def.label }),
      ),
    );
    const segmented = el('div', { class: 'segmented', attrs: { role: 'group', 'aria-label': '视图模式' } }, ...modeButtons);

    const folderInput = el('input', {
      class: 'folder-input',
      type: 'text',
      placeholder: '未分类',
      attrs: {
        'aria-label': '文件夹（留空表示未分类）',
        list: 'folder-options',
        autocomplete: 'off',
        autocorrect: 'off',
        autocapitalize: 'off',
        spellcheck: 'false',
        'data-testid': 'folder-input',
      },
    });
    const folderDatalist = el('datalist', { id: 'folder-options' });
    const folderField = el(
      'label',
      { class: 'meta-field folder-field', attrs: { title: '文件夹（例如 work/项目A，留空为未分类）' } },
      el('span', { class: 'meta-icon', attrs: { 'aria-hidden': 'true' } }, icon('folder', 15)),
      folderInput,
      folderDatalist,
    );

    const tagChips = el('span', { class: 'tag-chips' });
    const tagInput = el('input', {
      class: 'tag-input',
      type: 'text',
      placeholder: '添加标签…',
      attrs: {
        'aria-label': '添加标签，按回车确认',
        autocomplete: 'off',
        autocorrect: 'off',
        autocapitalize: 'off',
        spellcheck: 'false',
        'data-testid': 'tag-input',
      },
    });
    const tagField = el(
      'div',
      { class: 'meta-field tags-field', attrs: { 'data-testid': 'tag-field' } },
      el('span', { class: 'meta-icon', attrs: { 'aria-hidden': 'true' } }, icon('hash', 15)),
      tagChips,
      tagInput,
    );

    const wordCount = el('span', { class: 'word-count', attrs: { 'aria-hidden': 'true' } });
    const savePillIcon = el('span', { class: 'save-pill-icon', attrs: { 'aria-hidden': 'true' } });
    const savePillText = el('span', { class: 'save-pill-text', text: '已保存' });
    const savePill = el(
      'button',
      { class: 'save-pill', type: 'button', attrs: { 'data-testid': 'save-status', title: '保存状态' } },
      savePillIcon,
      savePillText,
    );
    const saveLive = el('span', { class: 'sr-only', attrs: { 'aria-live': 'polite' } });

    const bannerText = el('span', { class: 'save-banner-text' });
    const bannerAction = el('button', { class: 'btn btn-sm save-banner-action', type: 'button' });
    const saveBanner = el(
      'div',
      { class: 'save-banner', attrs: { role: 'status', hidden: true, 'data-testid': 'save-banner' } },
      el('span', { class: 'save-banner-icon', attrs: { 'aria-hidden': 'true' } }, icon('alert', 15)),
      bannerText,
      bannerAction,
    );

    const editorBody = el('div', { class: 'editor-body', dataset: { view: 'edit' } });
    const editorMount = el('div', { class: 'editor-mount' });
    const previewArticle = el('article', { class: 'prose', attrs: { 'aria-label': 'Markdown 预览' } });
    const previewPane = el(
      'section',
      { class: 'editor-pane-preview', dataset: { pane: 'preview' }, attrs: { 'aria-label': '预览' } },
      previewArticle,
    );
    editorBody.appendChild(
      el('section', { class: 'editor-pane-source', dataset: { pane: 'source' }, attrs: { 'aria-label': 'Markdown 编辑' } }, editorMount),
    );
    editorBody.appendChild(previewPane);

    const editorShell = el(
      'div',
      { class: 'editor-shell', attrs: { hidden: true, 'data-testid': 'editor-shell' } },
      el(
        'header',
        { class: 'editor-head' },
        el('div', { class: 'editor-head-row editor-head-top' }, mobileBackBtn, titleInput, segmented, deleteBtn),
        el(
          'div',
          { class: 'editor-head-row editor-head-meta' },
          folderField,
          tagField,
          wordCount,
          savePill,
          saveLive,
        ),
        saveBanner,
      ),
      editorBody,
    );

    const editorPane = el('main', { class: 'editor-pane', attrs: { 'aria-label': '笔记' } }, editorEmpty, editorShell);

    const workspace = el(
      'div',
      {
        class: 'workspace',
        dataset: { sidebar: this.sidebarOpen ? 'open' : 'closed', mobileSidebar: 'closed', mobilePane: 'list' },
      },
      scrim,
      sidebar,
      listPane,
      editorPane,
    );

    this.els = {
      workspace,
      scrim,
      sidebar,
      foldersList,
      tagsList,
      folderCount,
      tagCount,
      navAll,
      navUncat,
      allCount: navAllCount,
      sidebarToggle,
      sidebarClose,
      backupsBtn,
      themeBtn,
      logoutBtn,
      searchInput,
      searchClear,
      searchShortcut,
      newNoteBtn,
      summaryLabel,
      summaryCount,
      clearFiltersBtn,
      noteList,
      listFoot,
      editorEmpty,
      emptyNewBtn,
      editorShell,
      mobileBackBtn,
      titleInput,
      deleteBtn,
      folderInput,
      folderDatalist,
      tagField,
      tagChips,
      tagInput,
      wordCount,
      savePill,
      savePillText,
      savePillIcon,
      saveLive,
      saveBanner,
      bannerText,
      bannerAction,
      modeButtons,
      editorBody,
      editorMount,
      previewPane,
      previewArticle,
    };

    this.root.replaceChildren(workspace);
    this.applyLimitsToInputs();
    this.els.sidebarToggle.setAttribute('aria-expanded', this.sidebarOpen ? 'true' : 'false');

    this.editor = createMarkdownEditor(editorMount, {
      onDocChange: (text) => {
        if (!this.session || this.destroyed) return;
        this.session.edit({ body: text });
      },
    });
  }

  private applyLimitsToInputs(): void {
    if (!this.els) return;
    const limits = this.limits;
    this.els.titleInput.maxLength = limits.title_chars;
    this.els.folderInput.maxLength = limits.folder_chars;
    this.els.tagInput.maxLength = limits.tag_chars + 16; // room for leading '#' characters
  }

  // ---------------------------------------------------------------------------
  // Event wiring
  // ---------------------------------------------------------------------------

  private addListener<K extends keyof WindowEventMap>(
    target: Window,
    type: K,
    listener: (ev: WindowEventMap[K]) => void,
    options?: boolean | AddEventListenerOptions,
  ): void {
    target.addEventListener(type, listener, options);
    this.teardown.push(() => target.removeEventListener(type, listener, options));
  }

  private addMediaListener(media: MediaQueryList, handler: () => void): void {
    if (typeof media.addEventListener === 'function') {
      media.addEventListener('change', handler);
      this.teardown.push(() => media.removeEventListener('change', handler));
    } else if (typeof media.addListener === 'function') {
      media.addListener(handler);
      this.teardown.push(() => media.removeListener(handler));
    }
  }

  private bindEvents(): void {
    const e = this.els;

    // Search
    e.searchInput.addEventListener('input', () => {
      this.syncSearchClear();
      this.searchDebounced();
    });
    e.searchClear.addEventListener('click', () => this.clearSearch());
    e.searchInput.addEventListener('keydown', (event) => {
      if (event.key === 'Escape') {
        if (e.searchInput.value !== '') {
          event.preventDefault();
          this.clearSearch();
        } else {
          e.searchInput.blur();
        }
      }
    });
    e.clearFiltersBtn.addEventListener('click', () => this.clearAllFilters());

    // Sidebar clicks (delegated)
    e.sidebar.addEventListener('click', (event) => {
      const target = event.target as HTMLElement;
      const nav = target.closest<HTMLElement>('[data-nav]');
      if (nav) {
        const kind = nav.dataset.nav;
        if (kind === 'all') this.setFilter({ folder: null, tag: null });
        else if (kind === 'uncategorized') this.setFilter({ folder: '', tag: null });
        return;
      }
      const folderBtn = target.closest<HTMLElement>('[data-folder]');
      if (folderBtn) {
        const name = folderBtn.dataset.folder ?? '';
        if (this.filter.folder === name && this.filter.tag === null) this.setFilter({ folder: null });
        else this.setFilter({ folder: name, tag: null });
        return;
      }
      const tagBtn = target.closest<HTMLElement>('[data-tag]');
      if (tagBtn) {
        const name = tagBtn.dataset.tag ?? '';
        if (this.filter.tag === name && this.filter.folder === null) this.setFilter({ tag: null });
        else this.setFilter({ tag: name, folder: null });
        return;
      }
      if (target.closest('[data-side-action="retry-facets"]')) {
        void this.fetchFacets();
      }
    });
    e.scrim.addEventListener('click', () => this.closeOverlaySidebar(true));
    e.sidebarToggle.addEventListener('click', () => this.toggleSidebar());
    e.sidebarClose.addEventListener('click', () => {
      if (this.isMobile()) this.closeMobileSidebar(true);
      else if (this.isSidebarOverlay()) this.setSidebarOpen(false);
      else this.setSidebarOpen(false);
    });

    // List pane
    e.newNoteBtn.addEventListener('click', () => void this.createNote());
    e.emptyNewBtn.addEventListener('click', () => void this.createNote());
    e.noteList.addEventListener('click', (event) => {
      const target = event.target as HTMLElement;
      const actionEl = target.closest<HTMLElement>('[data-list-action]');
      if (actionEl) {
        const action = actionEl.dataset.listAction;
        if (action === 'retry-list') void this.fetchList({ reset: this.items.length === 0 });
        else if (action === 'load-more') void this.loadMore();
        else if (action === 'clear-filters') this.clearAllFilters();
        else if (action === 'new-note') void this.createNote();
        return;
      }
      const item = target.closest<HTMLElement>('[data-note-id]');
      if (item?.dataset.noteId) {
        void this.selectNote(item.dataset.noteId);
        this.closeOverlaySidebar();
      }
    });
    e.listFoot.addEventListener('click', (event) => {
      const target = event.target as HTMLElement;
      if (target.closest('[data-list-action="load-more"]')) void this.loadMore();
    });

    // Editor inputs
    e.titleInput.addEventListener('input', () => {
      this.session?.edit({ title: e.titleInput.value });
    });
    e.titleInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' && !event.isComposing) {
        event.preventDefault();
        this.editor.focus(this.editor.getDoc().length === 0 ? 'start' : 'end');
      }
    });
    e.folderInput.addEventListener('input', () => {
      this.session?.edit({ folder: e.folderInput.value });
    });
    e.folderInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter' && !event.isComposing) {
        event.preventDefault();
        e.folderInput.blur();
      }
    });

    e.tagChips.addEventListener('click', (event) => {
      const btn = (event.target as HTMLElement).closest<HTMLElement>('[data-remove-tag]');
      if (!btn || !this.session) return;
      const index = Number(btn.dataset.removeTag);
      const tags = this.session.draft.tags;
      if (!Number.isInteger(index) || index < 0 || index >= tags.length) return;
      const next = tags.filter((_, i) => i !== index);
      this.session.edit({ tags: next });
      this.renderTagChips();
      e.tagInput.focus();
    });
    e.tagField.addEventListener('mousedown', (event) => {
      const target = event.target as HTMLElement;
      if (target.closest('button')) return;
      if (target !== e.tagInput) {
        event.preventDefault();
        e.tagInput.focus();
      }
    });
    e.tagInput.addEventListener('keydown', (event) => {
      if (event.isComposing || event.keyCode === 229) return;
      if (event.key === 'Enter' || event.key === ',' || event.key === '，') {
        event.preventDefault();
        this.commitTagInput(true);
      } else if (event.key === 'Backspace' && e.tagInput.value === '') {
        const session = this.session;
        if (session && session.draft.tags.length > 0) {
          event.preventDefault();
          session.edit({ tags: session.draft.tags.slice(0, -1) });
          this.renderTagChips();
        }
      } else if (event.key === 'Escape') {
        e.tagInput.value = '';
        e.tagInput.blur();
      }
    });
    e.tagInput.addEventListener('paste', (event) => {
      const text = event.clipboardData?.getData('text') ?? '';
      if (!/[,，\n\r]/.test(text)) return;
      event.preventDefault();
      for (const part of text.split(/[,，\n\r]+/)) {
        if (part.trim() === '') continue;
        this.addTagToken(part, true);
      }
      this.renderTagChips();
    });
    e.tagInput.addEventListener('blur', () => {
      this.commitTagInput(true);
    });

    // Save status / banner
    e.savePill.addEventListener('click', () => {
      const session = this.session;
      if (!session) return;
      if (session.conflict) this.openConflictDialog();
      else if (session.state === 'error' || session.dirty) void this.saveNow();
    });
    e.bannerAction.addEventListener('click', () => {
      const session = this.session;
      if (!session) return;
      if (session.conflict) this.openConflictDialog();
      else void this.saveNow();
    });

    // Editor toolbar
    e.deleteBtn.addEventListener('click', () => void this.confirmDelete());
    for (const btn of e.modeButtons) {
      btn.addEventListener('click', () => {
        const mode = btn.dataset.mode as ViewMode | undefined;
        if (mode === 'edit' || mode === 'split' || mode === 'preview') this.setViewMode(mode);
      });
    }
    e.mobileBackBtn.addEventListener('click', () => this.setMobilePane('list'));

    // Sidebar footer
    e.backupsBtn.addEventListener('click', () => {
      this.closeOverlaySidebar();
      this.backups.openPanel();
    });
    e.themeBtn.addEventListener('click', () => {
      cycleTheme();
    });
    e.logoutBtn.addEventListener('click', () => void this.handleLogout());

    // Global shortcuts
    this.addListener(window, 'keydown', (event) => this.onGlobalKeydown(event), true);
    this.addListener(window, 'beforeunload', (event) => {
      const session = this.session;
      if (session && (session.dirty || session.saving)) {
        event.preventDefault();
        event.returnValue = '';
      }
    });
    this.addListener(window, 'online', () => {
      const session = this.session;
      if (session) session.notifyOnline();
      if (this.listError && this.items.length === 0) void this.fetchList({ reset: true });
    });
    this.addMediaListener(this.mediaNarrow, () => this.applyViewMode());
    this.addMediaListener(this.mediaWide, () => {
      this.closeMobileSidebar();
      this.setSidebarOpen(this.mediaWide.matches);
      if (this.session) requestAnimationFrame(() => this.editor.requestMeasure());
    });
    this.addMediaListener(this.mediaMobile, () => {
      if (!this.isMobile()) {
        this.closeMobileSidebar();
        if (this.session) requestAnimationFrame(() => this.editor.requestMeasure());
      }
    });

    this.themeUnsubscribe = onThemeChange(() => this.updateThemeButton());
  }

  private onGlobalKeydown(event: KeyboardEvent): void {
    if (this.destroyed) return;
    const mod = event.metaKey || event.ctrlKey;
    const anyOverlay = Boolean(document.querySelector('.dialog-backdrop')) || this.backups.open;
    if (mod && !event.altKey) {
      const key = event.key.toLowerCase();
      if (key === 's') {
        event.preventDefault();
        if (!anyOverlay) void this.saveNow();
        return;
      }
      if (key === 'n' && !event.shiftKey) {
        if (anyOverlay || this.switching || this.loggingOut) return;
        event.preventDefault();
        void this.createNote();
        return;
      }
      if (key === 'k' && !event.shiftKey) {
        if (anyOverlay) return;
        event.preventDefault();
        this.focusSearch();
        return;
      }
    }
    if (event.key === 'Escape' && !anyOverlay) {
      if (this.mobileSidebarOpen || (this.sidebarOpen && this.isSidebarOverlay())) {
        event.preventDefault();
        this.closeOverlaySidebar(true);
      }
    }
  }

  private focusSearch(): void {
    this.closeOverlaySidebar();
    if (this.isMobile()) this.setMobilePane('list');
    this.els.searchInput.focus();
    this.els.searchInput.select();
  }

  // ---------------------------------------------------------------------------
  // Layout helpers
  // ---------------------------------------------------------------------------

  private isMobile(): boolean {
    return this.mediaMobile.matches;
  }

  /** 860–1179px: the sidebar floats above the list pane when open. */
  private isSidebarOverlay(): boolean {
    return !this.isMobile() && !this.mediaWide.matches;
  }

  private setSidebarOpen(open: boolean): void {
    this.sidebarOpen = open;
    this.els.workspace.dataset.sidebar = open ? 'open' : 'closed';
    this.els.sidebarToggle.setAttribute('aria-expanded', open ? 'true' : 'false');
  }

  private closeMobileSidebar(restoreFocus?: boolean): void {
    if (!this.mobileSidebarOpen) return;
    this.mobileSidebarOpen = false;
    this.els.workspace.dataset.mobileSidebar = 'closed';
    if (restoreFocus) this.els.sidebarToggle.focus({ preventScroll: true });
  }

  private closeOverlaySidebar(restoreFocus = false): void {
    if (this.mobileSidebarOpen) {
      this.closeMobileSidebar(restoreFocus);
      return;
    }
    if (this.isSidebarOverlay() && this.sidebarOpen) {
      this.setSidebarOpen(false);
      if (restoreFocus) this.els.sidebarToggle.focus({ preventScroll: true });
      if (this.session) requestAnimationFrame(() => this.editor.requestMeasure());
    }
  }

  private setMobilePane(pane: MobilePane): void {
    this.els.workspace.dataset.mobilePane = pane;
    if (pane === 'editor' && this.session) {
      requestAnimationFrame(() => this.editor.requestMeasure());
    }
  }

  private setMobileSidebar(open: boolean): void {
    this.mobileSidebarOpen = open;
    this.els.workspace.dataset.mobileSidebar = open ? 'open' : 'closed';
    if (open) this.els.sidebarClose.focus({ preventScroll: true });
  }

  private toggleSidebar(): void {
    if (this.isMobile()) {
      if (this.mobileSidebarOpen) this.closeMobileSidebar(true);
      else this.setMobileSidebar(true);
      return;
    }
    this.closeMobileSidebar();
    this.setSidebarOpen(!this.sidebarOpen);
    if (this.session) requestAnimationFrame(() => this.editor.requestMeasure());
  }

  private setViewMode(mode: ViewMode): void {
    this.viewMode = mode;
    try {
      localStorage.setItem(VIEW_MODE_KEY, mode);
    } catch {
      // ignore storage errors
    }
    this.applyViewMode();
  }

  private applyViewMode(): void {
    const narrow = this.mediaNarrow.matches;
    const effective: ViewMode = this.viewMode === 'split' && narrow ? 'edit' : this.viewMode;
    this.els.editorBody.dataset.view = effective;
    for (const btn of this.els.modeButtons) {
      const mode = btn.dataset.mode as ViewMode;
      const pressed = mode === effective;
      btn.classList.toggle('is-active', pressed);
      btn.setAttribute('aria-pressed', pressed ? 'true' : 'false');
      if (mode === 'split') btn.hidden = narrow;
    }
    if (this.session) {
      if (effective !== 'edit') this.renderPreview(this.session.draft.body, false);
      requestAnimationFrame(() => this.editor.requestMeasure());
    }
  }

  private updateThemeButton(): void {
    const pref = getThemePref();
    setChildren(
      this.els.themeBtn,
      icon(THEME_ICONS[pref], 17),
      el('span', { class: 'side-foot-label', text: `外观 · ${THEME_LABELS[pref]}` }),
    );
    this.els.themeBtn.setAttribute('title', `当前：${THEME_LABELS[pref]}（点击切换）`);
    this.els.themeBtn.setAttribute('aria-label', `切换外观，当前为${THEME_LABELS[pref]}`);
  }

  // ---------------------------------------------------------------------------
  // Filtering, list & facets
  // ---------------------------------------------------------------------------

  private setFilter(patch: Partial<{ q: string; folder: string | null; tag: string | null }>): void {
    this.filter = { ...this.filter, ...patch };
    if (patch.q !== undefined) {
      this.els.searchInput.value = patch.q;
      this.syncSearchClear();
    }
    this.closeOverlaySidebar();
    if (this.isMobile()) this.setMobilePane('list');
    this.reloadList();
    this.renderSidebar();
  }

  private clearSearch(): void {
    this.els.searchInput.value = '';
    this.syncSearchClear();
    this.searchDebounced.cancel();
    if (this.filter.q !== '') {
      this.filter.q = '';
      this.reloadList();
      this.renderSidebar();
    }
    this.els.searchInput.focus();
  }

  private clearAllFilters(): void {
    this.els.searchInput.value = '';
    this.syncSearchClear();
    this.searchDebounced.cancel();
    this.filter = { q: '', folder: null, tag: null };
    this.closeOverlaySidebar();
    if (this.isMobile()) this.setMobilePane('list');
    this.reloadList();
    this.renderSidebar();
  }

  private syncSearchClear(): void {
    const hasValue = this.els.searchInput.value !== '';
    this.els.searchClear.hidden = !hasValue;
    this.els.searchShortcut.hidden = hasValue;
  }

  private reloadList(): void {
    this.items = [];
    this.total = 0;
    this.listError = null;
    this.listLoadingMore = false;
    this.els.noteList.scrollTop = 0;
    void this.fetchList({ reset: true });
  }

  private async loadMore(): Promise<void> {
    if (this.listLoading || this.listLoadingMore || this.listRefreshing) return;
    if (this.items.length >= this.total) return;
    await this.fetchList({ append: true });
  }

  private async fetchList(opts: { reset?: boolean; append?: boolean } = {}): Promise<void> {
    if (this.destroyed) return;
    const seq = ++this.listSeq;
    this.listAbort?.abort();
    const controller = new AbortController();
    this.listAbort = controller;

    if (opts.append) {
      this.listLoadingMore = true;
    } else if (opts.reset) {
      this.listLoading = true;
      this.listRefreshing = false;
      this.listError = null;
    } else {
      this.listRefreshing = true;
      this.listError = null;
      if (this.items.length === 0) this.listLoading = true;
    }
    this.renderList({ animate: opts.reset === true });

    const maxLimit = Math.max(1, this.limits.list_limit_max);
    const limit = opts.append ? Math.min(50, maxLimit) : Math.min(maxLimit, Math.max(50, opts.reset ? 50 : this.items.length || 50));
    const offset = opts.append ? this.items.length : 0;

    try {
      const res = await api.listNotes(
        { q: this.filter.q, folder: this.filter.folder, tag: this.filter.tag, limit, offset },
        controller.signal,
      );
      if (seq !== this.listSeq || this.destroyed) return;
      if (opts.append) {
        const seen = new Set(this.items.map((note) => note.id));
        this.items = [...this.items, ...res.items.filter((note) => !seen.has(note.id))];
      } else {
        this.items = res.items;
      }
      this.total = res.total;
      this.listLoading = false;
      this.listRefreshing = false;
      this.listLoadingMore = false;
      this.listError = null;
      if (this.filter.q === '' && this.filter.folder === null && this.filter.tag === null) {
        this.allTotal = res.total;
      }
      this.renderList({ animate: opts.reset === true });
      this.renderSidebar();
      this.updateListSelection();
    } catch (err) {
      if (isAbortError(err)) return;
      if (seq !== this.listSeq || this.destroyed) return;
      if (err instanceof ApiError && err.status === 401) return;
      this.listLoading = false;
      this.listRefreshing = false;
      this.listLoadingMore = false;
      this.listError = friendlyError(err);
      this.renderList();
    }
  }

  private async fetchFacets(): Promise<void> {
    if (this.destroyed) return;
    const seq = ++this.facetsSeq;
    try {
      const facets = await api.getFacets();
      if (seq !== this.facetsSeq || this.destroyed) return;
      this.facets = { folders: facets.folders ?? [], tags: facets.tags ?? [] };
      this.facetsError = false;
      this.renderSidebar();
    } catch (err) {
      if (isAbortError(err) || this.destroyed) return;
      if (err instanceof ApiError && err.status === 401) return;
      if (seq !== this.facetsSeq) return;
      this.facetsError = true;
      this.renderSidebar();
    }
  }

  private renderSidebar(): void {
    const e = this.els;
    if (!e) return;

    const activeAll = this.filter.folder === null && this.filter.tag === null;
    const activeUncat = this.filter.folder === '' && this.filter.tag === null;
    e.navAll.classList.toggle('is-active', activeAll);
    e.navAll.setAttribute('aria-current', activeAll ? 'true' : 'false');
    e.navUncat.classList.toggle('is-active', activeUncat);
    e.navUncat.setAttribute('aria-current', activeUncat ? 'true' : 'false');
    if (this.allTotal !== null) {
      e.allCount.textContent = String(this.allTotal);
      e.allCount.hidden = false;
    } else {
      e.allCount.hidden = true;
    }

    e.folderCount.textContent = this.facets.folders.length > 0 ? String(this.facets.folders.length) : '';
    e.tagCount.textContent = this.facets.tags.length > 0 ? String(this.facets.tags.length) : '';

    // Folders
    if (this.facets.folders.length === 0) {
      e.foldersList.replaceChildren(el('p', { class: 'side-empty', text: '还没有文件夹。在笔记里填写文件夹路径即可归类。' }));
    } else {
      const rows = this.facets.folders.map((folder) => {
        const active = this.filter.folder === folder.name && this.filter.tag === null;
        const slash = folder.name.lastIndexOf('/');
        const labelChildren: Child[] = [];
        if (slash > 0) {
          labelChildren.push(el('span', { class: 'folder-parent', text: `${folder.name.slice(0, slash + 1)}` }));
          labelChildren.push(el('span', { class: 'folder-leaf', text: folder.name.slice(slash + 1) }));
        } else {
          labelChildren.push(el('span', { class: 'folder-leaf', text: folder.name }));
        }
        return el(
          'button',
          {
            class: `side-row${active ? ' is-active' : ''}`,
            type: 'button',
            dataset: { folder: folder.name },
            attrs: { 'aria-current': active ? 'true' : 'false', title: folder.name },
          },
          el('span', { class: 'side-row-icon', attrs: { 'aria-hidden': 'true' } }, icon('folder', 15)),
          el('span', { class: 'side-row-label folder-path' }, ...labelChildren),
          el('span', { class: 'side-row-count', text: String(folder.count) }),
        );
      });
      e.foldersList.replaceChildren(...rows);
    }

    // Tags
    if (this.facets.tags.length === 0) {
      e.tagsList.replaceChildren(el('p', { class: 'side-empty', text: '还没有标签。在笔记里为它加上标签吧。' }));
    } else {
      const rows = this.facets.tags.map((tag) => {
        const active = this.filter.tag === tag.name && this.filter.folder === null;
        return el(
          'button',
          {
            class: `side-row${active ? ' is-active' : ''}`,
            type: 'button',
            dataset: { tag: tag.name },
            attrs: { 'aria-current': active ? 'true' : 'false', title: `#${tag.name}` },
          },
          el('span', { class: 'side-row-icon', attrs: { 'aria-hidden': 'true' } }, icon('hash', 14)),
          el('span', { class: 'side-row-label', text: tag.name }),
          el('span', { class: 'side-row-count', text: String(tag.count) }),
        );
      });
      if (this.facetsError) {
        rows.push(
          el(
            'button',
            { class: 'side-retry', type: 'button', dataset: { sideAction: 'retry-facets' } },
            icon('refresh', 13),
            el('span', { text: '筛选信息更新失败，点击重试' }),
          ),
        );
      }
      e.tagsList.replaceChildren(...rows);
    }

    // Folder suggestions for the editor input
    e.folderDatalist.replaceChildren(...this.facets.folders.map((folder) => el('option', { attrs: { value: folder.name } })));
  }

  private hasActiveFilter(): boolean {
    return this.filter.q !== '' || this.filter.folder !== null || this.filter.tag !== null;
  }

  private renderList(opts: { animate?: boolean } = {}): void {
    const e = this.els;
    if (!e) return;

    // Summary row
    const parts: string[] = [];
    if (this.filter.folder !== null) parts.push(this.filter.folder === '' ? '未分类' : `文件夹「${this.filter.folder}」`);
    if (this.filter.tag !== null) parts.push(`标签 #${this.filter.tag}`);
    if (this.filter.q !== '') parts.push(`搜索「${this.filter.q}」`);
    e.summaryLabel.textContent = parts.length > 0 ? parts.join(' · ') : '全部笔记';
    e.summaryCount.textContent = this.listLoading && this.items.length === 0 ? '加载中…' : `${this.total} 篇`;
    e.clearFiltersBtn.hidden = !this.hasActiveFilter();

    const scrollTop = e.noteList.scrollTop;
    const nodes: Child[] = [];

    if (this.listError && this.items.length > 0) {
      nodes.push(
        el(
          'div',
          { class: 'list-inline-error', attrs: { role: 'status' } },
          el('span', { text: `刷新失败：${this.listError}` }),
          el('button', { class: 'link-btn', type: 'button', dataset: { listAction: 'retry-list' }, text: '重试' }),
        ),
      );
    }

    if (this.listLoading && this.items.length === 0) {
      e.noteList.setAttribute('aria-busy', 'true');
      for (let i = 0; i < 5; i++) {
        nodes.push(
          el(
            'div',
            { class: 'note-skeleton', attrs: { 'aria-hidden': 'true' } },
            el('div', { class: 'sk sk-title' }),
            el('div', { class: 'sk sk-text' }),
            el('div', { class: 'sk sk-short' }),
          ),
        );
      }
      nodes.push(el('span', { class: 'sr-only', text: '正在加载笔记…' }));
    } else if (this.listError && this.items.length === 0) {
      e.noteList.removeAttribute('aria-busy');
      nodes.push(
        el(
          'div',
          { class: 'list-empty list-error', attrs: { role: 'alert' } },
          el('span', { class: 'list-empty-icon', attrs: { 'aria-hidden': 'true' } }, icon('alert', 24)),
          el('h3', { class: 'list-empty-title', text: '笔记列表加载失败' }),
          el('p', { class: 'list-empty-desc', text: this.listError }),
          el(
            'button',
            { class: 'btn btn-secondary', type: 'button', dataset: { listAction: 'retry-list' } },
            icon('refresh', 15),
            el('span', { text: '重试' }),
          ),
        ),
      );
    } else if (this.items.length === 0) {
      e.noteList.removeAttribute('aria-busy');
      nodes.push(this.renderListEmpty());
    } else {
      e.noteList.removeAttribute('aria-busy');
      const activeId = this.session?.note.id ?? null;
      const animate = opts.animate === true;
      const listWrap = el('div', { class: `note-items${animate ? ' is-entering' : ''}` });
      this.items.forEach((note, index) => {
        listWrap.appendChild(this.renderNoteItem(note, note.id === activeId, animate ? Math.min(index, 10) : null));
      });
      nodes.push(listWrap);
    }

    setChildren(e.noteList, ...nodes);
    e.noteList.scrollTop = scrollTop;
    this.renderListFoot();
  }

  private renderListEmpty(): HTMLElement {
    if (this.hasActiveFilter()) {
      let desc: string;
      if (this.filter.q !== '') desc = `没有包含「${this.filter.q}」的笔记。换个关键词，或者清除筛选后再看看。`;
      else if (this.filter.folder === '') desc = '「未分类」里还没有笔记。';
      else if (this.filter.folder !== null) desc = `文件夹「${this.filter.folder}」里还没有笔记。`;
      else desc = `还没有带有 #${this.filter.tag} 标签的笔记。`;
      return el(
        'div',
        { class: 'list-empty' },
        el('span', { class: 'list-empty-icon', attrs: { 'aria-hidden': 'true' } }, icon(this.filter.q !== '' ? 'search' : 'inbox', 24)),
        el('h3', { class: 'list-empty-title', text: '没有找到匹配的笔记' }),
        el('p', { class: 'list-empty-desc', text: desc }),
        el(
          'button',
          { class: 'btn btn-secondary', type: 'button', dataset: { listAction: 'clear-filters' } },
          el('span', { text: '清除搜索与筛选' }),
        ),
      );
    }
    return el(
      'div',
      { class: 'list-empty' },
      el('span', { class: 'list-empty-icon', attrs: { 'aria-hidden': 'true' } }, icon('book-open', 24)),
      el('h3', { class: 'list-empty-title', text: '还没有笔记' }),
      el('p', { class: 'list-empty-desc', text: '写下第一篇笔记，从一个标题或一句话开始。' }),
      el(
        'button',
        { class: 'btn btn-primary', type: 'button', dataset: { listAction: 'new-note' } },
        icon('plus', 15),
        el('span', { text: '新建笔记' }),
      ),
    );
  }

  private renderNoteItem(note: Note, active: boolean, staggerIndex: number | null): HTMLElement {
    const snippet = makeSnippet(note.body, 110);
    const children: Child[] = [
      el(
        'div',
        { class: 'note-item-top' },
        el('span', { class: 'note-item-title', text: displayTitle(note.title) }),
        el('time', {
          class: 'note-item-time',
          text: formatRelativeTime(note.updated_at),
          attrs: { datetime: note.updated_at, title: formatDateTimeCN(note.updated_at) },
        }),
      ),
      el('p', { class: snippet ? 'note-item-snippet' : 'note-item-snippet is-empty', text: snippet || '暂无正文' }),
    ];
    if (note.folder || note.tags.length > 0) {
      const meta: Child[] = [];
      if (note.folder) {
        meta.push(el('span', { class: 'note-cue note-cue-folder' }, icon('folder', 12), el('span', { text: note.folder })));
      }
      for (const tag of note.tags.slice(0, 2)) {
        meta.push(el('span', { class: 'note-cue note-cue-tag', text: `#${tag}` }));
      }
      if (note.tags.length > 2) {
        meta.push(el('span', { class: 'note-cue note-cue-more', text: `+${note.tags.length - 2}` }));
      }
      children.push(el('div', { class: 'note-item-meta' }, ...meta));
    }
    const props: Record<string, unknown> = {
      class: `note-item${active ? ' is-active' : ''}`,
      type: 'button',
      attrs: { 'data-note-id': note.id, 'aria-current': active ? 'true' : 'false' },
      dataset: { noteId: note.id },
    };
    if (staggerIndex !== null) props.attrs = { ...(props.attrs as Record<string, string>), style: `--i:${staggerIndex}` };
    return el('button', props, ...children);
  }

  private renderListFoot(): void {
    const e = this.els;
    if (this.listLoading && this.items.length === 0) {
      e.listFoot.replaceChildren();
      return;
    }
    if (this.items.length === 0) {
      e.listFoot.replaceChildren();
      return;
    }
    const remaining = Math.max(0, this.total - this.items.length);
    if (this.listLoadingMore) {
      e.listFoot.replaceChildren(
        el(
          'button',
          { class: 'btn btn-ghost load-more is-busy', type: 'button', disabled: true, attrs: { 'aria-busy': 'true' } },
          el('span', { class: 'btn-spinner', attrs: { 'aria-hidden': 'true' } }),
          el('span', { text: '正在加载…' }),
        ),
      );
    } else if (remaining > 0) {
      e.listFoot.replaceChildren(
        el(
          'button',
          { class: 'btn btn-ghost load-more', type: 'button', dataset: { listAction: 'load-more' }, attrs: { 'data-testid': 'load-more' } },
          el('span', { text: '加载更多' }),
          el('span', { class: 'load-more-count', text: `还有 ${remaining} 篇` }),
        ),
      );
    } else {
      e.listFoot.replaceChildren(el('p', { class: 'list-end', text: `已显示全部 ${this.total} 篇` }));
    }
  }

  private updateListSelection(): void {
    const activeId = this.session?.note.id ?? null;
    for (const node of Array.from(this.els.noteList.querySelectorAll<HTMLElement>('[data-note-id]'))) {
      const isActive = node.dataset.noteId === activeId;
      node.classList.toggle('is-active', isActive);
      node.setAttribute('aria-current', isActive ? 'true' : 'false');
      if (isActive) {
        const listRect = this.els.noteList.getBoundingClientRect();
        const itemRect = node.getBoundingClientRect();
        if (itemRect.top < listRect.top || itemRect.bottom > listRect.bottom) {
          node.scrollIntoView({ block: 'nearest' });
        }
      }
    }
  }

  // ---------------------------------------------------------------------------
  // Editor session
  // ---------------------------------------------------------------------------

  private openEditor(note: Note, opts: { fresh?: boolean; recoveredDraft?: Draft } = {}): void {
    if (this.destroyed) return;
    this.closeConflictDialog();
    this.session?.dispose();
    this.previewDebounced.cancel();

    const session = new EditorSession(note, {
      api: SESSION_API,
      isComposing: () => this.editor.isComposing(),
      onStateChange: () => this.onSessionStateChange(),
      onEdit: () => this.onSessionEdit(),
      onSaved: (saved) => this.onSessionSaved(saved),
      onServerSynced: (synced) => this.onSessionSynced(synced),
      onReplaced: (replaced) => this.onSessionReplaced(replaced),
      onConflict: () => {
        this.onSessionStateChange();
        if (!this.conflictDialog?.isOpen) this.openConflictDialog();
      },
    });
    this.session = session;

    const e = this.els;
    e.editorEmpty.hidden = true;
    e.editorShell.hidden = false;
    e.titleInput.value = session.draft.title;
    e.folderInput.value = session.draft.folder;
    e.tagInput.value = '';
    e.tagInput.disabled = false;
    this.renderTagChips();
    this.editor.setDoc(session.draft.body);
    this.renderPreview(session.draft.body, true);
    this.applyViewMode();
    this.updateSaveStatus();
    this.updateListSelection();

    if (opts.recoveredDraft) {
      this.loadDraftIntoUi(opts.recoveredDraft);
      session.edit(opts.recoveredDraft);
    }

    if (this.isMobile()) this.setMobilePane('editor');
    requestAnimationFrame(() => {
      if (this.destroyed || this.session !== session) return;
      this.editor.requestMeasure();
      const narrow = window.innerWidth < 720;
      if (narrow) return;
      if (opts.fresh && session.draft.title.trim() === '') e.titleInput.focus({ preventScroll: true });
      else this.editor.focus('end');
    });
  }

  private loadDraftIntoUi(draft: Draft): void {
    const e = this.els;
    if (e.titleInput.value !== draft.title) e.titleInput.value = draft.title;
    if (e.folderInput.value !== draft.folder) e.folderInput.value = draft.folder;
    if (this.editor.getDoc() !== draft.body) this.editor.setDoc(draft.body);
    this.renderTagChips();
    this.renderPreview(draft.body, true);
  }

  private showEditorEmpty(): void {
    this.closeConflictDialog();
    this.session?.dispose();
    this.session = null;
    this.previewDebounced.cancel();
    const e = this.els;
    e.editorShell.hidden = true;
    e.editorEmpty.hidden = false;
    e.tagInput.value = '';
    this.updateListSelection();
    this.updateSaveStatus();
    if (this.isMobile()) this.setMobilePane('list');
  }

  private onSessionEdit(): void {
    if (this.destroyed || !this.session) return;
    this.previewDebounced();
  }

  private onSessionStateChange(): void {
    if (this.destroyed) return;
    this.updateSaveStatus();
  }

  private onSessionSaved(saved: Note): void {
    if (this.destroyed) return;
    const index = this.items.findIndex((note) => note.id === saved.id);
    if (index >= 0) {
      const next = this.items.slice();
      next[index] = saved;
      this.items = next;
      // Update the item in place (no reorder, no scroll jump); a coalesced refresh re-sorts later.
      this.patchListItem(saved);
    }
    // note: total/facets can change (folder/tag edits); coalesce a full refresh
    this.refreshListSoon();
  }

  private patchListItem(note: Note): void {
    const node = this.els.noteList.querySelector<HTMLElement>(`[data-note-id="${CSS.escape(note.id)}"]`);
    if (!node) return;
    const titleEl = node.querySelector<HTMLElement>('.note-item-title');
    if (titleEl) titleEl.textContent = displayTitle(note.title);
    const snippetEl = node.querySelector<HTMLElement>('.note-item-snippet');
    if (snippetEl) {
      const snippet = makeSnippet(note.body, 110);
      snippetEl.textContent = snippet || '暂无正文';
      snippetEl.classList.toggle('is-empty', snippet === '');
    }
    const timeEl = node.querySelector<HTMLElement>('.note-item-time');
    if (timeEl) {
      timeEl.textContent = formatRelativeTime(note.updated_at);
      timeEl.setAttribute('datetime', note.updated_at);
      timeEl.setAttribute('title', formatDateTimeCN(note.updated_at));
    }
    // Folder/tag cues may have changed: rebuild just the meta row.
    node.querySelector('.note-item-meta')?.remove();
    if (note.folder || note.tags.length > 0) {
      const meta: Child[] = [];
      if (note.folder) meta.push(el('span', { class: 'note-cue note-cue-folder' }, icon('folder', 12), el('span', { text: note.folder })));
      for (const tag of note.tags.slice(0, 2)) meta.push(el('span', { class: 'note-cue note-cue-tag', text: `#${tag}` }));
      if (note.tags.length > 2) meta.push(el('span', { class: 'note-cue note-cue-more', text: `+${note.tags.length - 2}` }));
      node.appendChild(el('div', { class: 'note-item-meta' }, ...meta));
    }
  }

  private onSessionSynced(synced: Note): void {
    if (this.destroyed || !this.session) return;
    const e = this.els;
    // Reflect server-side normalization without disturbing a field the user is still typing in.
    if (document.activeElement !== e.titleInput && e.titleInput.value !== synced.title) {
      e.titleInput.value = synced.title;
    }
    if (document.activeElement !== e.folderInput && e.folderInput.value !== synced.folder) {
      e.folderInput.value = synced.folder;
    }
    if (this.session.state === 'saved') {
      const draft = this.session.draft;
      if (e.titleInput.value !== draft.title) e.titleInput.value = draft.title;
      if (e.folderInput.value !== draft.folder) e.folderInput.value = draft.folder;
      this.renderTagChips();
    }
  }

  private onSessionReplaced(note: Note): void {
    if (this.destroyed) return;
    const e = this.els;
    e.titleInput.value = note.title;
    e.folderInput.value = note.folder;
    e.tagInput.value = '';
    this.renderTagChips();
    this.editor.setDoc(note.body);
    this.renderPreview(note.body, true);
    this.updateSaveStatus();
    requestAnimationFrame(() => this.editor.requestMeasure());
  }

  private updateSaveStatus(): void {
    const e = this.els;
    if (!e) return;
    const session = this.session;
    if (!session) {
      e.savePill.hidden = true;
      e.saveBanner.hidden = true;
      e.wordCount.textContent = '';
      return;
    }
    e.savePill.hidden = false;
    const state: SaveState = session.state;
    e.savePill.dataset.state = state;
    e.savePill.className = `save-pill save-${state}`;
    e.savePill.disabled = false;

    let pillText = '';
    let iconNode: Child = null;
    let liveText = '';
    let bannerText = '';
    let bannerAction = '';
    let showBanner = false;
    let pillTitle = '保存状态';

    if (state === 'saved') {
      const stampSource: string | Date = session.lastSavedAt ?? session.note.updated_at;
      const stamp = formatSavedStamp(stampSource);
      pillText = stamp ? `已保存 ${stamp}` : '已保存';
      iconNode = icon('check', 14);
      liveText = '所有更改已保存';
      pillTitle = `已保存到服务器（${formatDateTimeCN(session.lastSavedAt ?? session.note.updated_at)}）`;
    } else if (state === 'dirty') {
      pillText = '未保存';
      iconNode = el('span', { class: 'dot dot-idle', attrs: { 'aria-hidden': 'true' } });
      liveText = '有未保存的修改';
      pillTitle = '将在片刻后自动保存，按 ⌘S / Ctrl+S 立即保存';
    } else if (state === 'saving') {
      pillText = '保存中…';
      iconNode = el('span', { class: 'spinner spinner-sm', attrs: { 'aria-hidden': 'true' } });
      liveText = '正在保存';
      pillTitle = '正在保存到服务器';
      e.savePill.disabled = true;
    } else if (state === 'error') {
      pillText = '保存失败 · 重试';
      iconNode = icon('alert', 14);
      liveText = `保存失败：${session.error ?? '未知错误'}`;
      pillTitle = session.error ?? '保存失败';
      bannerText = session.error ?? '保存失败，请稍后重试。';
      bannerAction = '重试';
      showBanner = true;
    } else {
      pillText = '有冲突 · 处理';
      iconNode = icon('alert', 14);
      liveText = '笔记存在冲突，需要处理';
      pillTitle = '服务器上的版本已更新，点击处理冲突';
      bannerText = '服务器上的版本已更新，你的修改仍保留在编辑器中。';
      bannerAction = '处理冲突';
      showBanner = true;
    }

    setChildren(e.savePillIcon, iconNode);
    e.savePillText.textContent = pillText;
    e.savePill.setAttribute('aria-label', pillText);
    e.savePill.setAttribute('title', pillTitle);
    e.saveLive.textContent = liveText;

    e.saveBanner.hidden = !showBanner;
    e.saveBanner.classList.toggle('is-conflict', state === 'conflict');
    e.saveBanner.classList.toggle('is-error', state === 'error');
    if (showBanner) {
      e.bannerText.textContent = bannerText;
      e.bannerAction.textContent = bannerAction;
      e.bannerAction.setAttribute('aria-label', bannerAction);
    }
  }

  private renderPreview(body: string, immediate: boolean): void {
    const article = this.els.previewArticle;
    if (body.trim() === '') {
      article.classList.remove('has-content');
      setChildren(
        article,
        el(
          'div',
          { class: 'preview-empty' },
          el('span', { class: 'preview-empty-icon', attrs: { 'aria-hidden': 'true' } }, icon('book-open', 24)),
          el('p', { class: 'preview-empty-title', text: '预览会出现在这里' }),
          el('p', { class: 'preview-empty-desc', text: '支持标题、列表、任务清单、引用、代码块、表格与链接。' }),
        ),
      );
    } else {
      // renderMarkdown() output is produced by markdown-it with html:false and sanitized by DOMPurify.
      article.innerHTML = renderMarkdown(body);
      article.classList.add('has-content');
      // Defense in depth for links: enforce safe target/rel on rendered anchors.
      for (const anchor of Array.from(article.querySelectorAll('a'))) {
        const href = anchor.getAttribute('href');
        if (href && /^https?:\/\//i.test(href)) {
          anchor.setAttribute('target', '_blank');
          anchor.setAttribute('rel', 'noopener noreferrer');
          anchor.setAttribute('referrerpolicy', 'no-referrer');
        } else if (href && /^mailto:/i.test(href)) {
          anchor.removeAttribute('target');
          anchor.setAttribute('rel', 'noopener noreferrer');
        }
      }
    }
    if (immediate) this.els.previewPane.scrollTop = 0;
    this.els.wordCount.textContent = body.trim() === '' ? '' : `${countWords(body)} 字`;
  }

  private renderTagChips(): void {
    const e = this.els;
    const session = this.session;
    if (!e) return;
    const tags = session?.draft.tags ?? [];
    const atMax = tags.length >= this.limits.tags_max;
    setChildren(
      e.tagChips,
      ...tags.map((tag, index) =>
        el(
          'span',
          { class: 'tag-chip' },
          el('span', { class: 'tag-hash', text: '#', attrs: { 'aria-hidden': 'true' } }),
          el('span', { class: 'tag-text', text: tag }),
          el(
            'button',
            {
              class: 'tag-remove',
              type: 'button',
              dataset: { removeTag: String(index) },
              attrs: { 'aria-label': `移除标签 ${tag}`, title: `移除标签 ${tag}` },
            },
            icon('x', 12),
          ),
        ),
      ),
    );
    if (e.tagInput.value === '') {
      e.tagInput.disabled = atMax || !session;
      e.tagInput.placeholder = !session ? '' : atMax ? `最多 ${this.limits.tags_max} 个标签` : tags.length === 0 ? '添加标签…' : '继续添加…';
    }
  }

  private commitTagInput(showToast: boolean): void {
    const e = this.els;
    if (!e || !this.session) return;
    const raw = e.tagInput.value;
    if (raw.trim() === '') {
      if (raw !== '') e.tagInput.value = '';
      if (this.session) e.tagInput.disabled = this.session.draft.tags.length >= this.limits.tags_max;
      return;
    }
    const consumed = this.addTagToken(raw, showToast);
    if (consumed) {
      e.tagInput.value = '';
      this.renderTagChips();
    }
  }

  /** Adds one tag token to the draft. Returns true when the input text was consumed. */
  private addTagToken(raw: string, showToast: boolean): boolean {
    const session = this.session;
    if (!session) return true;
    const token = normalizeTagToken(raw);
    if (token === '') return true;
    if (Array.from(token).length > this.limits.tag_chars) {
      if (showToast) toast(`单个标签最多 ${this.limits.tag_chars} 个字符。`, 'warn');
      return false;
    }
    const tags = session.draft.tags;
    if (tags.includes(token)) return true;
    if (tags.length >= this.limits.tags_max) {
      if (showToast) toast(`最多添加 ${this.limits.tags_max} 个标签。`, 'warn');
      return false;
    }
    session.edit({ tags: [...tags, token] });
    return true;
  }

  // ---------------------------------------------------------------------------
  // Selection, create, save, delete
  // ---------------------------------------------------------------------------

  /** Ensures the active session is clean before leaving it. Returns false when the user must stay. */
  private async flushBeforeLeave(reason: 'switch' | 'create' | 'logout' = 'switch'): Promise<boolean> {
    const session = this.session;
    if (!session) return true;
    if (session.conflict) {
      this.openConflictDialog();
      return false;
    }
    if (!session.dirty && !session.saving) return true;
    this.commitTagInput(false);
    for (let attempt = 0; attempt < 3; attempt++) {
      const result = await session.flush();
      if (this.destroyed || this.session !== session) return false;
      if (result === 'conflict') {
        this.openConflictDialog();
        return false;
      }
      if (result === 'error') {
        this.onSessionStateChange();
        if (reason !== 'logout') toast('当前笔记尚未保存成功，请先重试保存。', 'error');
        return false;
      }
      if (!session.dirty && !session.saving) return true;
    }
    if (reason !== 'logout') toast('当前笔记还有未保存的修改，请稍候再试。', 'warn');
    return false;
  }

  private async selectNote(id: string): Promise<void> {
    if (this.destroyed) return;
    if (this.session?.note.id === id) {
      if (this.isMobile()) this.setMobilePane('editor');
      this.updateListSelection();
      return;
    }
    if (this.switching) {
      this.queuedSelect = id;
      return;
    }
    this.switching = true;
    try {
      const proceed = await this.flushBeforeLeave();
      if (!proceed || this.destroyed) return;
      let note: Note | null = this.items.find((item) => item.id === id) ?? null;
      if (!note) {
        try {
          note = await api.getNote(id);
        } catch (err) {
          if (err instanceof ApiError && err.status === 401) return;
          if (err instanceof ApiError && err.status === 404) {
            toast('这篇笔记已不存在，列表已刷新。', 'warn');
            void this.fetchList({});
            void this.fetchFacets();
          } else {
            toast(friendlyError(err), 'error');
          }
          return;
        }
      }
      if (this.destroyed) return;
      if (this.session?.note.id === id) return;
      this.openEditor(note);
    } finally {
      this.switching = false;
      const queued = this.queuedSelect;
      this.queuedSelect = null;
      if (queued && !this.destroyed && queued !== this.session?.note.id) {
        void this.selectNote(queued);
      }
    }
  }

  private async createNote(): Promise<void> {
    if (this.destroyed || this.switching || this.loggingOut) return;
    if (document.querySelector('.dialog-backdrop') || this.backups.open) return;
    this.switching = true;
    try {
      const proceed = await this.flushBeforeLeave();
      if (!proceed || this.destroyed) return;
      const payload: CreateNotePayload = { title: '', body: '', folder: '', tags: [] };
      if (this.filter.folder !== null) payload.folder = this.filter.folder;
      if (this.filter.tag !== null) payload.tags = [this.filter.tag];
      let created: Note;
      try {
        created = await api.createNote(payload);
      } catch (err) {
        if (err instanceof ApiError && err.status === 401) return;
        toast(`新建笔记失败：${friendlyError(err)}`, 'error');
        return;
      }
      if (this.destroyed) return;
      this.items = [created, ...this.items.filter((note) => note.id !== created.id)];
      this.total += 1;
      if (this.allTotal !== null) this.allTotal += 1;
      this.openEditor(created, { fresh: true });
      this.renderList();
      this.renderSidebar();
      this.closeOverlaySidebar();
      void this.fetchFacets();
      this.refreshListSoon();
    } finally {
      this.switching = false;
      const queued = this.queuedSelect;
      this.queuedSelect = null;
      if (queued && !this.destroyed && queued !== this.session?.note.id) void this.selectNote(queued);
    }
  }

  private async saveNow(): Promise<void> {
    const session = this.session;
    if (!session || this.destroyed) return;
    if (session.conflict) {
      this.openConflictDialog();
      return;
    }
    this.commitTagInput(false);
    const result = await session.flush();
    if (this.destroyed || this.session !== session) return;
    if (result === 'conflict') this.openConflictDialog();
    else if (result === 'error') this.onSessionStateChange();
  }

  private async confirmDelete(): Promise<void> {
    const session = this.session;
    if (!session || this.destroyed) return;
    const noteId = session.note.id;
    const title = displayTitle(session.draft.title);
    openDialog({
      title: '删除这篇笔记？',
      description: `将永久删除「${title}」。此操作无法撤销，其他设备同步后也会删除这篇笔记。`,
      icon: 'trash',
      tone: 'danger',
      dismissible: true,
      actions: [
        { value: 'cancel', label: '取消', variant: 'secondary', autofocus: true },
        { value: 'delete', label: '删除', variant: 'danger' },
      ],
      onAction: async (value, ctx) => {
        if (value !== 'delete') {
          ctx.close();
          return;
        }
        if (this.session !== session) {
          ctx.close();
          return;
        }
        if (session.conflict) {
          ctx.close();
          this.openConflictDialog();
          return;
        }
        if (session.dirty || session.saving) {
          this.commitTagInput(false);
          const flushed = await session.flush();
          if (flushed === 'conflict') {
            ctx.close();
            this.openConflictDialog();
            return;
          }
          if (flushed === 'error') throw new Error(session.error ?? '保存失败，未能删除笔记。');
          if (session.dirty) throw new Error('笔记还有未保存的修改，请稍后再试。');
        }
        if (!ctx.isOpen || this.session !== session) return;
        try {
          await api.deleteNote(noteId, session.note.revision);
        } catch (err) {
          if (err instanceof ApiError && err.status === 401) {
            ctx.close();
            return;
          }
          if (err instanceof ApiError && err.status === 409) {
            const current = err.current;
            ctx.close();
            if (!current || current.deleted) this.removeDeletedNote(noteId, '笔记已在其他设备上删除。');
            else this.openDeleteConflictDialog(session, current);
            return;
          }
          if (err instanceof ApiError && err.status === 404) {
            ctx.close();
            this.removeDeletedNote(noteId, '这篇笔记已不存在。');
            return;
          }
          throw new Error(friendlyError(err));
        }
        ctx.close();
        this.removeDeletedNote(noteId, `已删除「${title}」。`);
      },
    });
  }

  private openDeleteConflictDialog(session: EditorSession, current: Note): void {
    openDialog({
      title: '服务器上的版本已更新',
      description: `「${displayTitle(current.title)}」在你操作期间被其他设备修改（当前为第 ${current.revision} 版，${formatDateTimeCN(current.updated_at)}），因此没有执行删除。请先加载最新版本，确认内容后再决定是否删除。`,
      icon: 'alert',
      tone: 'warn',
      dismissible: true,
      actions: [
        { value: 'load', label: '加载最新版本', variant: 'primary', autofocus: true },
        { value: 'cancel', label: '取消', variant: 'secondary' },
      ],
      onAction: (value, ctx) => {
        ctx.close();
        if (value !== 'load' || this.destroyed) return;
        if (this.session === session && !session.conflict) {
          session.adoptServerNote(current);
          toast('已加载服务器上的最新版本，你可以确认后再删除。', 'info');
        }
        void this.fetchList({});
        void this.fetchFacets();
      },
    });
  }

  private removeDeletedNote(noteId: string, message: string): void {
    if (this.destroyed) return;
    const index = this.items.findIndex((note) => note.id === noteId);
    const active = this.session?.note.id === noteId;
    if (index >= 0) {
      const next = this.items.slice();
      next.splice(index, 1);
      this.items = next;
      this.total = Math.max(0, this.total - 1);
      if (this.allTotal !== null) this.allTotal = Math.max(0, this.allTotal - 1);
    }
    if (active) {
      this.closeConflictDialog();
      this.session?.dispose();
      this.session = null;
      const nextNote = this.items[Math.min(index >= 0 ? index : 0, this.items.length - 1)] ?? null;
      if (nextNote) this.openEditor(nextNote);
      else this.showEditorEmpty();
      if (this.isMobile()) this.setMobilePane('list');
    }
    this.renderList();
    this.renderSidebar();
    void this.fetchFacets();
    this.refreshListSoon();
    if (message) toast(message, 'info');
  }

  // ---------------------------------------------------------------------------
  // Conflict resolution
  // ---------------------------------------------------------------------------

  private closeConflictDialog(): void {
    const dialog = this.conflictDialog;
    this.conflictDialog = null;
    if (dialog?.isOpen) dialog.close();
  }

  private openConflictDialog(): void {
    const session = this.session;
    if (!session || !session.conflict || this.destroyed) return;
    if (this.conflictDialog?.isOpen) return;
    const info: ConflictInfo = session.conflict;
    const reason = info.reason;
    const current = info.current;
    const baseRevision = session.note.revision;
    const exampleTitle = conflictCopyTitle(session.draft.title, new Date());

    const metaRows: Child[] = [
      el(
        'div',
        { class: 'conflict-row' },
        el('span', { class: 'conflict-label', text: '你的修改基于' }),
        el('span', { class: 'conflict-value', text: `第 ${baseRevision} 版` }),
      ),
    ];
    if (current && !current.deleted) {
      metaRows.push(
        el(
          'div',
          { class: 'conflict-row' },
          el('span', { class: 'conflict-label', text: '服务器最新版本' }),
          el('span', { class: 'conflict-value', text: `第 ${current.revision} 版 · ${formatDateTimeCN(current.updated_at)}${current.title ? ` · ${displayTitle(current.title)}` : ''}` }),
        ),
      );
    }

    const content = el(
      'div',
      { class: 'conflict-info' },
      ...(reason === 'modified' ? [el('dl', { class: 'conflict-meta' }, ...metaRows)] : []),
      reason !== 'deleted'
        ? el(
            'p',
            { class: 'conflict-copy-note' },
            icon('file', 14),
            el('span', {}, '冲突副本的标题将是「', el('strong', { text: exampleTitle }), '」。'),
          )
        : null,
    );

    const actions =
      reason === 'modified'
        ? [
            { value: 'copy', label: '保留我的版本为副本', variant: 'primary' as const, autofocus: true },
            { value: 'discard', label: '放弃我的修改并加载最新版本', variant: 'secondary' as const },
          ]
        : reason === 'deleted'
          ? [
              { value: 'copy', label: '将我的内容另存为新笔记', variant: 'primary' as const, autofocus: true },
              { value: 'discard', label: '放弃修改并关闭', variant: 'secondary' as const },
            ]
          : [
              { value: 'copy', label: '另存为新笔记', variant: 'primary' as const, autofocus: true },
              { value: 'discard', label: '放弃并关闭', variant: 'secondary' as const },
            ];

    const title =
      reason === 'modified'
        ? '这篇笔记已被其他设备修改'
        : reason === 'deleted'
          ? '这篇笔记已在其他设备上删除'
          : '这篇笔记已不存在';
    const description =
      reason === 'modified'
        ? '服务器上的版本比你打开时更新。你的修改仍完整保留在编辑器里，尚未丢失。请选择如何处理：'
        : reason === 'deleted'
          ? '服务器上的这篇笔记已被删除，你的修改仍保留在编辑器里。你可以把它另存为一篇新笔记，或放弃修改。'
          : '服务器上找不到这篇笔记（可能已被删除），你的修改仍保留在编辑器里。你可以把它另存为一篇新笔记，或放弃修改。';

    let handle: DialogHandle | null = null;
    handle = openDialog({
      title,
      description,
      icon: reason === 'deleted' ? 'trash' : 'alert',
      tone: reason === 'deleted' ? 'danger' : 'warn',
      dismissible: true,
      actions,
      content: () => content,
      onClose: () => {
        if (this.conflictDialog === handle) this.conflictDialog = null;
      },
      onAction: async (value, ctx) => {
        if (this.session !== session) {
          ctx.close();
          return;
        }
        if (value === 'copy') {
          const result = await session.keepMineAsCopy();
          if (!result.ok) throw new Error(`另存副本失败：${result.error} 你的修改仍保留在编辑器里，请重试。`);
          if (!ctx.isOpen) return;
          ctx.close();
          this.afterConflictCopy(result.copy, result.noteGone);
        } else if (value === 'discard') {
          const result = session.discardLocalChanges();
          ctx.close();
          if (result.noteGone) {
            const noteId = session.note.id;
            this.removeDeletedNote(noteId, '已放弃本地修改。');
          } else {
            toast('已放弃本地修改，并加载服务器上的最新版本。', 'info');
            void this.fetchList({});
            void this.fetchFacets();
          }
        }
      },
    });
    this.conflictDialog = handle;
  }

  private afterConflictCopy(copy: Note, noteGone: boolean): void {
    if (this.destroyed) return;
    const copyTitle = displayTitle(copy.title);
    // Refresh list/facets so the copy is visible immediately.
    void this.fetchFacets();
    void this.fetchList({});
    if (noteGone) {
      // Original note is deleted/missing: show the new copy so the user's work stays in front of them.
      const oldId = this.session?.note.id ?? null;
      if (this.session) {
        this.session.dispose();
        this.session = null;
      }
      this.items = [copy, ...this.items.filter((note) => note.id !== copy.id && note.id !== oldId)];
      if (oldId) {
        this.total = Math.max(0, this.total);
      }
      this.renderList();
      this.renderSidebar();
      this.openEditor(copy);
      toast(`原笔记已不存在，你的内容已另存为「${copyTitle}」。`, 'success');
      this.refreshListSoon();
      return;
    }
    toast(`已保留你的版本为副本「${copyTitle}」，当前显示服务器上的最新版本。`, 'success', {
      action: {
        label: '打开副本',
        onClick: () => {
          if (!this.destroyed) void this.selectNote(copy.id);
        },
      },
      duration: 8000,
    });
  }

  // ---------------------------------------------------------------------------
  // Session-expiry recovery
  // ---------------------------------------------------------------------------

  private async tryRecover(recovery: RecoveryDraft): Promise<void> {
    const noteId = recovery.note.id;
    let latest: Note | null = this.items.find((note) => note.id === noteId) ?? null;
    if (!latest) {
      try {
        latest = await api.getNote(noteId);
      } catch (err) {
        if (err instanceof ApiError && err.status === 401) return;
        if (!this.destroyed) {
          toast('上次未保存的内容所属的笔记已不存在，无法恢复。', 'warn');
        }
        return;
      }
    }
    if (this.destroyed || !latest) return;
    this.openEditor(latest, { recoveredDraft: recovery.draft });
    toast('已恢复上次未保存的修改，正在为你保存。', 'info');
  }

  // ---------------------------------------------------------------------------
  // Logout
  // ---------------------------------------------------------------------------

  private async handleLogout(): Promise<void> {
    if (this.loggingOut || this.destroyed) return;
    this.loggingOut = true;
    try {
      const session = this.session;
      if (session && (session.dirty || session.saving || session.conflict)) {
        if (!session.conflict && !this.isAnyDialogOpen()) {
          this.commitTagInput(false);
          await session.flush();
        }
        if (this.destroyed || this.session !== session) return;
        if (session.dirty || session.conflict || session.state === 'error' || session.saving) {
          const ok = await new Promise<boolean>((resolve) => {
            let confirmed = false;
            openDialog({
              title: '还有未保存的修改',
              description: '这篇笔记的修改尚未保存成功。退出登录后，这些修改将会丢失。',
              icon: 'alert',
              tone: 'warn',
              dismissible: true,
              actions: [
                { value: 'cancel', label: '留下继续编辑', variant: 'secondary', autofocus: true },
                { value: 'logout', label: '仍要退出', variant: 'danger' },
              ],
              onAction: (value, ctx) => {
                confirmed = value === 'logout';
                ctx.close();
              },
              onClose: () => resolve(confirmed),
            });
          });
          if (!ok || this.destroyed) return;
        }
      }
      this.backups.reset();
      try {
        await api.logout();
      } catch {
        // Clearing the cookie is best-effort; the login screen will still replace this view.
      }
      if (this.destroyed) return;
      this.exit('logout', null);
    } finally {
      this.loggingOut = false;
    }
  }

  private isAnyDialogOpen(): boolean {
    return Boolean(document.querySelector('.dialog-backdrop')) || this.backups.open;
  }
}
