import MarkdownIt from 'markdown-it';
import type { MarkdownIt as MarkdownItInstance, RendererRule, StateCore, Token } from 'markdown-it';
import DOMPurify from 'dompurify';

/**
 * Preview pipeline:
 *   markdown source -> markdown-it (raw HTML disabled) -> DOMPurify (allow-list) -> innerHTML
 * Only renderMarkdown()/sanitizePreviewHtml() output may be assigned to innerHTML.
 */

export function isSafeLinkUrl(url: string): boolean {
  const value = url.trim();
  if (value === '') return false;
  // Only absolute http(s) and mailto links are allowed. Relative links, anchors and
  // javascript:/data:/vbscript: URIs are rendered as inert text so the SPA never navigates away.
  return /^(https?:\/\/|mailto:)/i.test(value);
}

const TASK_PREFIX = /^\[([ xX])\]\s+/;

/** markdown-it plugin: GFM-style task list items rendered as CSS checkboxes (no <input> elements). */
function taskListPlugin(md: MarkdownItInstance): void {
  md.core.ruler.after('inline', 'task_lists', (state: StateCore) => {
    const tokens = state.tokens;
    for (let i = 2; i < tokens.length; i++) {
      const inline = tokens[i];
      if (inline.type !== 'inline' || !inline.children || inline.children.length === 0) continue;
      const paragraph = tokens[i - 1];
      const item = tokens[i - 2];
      if (paragraph.type !== 'paragraph_open' || item.type !== 'list_item_open') continue;
      const first = inline.children[0];
      if (first.type !== 'text') continue;
      const match = TASK_PREFIX.exec(first.content);
      if (!match) continue;

      const checked = match[1].toLowerCase() === 'x';
      first.content = first.content.slice(match[0].length);
      item.attrJoin('class', 'task-item');
      const checkbox = new state.Token('task_checkbox', '', 0);
      checkbox.meta = { checked };
      inline.children.unshift(checkbox);
    }
    return true;
  });

  md.renderer.rules.task_checkbox = (tokens: Token[], idx: number) => {
    const checked = Boolean(tokens[idx].meta && (tokens[idx].meta as { checked?: boolean }).checked);
    return `<span class="task-checkbox${checked ? ' is-checked' : ''}" role="img" aria-label="${checked ? '已完成' : '未完成'}"></span>`;
  };
}

export function createMarkdownIt(): MarkdownItInstance {
  const md = new MarkdownIt({
    html: false,
    linkify: true,
    breaks: false,
    typographer: false,
  });

  taskListPlugin(md);

  const renderTokenRule: RendererRule = (tokens, idx, options, _env, self) => self.renderToken(tokens, idx, options);
  const defaultLinkOpen: RendererRule = md.renderer.rules.link_open ?? renderTokenRule;

  md.renderer.rules.link_open = (tokens, idx, options, env, self) => {
    const token = tokens[idx];
    const href = String(token.attrGet('href') ?? '');
    if (!isSafeLinkUrl(href)) {
      token.attrs = token.attrs ? token.attrs.filter(([name]) => name !== 'href') : [];
      token.attrSet('class', 'md-link-blocked');
      token.attrSet('title', '已阻止不安全的链接');
      return self.renderToken(tokens, idx, options);
    }
    token.attrSet('target', '_blank');
    token.attrSet('rel', 'noopener noreferrer');
    token.attrSet('class', 'md-link');
    return defaultLinkOpen(tokens, idx, options, env, self);
  };

  // Images are not fetched (no external requests); they render as a link to open in a new tab.
  md.renderer.rules.image = (tokens, idx) => {
    const token = tokens[idx];
    const src = String(token.attrGet('src') ?? '');
    const alt = (token.content || '').trim();
    const label = alt || '未命名图片';
    const escape = md.utils.escapeHtml;
    if (!isSafeLinkUrl(src)) {
      return `<span class="md-image-placeholder">图片：${escape(label)}</span>`;
    }
    return `<a href="${escape(src)}" class="md-link md-image-link" target="_blank" rel="noopener noreferrer" title="在新窗口打开图片">图片：${escape(label)}<span aria-hidden="true"> ↗</span></a>`;
  };

  return md;
}

export const ALLOWED_PREVIEW_TAGS = [
  'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
  'p', 'br', 'hr',
  'strong', 'em', 's', 'del',
  'code', 'pre', 'blockquote',
  'ul', 'ol', 'li',
  'a', 'span',
  'table', 'thead', 'tbody', 'tr', 'th', 'td',
];

export const ALLOWED_PREVIEW_ATTRS = ['href', 'title', 'target', 'rel', 'class', 'role', 'aria-label', 'colspan', 'rowspan', 'align'];

const PURIFY_CONFIG = {
  ALLOWED_TAGS: ALLOWED_PREVIEW_TAGS,
  ALLOWED_ATTR: ALLOWED_PREVIEW_ATTRS,
  // Note: no custom ALLOWED_URI_REGEXP here. DOMPurify also runs that regex against
  // non-URL attribute values, so a strict "http(s)/mailto only" pattern would drop
  // target="_blank" and rel="noopener noreferrer". Safe link schemes are enforced in
  // the markdown-it renderer (isSafeLinkUrl); DOMPurify's default URI policy is the
  // second line of defence (it strips javascript:, vbscript:, data:, etc.).
  ALLOW_DATA_ATTR: false,
  FORBID_TAGS: ['style', 'script', 'iframe', 'object', 'embed', 'form', 'input', 'img', 'svg', 'math', 'button', 'textarea', 'select', 'link', 'meta'],
  FORBID_ATTR: ['style', 'src', 'srcset', 'action', 'formaction', 'onerror', 'onload', 'onclick'],
};

/** Sanitizes HTML that is about to be placed in the preview pane. */
export function sanitizePreviewHtml(html: string): string {
  return DOMPurify.sanitize(html, PURIFY_CONFIG) as unknown as string;
}

let sharedMd: MarkdownItInstance | null = null;

function getMd(): MarkdownItInstance {
  if (!sharedMd) sharedMd = createMarkdownIt();
  return sharedMd;
}

/** Renders Markdown to sanitized HTML suitable for innerHTML. */
export function renderMarkdown(source: string): string {
  if (!source || source.trim() === '') return '';
  return sanitizePreviewHtml(getMd().render(source));
}

/** Counts words roughly for the editor status line: CJK characters + Latin words. */
export function countWords(source: string): number {
  const text = source.replace(/\s+/g, ' ').trim();
  if (!text) return 0;
  const cjk = text.match(/[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]/g);
  // Latin tokens must start with a letter or digit so Markdown punctuation such as
  // "#", "-" or "[" in list/heading markers is not counted as a word.
  const latin = text.replace(/[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]/g, ' ').match(/[A-Za-z0-9][A-Za-z0-9_'-]*/g);
  return (cjk ? cjk.length : 0) + (latin ? latin.length : 0);
}
