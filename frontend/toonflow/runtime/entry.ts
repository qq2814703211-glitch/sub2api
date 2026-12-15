import { getBrandName } from "@custom/i18nOverrides";
import { ensureLocaleCatalog } from "./coreLocaleCatalogs";
import { installBrowserRuntimeInterceptor } from "./interceptor";
import { initPluginI18n } from "./pluginI18n";
import { getHostContext, initSub2ApiBridge, subscribeHostContext, subscribeIncomingMedia } from "./sub2apiBridge";
import { ASSETS_ROOT, ensureSeeded, joinPath, vfsWriteBytes } from "./vfs";

// 0. Guard duplicate custom element registrations (e.g. tdesign-icons-web-components t-icon-*)
// so re-evaluated bundles do not emit NotSupportedError console warnings.
if (typeof window !== "undefined" && window.customElements && typeof window.customElements.define === "function") {
  const registry = window.customElements as CustomElementRegistry & { __sub2apiDefineGuarded?: boolean };
  if (!registry.__sub2apiDefineGuarded) {
    const originalDefine = registry.define.bind(registry);
    registry.define = (name: string, constructor: CustomElementConstructor, options?: ElementDefinitionOptions) => {
      if (registry.get(name)) return;
      try {
        originalDefine(name, constructor, options);
      } catch (err) {
        if (err instanceof DOMException && err.name === "NotSupportedError") return;
        throw err;
      }
    };
    registry.__sub2apiDefineGuarded = true;
  }
}

// 1. Install browser-native local API runtime BEFORE studio boots
installBrowserRuntimeInterceptor();
initSub2ApiBridge();
initPluginI18n();

// 2. Sync host theme, surface, accent, locale, title, model caches & incoming media
function applyHostTheme(
  theme: "dark" | "light",
  surface?: "cosmos" | "dark" | "light",
  accentColor?: string,
) {
  const resolvedSurface: "cosmos" | "dark" | "light" =
    surface === "cosmos" || surface === "dark" || surface === "light"
      ? surface
      : theme === "light"
        ? "light"
        : "cosmos";
  const resolvedAccent = accentColor && /^#[\da-f]{6}$/i.test(accentColor) ? accentColor : "#ff6708";
  const hostWindow = window as Window & {
    __sub2apiHostTheme?: "dark" | "light";
    __sub2apiHostSurface?: "cosmos" | "dark" | "light";
    __sub2apiHostAccent?: string;
    __toonflowAppearanceReady?: boolean;
  };
  hostWindow.__sub2apiHostTheme = theme;
  hostWindow.__sub2apiHostSurface = resolvedSurface;
  hostWindow.__sub2apiHostAccent = resolvedAccent;
  document.documentElement.setAttribute("data-host-surface", resolvedSurface);
  document.documentElement.style.setProperty("--host-accent", resolvedAccent);
  window.dispatchEvent(
    new CustomEvent("toonflow:host-theme-changed", {
      detail: { theme, surface: resolvedSurface, accentColor: resolvedAccent },
    }),
  );
  if (!hostWindow.__toonflowAppearanceReady) {
    document.documentElement.classList.toggle("dark", theme === "dark");
    document.documentElement.setAttribute("theme-mode", theme);
    document.documentElement.setAttribute("data-theme", theme);
    document.documentElement.style.colorScheme = theme;
  }
}

function applyDocumentTitle(locale: string) {
  document.title = getBrandName(locale === "en" ? "en" : "zh-CN");
}

function syncStudioLocaleFromHost(hostLocale: string) {
  const target = hostLocale === "en" ? "en" : "zh-CN";
  applyDocumentTitle(target);
  void ensureLocaleCatalog(target)
    .then(() => import("@toonflow/i18n/vue"))
    .then(({ setLocale }) => {
      setLocale(target);
    });
}

const initialCtx = getHostContext();
let lastHostLocale = initialCtx.locale;
let lastKeysSig = "";
applyHostTheme(initialCtx.theme, initialCtx.surface, initialCtx.accentColor);
applyDocumentTitle(lastHostLocale);

subscribeHostContext((ctx) => {
  applyHostTheme(ctx.theme, ctx.surface, ctx.accentColor);
  if (ctx.locale !== lastHostLocale) {
    lastHostLocale = ctx.locale;
    syncStudioLocaleFromHost(ctx.locale);
  }
  const nextKeysSig = JSON.stringify([
    ctx.selectedTextKeyId,
    ctx.selectedImageKeyId,
    ctx.selectedVideoKeyId,
    ctx.selectedAudioKeyId,
    ctx.defaultTextModel,
    ctx.defaultImageModel,
    ctx.defaultVideoModel,
    ctx.defaultAudioModel,
    ctx.rewriteModel,
    ctx.keys.map((k) => k.id),
    ctx.discoveredModels,
  ]);
  if (nextKeysSig !== lastKeysSig) {
    lastKeysSig = nextKeysSig;
    void import("@toonflow/nodes-scaffold/nodeAi")
      .then(({ invalidateNodeModels }) => {
        invalidateNodeModels("language");
        invalidateNodeModels("media");
      })
      .catch(() => {});
  }
});

subscribeIncomingMedia(async (payload) => {
  try {
    await ensureSeeded();
    const resp = await fetch(payload.src);
    const bytes = new Uint8Array(await resp.arrayBuffer());
    const mimeType = resp.headers.get("content-type") || "image/png";
    const ext = mimeType.includes("webp") ? "webp" : mimeType.includes("jpeg") ? "jpg" : "png";
    const safeTitle = (payload.title || "快捷生图").replace(/[\\/:*?"<>|]/g, "_").slice(0, 40);
    const rel = `快捷生图导入/${safeTitle}-${Date.now().toString(36)}.${ext}`;
    await vfsWriteBytes(joinPath(ASSETS_ROOT, rel), bytes, { mimeType });
  } catch (err) {
    console.warn("[creative-plaza] 导入快捷生图素材失败:", err);
  }
});

// 3. Boot Creative Plaza web frontend
void ensureSeeded().then(async () => {
  const initialHostLocale = getHostContext().locale === "en" ? "en" : "zh-CN";
  await ensureLocaleCatalog(initialHostLocale);
  await import("@toonflow-upstream/apps/web/src/main.ts");
  const ctx = getHostContext();
  applyHostTheme(ctx.theme, ctx.surface, ctx.accentColor);
  syncStudioLocaleFromHost(ctx.locale);
});
