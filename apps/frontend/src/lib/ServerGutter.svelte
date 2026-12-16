<!--
@component

The **Server Gutter** — narrow inline-start column listing every server the user
is connected to, plus the add-server button pinned to the bottom. See the
"UI" section of `docs/GLOSSARY.md`.
-->
<script lang="ts">
  /* eslint-disable svelte/no-navigation-without-resolve -- externalLinks[].url comes from
     links.json and is an absolute URL, not an app route. Kept inside <script> rather
     than the template: a template-level comment renders into the DOM and breaks the
     element queries in layout.svelte.spec.ts. Same placement as ServerIcon.svelte. */
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import { serverRegistry } from '$lib/client';
  import { m } from '$lib/i18n/messages';
  import { ScrollFader } from '$lib/ui';
  import { onDestroy, onMount } from 'svelte';
  import { SvelteURL } from 'svelte/reactivity';
  import ServerSidebarEntry from './ServerSidebarEntry.svelte';
  import { serverGutterOrder } from '$lib/state/serverGutterOrder.svelte';
  import type { Attachment } from 'svelte/attachments';
  import { MediaQuery, SvelteSet } from 'svelte/reactivity';
  import { userPreferences } from '$lib/state/userPreferences.svelte';
  import { fade } from 'svelte/transition';
  import { flip } from 'svelte/animate';
  import { COMPACT_MOTION_DURATION_MS, expoOutTransition } from '$lib/ui/motion';
  import { TOUCH_ONLY_QUERY } from '$lib/utils/inputMediaQueries';
  import type { GutterItem } from './serverGutterDrag.svelte';

  const touchOnly = new MediaQuery(TOUCH_ONLY_QUERY, false);
  const servers = $derived(serverRegistry.servers);
  const originId = $derived(servers.find((server) => serverRegistry.isOriginServer(server.id))?.id);
  const serverIds = $derived(
    servers.filter((server) => serverRegistry.tryGetStore(server.id)).map((server) => server.id)
  );
  const membership = $derived([...serverIds].sort().join('\0'));
  // Track nodes so an interrupted exit can resume dragging on introstart.
  const exitingEntries = new SvelteSet<HTMLDivElement>();
  // Outgoing entries remain in the DOM; the drag library requires one child per item.
  const dragEnabled = $derived(
    !touchOnly.current && serverIds.length >= 2 && exitingEntries.size === 0
  );
  const orderedItems: GutterItem[] = $derived(
    serverGutterOrder.ordered(serverIds, originId).map((id) => ({ id, serverId: id }))
  );
  let preview = $state.raw<GutterItem[] | null>(null);
  const items: GutterItem[] = $derived(preview ?? orderedItems);
  const syncOrder: Attachment = () => serverGutterOrder.listen();

  /** A preview must contain each current server once, with at most one drag shadow. */
  function validPreview(candidate: GutterItem[]): boolean {
    return (
      candidate.length === serverIds.length &&
      new Set(candidate.map((item) => item.id)).size === candidate.length &&
      new Set(candidate.map((item) => item.serverId)).size === candidate.length &&
      candidate.every((item) => serverIds.includes(item.serverId)) &&
      candidate.filter((item) => item.isDndShadowItem).length <= 1
    );
  }

  /** Restart the drag action when membership changes, cancelling stale drops. */
  const dragServers: Attachment<HTMLDivElement> = (node) => {
    const initialMembership = membership;
    // Depend on the enabled state, not the server array. Replacing a same-ID
    // store must not restart the action or clear an active preview.
    if (!dragEnabled) return;
    let disposed = false;
    let detach: (() => void) | undefined;
    // Public pages import the gutter. Keep drag code outside their initial graph.
    void import('./serverGutterDrag.svelte').then(({ attachServerGutterDrag }) => {
      if (disposed) return;
      detach = attachServerGutterDrag(node, {
        items: () => items,
        consider: (detail) => {
          if (membership === initialMembership && validPreview(detail.items)) {
            // The library changes shadow IDs in place. Keep rendered keys in
            // our own snapshot, and retain the last valid preview on bad input.
            preview = detail.items.map((item) => ({ ...item }));
          }
        },
        finalize: ({ items: dropped, info }) => {
          const ids = dropped.filter((item) => !item.isDndShadowItem).map((item) => item.serverId);
          if (
            membership === initialMembership &&
            info.trigger !== 'droppedOutsideOfAny' &&
            ids.length === serverIds.length &&
            ids.every((id, index) => ids.indexOf(id) === index) &&
            ids.every((id) => serverIds.includes(id))
          ) {
            serverGutterOrder.save(ids);
          }
          preview = null;
        }
      });
    });
    return () => {
      disposed = true;
      detach?.();
      preview = null;
    };
  };

  const directoryHref = resolve('/chat/servers');
  const directoryActive = $derived(page.route.id === '/chat/servers');

  // 【本地改动 2026-09-01，2026-10-03 恢复；2026-12-13 合并上游】共存游戏入口：Server Gutter 列中服务器
  // 图标下方渲染一份外部链接图标（点击新标签页打开）。数据从本仓库根 links.json 拉取
  // （经 GitHub raw → proxy.moonchan.xyz 代理，与消息图片代理同源，隐藏来源并保留
  // CORS）。图标为图片 URL，走 proxyUrl 改写后作为 <img> src；拉取失败/为空时静默
  // 不显示，不影响 Server Gutter 主体。
  // 用户改链接：编辑 repo 根 links.json（每项 { name, icon, url }），push 即生效；
  // 无需改前端代码、无需重新构建部署。
  // 踩坑：proxy.moonchan.xyz 只透传原 URL 的 Content-Type（raw 的 .json 返回
  // application/json），fetch().json() 只看 body 不校验 header，故可直接解析。
  const LINKS_RAW_URL = 'https://raw.githubusercontent.com/Hana-ame/chatto/main/links.json';
  const IMAGE_PROXY_BASE = 'https://proxy.moonchan.xyz';

  type ExternalLink = { name: string; icon: string; url: string };

  function isSafeHttpUrl(rawUrl: string): boolean {
    try {
      const parsed = new URL(rawUrl);
      return parsed.protocol === 'http:' || parsed.protocol === 'https:';
    } catch {
      return false;
    }
  }

  function proxyUrl(src: string): string {
    let original: URL;
    try {
      original = new URL(src);
    } catch {
      return '#';
    }
    if (original.protocol !== 'http:' && original.protocol !== 'https:') return '#';
    if (original.hostname === new URL(IMAGE_PROXY_BASE).hostname) return src;
    const proxy = new SvelteURL(IMAGE_PROXY_BASE);
    proxy.pathname = original.pathname;
    proxy.search = original.search;
    proxy.searchParams.set('proxy_host', original.host);
    proxy.searchParams.set('proxy_scheme', original.protocol === 'https:' ? 'https' : 'http');
    proxy.hash = original.hash;
    return proxy.toString();
  }

  // 【本地改动 2026-12-12】外链图标改为「先 fetch、带超时、再走 blob URL」。
  // 原因：links.json 指向第三方站点，之前的裸 <img src> 一旦遇到「TCP 连上了但
  // 上游永不回包」的主机（实测 nyaa.moonchan.xyz），这个请求会一直挂在 in-flight，
  // 页面永远进不了 networkidle —— 所有 `waitForLoadState('networkidle')` 的 E2E
  // 用例因此卡满 30s 超时。加超时后坏掉的图标直接不渲染，页面能正常 idle。
  const LINKS_TIMEOUT_MS = 5000;
  const ICON_TIMEOUT_MS = 3000;

  async function loadIcon(icon: string): Promise<string | null> {
    if (!isSafeHttpUrl(icon)) return null;
    try {
      const response = await fetch(proxyUrl(icon), {
        referrerPolicy: 'no-referrer',
        credentials: 'omit',
        signal: AbortSignal.timeout(ICON_TIMEOUT_MS)
      });
      if (!response.ok) return null;
      const blob = await response.blob();
      return blob.type.startsWith('image/') ? URL.createObjectURL(blob) : null;
    } catch {
      // 超时/网络错误/CORS：丢掉这个图标，不影响其他链接
      return null;
    }
  }

  type LoadedExternalLink = ExternalLink & { src: string };

  let externalLinks = $state<LoadedExternalLink[]>([]);
  let disposed = false;

  onDestroy(() => {
    disposed = true;
    for (const link of externalLinks) {
      if (link.src.startsWith('blob:')) URL.revokeObjectURL(link.src);
    }
  });

  onMount(async () => {
    try {
      // 【本地改动 2026-10-19】加固代理请求与外部链接校验：fetch 显式声明
      // referrerPolicy: 'no-referrer' 与 credentials: 'omit'，并过滤非 http(s) 链接。
      const r = await fetch(proxyUrl(LINKS_RAW_URL), {
        referrerPolicy: 'no-referrer',
        credentials: 'omit',
        signal: AbortSignal.timeout(LINKS_TIMEOUT_MS)
      });
      if (!r.ok) return;
      const data = (await r.json()) as ExternalLink[];
      if (!Array.isArray(data)) return;
      const safe = data.filter(
        ({ url, icon }) => isSafeHttpUrl(url) && typeof icon === 'string' && isSafeHttpUrl(icon)
      );
      const loaded = await Promise.all(
        safe.map(async (link) => ({ ...link, src: await loadIcon(link.icon) }))
      );
      if (disposed) {
        for (const link of loaded) if (link.src) URL.revokeObjectURL(link.src);
        return;
      }
      // icon 加载失败/超时时保留链接，用原 proxyUrl 兜底（已带超时，不会卡 networkidle）；
      // 这样 links.json 里配置的链接始终显示，死主机只是图标裂图而非整条消失。
      externalLinks = loaded.map((link) => ({
        ...link,
        src: link.src ?? proxyUrl(link.icon)
      }));
    } catch {
      // 拉不到静默不显示——不影响 Server Gutter 主体
    }
  });
</script>

<div class="server-gutter flex min-h-0 flex-1 flex-col border-e border-border" {@attach syncOrder}>
  <ScrollFader top bottom scrollClass="scrollbar-hide">
    <div class="flex flex-col gap-2 p-2 max-md:ps-3">
      <div
        class="flex flex-col gap-2"
        data-sidebar-swipe-ignore={!touchOnly.current || undefined}
        data-testid="server-list"
        {@attach dragServers}
      >
        {#each items as item (item.id)}
          {@const store = serverRegistry.tryGetStore(item.serverId)}
          <div
            animate:flip={expoOutTransition(COMPACT_MOTION_DURATION_MS)}
            transition:fade={{
              duration: userPreferences.reducedMotion || preview || item.isDndShadowItem ? 0 : 150
            }}
            onoutrostart={(event) => exitingEntries.add(event.currentTarget)}
            onoutroend={(event) => exitingEntries.delete(event.currentTarget)}
            onintrostart={(event) => exitingEntries.delete(event.currentTarget)}
            aria-hidden={item.isDndShadowItem || undefined}
            data-is-dnd-shadow-item-hint={item.isDndShadowItem || undefined}
          >
            {#if store}
              <!-- Authentication changes replace the store; ordering keeps the entry mounted. -->
              {#key store}
                <ServerSidebarEntry serverId={item.serverId} />
              {/key}
            {/if}
          </div>
        {/each}
      </div>

      <!-- 【本地改动 2026-09-01；2026-12-13 合并上游】外链图标必须留在 dragServers
           容器之外：上游的拖拽库要求容器内每个子节点对应一个可拖拽项，外链不是
           GutterItem，放进去会破坏重排。 -->
      {#if externalLinks.length}
        <div class="h-px bg-border"></div>
        {#each externalLinks as link (link.url)}
          <a
            href={link.url}
            target="_blank"
            rel="noopener noreferrer"
            title={link.name}
            aria-label={link.name}
            class="server-gutter-item cursor-pointer"
          >
            <img
              src={link.src}
              alt={link.name}
              loading="lazy"
              referrerpolicy="no-referrer"
              class="h-11 w-11 shrink-0 rounded-xl object-cover"
            />
          </a>
        {/each}
      {/if}
    </div>
  </ScrollFader>

  <!-- Add Server - pinned to the bottom -->
  <div class="flex shrink-0 flex-col items-center gap-2 p-2 max-md:ps-3">
    <a
      href={directoryHref}
      title={m('chat.server_gutter.add_server')}
      aria-label={m('chat.server_gutter.add_server')}
      aria-current={directoryActive ? 'page' : undefined}
      class="server-gutter-item cursor-pointer"
    >
      <span aria-hidden="true" class="iconify icon-[uil--plus]"></span>
    </a>
  </div>
</div>
