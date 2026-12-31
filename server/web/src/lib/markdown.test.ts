import { describe, expect, it } from 'vitest';
import { countWords, isSafeLinkUrl, renderMarkdown, sanitizePreviewHtml } from './markdown';

describe('isSafeLinkUrl', () => {
  it('allows only absolute http(s) and mailto links', () => {
    expect(isSafeLinkUrl('https://example.com')).toBe(true);
    expect(isSafeLinkUrl('HTTP://example.com/x?y=1')).toBe(true);
    expect(isSafeLinkUrl('mailto:hi@example.com')).toBe(true);
    expect(isSafeLinkUrl('javascript:alert(1)')).toBe(false);
    expect(isSafeLinkUrl('  javascript:alert(1)')).toBe(false);
    expect(isSafeLinkUrl('data:text/html,<script>alert(1)</script>')).toBe(false);
    expect(isSafeLinkUrl('vbscript:msgbox(1)')).toBe(false);
    expect(isSafeLinkUrl('file:///etc/passwd')).toBe(false);
    expect(isSafeLinkUrl('/relative/path')).toBe(false);
    expect(isSafeLinkUrl('#anchor')).toBe(false);
    expect(isSafeLinkUrl('')).toBe(false);
  });
});

describe('renderMarkdown — core Markdown rendering', () => {
  it('renders headings, emphasis, strike and inline code', () => {
    const html = renderMarkdown('# 一级标题\n\n## 二级标题\n\n**粗体** 和 *斜体* 和 ~~删除~~ 和 `code`');
    expect(html).toContain('<h1>一级标题</h1>');
    expect(html).toContain('<h2>二级标题</h2>');
    expect(html).toContain('<strong>粗体</strong>');
    expect(html).toContain('<em>斜体</em>');
    expect(html).toContain('<s>删除</s>');
    expect(html).toContain('<code>code</code>');
  });

  it('renders blockquotes, lists, fenced code, tables and horizontal rules', () => {
    const html = renderMarkdown(
      [
        '> 引用内容',
        '',
        '- 第一项',
        '- 第二项',
        '',
        '1. 有序一',
        '2. 有序二',
        '',
        '```ts',
        'const answer = 42;',
        '```',
        '',
        '| 名称 | 数量 |',
        '| --- | --- |',
        '| 苹果 | 3 |',
        '',
        '---',
      ].join('\n'),
    );
    expect(html).toContain('<blockquote>');
    expect(html).toContain('引用内容');
    expect(html).toContain('<ul>');
    expect(html).toContain('<li>第一项</li>');
    expect(html).toContain('<ol>');
    expect(html).toContain('<li>有序一</li>');
    expect(html).toContain('<pre><code class="language-ts">');
    expect(html).toContain('const answer = 42;');
    expect(html).toContain('<table>');
    expect(html).toContain('<th>名称</th>');
    expect(html).toContain('<td>苹果</td>');
    expect(html).toContain('<hr>');
  });

  it('renders task lists with non-interactive CSS checkboxes', () => {
    const html = renderMarkdown('- [x] 已完成\n- [ ] 未完成\n- 普通项');
    expect(html).toContain('class="task-item"');
    expect(html).toContain('task-checkbox is-checked');
    expect(html).toContain('aria-label="已完成"');
    expect(html).toContain('task-checkbox"');
    expect(html).toContain('aria-label="未完成"');
    expect(html).toContain('<li>普通项</li>');
    expect(html).not.toContain('<input');
    expect(html).not.toContain('type="checkbox"');
  });

  it('returns an empty string for blank input', () => {
    expect(renderMarkdown('')).toBe('');
    expect(renderMarkdown('   \n  ')).toBe('');
  });
});

describe('renderMarkdown — link safety', () => {
  it('opens safe links in a new tab without a referrer or opener', () => {
    const html = renderMarkdown('[iNote](https://example.com/docs?a=1)');
    expect(html).toContain('href="https://example.com/docs?a=1"');
    expect(html).toContain('target="_blank"');
    expect(html).toContain('rel="noopener noreferrer"');
    expect(html).toContain('class="md-link"');
  });

  it('keeps mailto links but never turns javascript/data links into anchors', () => {
    expect(renderMarkdown('[写信](mailto:hi@example.com)')).toContain('href="mailto:hi@example.com"');
    for (const url of ['javascript:alert(1)', 'data:text/html,<script>alert(1)</script>', 'vbscript:msgbox(1)']) {
      const html = renderMarkdown(`[危险](${url})`);
      // markdown-it refuses to linkify these schemes, so no anchor or href is produced at all.
      expect(html).not.toContain('<a ');
      expect(html).not.toContain('href=');
      expect(html).not.toContain('target=');
      // The raw text stays visible as escaped text, never as executable markup.
      const box = document.createElement('div');
      box.innerHTML = html;
      expect(box.querySelectorAll('script, a, img')).toHaveLength(0);
    }
  });

  it('renders links with unsupported schemes as inert anchors', () => {
    const html = renderMarkdown('[ftp](ftp://example.com/file)');
    expect(html).toContain('md-link-blocked');
    expect(html).not.toContain('href');
    expect(html).toContain('ftp');
  });

  it('never emits raw HTML elements from the Markdown source', () => {
    const html = renderMarkdown(
      '<img src=x onerror="alert(1)">\n\n<script>window.pwned = true</script>\n\n<iframe src="https://evil.example"></iframe>',
    );
    expect(html).not.toContain('<img');
    expect(html).not.toContain('<script');
    expect(html).not.toContain('<iframe');
    // The tags survive only as escaped, visible text.
    const box = document.createElement('div');
    box.innerHTML = html;
    expect(box.querySelector('img, script, iframe')).toBeNull();
    expect(box.querySelector('[onerror]')).toBeNull();
    expect(box.textContent).toContain('<script>window.pwned = true</script>');
  });

  it('renders images as external links; remote images are never embedded', () => {
    const html = renderMarkdown('![风景](https://example.com/pic.png)');
    expect(html).not.toContain('<img');
    expect(html).toContain('md-image-link');
    expect(html).toContain('href="https://example.com/pic.png"');
    expect(html).toContain('target="_blank"');
    expect(html).toContain('rel="noopener noreferrer"');
    expect(html).toContain('风景');

    // Unsafe schemes are not parsed as images at all: only inert text remains.
    const unsafe = renderMarkdown('![坏图](javascript:alert(1))');
    expect(unsafe).not.toContain('<img');
    expect(unsafe).not.toContain('href');
    expect(unsafe).not.toContain('<a ');
    expect(unsafe).toContain('坏图');

    // A scheme markdown-it does accept (ftp) but we do not is shown as a placeholder.
    const blocked = renderMarkdown('![坏图](ftp://example.com/pic.png)');
    expect(blocked).not.toContain('<img');
    expect(blocked).not.toContain('href');
    expect(blocked).toContain('md-image-placeholder');
    expect(blocked).toContain('坏图');
  });
});

describe('sanitizePreviewHtml — DOMPurify allow-list', () => {
  it('strips event handlers, inline styles and dangerous tags', () => {
    const html = sanitizePreviewHtml(
      '<p onclick="alert(1)" style="color:red">文字</p><img src=x onerror="alert(2)"><script>alert(3)</script><iframe src="https://evil"></iframe>',
    );
    expect(html).toContain('<p>文字</p>');
    expect(html).not.toContain('onclick');
    expect(html).not.toContain('onerror');
    expect(html).not.toContain('style=');
    expect(html).not.toContain('<img');
    expect(html).not.toContain('<script');
    expect(html).not.toContain('<iframe');
  });

  it('keeps allowed formatting tags used by the preview', () => {
    const html = sanitizePreviewHtml('<h2>标题</h2><p><strong>粗</strong><em>斜</em><code>x</code></p><table><tr><td>1</td></tr></table>');
    expect(html).toBe('<h2>标题</h2><p><strong>粗</strong><em>斜</em><code>x</code></p><table><tbody><tr><td>1</td></tr></tbody></table>');
  });

  it('drops unsafe URLs even when they bypass the Markdown pipeline', () => {
    const html = sanitizePreviewHtml('<a href="javascript:alert(1)">x</a><a href="https://example.com">ok</a>');
    expect(html).not.toContain('javascript:');
    expect(html).toContain('href="https://example.com"');
  });
});

describe('countWords', () => {
  it('counts CJK characters plus Latin words', () => {
    expect(countWords('')).toBe(0);
    expect(countWords('你好 world hello')).toBe(4);
    expect(countWords('# 标题\n\n- [ ] 任务 one')).toBe(5);
  });
});
