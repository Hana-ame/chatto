<!--
@component

Single audited sink for HTML produced by the full and restricted renderers in
`$lib/markdown`.

The markdown renderer disables source HTML and owns every tag/attribute it emits.
Keep all rendered markdown HTML flowing through this component so raw HTML usage
does not spread into feature components. Callers may pass only markdown renderer
output, plus the mention and edited-marker post-processing in the message path.
This component also owns link navigation, code copy actions, and footnote navigation. Footnote
targets are unique to each component, including when callers reuse rendered HTML.
【本地改动 2026-10-19】此外还负责内联 Markdown 图片的附件式灯箱大图查看器
（AttachmentModal + ZoomableImage，按需懒加载）。
-->
<script lang="ts">
  import { m } from '$lib/i18n/messages';
  import { trustedMarkdownHtml, parseTrustedMarkdownHtml } from '$lib/security/trustedHtml';
  import { renderArtifactFallback } from '$lib/markdown';
  import { toast } from '$lib/ui/toast';
  import { handleRenderedLinkClick } from '$lib/navigation/renderedLink';
  import { attachCodeFrames } from '$lib/markdownArtifacts';
  import { attachCodeScrollFades } from '$lib/markdownCodeScroll';
  import type { Attachment } from 'svelte/attachments';
  import { CopyFeedback } from '$lib/dom/actionFeedback';
  // 【本地改动 2026-12-13 合并上游】灯箱失败重试与内联图集滚动边缘仍需 fork 侧依赖。
  import LoadRetry from './LoadRetry.svelte';
  import { trackScrollEdges } from './scrollEdges';
  const feedback = new CopyFeedback();

  let {
    html,
    artifactOwner,
    enhanceLink
  }: {
    html: string;
    /** Loaded message identity; images and layouts can survive virtualized row remounts. */
    artifactOwner?: object;
    /** Optional message-owned enhancement; its lifetime follows this rendered HTML. */
    enhanceLink?: Attachment<HTMLAnchorElement>;
  } = $props();

  // 【本地改动 2026-10-19】灯箱条目：src 走图片代理，originalUrl 为未代理的原图地址。
  type MarkdownLightboxItem = {
    src: string;
    originalUrl: string;
    alt: string;
    filename: string;
    contentType: string;
  };

  const footnoteScope = $props.id();
  // Parent metadata updates can invalidate prop getters while their values stay
  // equal. Compare the values before creating another artifact attachment.
  const markup = $derived(html);
  const previewOwner = $derived(artifactOwner);
  const trusted = $derived(trustedMarkdownHtml(scopeFootnotes(markup)));

  // 【本地改动 2026-10-19】对齐附件图片「点击大图」交互：记录当前打开的 Markdown 内联图集
  // 与选中索引，复用 AttachmentModal (imageViewer) + ZoomableImage 渲染可缩放/平移/翻页的大图灯箱。
  let lightbox = $state<{ items: MarkdownLightboxItem[]; index: number } | null>(null);

  function extractImageFilename(url: string, alt: string, fallbackIndex: number): string {
    try {
      const parsed = new URL(url);
      const lastSegment = parsed.pathname.split('/').filter(Boolean).pop();
      if (lastSegment) {
        const decoded = decodeURIComponent(lastSegment).trim();
        if (decoded) return decoded;
      }
    } catch {
      /* ignore malformed URLs */
    }
    return alt || `image-${fallbackIndex}.png`;
  }

  function inferImageContentType(filename: string): string {
    const ext = filename.split('.').pop()?.toLowerCase();
    switch (ext) {
      case 'jpg':
      case 'jpeg':
        return 'image/jpeg';
      case 'gif':
        return 'image/gif';
      case 'webp':
        return 'image/webp';
      case 'avif':
        return 'image/avif';
      case 'svg':
        return 'image/svg+xml';
      default:
        return 'image/png';
    }
  }

  /** Keep failure markup in the same audited sink as the initial Markdown. */
  function showArtifactSource(frame: HTMLElement, source: string, language: string) {
    const fallback = renderArtifactFallback(source, language);
    frame.replaceChildren(...parseTrustedMarkdownHtml(fallback).body.childNodes);
    frame.dataset.presentation = 'code';
    delete frame.dataset.artifactSource;
    return attachCodeScrollFades(markup)(frame);
  }

  /** Qualifies only the numeric footnote attributes emitted by markdown-it. */
  function scopeFootnotes(value: string): string {
    return value.replace(
      /\b(id|href)="(#?)(fn(?:ref)?\d+(?::\d+)?)"/g,
      (_match, attribute: string, fragment: string, id: string) =>
        `${attribute}="${fragment}${footnoteScope}-${id}"`
    );
  }

  async function handleClick(event: MouseEvent) {
    const target = event.target;
    if (!(target instanceof Element)) return;

    const footnote = target.closest<HTMLAnchorElement>('.footnote-ref > a, a.footnote-backref');
    if (footnote) {
      // Handle this before message links or SvelteKit can navigate the route.
      event.preventDefault();
      event.stopPropagation();
      const href = footnote.getAttribute('href');
      const root = event.currentTarget;
      if (!href?.startsWith('#') || !(root instanceof HTMLDivElement)) return;
      const destination = root.querySelector<HTMLElement>(`#${CSS.escape(href.slice(1))}`);
      destination?.focus({ preventScroll: true });
      destination?.scrollIntoView({ block: 'nearest' });
      return;
    }

    // 【本地改动 2026-12-13 合并上游】内联图片灯箱拦截必须排在通用链接处理之前：
    // a.markdown-image-link 自身就是一个外链 <a>，若落到下面的 handleRenderedLinkClick
    // 分支会直接打开原图而非弹灯箱。
    // 【本地改动 2026-10-19】拦截对内联图片（a.markdown-image-link）的普通左键点击，
    // 阻止 MessageContent 跳新标签页，改为弹出与附件一致的灯箱大图查看器（支持缩放与多图翻页）。
    const imageLink = target.closest<HTMLAnchorElement>('a.markdown-image-link');
    if (
      imageLink &&
      event.button === 0 &&
      !event.metaKey &&
      !event.ctrlKey &&
      !event.shiftKey &&
      !event.altKey
    ) {
      const clickedImg = imageLink.querySelector<HTMLImageElement>('img');
      const clickedSrc = clickedImg?.getAttribute('src');
      if (clickedImg && clickedSrc && clickedSrc !== '#') {
        event.preventDefault();
        event.stopPropagation();
        const root = imageLink.closest('.markdown-html') ?? imageLink.parentElement;
        const allLinks = Array.from(
          root?.querySelectorAll<HTMLAnchorElement>('a.markdown-image-link') ?? [imageLink]
        );
        const items: MarkdownLightboxItem[] = [];
        let selectedIndex = 0;
        for (const link of allLinks) {
          const img = link.querySelector<HTMLImageElement>('img');
          const src = img?.getAttribute('src');
          if (!img || !src || src === '#') continue;
          if (link === imageLink) selectedIndex = items.length;
          const originalUrl = link.getAttribute('href') || src;
          const alt = img.getAttribute('alt')?.trim() || '';
          const filename = extractImageFilename(originalUrl, alt, items.length + 1);
          items.push({
            src,
            originalUrl,
            alt,
            filename,
            contentType: inferImageContentType(filename)
          });
        }
        if (items.length > 0) {
          lightbox = { items, index: selectedIndex };
        }
        return;
      }
    }

    const button = target.closest<HTMLButtonElement>('button[data-markdown-copy]');
    if (!button) {
      const anchor = target.closest('a');
      if (anchor?.href) handleRenderedLinkClick(event, anchor.dataset.contentHref ?? anchor.href);
      return;
    }

    event.preventDefault();
    event.stopPropagation();
    const code = button
      .closest('.markdown-code-frame')
      ?.querySelector('[data-copy-source]')
      ?.getAttribute('data-copy-source');
    if (code === null || code === undefined) return;

    try {
      await navigator.clipboard.writeText(code);
      if (button.isConnected) feedback.show(button, m('common.copied_to_clipboard'));
      toast.success(m('common.copied_to_clipboard'));
    } catch {
      toast.error(m('room.message.actions.copy_text_failed'));
    }
  }

  // Markdown actions come from the audited HTML renderer, so they use one
  // delegated listener on this component's DOM root.
  function attachMarkdownActions(element: HTMLDivElement) {
    // Reference trusted so scroll-edge observers re-bind when rendered HTML updates.
    void trusted;
    // Rerun after the HTML changes, and dispose mounted link content before replacement.
    const linkCleanups =
      enhanceLink && markup.includes('data-content-href=')
        ? Array.from(
            element.querySelectorAll<HTMLAnchorElement>('a[data-content-href]'),
            enhanceLink
          )
        : [];
    element.addEventListener('click', handleClick);
    // Block the message row's long-press/selection gestures, while letting
    // pointer events reach document-level outside-press dismissal handlers.
    const gestures = ['mousedown', 'mouseup', 'touchstart', 'touchend'] as const;
    const consumeControlGesture = (event: Event) => {
      if (
        event.target instanceof Element &&
        event.target.closest('.markdown-code-frame .preview-actions button')
      ) {
        event.stopPropagation();
      }
    };
    for (const type of gestures) element.addEventListener(type, consumeControlGesture);
    // 【本地改动 2026-12-13 合并上游】内联图集（连续多张 ![]()）的左右边缘渐隐指示。
    const cleanups: (() => void)[] = [];
    const tracks = element.querySelectorAll<HTMLElement>('.markdown-image-gallery-track');
    for (const track of tracks) {
      const container = track.closest('.markdown-image-gallery-container');
      const startFade = container?.querySelector<HTMLElement>(
        '[data-testid="message-image-gallery-start-fade"]'
      );
      const endFade = container?.querySelector<HTMLElement>(
        '[data-testid="message-image-gallery-end-fade"]'
      );
      const cleanup = trackScrollEdges('x', (edges) => {
        startFade?.classList.toggle('opacity-0', !edges.start);
        endFade?.classList.toggle('opacity-0', !edges.end);
      })(track);
      if (typeof cleanup === 'function') cleanups.push(cleanup);
    }
    return () => {
      for (const cleanup of linkCleanups) cleanup?.();
      for (const cleanup of cleanups) cleanup();
      feedback.dispose();
      element.removeEventListener('click', handleClick);
      for (const type of gestures) element.removeEventListener(type, consumeControlGesture);
    };
  }

  // Portal the lightbox out of `.prose` containers so prose typography/image
  // rules and parent click handlers (e.g. MessageContent) do not leak into it.
  function portalToBody(node: HTMLElement) {
    document.body.appendChild(node);
    return () => {
      node.remove();
    };
  }
</script>

<div
  class="markdown-html contents"
  {@attach attachMarkdownActions}
  {@attach attachCodeFrames(markup, footnoteScope, showArtifactSource, previewOwner)}
  {@attach attachCodeScrollFades(markup)}
>
  <!-- eslint-disable-next-line svelte/no-at-html-tags -- rendered markdown from `$lib/markdown`; see component docs above -->
  {@html trusted}
</div>

{#if lightbox}
  {@const activeItem = lightbox.items[lightbox.index]}
  {#if activeItem}
    <div class="contents" {@attach portalToBody}>
      <!-- 【本地改动 2026-10-20】灯箱组件必须懒加载。
           原因：MarkdownHtml 在 login/overview 等路由的首包图里可达（经 ServerGutter 的 MOTD
           单行预览链上来），AttachmentModal + ZoomableImage 若静态 import 会把整个大图查看器
           拉进首包，顶穿 `check-bundle-size` 预算。patch 0005 提交后 CI 实测
           login 338.4/337.0 KiB、overview 381.8/379.0 KiB 双 FAIL，`pnpm run build` 失败，
           连带 desktop 三个平台与全部 test-e2e 一起红。
           修法：沿用仓库既有 `{#await import()}` 模式（参见 MessageActionOverlays.svelte），
           分支渲染时才发 chunk 请求，因此只有首次点击图片才会加载它。
           验证（本地 pnpm run build，原始预算未改动）：login 335.2/337.0 PASS、
           overview 378.6/379.0 PASS、room 561.9/570.0 PASS、csp PASS —— 净回收约 3.2 KiB。
           踩坑：`{:catch}` 必须用 Svelte 5 的裸标识符 `{:catch error}`，不能写 `{:catch (error)}`；
           `{@render}` 只接受调用表达式，所以是 `{@render lightboxLoadError()}`。 -->
      {#await import('./AttachmentModal.svelte')}
        <!-- 待加载期不渲染任何 UI：模态框尚未弹出，缩略图仍在原位，无需占位。 -->
        <!-- 注意：pending 分支不能放 LoadRetry，否则「正在加载」和「加载失败」无法区分，
             组件测试里也会误判成网络错误。 -->
      {:then { default: AttachmentModal }}
        {#await import('./ZoomableImage.svelte') then { default: ZoomableImage }}
          <AttachmentModal
            filename={activeItem.filename}
            contentType={activeItem.contentType}
            description={activeItem.alt || undefined}
            size={null}
            sizeLoading={false}
            index={lightbox.index}
            count={lightbox.items.length}
            onnavigate={(direction) => {
              if (!lightbox) return;
              lightbox.index =
                (lightbox.index + direction + lightbox.items.length) % lightbox.items.length;
            }}
            downloadUrl={activeItem.originalUrl}
            imageViewer
            ondownload={() => {}}
            onclose={() => (lightbox = null)}
          >
            {#key lightbox.index}
              <ZoomableImage
                src={activeItem.src}
                alt={activeItem.alt || activeItem.filename}
                onerror={() => {}}
              />
            {/key}
          </AttachmentModal>
        {:catch}
          {@render lightboxLoadError()}
        {/await}
      {:catch}
        {@render lightboxLoadError()}
      {/await}
    </div>
  {/if}
{/if}

{#snippet lightboxLoadError()}
  <!-- Retry 只是丢掉当前 lightbox 状态；块被销毁后下一次点击会重新发起 chunk 请求。 -->
  <LoadRetry onretry={() => (lightbox = null)} />
{/snippet}
