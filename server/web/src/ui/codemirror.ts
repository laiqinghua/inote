import { EditorState } from '@codemirror/state';
import {
  EditorView,
  drawSelection,
  dropCursor,
  highlightActiveLine,
  highlightSpecialChars,
  keymap,
  placeholder,
  rectangularSelection,
} from '@codemirror/view';
import { defaultKeymap, history, historyKeymap } from '@codemirror/commands';
import { markdown, markdownLanguage } from '@codemirror/lang-markdown';
import { HighlightStyle, syntaxHighlighting } from '@codemirror/language';
import { highlightSelectionMatches, search, searchKeymap } from '@codemirror/search';
import { tags as t } from '@lezer/highlight';

/** Syntax colours come from CSS custom properties so light/dark switch without reconfiguring CodeMirror. */
const markdownHighlight = HighlightStyle.define([
  { tag: t.heading1, fontSize: '1.52em', fontWeight: '700', fontFamily: 'var(--font-reading)', lineHeight: '1.4' },
  { tag: t.heading2, fontSize: '1.3em', fontWeight: '700', fontFamily: 'var(--font-reading)', lineHeight: '1.45' },
  { tag: t.heading3, fontSize: '1.15em', fontWeight: '700' },
  { tag: [t.heading4, t.heading5, t.heading6], fontWeight: '700' },
  { tag: t.strong, fontWeight: '700', color: 'var(--ink-strong)' },
  { tag: t.emphasis, fontStyle: 'italic' },
  { tag: t.strikethrough, textDecoration: 'line-through', color: 'var(--ink-faint)' },
  { tag: t.link, color: 'var(--link)' },
  { tag: t.url, color: 'var(--ink-muted)' },
  { tag: t.monospace, fontFamily: 'var(--font-mono)', color: 'var(--code-ink)' },
  { tag: [t.quote, t.processingInstruction], color: 'var(--accent-ink)' },
  { tag: [t.meta, t.contentSeparator], color: 'var(--ink-faint)' },
  { tag: [t.list, t.labelName], color: 'var(--accent-ink)' },
  { tag: t.escape, color: 'var(--accent-ink)' },
]);

const editorTheme = EditorView.theme({
  '&': {
    height: '100%',
    fontSize: '15px',
    color: 'var(--ink)',
    backgroundColor: 'transparent',
  },
  '&.cm-focused': { outline: 'none' },
  '.cm-scroller': {
    fontFamily: 'var(--font-editor)',
    lineHeight: '1.85',
    overflow: 'auto',
  },
  '.cm-content': {
    padding: '30px 0 42vh',
    maxWidth: 'var(--editor-measure)',
    margin: '0 auto',
    caretColor: 'var(--accent)',
  },
  '.cm-line': { padding: '0 32px' },
  '.cm-cursor, .cm-dropCursor': { borderLeftColor: 'var(--accent)', borderLeftWidth: '2px' },
  '&.cm-focused > .cm-scroller > .cm-selectionLayer .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection':
    { backgroundColor: 'var(--selection)' },
  '.cm-activeLine': { backgroundColor: 'var(--active-line)' },
  '.cm-selectionMatch': { backgroundColor: 'var(--selection-match)' },
  '.cm-placeholder': { color: 'var(--ink-faint)', fontStyle: 'normal' },
  '.cm-panels': {
    backgroundColor: 'var(--surface-raised)',
    color: 'var(--ink)',
    fontFamily: 'var(--font-ui)',
    fontSize: '13px',
  },
  '.cm-panels.cm-panels-top': { borderBottom: '1px solid var(--border)' },
  '.cm-searchMatch': { backgroundColor: 'var(--search-match)', outline: '1px solid var(--accent-line)' },
  '.cm-searchMatch.cm-searchMatch-selected': { backgroundColor: 'var(--selection-strong)' },
  '.cm-search': { padding: '8px 14px', gap: '6px' },
  '.cm-search label': { fontSize: '12px', color: 'var(--ink-muted)' },
  '.cm-textfield': {
    backgroundColor: 'var(--surface)',
    color: 'var(--ink)',
    border: '1px solid var(--border-strong)',
    borderRadius: '6px',
    padding: '4px 8px',
    fontSize: '13px',
  },
  '.cm-button': {
    backgroundImage: 'none',
    backgroundColor: 'var(--surface)',
    color: 'var(--ink)',
    border: '1px solid var(--border-strong)',
    borderRadius: '6px',
    padding: '3px 10px',
    fontSize: '12px',
  },
  '.cm-panel.cm-search [name=close]': { color: 'var(--ink-muted)', fontSize: '18px', padding: '0 6px' },
});

// Localized labels for the built-in search panel (Cmd/Ctrl+F inside the editor).
const phrases = EditorState.phrases.of({
  Find: '查找',
  Replace: '替换',
  next: '下一个',
  previous: '上一个',
  all: '全部',
  'match case': '区分大小写',
  regexp: '正则表达式',
  replace: '替换',
  'replace all': '全部替换',
  close: '关闭',
  'current match': '当前匹配',
  'replaced match on line $': '已替换第 $ 行的匹配项',
  'replaced $ matches': '已替换 $ 处匹配',
  'Go to line': '跳转到行',
  go: '跳转',
});

export interface MarkdownEditorHandle {
  readonly view: EditorView;
  /** Replaces the document with a fresh history (used when switching notes or loading server state). */
  setDoc(text: string): void;
  getDoc(): string;
  focus(position: 'start' | 'end'): void;
  requestMeasure(): void;
  isComposing(): boolean;
  destroy(): void;
}

export function createMarkdownEditor(
  parent: HTMLElement,
  options: { onDocChange: (text: string) => void; placeholder?: string },
): MarkdownEditorHandle {
  let suppressChange = false;

  const createState = (doc: string): EditorState =>
    EditorState.create({
      doc,
      extensions: [
        history(),
        drawSelection(),
        dropCursor(),
        highlightSpecialChars(),
        highlightActiveLine(),
        rectangularSelection(),
        EditorView.lineWrapping,
        search({ top: true }),
        highlightSelectionMatches(),
        markdown({ base: markdownLanguage }),
        syntaxHighlighting(markdownHighlight),
        keymap.of([...defaultKeymap, ...historyKeymap, ...searchKeymap]),
        phrases,
        editorTheme,
        placeholder(options.placeholder ?? '开始写点什么…'),
        EditorView.contentAttributes.of({
          'aria-label': 'Markdown 正文',
          'aria-multiline': 'true',
          spellcheck: 'false',
          autocapitalize: 'off',
          autocorrect: 'off',
        }),
        EditorView.updateListener.of((update) => {
          if (update.docChanged && !suppressChange) {
            options.onDocChange(update.state.doc.toString());
          }
        }),
      ],
    });

  const view = new EditorView({ state: createState(''), parent });

  return {
    view,
    setDoc(text: string): void {
      suppressChange = true;
      try {
        view.setState(createState(text));
      } finally {
        suppressChange = false;
      }
    },
    getDoc(): string {
      return view.state.doc.toString();
    },
    focus(position: 'start' | 'end'): void {
      view.focus();
      const length = view.state.doc.length;
      if (position === 'start') {
        view.dispatch({ selection: { anchor: 0 }, scrollIntoView: true });
      } else {
        view.dispatch({ selection: { anchor: length }, scrollIntoView: true });
      }
    },
    requestMeasure(): void {
      view.requestMeasure();
    },
    isComposing(): boolean {
      return view.composing;
    },
    destroy(): void {
      view.destroy();
    },
  };
}
