<template>
  <div class="home" :class="{ sidebarCollapsed }" :inert="creating || opening || workspaceStore.projectLoadingVisible">
    <bg v-if="!isCosmosSurface" class="pageBackground" :scrollTop="backgroundScrollTop" />
    <aside id="homeSidebar" class="homeSidebar" aria-label="首页侧栏">
      <div class="sidebarHeader">
        <button class="sidebarToggle" type="button" :aria-label="sidebarCollapsed ? '展开侧栏' : '收起侧栏'" :title="sidebarCollapsed ? '展开侧栏' : '收起侧栏'" :aria-expanded="!sidebarCollapsed" aria-controls="homeSidebar" @click="sidebarCollapsed = !sidebarCollapsed">
          <icon-layout-sidebar-left-expand v-if="sidebarCollapsed" :size="18" aria-hidden="true" />
          <icon-layout-sidebar-left-collapse v-else :size="18" aria-hidden="true" />
        </button>
      </div>
      <nav class="sidebarNav" aria-label="首页导航">
        <button v-for="section in homeSections" :key="section.id" class="sidebarItem" :class="{ active: activeSection === section.id }" type="button" :aria-current="activeSection === section.id ? 'page' : undefined" :aria-label="translate(section.label)" :title="translate(section.label)" :data-section="section.id" @click="showSection(section.id)">
          <component :is="section.icon" :size="18" aria-hidden="true" />
          <span class="sidebarText">{{ translate(section.label) }}</span>
        </button>
        <button class="sidebarItem" :class="{ active: activeSection === 'assets' }" type="button" :aria-current="activeSection === 'assets' ? 'page' : undefined" aria-label="素材库" title="素材库" data-section="assets" @click="showSection('assets')">
          <icon-library-photo :size="18" aria-hidden="true" />
          <span class="sidebarText">素材库</span>
        </button>
        <button v-if="!publicWeb" class="sidebarItem" :class="{ active: activeSection === 'pluginMarket' }" type="button" :aria-current="activeSection === 'pluginMarket' ? 'page' : undefined" aria-label="插件市场" title="插件市场" data-section="pluginMarket" @click="showSection('pluginMarket')">
          <icon-building-store :size="18" aria-hidden="true" />
          <span class="sidebarText">插件市场</span>
        </button>
        <hr class="sidebarDivider" />
        <button class="sidebarItem" :class="{ active: activeSection === 'trumanMap' }" type="button" :aria-current="activeSection === 'trumanMap' ? 'page' : undefined" aria-label="白模预演" title="白模预演" data-section="trumanMap" @click="showSection('trumanMap')">
          <icon-cube :size="18" aria-hidden="true" />
          <span class="sidebarText">白模预演</span>
        </button>
      </nav>
      <div class="sidebarFooter">
        <homeAccount :collapsed="sidebarCollapsed" @openSettings="openSettings()" @openApiKeys="openSettings('apiKeys')" />
      </div>
    </aside>
    <el-scrollbar v-show="activeSection !== 'assets'" ref="pageScroll" class="pageScroll" @scroll="backgroundScrollTop = $event.scrollTop">
      <div class="pageBody">
        <el-main class="pageContent">
          <homePage v-show="activeSection === 'home'" :disabled="creating || opening" :loading="creating" @create="createProject" @open="openProject" @showSection="showSection" />
          <quickImagePage v-if="quickImageMounted" v-show="activeSection === 'quickImage'" :active="activeSection === 'quickImage'" />
          <projectsPage v-if="projectsMounted" v-show="activeSection === 'projects'" :disabled="creating || opening" :loading="creating || !!relocationPicker?.selecting" @create="createProject()" @open="openProject" />
          <section v-if="!publicWeb && activeSection === 'pluginMarket'" class="marketPage" aria-labelledby="marketTitle">
            <h2 id="marketTitle">插件市场</h2>
            <pluginMarket />
          </section>
          <trumanMapPage v-if="activeSection === 'trumanMap'" />
        </el-main>
      </div>
    </el-scrollbar>
    <!-- 素材库自带内部滚动，需要确定高度，所以与滚动区占同一格，而不放进滚动区。 -->
    <assetsPage v-if="assetsMounted" v-show="activeSection === 'assets'" :active="activeSection === 'assets'" />
    <settings v-if="settingsMounted" ref="settingsDialog" v-model="settingsVisible" />
    <workspacePicker ref="relocationPicker" hideTrigger />
  </div>
</template>

<script setup lang="ts">
import { translate } from "@toonflow/i18n/vue";
import axios from "axios";
import { defineAsyncComponent, nextTick, onMounted, onUnmounted, provide, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { ElMessage, ElMessageBox, type ScrollbarInstance } from "element-plus";
import { IconHome, IconFolder, IconSparkles } from "@tabler/icons-vue";
import { useWorkspaceStore, type Project } from "@/stores/workspace";
import { publicWeb } from "@/stores/multiTenant";
import useWorkspaceFiles from "@/lib/workspaceFiles";
import { waitForControlValue } from "@/lib/mcpControl";
import bg from "./bg.vue";
import workspacePicker from "./workspacePicker.vue";
import homeAccount from "./homeAccount.vue";
import homePage from "./pages/home/index.vue";

const quickImagePage = defineAsyncComponent(() => import("@custom/quickImage/index.vue"));
const projectsPage = defineAsyncComponent(() => import("./pages/projects/index.vue"));
const assetsPage = defineAsyncComponent(() => import("./pages/assets/index.vue"));
const trumanMapPage = defineAsyncComponent(() => import("./pages/trumanMap/index.vue"));
const settings = defineAsyncComponent(() => import("@/components/settings/index.vue"));
const settingsVisible = ref(false);
const settingsMounted = ref(false);
const pendingSettingsPanel = ref<string>();
const settingsDialog = ref<InstanceType<typeof settings>>();
provide("openSettingsPanel", (id: string) => openSettings(id));

async function applyPendingSettingsPanel() {
  await nextTick();
  if (!settingsMounted.value || !settingsDialog.value || !pendingSettingsPanel.value) return;
  settingsDialog.value.openPanel(pendingSettingsPanel.value);
  pendingSettingsPanel.value = undefined;
}

function openSettings(panel?: string) {
  pendingSettingsPanel.value = panel;
  settingsMounted.value = true;
  settingsVisible.value = true;
  void applyPendingSettingsPanel();
}

watch(settingsDialog, (dialog) => {
  if (dialog && pendingSettingsPanel.value) void applyPendingSettingsPanel();
});

watch(settingsVisible, (visible) => {
  if (!visible) pendingSettingsPanel.value = undefined;
});
const sidebarCollapsed = ref(false);
const isCosmosSurface = ref(
  typeof document !== "undefined" && document.documentElement.getAttribute("data-host-surface") === "cosmos",
);
let surfaceObserver: MutationObserver | undefined;
const pageScroll = ref<ScrollbarInstance>();
const backgroundScrollTop = ref(0);
const activeSection = ref("home");
const quickImageMounted = ref(false);
const projectsMounted = ref(false);
const assetsMounted = ref(false);
const homeSections = [
  { id: "home", label: "首页", icon: IconHome },
  { id: "quickImage", label: "快捷生图", icon: IconSparkles },
  { id: "projects", label: "项目", icon: IconFolder },
];
const pluginMarket = defineAsyncComponent(() => import("@/components/settings/panels/pluginMarket/index.vue"));
const router = useRouter();
const pageLifetime = new AbortController();
const creating = ref(false);
const opening = ref(false);
const relocationPicker = ref<InstanceType<typeof workspacePicker>>();
const workspaceStore = useWorkspaceStore();

const validSections = new Set(["home", "quickImage", "projects", "assets", "pluginMarket", "trumanMap"]);

function syncSectionFromRoute() {
  const raw = router.currentRoute.value.query.section;
  const section = typeof raw === "string" ? raw : "";
  if (!section) {
    if (router.currentRoute.value.path === "/home") showSection("home");
    return;
  }
  if (validSections.has(section)) {
    if (section === "pluginMarket" && publicWeb.value) return;
    showSection(section);
  }
}

function handleHostNavigate(event: Event) {
  const target = (event as CustomEvent<string>).detail;
  if (typeof target !== "string") return;
  const queryIndex = target.indexOf("?");
  if (queryIndex >= 0) {
    const params = new URLSearchParams(target.slice(queryIndex + 1));
    const section = params.get("section") || "";
    if (section && validSections.has(section)) {
      if (section === "pluginMarket" && publicWeb.value) return;
      showSection(section);
      return;
    }
  }
  if (target === "#/home" || target.startsWith("#/home?")) {
    showSection("home");
  }
}

onMounted(() => {
  syncSectionFromRoute();
  window.addEventListener("toonflow:host-navigate", handleHostNavigate);
  if (typeof MutationObserver !== "undefined" && typeof document !== "undefined") {
    const syncSurface = () => {
      isCosmosSurface.value = document.documentElement.getAttribute("data-host-surface") === "cosmos";
    };
    syncSurface();
    surfaceObserver = new MutationObserver(syncSurface);
    surfaceObserver.observe(document.documentElement, { attributes: true, attributeFilter: ["data-host-surface"] });
  }
});

watch(
  () => router.currentRoute.value.query.section,
  () => {
    syncSectionFromRoute();
  }
);

onUnmounted(() => {
  window.removeEventListener("toonflow:host-navigate", handleHostNavigate);
  surfaceObserver?.disconnect();
  surfaceObserver = undefined;
  pageLifetime.abort();
  if (router.currentRoute.value.path !== "/workspace") workspaceStore.projectLoading = false;
});
watch([creating, opening], ([creating, opening]) => {
  if (creating || opening) {
    workspaceStore.projectLoadingDrawn = false;
    workspaceStore.projectLoading = true;
  } else if (router.currentRoute.value.path !== "/workspace") {
    workspaceStore.projectLoading = false;
  }
}, { flush: "sync" });

function showSection(section: string) {
  if (section === "quickImage") quickImageMounted.value = true;
  if (section === "projects") projectsMounted.value = true;
  if (section === "assets") assetsMounted.value = true;
  activeSection.value = section;
  pageScroll.value?.setScrollTop(0);
}

async function enterWorkspace() {
  await waitForControlValue(() => workspaceStore.projectLoadingDrawn || undefined, pageLifetime.signal).catch(error => {
    if (!pageLifetime.signal.aborted) throw error;
  });
  if (pageLifetime.signal.aborted) return;
  if (!document.hidden) await new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  if (pageLifetime.signal.aborted) return;
  await router.push("/workspace");
}

async function openProject(project: Project) {
  if (creating.value || opening.value) return;
  opening.value = true;
  try {
    const directory = project.directory;
    try { await workspaceStore.openProject(directory); }
    catch (err) {
      if (!axios.isAxiosError(err) || err.response?.status !== 404) throw err;
      const reselect = await ElMessageBox.confirm(`项目“${project.name}”的文件夹不存在，是否重新选择文件夹？`, "工作目录不存在", {
        confirmButtonText: "重新选择", cancelButtonText: "取消", type: "warning",
      }).then(() => true, () => false);
      if (!reselect) return;
      const directory = await relocationPicker.value?.chooseDirectory();
      if (!directory) return;
      await workspaceStore.openProject(directory, project.directory);
    }
    await enterWorkspace();
  } catch (err) {
    ElMessage.error(axios.isAxiosError<{ message?: string }>(err)
      ? err.response?.data.message || "无法打开项目，请重试"
      : err instanceof Error ? err.message : "无法打开项目，请重试");
  } finally { opening.value = false; }
}

// 首页面板传入创作请求；项目面板不传，改为选择文件夹新建或打开。
async function createProject(request?: NonNullable<typeof workspaceStore.pendingAgentMessage>) {
  if (creating.value || opening.value) return;
  const path = request ? request.directory : await relocationPicker.value?.chooseDirectory();
  if (!path || creating.value || opening.value || pageLifetime.signal.aborted) return;
  creating.value = true;
  try {
    const { directory, empty, entries } = await useWorkspaceFiles(path).list();
    let targetDirectory = directory;
    if (request && !empty) {
      const normalizedDir = directory.replaceAll("\\", "/").replace(/\/$/, "");
      const isKnownProject = workspaceStore.projectList.some(
        (item) => item.directory.replaceAll("\\", "/").replace(/\/$/, "") === normalizedDir,
      );
      const hasCanvasFile = entries.some((entry) => entry.type === "file" && entry.name.toLowerCase().endsWith(".json"));
      if (isKnownProject || hasCanvasFile) {
        targetDirectory = directory;
      } else if (normalizedDir === "/workspaces") {
        const rawTitle = request.prompt.trim().replace(/[<>:"/\\|?*\x00-\x1f]/g, "").slice(0, 18).trim();
        const folderName = rawTitle ? `${rawTitle}-${Date.now().toString().slice(-4)}` : `创意项目-${Date.now().toString().slice(-4)}`;
        await useWorkspaceFiles(directory).mkdir(folderName);
        targetDirectory = `${normalizedDir}/${folderName}`;
        await useWorkspaceFiles(targetDirectory).writeJson("画布1.json", { toonflowCanvas: true, nodes: [], edges: [], viewport: { x: 0, y: 0, zoom: 1 } }, true);
      } else {
        return ElMessage.warning("该文件夹不为空，请重新选择空文件夹；已有项目请使用“新建项目”入口或点击项目列表打开。");
      }
    } else if (empty) {
      await useWorkspaceFiles(targetDirectory).writeJson("画布1.json", { toonflowCanvas: true, nodes: [], edges: [], viewport: { x: 0, y: 0, zoom: 1 } }, true);
    }
    await workspaceStore.openProject(targetDirectory);
    if (request && (request.prompt.trim() || request.attachments?.length)) {
      workspaceStore.pendingAgentMessage = { ...request, directory: workspaceStore.project!.directory };
    }
    await enterWorkspace();
  } catch (err) {
    ElMessage.error(axios.isAxiosError<{ message?: string }>(err)
      ? err.response?.data.message || "无法打开或创建项目，请重试"
      : err instanceof Error ? err.message : "无法打开或创建项目，请重试");
  } finally {
    creating.value = false;
  }
}
</script>

<style lang="scss" scoped>
.home {
  --sidebarWidth: 212px;
  --sidebarMotion: 220ms;
  --sidebarFade: 140ms;
  position: relative;
  display: grid;
  grid-template-columns: var(--sidebarWidth) minmax(0, 1fr);
  grid-template-rows: auto minmax(0, 1fr);
  height: 100dvh;
  overflow: hidden;
  color: var(--el-text-color-primary);
  background: color-mix(in srgb, var(--el-bg-color) 96%, var(--el-text-color-primary));
  transition: grid-template-columns var(--sidebarMotion) ease;

  @media (prefers-reduced-motion: reduce) { transition: none; }

  .topPromotion { grid-column: 1 / -1; grid-row: 1; z-index: 1; }

  .pageBackground {
    position: absolute;
    inset-block: 0;
    inset-inline-start: var(--sidebarWidth);
    width: calc(100% - var(--sidebarWidth));
    transition: inset-inline-start var(--sidebarMotion) ease, width var(--sidebarMotion) ease;

    @media (prefers-reduced-motion: reduce) { transition: none; }
  }

  &.sidebarCollapsed {
    --sidebarWidth: 64px;

    .homeSidebar {
      .sidebarPromotion { display: none; }
      .sidebarHeader {
        justify-content: center;
      }

      .sidebarItem {
        gap: 0;
        padding-inline: 14px;

        .sidebarText { max-width: 0; opacity: 0; }
      }
    }
  }

  .homeSidebar {
    position: relative;
    grid-column: 1;
    grid-row: 2;
    min-height: 0;
    display: flex;
    flex: 0 0 var(--sidebarWidth);
    flex-direction: column;
    width: var(--sidebarWidth);
    padding: 14px 12px 16px;
    overflow-x: hidden;
    overflow-y: auto;
    border-inline-end: 1px solid var(--el-border-color-lighter);
    background: inherit;
    transition: flex-basis var(--sidebarMotion) ease, width var(--sidebarMotion) ease;

    .sidebarHeader {
      position: relative;
      display: flex;
      align-items: center;
      justify-content: flex-end;
      flex-shrink: 0;
      height: 30px;
      margin-bottom: 10px;
      padding: 0 4px;

      .sidebarToggle {
        display: grid;
        flex-shrink: 0;
        place-items: center;
        width: 28px;
        height: 28px;
        padding: 0;
        border: 0;
        border-radius: var(--ui-radius);
        background: transparent;
        color: var(--el-text-color-secondary);
        cursor: pointer;
        transition: background-color 150ms ease, color 150ms ease;

        &:hover { background: var(--el-fill-color); color: var(--el-text-color-primary); }
        &:focus-visible { outline: 2px solid var(--el-color-primary); outline-offset: 2px; }
        &:dir(rtl) svg { transform: scaleX(-1); }
      }
    }

    .sidebarItem {
      display: flex;
      align-items: center;
      flex-shrink: 0;
      min-height: 42px;
      width: 100%;
      gap: 10px;
      padding: 10px 12px;
      border: 0;
      border-radius: var(--ui-radius);
      background: transparent;
      color: var(--el-text-color-regular);
      font: inherit;
      font-size: 14px;
      line-height: 1.5;
      text-align: start;
      text-decoration: none;
      cursor: pointer;
      transition: gap var(--sidebarMotion) ease, padding var(--sidebarMotion) ease;

      > svg { flex-shrink: 0; }
      .sidebarText {
        min-width: 0;
        max-width: 180px;
        overflow: hidden;
        white-space: nowrap;
        text-overflow: ellipsis;
        transition: max-width var(--sidebarMotion) ease, opacity var(--sidebarFade) ease;
      }

      &:hover:not(:disabled) { background: var(--el-fill-color); color: var(--el-text-color-primary); }
      &:focus-visible { outline: 2px solid var(--el-color-primary); outline-offset: 2px; }
      &:disabled { cursor: wait; opacity: 0.6; }
      &.active {
        background: color-mix(in srgb, var(--el-color-primary) 14%, transparent);
        color: var(--el-color-primary-light-3);
        font-weight: 500;

        html[theme-mode="light"] & {
          color: var(--el-color-primary-dark-2);
        }
      }
    }

    .sidebarNav, .sidebarFooter { display: flex; flex-direction: column; gap: 4px; }
    .sidebarNav {
      .sidebarDivider { margin: 12px 8px; border: 0; border-top: 1px solid var(--el-border-color-lighter); }
    }
    .sidebarFooter { margin-top: auto; padding-top: 24px; }

    @media (prefers-reduced-motion: reduce) {
      --sidebarMotion: 0ms;
      --sidebarFade: 0ms;
    }
  }

  .pageScroll {
    grid-column: 2;
    grid-row: 2;
    position: relative;
    flex: 1;
    min-width: 0;
    height: 100%;

    :deep(.el-scrollbar__view) { min-height: 100%; }

    .pageBody {
      position: relative;
      min-height: 100%;

      .pageContent {
        padding: 24px clamp(20px, 4vw, 56px) 56px;

        .marketPage {
          max-width: 1280px;
          margin-inline: auto;

          h2 { margin: 0 0 16px; font-size: 22px; font-weight: 600; line-height: 1.5; }
          :deep(.marketToolbar) { position: static; background: transparent; }
          :deep(.ffmpegPanel .advancedSettings) {
            --el-collapse-header-bg-color: transparent;
            --el-collapse-content-bg-color: transparent;
          }
        }
      }
    }
  }

  .assetsPanel {
    position: relative;
    grid-column: 2;
    grid-row: 2;
    padding: 24px clamp(20px, 4vw, 56px);
  }

  @media (max-width: 900px) {
    --sidebarWidth: 64px;

    .homeSidebar {
      .sidebarPromotion { display: none; }
      .sidebarHeader { display: none; }

      .sidebarItem {
        gap: 0;
        padding-inline: 14px;

        .sidebarText { max-width: 0; opacity: 0; }
      }
    }
  }

  @media (max-width: 560px) {
    .pageScroll .pageBody .pageContent { padding: 24px 16px 40px; }
    .assetsPanel { padding: 16px; }
    .homeSidebar .sidebarItem { min-height: 44px; }
  }
}
</style>
