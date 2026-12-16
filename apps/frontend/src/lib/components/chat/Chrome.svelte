<script lang="ts">
  import type { Snippet } from 'svelte';
  import { serverUi } from '$lib/state/server/serverUi';
  import { resolve } from '$app/paths';
  import { page } from '$app/state';
  import { useServerScope } from '$lib/state/server/scope.svelte';
  import { serverIdToSegment } from '$lib/navigation';
  import ServerSidebar from '$lib/components/ServerSidebar.svelte';
  import { ScrollFader } from '$lib/ui';
  import RoomList from '$lib/RoomList.svelte';
  import ServerHeader from './ServerHeader.svelte';
  import ServerBanner from './ServerBanner.svelte';
  import ServerSubscriptionMarker from './ServerSubscriptionMarker.svelte';
  import OwnerWelcomeDialog from './OwnerWelcomeDialog.svelte';
  import SettingsSidebar from '$lib/components/settings/SettingsSidebar.svelte';
  import MyThreadsNavItem from './MyThreadsNavItem.svelte';
  import { getSettingsNavGroups } from '$lib/navigation/settingsNav';
  import { useSettingsManagementNav } from '$lib/navigation/settingsManagementNav';
  import { m } from '$lib/i18n/messages';
  import {
    DEFAULT_SERVER_SETTINGS_ROUTE,
    SERVER_SETTINGS_ROOT_ROUTE
  } from '$lib/navigation/settingsRoutes';

  let { children }: { children?: Snippet } = $props();

  const serverScope = useServerScope();
  const managementItems = useSettingsManagementNav();
  const serverSegment = $derived(serverIdToSegment(serverScope.serverId));
  const activeStore = serverScope.store;

  // All server- and resource-scoped management screens share one shell.
  const serverManagementPrefix = $derived(
    resolve('/chat/[serverId]/manage/server', { serverId: serverSegment })
  );
  const managementPrefix = $derived(serverManagementPrefix.slice(0, -'/server'.length));
  const isManageMode = $derived(
    page.url.pathname === managementPrefix || page.url.pathname.startsWith(`${managementPrefix}/`)
  );

  // Server preferences and permission-gated server administration share one
  // settings shell, regardless of which route family owns the content page.
  const settingsPrefix = $derived(resolve(SERVER_SETTINGS_ROOT_ROUTE, { serverId: serverSegment }));
  const isSettingsMode = $derived(page.url.pathname.startsWith(settingsPrefix));
  const isServerSettingsMode = $derived(isSettingsMode || isManageMode);

  // Detect if we're on the server Overview page
  const isHomeActive = $derived(
    page.url.pathname === resolve('/chat/[serverId]/overview', { serverId: serverSegment })
  );

  const searchHref = $derived(resolve('/chat/[serverId]/search', { serverId: serverSegment }));
  const isSearchActive = $derived(page.url.pathname === searchHref);
  // Wait for remote discovery, but allow best-effort feature requests.
  const serverCanConnect = $derived(activeStore.serverInfo.canConnect);
  const messageSearchAvailable = $derived(
    serverCanConnect && serverUi(activeStore).messageSearch.availability.showSearchControls
  );

  $effect(() => {
    if (serverCanConnect && activeStore.isAuthenticated)
      void serverUi(activeStore).messageSearch.availability.ensureStatus();
  });

  // Detect if we're on the My Threads page
  const isMyThreadsActive = $derived(
    page.url.pathname === resolve('/chat/[serverId]/threads', { serverId: serverSegment })
  );

  // Server chrome is part of the canonical retained projection. Switching a
  // warm server selects this state synchronously; only a genuinely cold
  // projection renders the quiet loading branch below.
  const serverData = $derived(
    activeStore.realtimeSync.hasDisplayableView
      ? { name: activeStore.serverInfo.name, bannerUrl: activeStore.serverInfo.bannerUrl }
      : null
  );

  // Server updates mutate the retained projection, so these derived values
  // update without a separate validation query.
  let serverName = $derived(serverData?.name ?? null);
  let bannerUrl = $derived(serverData?.bannerUrl ?? null);

  // Admin navigation items - filtered based on permissions
  const adminNavItems = $derived(managementItems());
  const managedRoom = $derived(
    page.params.roomId
      ? (serverUi(activeStore).navigation.rooms.find((room) => room.id === page.params.roomId) ??
          null)
      : null
  );
  const managedGroup = $derived(
    page.params.groupId
      ? (serverUi(activeStore).navigation.roomGroups.find(
          (group) => group.id === page.params.groupId
        ) ?? null)
      : null
  );
  const managementNavItems = $derived(
    adminNavItems.length > 0
      ? adminNavItems
      : managedRoom?.viewerCanManageRoom
        ? [
            {
              href: resolve('/chat/[serverId]/manage/rooms/[roomId]', {
                serverId: serverSegment,
                roomId: managedRoom.id
              }),
              label: m('room_list.open_room_settings'),
              icon: 'iconify icon-[uil--setting]'
            }
          ]
        : managedGroup?.viewerCanManageGroup
          ? [
              {
                href: resolve('/chat/[serverId]/manage/room-groups/[groupId]', {
                  serverId: serverSegment,
                  groupId: managedGroup.id
                }),
                label: m('room_list.group_settings', { group: managedGroup.name }),
                icon: 'iconify icon-[uil--setting]'
              }
            ]
          : []
  );
  const settingsNavGroups = $derived(
    getSettingsNavGroups({
      serverId: serverScope.serverId,
      serverSegment,
      managementNavItems
    })
  );
</script>

<ServerSubscriptionMarker />
<OwnerWelcomeDialog />
<!-- Sidebar -->
<ServerSidebar>
  {#if isServerSettingsMode}
    <SettingsSidebar
      subtitle={serverName ?? activeStore.serverInfo.name}
      overviewHref={resolve(DEFAULT_SERVER_SETTINGS_ROUTE, { serverId: serverSegment })}
      groups={settingsNavGroups}
      backHref={resolve('/chat/[serverId]', { serverId: serverSegment })}
    />
  {:else}
    <!-- One header for both states, so an open server menu survives loading. -->
    <ServerHeader
      serverId={serverScope.serverId}
      serverName={serverName ?? activeStore.serverInfo.name}
    />
    {#if !serverData}
      <!--
        【本地改动 2026-09-01，2026-10-03 恢复；2026-12-13 合并上游】Room List 必须始终
        可见：原代码把 RoomList 绑定在 serverData 门控之后，当 store 被替换或冷
        projection 迟迟收不到 viewerUpsert 时 serverData 为 null，整块 RoomList 消失
        （只剩加载雾）。上游本轮把该分支并进 `{:else}` 并改用 LoadingDots；fork 保持
        「冷 projection 期间也渲染 RoomList」（RoomList 自己处理空/加载态），因此这里
        不用 LoadingDots（其 import 一并移除，避免未使用导入）。RoomList 展开状态经
        storage 持久化不受重挂载影响。默认不传 canReorderGroups（=false），加载期本就
        无需拖拽重排。
      -->
      <RoomList />
    {:else}
      <!-- Scrollable area for room list sidebar -->
      <ScrollFader top bottom>
        {#if bannerUrl}
          <ServerBanner url={bannerUrl} />
        {/if}

        <nav class="sidebar-nav p-2">
          <a
            href={resolve('/chat/[serverId]/overview', { serverId: serverSegment })}
            aria-current={isHomeActive ? 'page' : undefined}
            class="sidebar-item"
          >
            <span aria-hidden="true" class="iconify sidebar-icon icon-[uil--estate]"></span>
            {m('chat.overview.title')}
          </a>
          {#if messageSearchAvailable}
            <!-- eslint-disable-next-line svelte/no-navigation-without-resolve -- searchHref is resolved above -->
            <a
              href={searchHref}
              aria-current={isSearchActive ? 'page' : undefined}
              class="sidebar-item"
            >
              <span class="iconify sidebar-icon icon-[uil--search]" aria-hidden="true"></span>
              {m('search.action')}
            </a>
          {/if}
          <MyThreadsNavItem active={isMyThreadsActive} />
        </nav>

        <hr class="border-border" />

        <!-- Room List - always visible to server members (shows rooms user has joined) -->
        <RoomList canReorderGroups={activeStore.permissions.canManageRooms} />
      </ScrollFader>
    {/if}
  {/if}
</ServerSidebar>

<!-- Main content - always renders so room can load in parallel -->
<div class="flex min-h-0 min-w-0 flex-1 flex-col" data-navigation-content>
  {@render children?.()}
</div>
