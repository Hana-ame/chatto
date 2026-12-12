import MarkdownIt from 'markdown-it';
import { parseArtifactFence, type ArtifactFence } from './artifactFence';
import { MAX_SVG_SOURCE_LENGTH } from './svgPolicy';
import { isMermaidSourceAllowed, MAX_MERMAID_PREVIEWS } from './mermaid/policy';
import footnotePlugin from 'markdown-it-footnote';
import type StateInline from 'markdown-it/lib/rules_inline/state_inline.mjs';
import type StateCore from 'markdown-it/lib/rules_core/state_core.mjs';
import type StateBlock from 'markdown-it/lib/rules_block/state_block.mjs';
import type Token from 'markdown-it/lib/token.mjs';
import { configureMarkdownLinks } from './markdownLinks';
import { renderedLinkTarget } from '$lib/navigation/renderedLink';
import { collectMentionHandles, MENTIONS_ENV_KEY, mentionPlugin } from '$lib/markdownMentions';
import { m } from '$lib/i18n/messages';
import { emojiPlugin } from './markdownEmoji';

type CodeHighlightingModule = typeof import('$lib/codeHighlighting');

/**
 * Disabled markdown-it rules - we only allow a subset of markdown syntax.
 */
const DISABLED_RULES = [
  // Block-level
  'lheading',
  'hr',
  'reference',
  // Inline
  // 【本地改动，2026-10-03 恢复】重新启用 image 规则以渲染消息正文内联 ![]()
  // 图片；实际 <img> 由 image 渲染器走图片代理重写（见 IMAGE_PROXY_BASE /
  // proxyImageSource），隐藏观看者 IP/Referer。
  'html_inline',
  // Backslash escapes turn `\_` into a literal `_`, which eats the arms of
  // common kaomoji like ¯\_(ツ)_/¯. Chat users type literal backslashes far
  // more often than they need CommonMark escapes; code spans still work for
  // escaping markdown chars when needed.
  'escape'
] as const;

// Combining marks belong to their word even when text is not NFC-normalized.
const WORD_START = /^(?:\p{L}|\p{N}|\p{M})/u;
const WORD_END = /(?:\p{L}|\p{N}|\p{M})$/u;
const PARENTHESIZED_GLYPH = /^\([\p{L}\p{N}\p{S}]\p{M}*\)/u;
const MAX_TABLE_COLUMNS = 64;
const MAX_TABLE_ROWS = 256;
const MAX_TABLE_CELLS = 4_096;
const MAX_TABLE_CELLS_PER_MESSAGE = 8_192;
const tableCellCountKey = Symbol('tableCellCount');
const ansiArtKey = Symbol('ansiArt');
const MAX_ANSI_BLOCKS = 4;
const svgPreviewCountKey = Symbol('svgPreviewCount');
const MAX_SVG_PREVIEWS = 4;
const mermaidPreviewCountKey = Symbol('mermaidPreviewCount');

type MarkdownBlockRule = (
  state: StateBlock,
  startLine: number,
  endLine: number,
  silent: boolean
) => boolean;

function getBlockLine(state: StateBlock, line: number): string {
  const start = state.bMarks[line] + state.tShift[line];
  return state.src.slice(start, state.eMarks[line]);
}

function splitEscapedTableRow(row: string): string[] {
  const cells: string[] = [];
  let lastPosition = 0;
  let current = '';
  let escaped = false;

  for (let position = 0; position < row.length; position++) {
    const char = row[position];
    if (char === '|' && !escaped) {
      cells.push(current + row.slice(lastPosition, position));
      current = '';
      lastPosition = position + 1;
    } else if (char === '|' && escaped) {
      current += row.slice(lastPosition, position - 1);
      lastPosition = position;
    }

    escaped = char === '\\';
  }
  cells.push(current + row.slice(lastPosition));

  return cells;
}

function tableColumnCount(state: StateBlock, startLine: number, endLine: number): number | null {
  if (startLine + 2 > endLine) return null;

  const delimiterLine = getBlockLine(state, startLine + 1);
  if (!/^[|:\-\t ]+$/.test(delimiterLine)) return null;

  const delimiters = delimiterLine.split('|');
  if (delimiters[0]?.trim() === '') delimiters.shift();
  if (delimiters.at(-1)?.trim() === '') delimiters.pop();
  if (delimiters.length === 0 || delimiters.some((cell) => !/^:?-+:?$/.test(cell.trim()))) {
    return null;
  }

  const headerLine = getBlockLine(state, startLine).trim();
  if (!headerLine.includes('|')) return null;

  const headers = splitEscapedTableRow(headerLine);
  if (headers[0] === '') headers.shift();
  if (headers.at(-1) === '') headers.pop();

  return headers.length === delimiters.length ? headers.length : null;
}

function countTableCells(
  state: StateBlock,
  startLine: number,
  endLine: number,
  columnCount: number
): number {
  let rowCount = 1;
  const terminatorRules = state.md.block.ruler.getRules('blockquote');

  for (let line = startLine + 2; line < endLine; line++) {
    if (state.sCount[line] < state.blkIndent) break;
    if (state.sCount[line] - state.blkIndent >= 4) break;
    if (terminatorRules.some((rule) => rule(state, line, endLine, true))) break;
    if (!getBlockLine(state, line).trim()) break;

    rowCount++;
    if (rowCount > MAX_TABLE_ROWS || rowCount * columnCount > MAX_TABLE_CELLS) {
      return MAX_TABLE_CELLS + 1;
    }
  }

  return rowCount * columnCount;
}

function boundedTableRule(tableRule: MarkdownBlockRule): MarkdownBlockRule {
  return (state, startLine, endLine, silent) => {
    const columnCount = tableColumnCount(state, startLine, endLine);
    if (columnCount === null) return false;
    if (columnCount > MAX_TABLE_COLUMNS) return false;

    const cellCount = countTableCells(state, startLine, endLine, columnCount);
    const renderedCellCount = (state.env[tableCellCountKey] as number | undefined) ?? 0;
    if (
      cellCount > MAX_TABLE_CELLS ||
      renderedCellCount + cellCount > MAX_TABLE_CELLS_PER_MESSAGE
    ) {
      return false;
    }

    const parsed = tableRule(state, startLine, endLine, silent);
    if (parsed && !silent) state.env[tableCellCountKey] = renderedCellCount + cellCount;
    return parsed;
  };
}

/**
 * Inline rule that consumes `*` or `_` marker runs as literal text when they
 * occur inside words or surround only punctuation. Unicode letters, numbers,
 * and combining marks are word characters. Single-marker, parenthesized
 * one-glyph faces stay literal by shape, not by the glyph's writing system.
 */
function wordBoundaryEmphasis(state: StateInline, silent: boolean): boolean {
  const start = state.pos;
  const marker = state.src.charCodeAt(start);
  if (marker !== 0x2a /* * */ && marker !== 0x5f /* _ */) return false;

  let runEnd = start + 1;
  while (runEnd < state.posMax && state.src.charCodeAt(runEnd) === marker) {
    runEnd++;
  }
  const runLength = runEnd - start;

  // Preserve faces such as _(ツ)_ and *(x)* without classifying their letters
  // as punctuation. Longer parenthesized words remain eligible for emphasis.
  if (runLength === 1 && state.src[runEnd] === '(') {
    const face = PARENTHESIZED_GLYPH.exec(state.src.slice(runEnd, state.posMax));
    const close = runEnd + (face?.[0].length ?? 0);
    if (
      face &&
      close < state.posMax &&
      state.src.charCodeAt(close) === marker &&
      state.src.charCodeAt(close + 1) !== marker
    ) {
      if (!silent) state.pending += state.src.slice(start, close + 1);
      state.pos = close + 1;
      return true;
    }
  }

  // Two UTF-16 code units include a complete adjacent supplementary character.
  const beforeWord = WORD_END.test(state.src.slice(Math.max(0, start - 2), start));
  const afterWord = WORD_START.test(state.src.slice(runEnd, runEnd + 2));

  // Single-marker intraword runs are definitely literal (`snake_case`,
  // `foo*bar*baz`). Double-marker runs are still allowed so bold can end next
  // to a following word (`**bold**text`).
  const intraword = runLength === 1 && beforeWord && afterWord;
  // Punctuation-only runs stay literal. Search both directions so a closing
  // marker after punctuation in real text still works, as in **word:** **next**.
  let punctuationOnly = false;
  if (!beforeWord && !afterWord) {
    let forwardOK = true;
    for (let i = runEnd; i < state.posMax; i++) {
      if (state.src.charCodeAt(i) === marker) break;
      if (WORD_START.test(state.src.slice(i, i + 2))) {
        forwardOK = false;
        break;
      }
    }
    if (forwardOK) {
      punctuationOnly = true;
      for (let i = start - 1; i >= 0; i--) {
        if (state.src.charCodeAt(i) === marker) break;
        if (WORD_START.test(state.src.slice(i, i + 2))) {
          punctuationOnly = false;
          break;
        }
      }
    }
  }
  if (intraword || punctuationOnly) {
    if (!silent) state.pending += state.src.slice(start, runEnd);
    state.pos = runEnd;
    return true;
  }

  return false;
}

let md: MarkdownIt | null = null;
let codeHighlighting: CodeHighlightingModule | null = null;

// 【本地改动，2026-10-03 恢复】数学公式（KaTeX）：math_inline 规则把 $...$ /
// $$...$$ 捕获为安全占位符，renderMarkdown 后处理阶段用 katex 渲染成 HTML。
// 安全：只用 katex 默认渲染（未启用 mhchem / html 插件，输出不含 <script>）；
// throwOnError=false 防恶意/畸形输入导致崩溃（恶意输入渲染为 TeX 错误框）；
// 行内 $...$ 要求内容含字母或 LaTeX 运算符才触发，避免聊天中 $10 等金额被误识别。
const MATH_PLACEHOLDER_RE = /<span class="math" data-latex="([^"]*)" data-math-type="(\w+)"><\/span>/g;
// 【本地改动 2026-10-19】标记单行内联渲染模式（renderInlineMarkdown，用于顶栏 MOTD 等
// 单行同步预览）：在该模式下跳过异步 KaTeX 占位符与块级 <img> 展开，避免产出空 <span>
// 吞掉文字或把单行顶栏撑破。
const INLINE_ONLY_ENV_KEY = 'inlineOnly';

let katexRenderer: ((latex: string, opts: { throwOnError: boolean; displayMode: boolean }) => string) | null = null;
let katexLoading = false;

function hasMathyContent(latex: string): boolean {
  // Inline $...$ 需含字母或 LaTeX 运算符才触发公式模式；纯数字/空白/标点视为
  // 普通文本（$10、$5.00 等金额），避免聊天中金额被误识别。$$...$$ 不受此限。
  return /[a-zA-Z\\^_{}&%]/.test(latex);
}

function decodeHtmlEntities(value: string): string {
  // 仅解码 escapeHtml() 生成的标准实体；我们控制编码端，无需通用解析器。
  return value
    .replaceAll('&amp;', '&')
    .replaceAll('&lt;', '<')
    .replaceAll('&gt;', '>')
    .replaceAll('&quot;', '"')
    .replaceAll('&#39;', "'");
}

function mathInline(state: StateInline, silent: boolean): boolean {
  if (state.env?.[INLINE_ONLY_ENV_KEY] === true) return false;
  const start = state.pos;
  if (start >= state.posMax) return false;
  const first = state.src.charCodeAt(start);
  if (first !== 0x24) return false; // not $

  // Escaped `\$`（escape 规则虽禁用，防御性处理）。
  if (start > 0 && state.src.charCodeAt(start - 1) === 0x5c) return false;

  // 判断是 $$...$$（独立行）还是 $...$（行内），并扫描闭合符。
  if (start + 1 < state.posMax && state.src.charCodeAt(start + 1) === 0x24) {
    // $$...$$ 独立行公式：消费开头的 $$，向后找下一个未转义的 $$ 作为闭合。
    let close = start + 2;
    while (close < state.posMax) {
      const c = state.src.charCodeAt(close);
      if (c === 0x24 && close + 1 < state.posMax && state.src.charCodeAt(close + 1) === 0x24) {
        break;
      }
      if (c === 0x5c) close++; // 跳过反斜杠转义
      close++;
    }
    if (close >= state.posMax) return false; // 无闭合 $$
    const latex = state.src.slice(start + 2, close);
    if (silent) {
      state.pos = close + 2;
      return true;
    }
    if (!hasMathyContent(latex)) {
      // 纯数字/符号：视为普通文本，原样输出整段（含 $$ 边界）。
      state.pending += state.src.slice(start, close + 2);
      state.pos = close + 2;
      return true;
    }
    // 用 state.push 推 html_inline token：state.pending 里的原始 HTML 会被
    // markdown-it 转义成 &lt;span&gt;，占位符正则匹配不上；html_inline token
    // 内容作为原始 HTML 落地，占位符可被 replaceMathPlaceholders 正确替换。
    const placeholder = state.push('html_inline', '', 0);
    placeholder.content = `<span class="math" data-latex="${escapeHtml(latex)}" data-math-type="display"></span>`;
    state.pos = close + 2;
    return true;
  }

  // $...$ 行内公式：下一个 $ 且其后非 $ 的即为闭合。
  let close = start + 1;
  while (close < state.posMax) {
    const c = state.src.charCodeAt(close);
    if (c === 0x24) break;
    if (c === 0x5c) close++; // 跳过反斜杠转义
    close++;
  }
  if (close >= state.posMax) return false; // 无闭合 $
  const latex = state.src.slice(start + 1, close);
  // 【本地改动 2026-10-19】遵循 Pandoc tex_math_dollars 边界规则：行内 $...$
  // 开头 $ 后不能紧跟空白、闭合 $ 前不能紧邻空白、闭合 $ 后不能紧跟数字（0-9）。
  // 踩坑：此前形如 "from $10 to $20" 的价格区间因中间含字母 "to" 通过了
  // hasMathyContent，导致 `$10 to $` 被误识别为公式并吞掉美元符号。
  const nextAfterClose = close + 1 < state.src.length ? state.src[close + 1]! : '';
  const validDollarBoundaries =
    latex.length > 0 &&
    !/^\s/.test(latex) &&
    !/\s$/.test(latex) &&
    !/^[0-9]/.test(nextAfterClose);
  if (silent) {
    if (!validDollarBoundaries || !hasMathyContent(latex)) return false;
    state.pos = close + 1;
    return true;
  }
  if (!validDollarBoundaries || !hasMathyContent(latex)) {
    // 内容不满足行内公式边界或不含字母/运算符：视为普通文本，仅输出开头 $（让剩余
    // 内容被重新解析，从而允许 $10 $a^2$ 或 "$10 to $20" 中后续文本/公式被正确处理）。
    state.pending += state.src.slice(start, start + 1);
    state.pos = start + 1;
    return true;
  }
  const inlinePlaceholder = state.push('html_inline', '', 0);
  inlinePlaceholder.content = `<span class="math" data-latex="${escapeHtml(latex)}" data-math-type="inline"></span>`;
  state.pos = close + 1;
  return true;
}

async function ensureKatexReady(): Promise<void> {
  if (katexRenderer) return;
  if (katexLoading) {
    // 等待进行中的加载完成。
    while (katexLoading && !katexRenderer) {
      await new Promise((r) => setTimeout(r, 10));
    }
    return;
  }
  katexLoading = true;
  try {
    // CSS 懒加载：浏览器环境 Vite 会注入 <link>；Node 测试环境（server 项目）
    // 不支持动态 import CSS，静默跳过——公式仍能渲染，仅缺样式（测试不关心样式）。
    try {
      await import('katex/dist/katex.min.css');
    } catch {
      /* CSS unavailable in this environment; katex HTML output still valid. */
    }
    const katexModule = await import('katex');
    katexRenderer = katexModule.renderToString;
  } finally {
    katexLoading = false;
  }
}

async function replaceMathPlaceholders(html: string): Promise<string> {
  if (!html.includes('class="math"')) return html;
  await ensureKatexReady();
  if (!katexRenderer) return html;
  return html.replace(MATH_PLACEHOLDER_RE, (_match, escapedLatex, blockType) => {
    const latex = decodeHtmlEntities(escapedLatex);
    const displayMode = blockType === 'display';
    const render = katexRenderer!;
    return render(latex, { throwOnError: false, displayMode });
  });
}

type LowlightText = {
  type: 'text';
  value: string;
};

type LowlightElement = {
  type: 'element';
  tagName: string;
  properties?: Record<string, unknown>;
  children?: LowlightNode[];
};

type LowlightNode =
  | LowlightText
  | LowlightElement
  | {
      type: string;
      children?: LowlightNode[];
    };

function escapeHtml(value: string): string {
  return value
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;');
}

function escapeAttribute(value: string): string {
  // HTML normalizes literal CR/CRLF before parsing attributes. An entity keeps
  // carriage-return commands intact when code is copied from data-copy-source.
  return escapeHtml(value).replaceAll("'", '&#39;').replaceAll('\r', '&#13;');
}

function renderClassName(value: unknown): string | null {
  if (Array.isArray(value)) {
    const classes = value.filter((item): item is string => typeof item === 'string');
    return classes.length > 0 ? classes.join(' ') : null;
  }

  return typeof value === 'string' && value.length > 0 ? value : null;
}

function renderElementOpen(node: LowlightElement): string {
  const className = renderClassName(node.properties?.className);
  const classAttribute = className ? ` class="${escapeAttribute(className)}"` : '';
  return `<${node.tagName}${classAttribute}>`;
}

function isLowlightText(node: LowlightNode): node is LowlightText {
  return node.type === 'text';
}

function isLowlightElement(node: LowlightNode): node is LowlightElement {
  return node.type === 'element';
}

function renderLowlightLines(nodes: LowlightNode[]): string[] {
  const lines = [''];

  function append(value: string) {
    lines[lines.length - 1] += value;
  }

  function renderNode(node: LowlightNode, activeOpen: string, activeClose: string) {
    if (isLowlightText(node)) {
      const parts = node.value.replaceAll('\t', '    ').split('\n');

      for (let i = 0; i < parts.length; i++) {
        if (i > 0) {
          append(activeClose);
          lines.push(activeOpen);
        }
        append(escapeHtml(parts[i]));
      }
      return;
    }

    if (isLowlightElement(node)) {
      const open = renderElementOpen(node);
      const close = `</${node.tagName}>`;
      append(open);

      for (const child of node.children ?? []) {
        renderNode(child, `${activeOpen}${open}`, `${close}${activeClose}`);
      }

      append(close);
      return;
    }

    for (const child of 'children' in node ? (node.children ?? []) : []) {
      renderNode(child, activeOpen, activeClose);
    }
  }

  for (const node of nodes) {
    renderNode(node, '', '');
  }

  return lines;
}

function renderPlainCodeLines(code: string): string[] {
  return code.replaceAll('\t', '    ').split('\n').map(escapeHtml);
}

function renderCodeCopyButton(): string {
  const label = escapeAttribute(m('common.copy_to_clipboard'));
  return `<button type="button" class="markdown-code-copy copy-feedback attachment-action-button" data-markdown-copy aria-label="${label}" title="${label}"><span data-copy-icon class="iconify icon-[uil--copy] text-sm" aria-hidden="true"></span><span data-copy-check class="iconify icon-[uil--check] text-sm text-action" aria-hidden="true"></span></button>`;
}

type ArtifactPreview = {
  available: boolean;
  presentation: ArtifactFence['presentation'];
  content?: string;
};

/** Visual-only frames retain raw source for rendering and failure recovery, without code UI. */
function renderCodeFrame(code: string, language: string, artifact?: ArtifactPreview): string {
  const visual = artifact?.available && artifact.presentation === 'visual';
  const attributes = artifact
    ? ` data-artifact="${language}" data-presentation="${visual ? 'visual' : 'code'}"`
    : '';
  const content = visual
    ? `<div data-code-panel="render">${artifact.content ?? ''}</div>`
    : renderCodeFrameContents(code, language, artifact);
  // Code frames are preview frames. A source/render tab list groups two of the
  // three preview actions, so the frame states the count that sizes the pill.
  // Visual frames keep it for their source fallback.
  const count = artifact ? ' style="--preview-actions-count:3"' : '';
  return `<div class="markdown-code-frame group/preview relative"${count}${attributes}${visual ? ` data-artifact-source="${escapeAttribute(code)}"` : ''}>${content}</div>\n`;
}

/** Source fallback markup for the audited MarkdownHtml sink, built only after a visual fails. */
export function renderArtifactFallback(code: string, language: string): string {
  return renderCodeFrameContents(code, language, { available: false, presentation: 'code' });
}

function renderCodeFrameContents(
  code: string,
  language: string,
  artifact?: ArtifactPreview
): string {
  const sourceLabel = escapeAttribute(m('common.code_source'));
  const renderLabel = escapeAttribute(m('common.code_render'));
  const tabs = artifact
    ? `<div role="tablist" aria-label="${escapeAttribute(language)}"><button type="button" role="tab" class="attachment-action-button" data-code-tab="source" aria-label="${sourceLabel}" title="${sourceLabel}" aria-selected="true" tabindex="0"><span class="iconify icon-[uil--brackets-curly] text-sm" aria-hidden="true"></span></button><button type="button" role="tab" class="attachment-action-button" data-code-tab="render" aria-label="${renderLabel}" title="${renderLabel}" aria-selected="false" tabindex="-1"${artifact.available ? '' : ' disabled'}><span class="iconify icon-[uil--eye] text-sm" aria-hidden="true"></span></button></div>`
    : '';
  // The preview header holds the language label and the preview actions.
  return `<div class="markdown-code-header preview-header"><span class="markdown-code-language">${escapeHtml(language)}</span></div><div class="preview-actions">${tabs}${renderCodeCopyButton()}</div><div data-code-panel="source">${renderCodeFence(code, language)}</div>${artifact ? `<div data-code-panel="render" hidden>${artifact.content ?? ''}</div><p class="markdown-code-error" role="status"${artifact.available ? ' hidden' : ''}>${escapeHtml(m('common.code_render_failed'))}</p>` : ''}`;
}

function renderCodeFence(code: string, rawLanguage: string): string {
  const displayLanguage = normalizeCodeLanguage(rawLanguage);
  const resolvedLanguage = codeHighlighting?.resolveCodeLanguage(displayLanguage);
  const displayCode = code.replace(/\r?\n$/, '');
  const lines =
    resolvedLanguage && codeHighlighting?.lowlight.registered(displayLanguage)
      ? renderLowlightLines(
          (
            codeHighlighting.lowlight.highlight(displayLanguage, displayCode) as {
              children: LowlightNode[];
            }
          ).children
        )
      : resolvedLanguage && codeHighlighting?.lowlight.registered(resolvedLanguage)
        ? renderLowlightLines(
            (
              codeHighlighting.lowlight.highlight(resolvedLanguage, displayCode) as {
                children: LowlightNode[];
              }
            ).children
          )
        : renderPlainCodeLines(displayCode);
  const lineHtml = lines
    .map(
      (line, index) =>
        `<span class="line"><span class="markdown-code-line-number" data-line="${index + 1}" aria-hidden="true"></span>${line}</span>`
    )
    .join('');

  // Copy the parser's code content before display-only newline and tab changes.
  return `<pre class="hljs markdown-code" data-language="${escapeAttribute(displayLanguage)}" data-copy-source="${escapeAttribute(code)}" style="--code-line-digits:${String(lines.length).length}"><code class="language-${escapeAttribute(displayLanguage)}" tabindex="0">${lineHtml}</code></pre>`;
}

function normalizeCodeLanguage(language: string | null | undefined): string {
  const token = language
    ?.trim()
    .toLowerCase()
    .match(/[a-z0-9+#_.-]+/)?.[0];
  return token || 'text';
}

function extractFenceLanguages(markdown: string): string[] {
  const languages = new Set<string>();
  const fencePattern = /^[ \t]*(```|~~~)[ \t]*([^\s`~]*)/gm;
  let match: RegExpExecArray | null;

  while ((match = fencePattern.exec(markdown))) {
    languages.add(normalizeCodeLanguage(match[2]));
  }

  return [...languages];
}

function isLineBreakToken(token: Token): boolean {
  return token.type === 'softbreak' || token.type === 'hardbreak';
}

function isWhitespaceOnlyInlineSegment(tokens: Token[]): boolean {
  return tokens.every((token) => {
    if (token.type === 'text' || token.type === 'text_special') {
      return token.content.trim().length === 0;
    }
    return token.type.endsWith('_open') || token.type.endsWith('_close');
  });
}

function lineAfterBreakIsWhitespaceOnly(tokens: Token[], idx: number): boolean {
  let lineEnd = idx + 1;
  while (lineEnd < tokens.length && !isLineBreakToken(tokens[lineEnd])) lineEnd++;
  return isWhitespaceOnlyInlineSegment(tokens.slice(idx + 1, lineEnd));
}

function renderChatLineBreak(tokens: Token[], idx: number): string {
  return lineAfterBreakIsWhitespaceOnly(tokens, idx) ? '' : '<br>\n';
}

function renderParagraphOpen(tokens: Token[], idx: number): string {
  return tokens[idx].hidden ? '<span class="list-item-content">' : '<p>';
}

function renderParagraphClose(tokens: Token[], idx: number): string {
  return tokens[idx].hidden ? '</span>\n' : '</p>\n';
}

function normalizeInlineNonBreakingSpaces(state: StateCore): void {
  for (let i = 0; i < state.tokens.length; i++) {
    const token = state.tokens[i];
    if (token.type !== 'inline') continue;
    for (const child of token.children ?? []) {
      if (child.type === 'text' || child.type === 'text_special') {
        child.content = child.content.replaceAll('\u00A0', ' ');
      }
    }
    if (isWhitespaceOnlyInlineSegment(token.children ?? [])) {
      if (state.tokens[i - 1]?.type === 'paragraph_open') state.tokens[i - 1].hidden = true;
      if (state.tokens[i + 1]?.type === 'paragraph_close') state.tokens[i + 1].hidden = true;
    }
  }
}

async function ensureFenceLanguagesLoaded(languages: string[]): Promise<void> {
  if (languages.length === 0) return;

  codeHighlighting ??= await import('$lib/codeHighlighting');
  await codeHighlighting.ensureCodeLanguagesLoaded(languages);
}

/**
 * Base URL of Chatto's image proxy. Every inline `![]()` image is rewritten
 * through it so the viewer's IP/Referer is hidden from the original source
 * host. The proxy re-fetches the original using the `proxy_host` and
 * `proxy_scheme` params; the original path/query are preserved and any
 * fragment stays at the end.
 */
// 【本地改动，2026-10-03 恢复】内联图片统一走该图片代理：隐藏观看者的 IP/Referer，
// 避免消息正文直接暴露原始图片 host。用 URL + searchParams 保留原始 path/query，
// 并追加 proxy_host / proxy_scheme，fragment 留在最末尾。踩坑：带端口的 host 会被
// searchParams 编码成 host%3Aport（`:` → `%3A`），代理端按 query param 正常解码即可。
// 边界：仅影响消息正文 inline image；现有附件（独立签名 URL + MessageAttachments
// 渲染）完全不受影响。
const IMAGE_PROXY_BASE = 'https://proxy.moonchan.xyz';

// 【本地改动，2026-10-03 恢复】把原始图片 src 重写为代理 URL；非 http(s)
// （含 javascript:/data:/相对路径/ftp:/mailto: 等）一律返回 '#'，与 image 渲染器的
// 安全兜底一致。markdown-it 自带 validateLink 已先拦掉 javascript:/vbscript:/file:/
// data: 等危险协议，这里再锁死 http(s)。
// src 本就指向图片代理自身时不再套一层代理，原样直通（否则 proxy_host 写成
// proxy.moonchan.xyz 自引用形成环/404/超时）；只按 hostname 判定，保留用户原始
// query 与 fragment。
function proxyImageSource(src: string): string {
  let original: URL;
  try {
    original = new URL(src);
  } catch {
    return '#';
  }
  if (original.protocol !== 'http:' && original.protocol !== 'https:') {
    return '#';
  }
  const proxyHostname = new URL(IMAGE_PROXY_BASE).hostname;
  if (original.hostname === proxyHostname) {
    return src;
  }
  const proxy = new URL(IMAGE_PROXY_BASE);
  proxy.pathname = original.pathname;
  proxy.search = original.search;
  proxy.searchParams.set('proxy_host', original.host);
  proxy.searchParams.set('proxy_scheme', original.protocol === 'https:' ? 'https' : 'http');
  proxy.hash = original.hash;
  return proxy.toString();
}

// 【本地改动 2026-10-19】检测当前 inline token 是否已处于外层 Markdown 链接
// （如 `[![alt](img)](url)`）的 `link_open`..`link_close` 区间内。
// 目的/踩坑：HTML5 规范严禁 `<a>` 标签嵌套。若不对已处于外层链接内的图片跳过二次
// `<a>` 包裹，输出的 `<a href="outer"><a href="img"><img ...></a></a>` 会被
// 浏览器和 DOMParser（parseTrustedMarkdownHtml）在第二个 `<a>` 处强制闭合外层
// `<a>`，导致用户点击带链图片时跳转到图片源地址而非外层目标链接，且图片后的链接
// 文字脱离 `<a>` 变成普通文本。
function isInsideLink(tokens: Token[], idx: number): boolean {
  let linkDepth = 0;
  for (let i = 0; i < idx; i++) {
    if (tokens[i].type === 'link_open') linkDepth++;
    else if (tokens[i].type === 'link_close') linkDepth = Math.max(0, linkDepth - 1);
  }
  return linkDepth > 0;
}

/**
 * Initialize the markdown-it instance.
 * Called once on first render.
 */
function initialize(): void {
  if (md) return;

  md = new MarkdownIt({
    html: false, // Disable HTML tags in source
    linkify: true, // Auto-convert URLs to links
    breaks: true // Convert \n to <br>
  });

  configureMarkdownLinks(md);

  // markdown-it pads short table rows to the header width. Without a guard, a
  // tiny table source can therefore expand into hundreds of thousands of DOM
  // nodes. Resolve the built-in rule through the public ruler API, then bound
  // it before token allocation while preserving its normal parsing behavior.
  const tableRules = new MarkdownIt().block.ruler;
  tableRules.enableOnly(['table']);
  const tableRule = tableRules.getRules('')[0] as MarkdownBlockRule | undefined;
  if (!tableRule) throw new Error('markdown-it table rule is unavailable');
  md.block.ruler.at('table', boundedTableRule(tableRule), {
    alt: ['paragraph', 'reference']
  });

  // Disable unwanted syntax - only keep what we explicitly want
  md.disable([...DISABLED_RULES]);

  // Named footnotes share the normal block and inline formatting rules.
  // Keep Pandoc's inline-note extension disabled so renderInlineMarkdown
  // cannot emit references without a corresponding footnote section.
  md.use(footnotePlugin);
  md.disable('footnote_inline');
  const renderFootnoteOpen = md.renderer.rules.footnote_open!;
  md.renderer.rules.footnote_open = (tokens, idx, options, env, self) =>
    renderFootnoteOpen(tokens, idx, options, env, self).replace(
      'class="footnote-item"',
      'class="footnote-item" tabindex="-1"'
    );

  // Restrict `*` and `_` emphasis to word boundaries. Prevents intraword
  // emphasis (e.g. `snake_case`, `foo*bar*baz`) and emphasis between
  // punctuation (e.g. the underscores in `¯\_(ツ)_/¯`) from being parsed
  // as italics. Inserted before the `emphasis` rule so non-boundary marker
  // runs are consumed as literal text.
  md.inline.ruler.before('emphasis', 'word_boundary_emphasis', wordBoundaryEmphasis);

  // 【本地改动，2026-10-03 恢复】数学公式：注册 math_inline 规则，在 emphasis
  // 之前捕获 $...$ / $$...$$ 为安全占位符（渲染见 replaceMathPlaceholders）。
  md.inline.ruler.before('emphasis', 'math_inline', mathInline);

  // 【本地改动 2026-12-13 合并上游】上游新增 `__下划线__` → <u> 的渲染覆盖；它只改
  // renderer 规则，与上面注册的 math_inline inline 规则互不干扰，两者同时保留。
  // Reuse emphasis parsing so code, link destinations, and literal marker runs
  // stay untouched. Only paired double underscores change their rendered tag.
  for (const type of ['strong_open', 'strong_close']) {
    md.renderer.rules[type] = (tokens, index, options, _env, self) => {
      if (tokens[index].markup === '__') tokens[index].tag = 'u';
      return self.renderToken(tokens, index, options);
    };
  }

  // CommonMark decodes entities in prose but leaves them literal in code. Turn
  // decoded NBSPs into collapsible spaces only in ordinary inline text so long
  // `&nbsp;` runs cannot create giant blank message rows without corrupting
  // code samples that intentionally contain the entity source.
  md.core.ruler.after('inline', 'normalize_non_breaking_spaces', normalizeInlineNonBreakingSpaces);
  // Recognize @mentions in the token tree after linkify, so URLs, links,
  // code, and blockquotes keep their text. See `$lib/markdownMentions`.
  md.use(mentionPlugin);
  md.use(emojiPlugin);
  md.renderer.rules.fence = (tokens, index, _options, env) => {
    const token = tokens[index];
    const hint = parseArtifactFence(token.info);
    const language = normalizeCodeLanguage(token.info);
    if (!hint) return renderCodeFrame(token.content, language);
    const { presentation } = hint;
    if (language === 'mermaid') {
      const count = (env[mermaidPreviewCountKey] as number | undefined) ?? 0;
      const available = count < MAX_MERMAID_PREVIEWS && isMermaidSourceAllowed(token.content);
      if (available) env[mermaidPreviewCountKey] = count + 1;
      return renderCodeFrame(token.content, language, { available, presentation });
    }
    // SVG stays an image resource, never inline HTML, an object, or an iframe.
    if (language === 'svg') {
      const count = (env[svgPreviewCountKey] as number | undefined) ?? 0;
      const available = count < MAX_SVG_PREVIEWS && token.content.length <= MAX_SVG_SOURCE_LENGTH;
      if (available) env[svgPreviewCountKey] = count + 1;
      return renderCodeFrame(token.content, language, { available, presentation });
    }
    const art: string | undefined = env[ansiArtKey]?.get(token);
    return renderCodeFrame(token.content, language, {
      available: art !== undefined,
      presentation,
      content:
        art === undefined
          ? ''
          : `<pre class="markdown-code markdown-ansi"><code tabindex="0">${art}</code></pre>`
    });
  };
  md.renderer.rules.softbreak = renderChatLineBreak;
  md.renderer.rules.hardbreak = renderChatLineBreak;
  md.renderer.rules.table_open = () => '<div class="table-scroll" tabindex="0"><table>\n';
  md.renderer.rules.table_close = () => '</table></div>\n';
  // Markdown-it hides paragraph tags in tight lists. Keep their inline content
  // grouped so ordered-list grid markers do not turn each inline element into
  // a separate grid row.
  md.renderer.rules.paragraph_open = renderParagraphOpen;
  md.renderer.rules.paragraph_close = renderParagraphClose;
  md.renderer.rules.code_block = (tokens, idx) => {
    const code = tokens[idx].content;
    return renderCodeFrame(code, 'text');
  };

  // Customize link rendering for security
  const defaultLinkRender =
    md.renderer.rules.link_open ||
    function (tokens, idx, options, _env, self) {
      return self.renderToken(tokens, idx, options);
    };

  md.renderer.rules.link_open = function (tokens, idx, options, env, self) {
    const token = tokens[idx];
    const hrefIndex = token.attrIndex('href');
    if (hrefIndex >= 0) {
      const href = token.attrs![hrefIndex][1];
      if (!/^mailto:/i.test(href)) {
        const target = renderedLinkTarget(href);
        token.attrSet('data-content-href', href);
        if (token.markup === 'linkify' || token.markup === 'autolink') {
          token.attrSet('data-entity-autolink', '');
        }
        token.attrSet('href', target.href);
        if (target.target) token.attrSet('target', target.target);
        if (target.rel) token.attrSet('rel', target.rel);
      }
    }

    return defaultLinkRender(tokens, idx, options, env, self);
  };

  // 【本地改动，2026-10-03 恢复，2026-10-19 对齐附件图片渲染体验】内联图片渲染：
  // 1. 先把 src 经代理重写（proxyImageSource），加固输出标签（loading=lazy /
  //    referrerpolicy=no-referrer / rel=noopener noreferrer）。
  // 2. 与 MessageAttachments.svelte 的附件图片渲染方式保持一致（限高、左右滚动、点击大图）：
  //    - 限高：单图最大高度 200px（SINGLE_THUMB_MAX_HEIGHT = 200）、最大宽度 480px
  //      （LANDSCAPE_THUMB_MAX_WIDTH = 480）；多图画廊固定高度 180px（GALLERY_THUMB_HEIGHT = 180）、
  //      宽度范围 72px～320px，统一使用 embed-frame 卡片边框与阴影。
  //    - 左右滚动：单图外层具备 overflow-x: auto; overscroll-behavior-x: contain，窄屏下宽图
  //      保持限高并可横向滚动；连续多张 ![]() 图片（同行空格、单换行或连续图片段落）由
  //      groupMarkdownImageGalleries 自动聚合为横向滚动图集（data-testid="message-image-gallery"）
  //      并附带左右边缘渐变遮罩。
  //    - 点击大图：外层 <a> 标记 class="markdown-image-link embed-frame" 与
  //      data-message-image-attachment，由 MarkdownHtml.svelte 拦截普通左键点击并弹出
  //      AttachmentModal + ZoomableImage 灯箱大图查看器（支持滚轮/双指/双击缩放、拖拽平移、
  //      多图左右翻页与原图下载；修饰键点击或灯箱下载按钮仍可打开 cleanUrl）。
  const defaultImageRender =
    md.renderer.rules.image ||
    function (tokens, idx, options, _env, self) {
      return self.renderToken(tokens, idx, options);
    };

  md.renderer.rules.image = function (tokens, idx, options, env, self) {
    const token = tokens[idx];
    // 【本地改动 2026-10-19】单行内联预览模式（如顶栏 MOTD）不出块级 <img> 与外层 <a>，
    // 仅渲染图片的纯文本 alt（若无 alt 则为空），防止图片撑破单行顶栏或拦截弹窗点击。
    if (env?.[INLINE_ONLY_ENV_KEY] === true) {
      return escapeHtml(token.content || '');
    }
    const srcIndex = token.attrIndex('src');
    let originalSrc = '';
    let proxiedSrc = '#';
    if (srcIndex >= 0) {
      originalSrc = token.attrs![srcIndex][1];
      proxiedSrc = proxyImageSource(originalSrc);
      token.attrs![srcIndex][1] = proxiedSrc;
    }
    // Drop the optional title to avoid tooltip injection/abuse.
    const titleIndex = token.attrIndex('title');
    if (titleIndex >= 0) token.attrs!.splice(titleIndex, 1);
    token.attrSet('loading', 'lazy');
    token.attrSet('referrerpolicy', 'no-referrer');
    token.attrSet('rel', 'noopener noreferrer');
    token.attrSet(
      'style',
      'display: block; width: auto; height: auto; max-width: 480px; max-height: 200px; object-fit: contain; cursor: pointer;'
    );

    const imgHtml = defaultImageRender(tokens, idx, options, env, self);
    // 【本地改动 2026-10-19】仅当代理重写未降级为 '#'（即确认为合法 http/https 图片源）
    // 且当前图片未处于外层 Markdown 链接（[![alt](img)](url)）内部时，才包裹原图 <a>。
    if (proxiedSrc !== '#' && originalSrc && !isInsideLink(tokens, idx)) {
      let cleanUrl: string;
      try {
        const urlObj = new URL(originalSrc);
        if (urlObj.protocol !== 'http:' && urlObj.protocol !== 'https:') {
          return imgHtml;
        }
        cleanUrl = urlObj.origin + urlObj.pathname + urlObj.search;
      } catch {
        // 无效 URL 则不包裹链接。
        return imgHtml;
      }
      return `<a href="${escapeAttribute(cleanUrl)}" target="_blank" rel="noopener noreferrer" class="markdown-image-link embed-frame" data-message-image-attachment style="display: inline-block; max-width: 100%; max-height: 200px; overflow-x: auto; overscroll-behavior-x: contain; vertical-align: bottom;">${imgHtml}</a>`;
    }
    return imgHtml;
  };
}

/**
 * Renders inline formatting and safe links on one line, without block markup.
 * `@handle` stays plain text.
 */
export function renderInlineMarkdown(body: string): string {
  initialize();
  return md!.renderInline(body.replace(/[\r\n]+/g, ' '), { [INLINE_ONLY_ENV_KEY]: true });
}

/**
 * Returns the `@handle` mentions of a message body, deduplicated, in order of
 * appearance. The renderer parses the body with the same rules, so these are
 * exactly the mention candidates that `renderMarkdown` emits with
 * `{ mentions: true }`.
 */
export function extractMarkdownMentions(body: string): string[] {
  if (!body.includes('@')) return [];
  initialize();
  return collectMentionHandles(md!.parse(body, { [MENTIONS_ENV_KEY]: true }));
}

/** Options for {@link renderMarkdown}. */
export type RenderMarkdownOptions = {
  /**
   * Marks `@handle` mentions as unresolved candidates for
   * `resolveRenderedMentions` in `$lib/mentions`. Only message bodies have
   * mentions; the default leaves `@handle` as plain text.
   */
  mentions?: boolean;
};

const MARKDOWN_IMAGE_LINK_UNIT =
  '<a\\b[^>]*\\bclass="markdown-image-link\\b[^>]*><img\\b[^>]*><\\/a>';
const ADJACENT_IMAGE_PARAGRAPHS_RE = new RegExp(
  `(${MARKDOWN_IMAGE_LINK_UNIT})\\s*<\\/p>\\n<p>\\s*(?=${MARKDOWN_IMAGE_LINK_UNIT})`,
  'g'
);
const CONSECUTIVE_MARKDOWN_IMAGES_RE = new RegExp(
  `${MARKDOWN_IMAGE_LINK_UNIT}(?:(?:\\s|<br>\\n?)+${MARKDOWN_IMAGE_LINK_UNIT})+`,
  'g'
);
const SINGLE_MARKDOWN_IMAGE_RE = new RegExp(MARKDOWN_IMAGE_LINK_UNIT, 'g');

// 【本地改动 2026-10-19】将连续 2 张及以上的 Markdown 内联图片（同行空格分隔、单换行分隔、
// 或相邻纯图片段落）聚合为与 MessageAttachments.svelte 一致的横向滚动图集容器：
// - 使用 <span>（配合 display: block / flex）而非 <div>，保证置于 <p> 内时仍是合法的
//   HTML5 phrasing content，避免 DOMParser（parseTrustedMarkdownHtml）在二次解析时把
//   <p> 拆碎产生多余空段落。
// - 图集容器带 data-testid="message-image-gallery" 及左右渐隐遮罩，由 MarkdownHtml.svelte
//   挂载 trackScrollEdges('x', ...) 实时更新滚动边缘指示。
function groupMarkdownImageGalleries(html: string): string {
  if (!html.includes('markdown-image-link')) return html;

  let merged = html;
  let previous = '';
  while (merged !== previous) {
    previous = merged;
    merged = merged.replace(ADJACENT_IMAGE_PARAGRAPHS_RE, '$1\n');
  }

  return merged.replace(CONSECUTIVE_MARKDOWN_IMAGES_RE, (groupMatch) => {
    const items = groupMatch.match(SINGLE_MARKDOWN_IMAGE_RE);
    if (!items || items.length < 2) return groupMatch;
    return (
      '<span class="markdown-image-gallery-container relative my-1.5 block w-full max-w-full min-w-0">' +
      '<span class="markdown-image-gallery block w-full overflow-x-auto overscroll-x-contain" data-testid="message-image-gallery">' +
      `<span class="markdown-image-gallery-track flex w-max min-w-full gap-3 p-1">${items.join('')}</span>` +
      '</span>' +
      '<span aria-hidden="true" data-testid="message-image-gallery-start-fade" class="markdown-image-gallery-fade-start pointer-events-none absolute inset-y-0 start-0 z-10 w-8 bg-gradient-to-r from-background to-transparent opacity-0 transition-opacity group-hover/msg:from-surface rtl:bg-gradient-to-l"></span>' +
      '<span aria-hidden="true" data-testid="message-image-gallery-end-fade" class="markdown-image-gallery-fade-end pointer-events-none absolute inset-y-0 end-0 z-10 w-8 bg-gradient-to-l from-background to-transparent opacity-0 transition-opacity group-hover/msg:from-surface rtl:bg-gradient-to-r"></span>' +
      '</span>'
    );
  });
}

/**
 * Renders markdown to HTML.
 */
export async function renderMarkdown(
  body: string,
  { mentions = false }: RenderMarkdownOptions = {}
): Promise<string> {
  try {
    await ensureFenceLanguagesLoaded(
      extractFenceLanguages(body).filter((language) => language !== 'ansi')
    );
    initialize();

    const env = { [MENTIONS_ENV_KEY]: mentions, [ansiArtKey]: new Map<Token, string>() };
    const tokens = md!.parse(body, env);
    // Work from parsed fences so quoted/list blocks work and inline examples do
    // not load the terminal parser. Keep the results local to this render call.
    const fences = tokens.filter(
      (token) => token.type === 'fence' && parseArtifactFence(token.info)?.language === 'ansi'
    );
    if (fences.length) {
      const { renderAnsiArt, MAX_SOURCE_LENGTH } = await import('$lib/ansiArt');
      const sourceEndings = body.match(/\r\n|\r|\n/g) ?? [];
      for (const token of fences) {
        // Markdown normalizes CR to LF. In a terminal, a bare CR moves to
        // column one without changing the row. Token maps count source lines,
        // including those split by CR, so restore their original separators.
        let line = (token.map?.[0] ?? 0) + 1;
        token.content = token.content.replace(/\n/g, () => sourceEndings[line++] ?? '\n');
      }
      for (const token of fences.slice(0, MAX_ANSI_BLOCKS)) {
        if (token.content.length > MAX_SOURCE_LENGTH) continue;
        env[ansiArtKey].set(token, await renderAnsiArt(token.content));
      }
    }
    // 【本地改动 2026-12-13 合并上游】上游把 renderMarkdown 改成 parse + renderer.render
    // （ANSI 艺术块预渲染）；fork 的两项后处理在其输出上继续执行：先把连续多张内联图片
    // 聚合为与附件一致的横向滚动图集（groupMarkdownImageGalleries），再把 $...$ /
    // $$...$$ 占位符替换为 KaTeX 生成的 HTML（懒加载，首屏 bundle 零开销）。
    let html = md!.renderer.render(tokens, md!.options, env);
    html = groupMarkdownImageGalleries(html);
    html = await replaceMathPlaceholders(html);
    return html;
  } catch (err) {
    console.error('[Markdown] renderMarkdown failed:', err, { bodyLength: body.length });
    throw err;
  }
}
