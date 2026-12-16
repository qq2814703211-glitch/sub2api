import type { BrowserFfmpegRequest } from "./ffmpegArgs";
import axios, { AxiosHeaders, type AxiosResponse, type InternalAxiosRequestConfig } from "axios";
import { translate } from "../upstream/packages/i18n/src/index";
import { getHostContext } from "./sub2apiBridge";
import {
  ASSETS_ROOT,
  DEFAULT_SCENE_DIR,
  DEFAULT_WORKSPACE_DIR,
  SCENES_ROOT,
  WORKSPACES_ROOT,
  dirnamePath,
  ensureDir,
  ensureSeeded,
  joinPath,
  kvGet,
  kvSet,
  normalizePath,
  vfsCopy,
  vfsExportZip,
  vfsListAssetTree,
  vfsListDir,
  vfsListWorkspaceRel,
  vfsMkdir,
  vfsReadBytes,
  vfsReadText,
  vfsRemove,
  vfsRename,
  vfsWriteBytes,
} from "./vfs";
import type { StoredAgentTeam } from "./mcpAndA2a";

// These browser-runtime domains carry large optional dependencies (zod, agent tools,
// ffmpeg engine, plugin market assets). Keep them out of the entry chunk and load on
// the first request that actually needs the domain.
let aiGatewayPromise: Promise<typeof import("./aiGateway")> | undefined;
let mcpAndA2aPromise: Promise<typeof import("./mcpAndA2a")> | undefined;
let pluginMarketPromise: Promise<typeof import("./pluginMarketRuntime")> | undefined;
let browserMediaPromise: Promise<typeof import("./browserMedia")> | undefined;
let agentRuntimePromise: Promise<typeof import("./agentRuntime")> | undefined;

function loadAiGateway() { return (aiGatewayPromise ??= import("./aiGateway")); }
function loadMcpAndA2a() { return (mcpAndA2aPromise ??= import("./mcpAndA2a")); }
function loadPluginMarket() { return (pluginMarketPromise ??= import("./pluginMarketRuntime")); }
function loadBrowserMedia() { return (browserMediaPromise ??= import("./browserMedia")); }
function loadAgentRuntime() { return (agentRuntimePromise ??= import("./agentRuntime")); }

// The Vite build defines the immutable URLs for this release's bundled scripts.
declare const __STUDIO_EXT_FILES__: Readonly<Record<string, string>>;

const SETTINGS_KV_KEY = "toonflow.settings";
let settingsRevision = 1;
let installed = false;
let nativeFetch: typeof fetch;

function ok(data: unknown = null, message = "ok", extraHeaders?: Record<string, string>): Response {
  return new Response(JSON.stringify({ code: 200, data, message }), {
    status: 200,
    headers: { "Content-Type": "application/json; charset=utf-8", ...(extraHeaders ?? {}) },
  });
}

function fail(status: number, message: string, data: unknown = null): Response {
  return new Response(JSON.stringify({ code: status, data, message }), {
    status,
    headers: { "Content-Type": "application/json; charset=utf-8" },
  });
}

function isBlockedExternalHost(url: URL): boolean {
  const host = url.hostname.toLowerCase();
  return host === "toonflow.net" || host.endsWith(".toonflow.net") || host === "toonflow.ai" || host.endsWith(".toonflow.ai");
}

function isToonflowInternalApi(url: URL): boolean {
  if (url.origin !== window.location.origin) return false;
  const p = url.pathname;
  if (!p.startsWith("/api/")) return false;
  // Pass real sub2api backend routes through untouched
  if (p.startsWith("/api/v1/") || p.startsWith("/api/v2/") || p.startsWith("/api/v3/")) return false;
  return true;
}

function isArrayBufferLike(value: unknown): value is ArrayBuffer {
  return value instanceof ArrayBuffer || Object.prototype.toString.call(value) === "[object ArrayBuffer]";
}

function isBlobLike(value: unknown): value is Blob {
  return value instanceof Blob || (typeof value === "object" && value !== null && typeof (value as Blob).arrayBuffer === "function" && typeof (value as Blob).text === "function");
}

function isFormDataLike(value: unknown): value is FormData {
  return value instanceof FormData || Object.prototype.toString.call(value) === "[object FormData]";
}

async function readJsonBody(body: BodyInit | null | undefined): Promise<Record<string, unknown>> {
  if (!body) return {};
  if (typeof body === "string") {
    try {
      return JSON.parse(body) as Record<string, unknown>;
    } catch {
      return {};
    }
  }
  if (ArrayBuffer.isView(body) || isArrayBufferLike(body)) {
    const view = ArrayBuffer.isView(body)
      ? new Uint8Array(body.buffer, body.byteOffset, body.byteLength)
      : new Uint8Array(body);
    const text = new TextDecoder().decode(view);
    try {
      return JSON.parse(text) as Record<string, unknown>;
    } catch {
      return {};
    }
  }
  if (isBlobLike(body)) {
    const text = await body.text();
    try {
      return JSON.parse(text) as Record<string, unknown>;
    } catch {
      return {};
    }
  }
  return {};
}

async function readRawBytes(body: BodyInit | null | undefined): Promise<Uint8Array> {
  if (!body) return new Uint8Array();
  if (typeof body === "string") return new TextEncoder().encode(body);
  if (ArrayBuffer.isView(body)) {
    return new Uint8Array(body.buffer.slice(body.byteOffset, body.byteOffset + body.byteLength));
  }
  if (isArrayBufferLike(body)) return new Uint8Array(body.slice(0));
  if (isBlobLike(body)) return new Uint8Array(await body.arrayBuffer());
  if (isFormDataLike(body)) {
    const file = body.get("file");
    if (isBlobLike(file)) return new Uint8Array(await file.arrayBuffer());
  }
  return new Uint8Array();
}

async function documentExtensionResponse(url: URL, method: string, rawBody: BodyInit | null | undefined, signal?: AbortSignal): Promise<Response> {
  const path = url.pathname;
  if (path === "/api/ext/list") {
    if (method !== "GET") return fail(405, "请求方法不支持");
    return ok(await (await loadPluginMarket()).listInstalledExtensions(), "ok", { "Cache-Control": "no-store" });
  }
  // Installed scripts ship with the site. The browser has no upstream installer or filesystem to mutate.
  if (path === "/api/ext/install" || path === "/api/ext/uninstall") {
    const install = path === "/api/ext/install";
    if (method !== (install ? "POST" : "DELETE")) return fail(405, "请求方法不支持");
    return fail(403, install ? "请在桌面端或服务器本机安装文件扩展" : "请在桌面端或服务器本机卸载文件扩展");
  }
  const read = path === "/api/ext/read";
  if (!read && path !== "/api/ext/save" && path !== "/api/ext/setEnabled") return fail(404, "文件扩展接口不存在");
  if (method !== (read ? "GET" : "PUT")) return fail(405, "请求方法不支持");
  const body = read ? {} : await readJsonBody(rawBody);
  const name = read ? url.searchParams.get("name") : body?.name;
  if (typeof name !== "string" || name.length > 96 || !/^(?:ext-)?[a-z][a-zA-Z0-9]*$/.test(name)) return fail(400, "文件扩展名称无效");

  // The document host uses the full id; the market and existing KV keys use the short name.
  const ext = (await (await loadPluginMarket()).listInstalledExtensions()).find(item => item.name === name || item.id === name);
  if (!ext) return fail(404, "文件扩展不存在");
  if (path === "/api/ext/save") {
    const config = body.config;
    if (!config || typeof config !== "object" || Array.isArray(config)) return fail(400, "文件扩展配置无效");
    return ok(await (await loadPluginMarket()).savePluginConfig("ext", ext.name, config as Record<string, unknown>));
  }
  if (path === "/api/ext/setEnabled") {
    if (typeof body.enabled !== "boolean") return fail(400, "文件扩展状态无效");
    await (await loadPluginMarket()).setPluginEnabled("ext", ext.name, body.enabled);
    return ok({ name, enabled: body.enabled });
  }

  if (!ext.enabled) return fail(404, "文件扩展已禁用");
  const asset = __STUDIO_EXT_FILES__[ext.name];
  if (!asset) return fail(404, "文件扩展不存在");
  const script = await nativeFetch(asset, { signal, redirect: "error" });
  const mime = script.headers.get("Content-Type")?.split(";", 1)[0]?.trim() ?? "";
  if (!script.ok || !/^(text|application)\/(java|ecma)script$/i.test(mime)) return fail(404, "文件扩展不存在");
  return new Response(script.body, { headers: {
    "Content-Type": "text/javascript; charset=utf-8", "Cache-Control": "no-cache", "Content-Location": asset,
  } });
}

async function routeToonflowApi(
  url: URL,
  method: string,
  headers: Headers,
  rawBody: BodyInit | null | undefined,
  signal?: AbortSignal
): Promise<Response> {
  await ensureSeeded();
  const path = url.pathname;
  const q = url.searchParams;
  const m = method.toUpperCase();

  try {
    // -------------------- Session & Hello --------------------
    if (path === "/api/multiTenant/user/session") {
      const host = getHostContext();
      return ok({
        enabled: false,
        publicWeb: false,
        host: true,
        registrationEnabled: false,
        user: host.user
          ? {
              id: String(host.user.id),
              username: host.user.username || host.user.email || "creator",
              role: "admin",
            }
          : null,
      });
    }
    if (path === "/api/multiTenant/enabled") return ok({ enabled: false });
    if (path === "/api/multiTenant/status" || path === "/api/multiTenant/state") {
      return ok({ enabled: false, initialized: true });
    }
    if (path === "/api/hello" || path === "/api/hello/status") {
      return ok({ completed: true });
    }

    // -------------------- Settings & Personalization --------------------
    if (path === "/api/settings/get") {
      const saved = await kvGet<Record<string, unknown>>(SETTINGS_KV_KEY, {});
      const ui = (saved.ui && typeof saved.ui === "object" ? saved.ui : {}) as Record<string, unknown>;
      const stores = (saved.stores && typeof saved.stores === "object" ? saved.stores : {}) as Record<string, unknown>;
      // Seed starter workspace & 3D scene list on first launch if empty
      if (!stores["toonflow.projectList"]) {
        stores["toonflow.projectList"] = {
          project: { directory: DEFAULT_WORKSPACE_DIR, name: "雨夜便利店·短剧分镜", lastOpenedAt: Date.now() },
          projectList: [{ directory: DEFAULT_WORKSPACE_DIR, name: "雨夜便利店·短剧分镜", lastOpenedAt: Date.now() }],
          sceneList: [{ directory: DEFAULT_SCENE_DIR, name: "雨夜街角·白模片场", lastOpenedAt: Date.now() }],
        };
      }
      const savedMcp = (saved.mcp && typeof saved.mcp === "object" ? saved.mcp : {}) as Record<string, unknown>;
      const merged = {
        ...saved,
        helloCompleted: true,
        multiTenantEnabled: false,
        customProviders: [],
        toonflowAccount: null,
        toonflowAccountToken: "",
        toonflowAccountInfo: null,
        toonflowProvider: null,
        mcp: {
          enabled: true,
          port: 10588,
          token: "creative-plaza-mcp",
          ...savedMcp,
        },
        ui: {
          theme: "system",
          primaryColor: "#ff6708",
          fontScale: 100,
          mobileScale: 75,
          radius: 8,
          startupAnimation: false,
          ...ui,
          language: "system",
        },
        stores,
        aiModels: await (await loadAiGateway()).listAiModels(),
      };
      return ok(merged, "ok", { "X-Toonflow-Settings-Revision": String(settingsRevision) });
    }

    if (path === "/api/settings/save") {
      const body = await readJsonBody(rawBody);
      const rawSettings = (body.settings && typeof body.settings === "object"
        ? body.settings
        : {}) as Record<string, unknown>;
      // Enforce site-only API: strip any external providers or Toonflow account data.
      const nextSettings: Record<string, unknown> = {
        ...rawSettings,
        customProviders: [],
        toonflowAccount: null,
        toonflowAccountToken: "",
        toonflowAccountInfo: null,
        toonflowProvider: null,
      };
      await kvSet(SETTINGS_KV_KEY, nextSettings);
      settingsRevision++;
      return ok(
        {
          customProviders: [],
          mediaProviderConfigs: {},
          toonflowProvider: null,
          nodeMenu: nextSettings.nodeMenu ?? null,
          aiModels: await (await loadAiGateway()).listAiModels(),
          multiTenantEnabled: false,
        },
        "设置已保存",
        { "X-Toonflow-Settings-Revision": String(settingsRevision) }
      );
    }

    if (path === "/api/settings/personalization/get") {
      const doc = q.get("document") || "agents";
      const content = await kvGet<string>(`toonflow.personalization.${doc}`, "");
      return ok({ document: doc, content });
    }
    if (path === "/api/settings/personalization/save") {
      const body = await readJsonBody(rawBody);
      const doc = String(body.document || "agents");
      await kvSet(`toonflow.personalization.${doc}`, String(body.content || ""));
      return ok({ document: doc });
    }
    if (path === "/api/settings/systemPrompt") {
      return ok({ prompt: "你是创意广场 AI 创作助手。" });
    }

    // -------------------- Workspaces & Virtual Filesystem --------------------
    if (path === "/api/workspaces/check") {
      const dir = normalizePath(q.get("directory") || DEFAULT_WORKSPACE_DIR);
      await ensureDir(dir);
      return ok({ directory: dir });
    }
    if (path === "/api/workspaces/selectDirectory") {
      return ok({ native: false, directory: null });
    }
    if (path === "/api/workspaces/list") {
      const target = normalizePath(q.get("path") || WORKSPACES_ROOT);
      await ensureDir(target);
      const entries = await vfsListDir(target);
      const parentPath = target === "/" ? null : dirnamePath(target);
      return ok({
        path: target,
        absolutePath: target,
        parentPath,
        roots: [
          { name: "创作工作区", path: WORKSPACES_ROOT },
          { name: "白模片场", path: SCENES_ROOT },
        ],
        entries: entries.filter((e) => e.type === "directory"),
      });
    }
    if (path === "/api/workspaces/clone") {
      const body = await readJsonBody(rawBody);
      const name = String(body.name || `项目-${Date.now().toString(36)}`).replace(/[\\/]/g, "-");
      const baseDir = normalizePath(String(body.directory || WORKSPACES_ROOT));
      const targetDir = joinPath(baseDir, name);
      await ensureDir(targetDir);
      const projId = String(body.url || "").replace(/^explore:\/\//, "");
      const explore = (await loadPluginMarket()).getExploreProjectById(projId);
      await vfsWriteBytes(
        joinPath(targetDir, "主画布.json"),
        JSON.stringify({ toonflowCanvas: true, ...explore.process, viewport: { x: 80, y: 60, zoom: 0.85 } }, null, 2)
      );
      return ok({ directory: targetDir });
    }

    if (path === "/api/workspaces/files/list") {
      const dir = q.get("directory") || DEFAULT_WORKSPACE_DIR;
      const sub = q.get("path") || "";
      return ok(await vfsListWorkspaceRel(dir, sub));
    }
    if (path === "/api/workspaces/files/read") {
      const dir = q.get("directory") || DEFAULT_WORKSPACE_DIR;
      const rel = q.get("path") || "";
      const fullPath = joinPath(dir, rel);
      if (q.get("snapshot") === "true") {
        const snap = await vfsReadText(fullPath);
        return ok(snap);
      }
      const { bytes, mimeType } = await vfsReadBytes(fullPath);
      const rangeHeader = headers.get("range");
      if (rangeHeader) {
        const match = /^bytes=(\d+)-(\d*)$/.exec(rangeHeader);
        if (match) {
          if (bytes.byteLength === 0) {
            return new Response(null, { status: 416, headers: { "Content-Range": "bytes */0" } });
          }
          const start = Number(match[1]);
          const end = match[2] ? Math.min(bytes.byteLength - 1, Number(match[2])) : bytes.byteLength - 1;
          const slice = bytes.subarray(start, end + 1);
          const sliceCopy = new Uint8Array(slice.byteLength);
          sliceCopy.set(slice);
          return new Response(sliceCopy, {
            status: 206,
            headers: {
              "Content-Type": mimeType,
              "Content-Range": `bytes ${start}-${end}/${bytes.byteLength}`,
            },
          });
        }
      }
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      return new Response(copy, { status: 200, headers: { "Content-Type": mimeType } });
    }
    if (path === "/api/workspaces/files/write") {
      const dir = q.get("directory") || DEFAULT_WORKSPACE_DIR;
      const rel = q.get("path") || "";
      const exclusive = q.get("exclusive") === "true";
      const expectedRevision = q.get("expectedRevision") || undefined;
      const bytes = await readRawBytes(rawBody);
      const res = await vfsWriteBytes(joinPath(dir, rel), bytes, { exclusive, expectedRevision });
      return ok({ revision: res.revision, path: rel });
    }
    if (path === "/api/workspaces/files/mkdir") {
      const body = await readJsonBody(rawBody);
      await vfsMkdir(joinPath(String(body.directory || DEFAULT_WORKSPACE_DIR), String(body.path || "")));
      return ok();
    }
    if (path === "/api/workspaces/files/rename") {
      const body = await readJsonBody(rawBody);
      const dir = String(body.directory || DEFAULT_WORKSPACE_DIR);
      await vfsRename(joinPath(dir, String(body.path || "")), joinPath(dir, String(body.target || "")));
      return ok();
    }
    if (path === "/api/workspaces/files/copy") {
      const body = await readJsonBody(rawBody);
      const dir = String(body.directory || DEFAULT_WORKSPACE_DIR);
      await vfsCopy(joinPath(dir, String(body.path || "")), joinPath(dir, String(body.target || "")));
      return ok();
    }
    if (path === "/api/workspaces/files/remove") {
      const body = await readJsonBody(rawBody);
      const dir = String(body.directory || DEFAULT_WORKSPACE_DIR);
      await vfsRemove(joinPath(dir, String(body.path || "")), body.recursive !== false);
      return ok();
    }
    if (path === "/api/workspaces/files/export") {
      const dir = q.get("directory") || DEFAULT_WORKSPACE_DIR;
      const zip = await vfsExportZip(dir);
      const zipCopy = new Uint8Array(zip.byteLength);
      zipCopy.set(zip);
      return new Response(zipCopy, { status: 200, headers: { "Content-Type": "application/zip" } });
    }
    if (path === "/api/workspaces/files/importImage") {
      const body = await readJsonBody(rawBody);
      const dir = String(body.directory || DEFAULT_WORKSPACE_DIR);
      const imageUrl = String(body.url || "");
      const resp = await nativeFetch(imageUrl, { signal });
      if (!resp.ok) throw new Error(`拉取图片失败（HTTP ${resp.status}）`);
      const mimeType = resp.headers.get("content-type") || "image/png";
      const ext = mimeType.includes("webp") ? "webp" : mimeType.includes("jpeg") ? "jpg" : "png";
      const rel = `assets/import-${Date.now()}.${ext}`;
      await vfsWriteBytes(joinPath(dir, rel), new Uint8Array(await resp.arrayBuffer()), { mimeType });
      return ok({ path: rel, mimeType });
    }
    if (path === "/api/workspaces/files/reveal") {
      return ok({ revealed: false, message: "支持导出项目 ZIP 打包下载查看。" });
    }

    // -------------------- Global Assets Library --------------------
    if (path === "/api/assets/list") {
      const sub = q.get("path") || "";
      return ok({ entries: await vfsListAssetTree(sub) });
    }
    if (path === "/api/assets/mkdir") {
      const body = await readJsonBody(rawBody);
      await vfsMkdir(joinPath(ASSETS_ROOT, String(body.path || "")), { exclusive: true });
      return ok();
    }
    if (path === "/api/assets/read") {
      const rel = q.get("path") || "";
      const { bytes, mimeType } = await vfsReadBytes(joinPath(ASSETS_ROOT, rel));
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      return new Response(copy, { status: 200, headers: { "Content-Type": mimeType } });
    }
    if (path === "/api/assets/save") {
      const rel = q.get("path") || "";
      const bytes = await readRawBytes(rawBody);
      await vfsWriteBytes(joinPath(ASSETS_ROOT, rel), bytes);
      return ok({ path: rel });
    }
    if (path === "/api/assets/rename") {
      const body = await readJsonBody(rawBody);
      await vfsRename(joinPath(ASSETS_ROOT, String(body.path || "")), joinPath(ASSETS_ROOT, String(body.target || "")));
      return ok();
    }
    if (path === "/api/assets/remove") {
      const body = await readJsonBody(rawBody);
      await vfsRemove(joinPath(ASSETS_ROOT, String(body.path || "")), true);
      return ok();
    }
    if (path === "/api/media/preview") {
      if (m === "POST" && rawBody) {
        const bytes = await readRawBytes(rawBody);
        const kind = q.get("kind") || "image";
        const mimeType = kind === "video" ? "video/mp4" : kind === "audio" ? "audio/mpeg" : "image/png";
        const copy = new Uint8Array(bytes.byteLength);
        copy.set(bytes);
        return new Response(copy, { status: 200, headers: { "Content-Type": mimeType } });
      }
      const dir = q.get("directory") || ASSETS_ROOT;
      const rel = q.get("path") || "";
      const { bytes, mimeType } = await vfsReadBytes(joinPath(dir, rel));
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      return new Response(copy, { status: 200, headers: { "Content-Type": mimeType } });
    }

    // -------------------- Nodes, Extensions, Tools, Skills --------------------
    if (path === "/api/nodes/get") return ok(await (await loadPluginMarket()).listInstalledNodes());
    if (path === "/api/nodes/files") {
      const name = q.get("name") || "";
      const code = await (await loadPluginMarket()).getNodeSourceCode(name);
      if (code === null) return fail(404, `节点 ${name} 由浏览器 ESM 原生加载`);
      return new Response(code, { status: 200, headers: { "Content-Type": "text/javascript; charset=utf-8" } });
    }
    if (path === "/api/nodes/setEnabled") {
      const body = await readJsonBody(rawBody);
      await (await loadPluginMarket()).setPluginEnabled("node", String(body.name || ""), Boolean(body.enabled));
      return ok();
    }
    if (path === "/api/nodes/saveConfig" || path === "/api/nodes/save") {
      const body = await readJsonBody(rawBody);
      const saved = await (await loadPluginMarket()).savePluginConfig("node", String(body.name || ""), (body.config as Record<string, unknown>) ?? {});
      return ok(saved);
    }
    if (path.startsWith("/api/ext/")) return await documentExtensionResponse(url, m, rawBody, signal);
    if (path === "/api/tools/get") return ok(await (await loadPluginMarket()).listInstalledTools());
    if (path === "/api/tools/renderers") return ok([]);
    if (path === "/api/tools/setEnabled") {
      const body = await readJsonBody(rawBody);
      await (await loadPluginMarket()).setPluginEnabled("tool", String(body.name || ""), Boolean(body.enabled));
      return ok();
    }
    if (path === "/api/tools/save" || path === "/api/tools/saveConfig") {
      const body = await readJsonBody(rawBody);
      const saved = await (await loadPluginMarket()).savePluginConfig("tool", String(body.name || ""), (body.config as Record<string, unknown>) ?? {});
      return ok(saved);
    }

    if (path === "/api/agent/skills") {
      const skills = (await (await loadPluginMarket()).listAllSkills()).filter((s) => s.enabled);
      return ok(skills.map((s) => ({ name: s.name, displayName: s.displayName, description: s.description })));
    }
    if (path === "/api/skills/get") return ok(await (await loadPluginMarket()).listAllSkills());
    if (path === "/api/skills/list") {
      const name = q.get("name") || "";
      const skills = await (await loadPluginMarket()).listAllSkills();
      const found = skills.find((s) => s.name === name);
      const files = Object.keys(found?.files ?? { "SKILL.md": "" });
      return ok({ mainPath: "SKILL.md", files: files.map((f) => ({ name: f, path: f, type: "file" })) });
    }
    if (path === "/api/skills/read") {
      const name = q.get("name") || "";
      const relPath = (q.get("path") || "SKILL.md").replaceAll("\\", "/").replace(/^\/+/, "") || "SKILL.md";
      const skills = await (await loadPluginMarket()).listAllSkills();
      const found = skills.find((s) => s.name === name);
      if (!found) return fail(404, `未找到技能：${name}`);
      const fileContent =
        (found.files && Object.prototype.hasOwnProperty.call(found.files, relPath) ? found.files[relPath] : undefined) ??
        (relPath === "SKILL.md" ? found.content : undefined);
      if (fileContent === undefined) return fail(404, `技能文件不存在：${name}/${relPath}`);
      return ok({ name: found.name, content: fileContent, path: relPath });
    }
    if (path === "/api/skills/create" || path === "/api/skills/save") {
      const body = await readJsonBody(rawBody);
      const saved = await (await loadPluginMarket()).saveSkillContent(
        String(body.name || `skill-${Date.now()}`),
        String(body.content || ""),
        typeof body.displayName === "string" ? body.displayName : undefined,
        typeof body.description === "string" ? body.description : undefined
      );
      return ok(saved);
    }
    if (path === "/api/skills/setEnabled") {
      const body = await readJsonBody(rawBody);
      await (await loadPluginMarket()).setPluginEnabled("skill", String(body.name || ""), Boolean(body.enabled));
      return ok();
    }
    if (path === "/api/skills/uninstall" || path === "/api/skills/remove") {
      const body = await readJsonBody(rawBody);
      await (await loadPluginMarket()).uninstallSkill(String(body.name || q.get("name") || ""));
      return ok();
    }

    // -------------------- AI Models & Media Providers --------------------
    if (path === "/api/ai/models") return ok(await (await loadAiGateway()).listAiModels());
    if (path === "/api/ai/generate") {
      const body = await readJsonBody(rawBody);
      return (await loadAiGateway()).createNodeAiGenerateStreamResponse(nativeFetch, body as never, signal);
    }
    if (path === "/api/providers/models") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadAiGateway()).fetchRemoteProviderModels(nativeFetch, body as never));
    }
    if (path === "/api/channel/provider/getSource") {
      return ok({ language: "site-gateway", media: "site-media" });
    }
    if (path === "/api/providers/account/install") {
      return fail(403, translate("仅支持使用站内 API"));
    }
    if (path === "/api/providers/builtin/list") {
      return ok([]);
    }
    if (path === "/api/providers/media/list") return ok(await (await loadAiGateway()).listMediaProviders());
    if (path === "/api/providers/media/models" || path === "/api/ai/media/models") {
      return ok(await (await loadAiGateway()).listMediaModelsByType(q.get("mediaType") || q.get("type") || undefined));
    }
    if (path === "/api/providers/media/save" || path === "/api/providers/media/add") {
      return fail(403, translate("仅支持使用站内 API"));
    }
    if (path === "/api/providers/media/delete") {
      return fail(403, translate("仅支持使用站内 API"));
    }
    if (path === "/api/providers/media/validate") return ok({ valid: true });

    if (path === "/api/ai/media/price") {
      return ok(null);
    }
    if (path === "/api/ai/media/balance") {
      return ok({ accountId: "", balance: null, revision: 0 });
    }
    if (path === "/api/ai/media/balanceEvents") {
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new TextEncoder().encode(": connected\n\n"));
        },
      });
      return new Response(stream, { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }
    if (path === "/api/ai/media/generate") {
      const body = await readJsonBody(rawBody);
      if (body.taskId) {
        return ok((await loadAiGateway()).startAsyncMediaTask(nativeFetch, body as never));
      }
      const files = await (await loadAiGateway()).runSyncMediaGeneration(nativeFetch, body as never, signal);
      return ok(files);
    }
    if (path === "/api/ai/media/tasks/status") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAiGateway()).getMediaTaskStatuses(Array.isArray(body.taskIds) ? (body.taskIds as string[]) : []));
    }
    if (path === "/api/ai/media/tasks/cancel") {
      const body = await readJsonBody(rawBody);
      (await loadAiGateway()).cancelMediaTasks(Array.isArray(body.taskIds) ? (body.taskIds as string[]) : []);
      return ok();
    }

    // -------------------- AI Assistant & SingleAgent (TrumanMap) --------------------
    if (path === "/api/agent" && m === "POST") {
      const body = await readJsonBody(rawBody);
      return (await loadAgentRuntime()).runWorkspaceAgentMessage(nativeFetch, body as never, signal);
    }
    if (path === "/api/agent/create") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadAgentRuntime()).createAgentConversation(String(body.directory || DEFAULT_WORKSPACE_DIR)));
    }
    if (path === "/api/agent/branch") {
      const body = await readJsonBody(rawBody);
      return ok(
        await (await loadAgentRuntime()).branchAgentConversation(
          String(body.directory || DEFAULT_WORKSPACE_DIR),
          String(body.sessionFile || ""),
          typeof body.entryId === "string" ? body.entryId : undefined,
          typeof body.replyTo === "string" ? body.replyTo : undefined
        )
      );
    }
    if (path === "/api/agent/list") {
      return ok(await (await loadAgentRuntime()).listAgentSessions(q.get("directory") || DEFAULT_WORKSPACE_DIR));
    }
    if (path === "/api/agent/get") {
      return ok(await (await loadAgentRuntime()).getAgentSession(q.get("directory") || DEFAULT_WORKSPACE_DIR, q.get("sessionFile") || ""));
    }
    if (path === "/api/agent/rename") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadAgentRuntime()).renameAgentSession(String(body.directory || DEFAULT_WORKSPACE_DIR), String(body.sessionFile || ""), String(body.name || "")));
    }
    if (path === "/api/agent/message") {
      const body = await readJsonBody(rawBody);
      if (m === "DELETE") {
        return ok(
          await (await loadAgentRuntime()).deleteAgentMessages(String(body.directory || DEFAULT_WORKSPACE_DIR), String(body.sessionFile || ""), {
            replyTo: typeof body.replyTo === "string" ? body.replyTo : undefined,
            entryIds: Array.isArray(body.entryIds) ? body.entryIds.map(String) : undefined,
          })
        );
      }
      return (await loadAgentRuntime()).runWorkspaceAgentMessage(nativeFetch, body as never, signal);
    }
    if (path === "/api/agent/stop") {
      const body = await readJsonBody(rawBody);
      (await loadAgentRuntime()).stopAgentRun(
        String(body.directory || DEFAULT_WORKSPACE_DIR),
        typeof body.sessionFile === "string" ? body.sessionFile : undefined,
        Array.isArray(body.runIds) ? body.runIds.map(String) : undefined
      );
      return ok();
    }
    if (path === "/api/agent/answer") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).answerAgentQuestion(String(body.callId || ""), body));
    }
    if (path === "/api/agent/canvasResult") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).submitAgentCanvasResult(body as never));
    }
    if (path === "/api/agent/command") {
      const body = await readJsonBody(rawBody);
      return ok(
        await (await loadAgentRuntime()).applyAgentCommand(
          String(body.directory || DEFAULT_WORKSPACE_DIR),
          String(body.sessionFile || ""),
          (body.command ?? {}) as never
        )
      );
    }
    if (path === "/api/agent/automations/list") return ok([]);
    if (path === "/api/agent/automations/update") return ok([]);
    if (path === "/api/agent/queue" || path === "/api/agent/queue/steer") {
      return ok({ runId: "", revision: 0, steering: [], followUp: [] });
    }
    if (path === "/api/agent/mentionSource") return ok([]);

    if (path === "/api/singleAgent/create") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).createSingleAgentSession(body as never));
    }
    if (path === "/api/singleAgent/run") {
      const body = await readJsonBody(rawBody);
      return (await loadAgentRuntime()).runSingleAgentStream(nativeFetch, body as never, signal);
    }
    if (path === "/api/singleAgent/toolResult") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).submitSingleAgentToolResult(body as never));
    }
    if (path === "/api/singleAgent/control") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).controlSingleAgent(body as never));
    }
    if (path === "/api/singleAgent/answer") {
      const body = await readJsonBody(rawBody);
      return ok((await loadAgentRuntime()).answerAgentQuestion(String(body.callId || ""), body));
    }

    // -------------------- MCP & A2A --------------------
    if (path === "/api/mcp/status") {
      const settings = await kvGet<Record<string, unknown>>(SETTINGS_KV_KEY, {});
      const mcp = (settings.mcp && typeof settings.mcp === "object" ? settings.mcp : {}) as Record<string, unknown>;
      return ok({
        enabled: mcp.enabled !== false,
        running: true,
        preferredPort: Number(mcp.port || 10588),
        port: Number(mcp.port || 10588),
        endpoint: `${window.location.origin}/mcp`,
        stdio: null,
        error: null,
        connections: (await loadMcpAndA2a()).listControlConnections(),
        browserNative: true,
      });
    }
    if (path === "/api/mcp/skill") {
      return new Response((await loadMcpAndA2a()).getMcpSkillMarkdown(), {
        status: 200,
        headers: { "Content-Type": "text/markdown; charset=utf-8" },
      });
    }
    if (path === "/api/mcp/control/events") {
      return (await loadMcpAndA2a()).createMcpControlSseResponse(q.get("connectionId") || crypto.randomUUID(), signal);
    }
    if (path.startsWith("/api/mcp/control/")) {
      const sub = path.slice("/api/mcp/control/".length);
      const body = await readJsonBody(rawBody);
      return ok((await loadMcpAndA2a()).handleMcpControlCall(sub, body));
    }
    if (path === "/api/mcp/servers/list") {
      return ok({
        servers: await (await loadMcpAndA2a()).listMcpServers(),
        canManage: true,
        localSupported: false,
      });
    }
    if (path === "/api/mcp/servers/save") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadMcpAndA2a()).saveMcpServer((body.server ?? body) as never), "MCP 配置已保存");
    }
    if (path === "/api/mcp/servers/remove") {
      const body = await readJsonBody(rawBody);
      await (await loadMcpAndA2a()).removeMcpServer(String(body.id || q.get("id") || ""));
      return ok(null, "MCP 服务已移除");
    }
    if (path === "/api/mcp/servers/setEnabled") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadMcpAndA2a()).setMcpServerEnabled(String(body.id || ""), Boolean(body.enabled)));
    }
    if (path === "/api/mcp/servers/test") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadMcpAndA2a()).testMcpServer(nativeFetch, (body.server ?? body) as never), "MCP 连接成功");
    }

    if (path === "/api/agents/get") {
      return ok({ agents: await (await loadMcpAndA2a()).listAgentTeams(), canManage: true });
    }
    if (path === "/api/agents/a2a/get") return ok(await (await loadMcpAndA2a()).getA2aSettings());
    if (path === "/api/agents/a2a/save") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadMcpAndA2a()).saveA2aSettings(body as never), "A2A 设置已保存");
    }
    if (path === "/api/agents/connect") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadMcpAndA2a()).connectRemoteA2aAgent(nativeFetch, body as never), "远端团队已连接");
    }
    if (path === "/api/agents/read") {
      const name = q.get("name") || "";
      const list = await (await loadMcpAndA2a()).listAgentTeams();
      const team = list.find((t) => t.name === name);
      if (!team) return fail(404, `未找到 Agent 团队：${name}`);
      return ok(team);
    }
    if (path === "/api/agents/save") {
      const body = await readJsonBody(rawBody);
      const saved = await (await loadMcpAndA2a()).saveAgentTeam({
        name: String(body.name || `agent-${Date.now()}`),
        displayName: String(body.displayName || body.name || "自定义团队"),
        description: String(body.description || ""),
        version: String(body.version || "1.0.0"),
        author: String(body.author || "User"),
        kind: "local",
        enabled: true,
        files: (body.files as Record<string, string>) ?? {},
        installedAt: Date.now(),
      } satisfies StoredAgentTeam);
      return ok(saved);
    }
    if (path === "/api/agents/setEnabled") {
      const body = await readJsonBody(rawBody);
      await (await loadMcpAndA2a()).setAgentTeamEnabled(String(body.name || ""), Boolean(body.enabled));
      return ok();
    }
    if (path === "/api/agents/uninstall") {
      const body = await readJsonBody(rawBody);
      await (await loadMcpAndA2a()).uninstallAgentTeam(String(body.name || q.get("name") || ""));
      return ok();
    }

    // -------------------- Plugin Market, Explore & Channel --------------------
    if (path === "/api/channel/plugin/getPlugins") {
      const body = m === "GET" ? Object.fromEntries(q.entries()) : await readJsonBody(rawBody);
      return ok(await (await loadPluginMarket()).listMarketPlugins(body as never));
    }
    if (path === "/api/channel/plugin/getPluginExistence") {
      const body = await readJsonBody(rawBody);
      const items = Array.isArray(body.plugins) ? (body.plugins as { type: string; identifier: string }[]) : [];
      return ok(items.map((item) => ({ ...item, exists: true })));
    }
    if (path === "/api/channel/plugin/toggleCollection") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadPluginMarket()).toggleMarketCollection(Number(body.pluginId ?? body.id ?? 0)));
    }
    if (path === "/api/channel/plugin/uploadPlugin") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadPluginMarket()).publishLocalMarketPlugin(body as never));
    }
    if (path === "/api/channel/plugin/deletePlugin") return ok();
    if (path === "/api/desktop/plugins/install" || path === "/api/plugins/install") {
      const body = await readJsonBody(rawBody);
      return ok(await (await loadPluginMarket()).installFromMarketOrFile(body as never), "插件已安装");
    }
    if (path === "/api/plugins/export") {
      const payload = JSON.stringify({ exportedAt: new Date().toISOString(), source: "toonflow-web" }, null, 2);
      return new Response(payload, { status: 200, headers: { "Content-Type": "application/json" } });
    }

    if (path === "/api/channel/community/getAdvertisements") {
      return ok({ banner: null, banners: [], sidebar: [], bannerMode: "carousel", bannerInterval: 5000 });
    }
    if (path === "/api/channel/community/getSponsorList") return ok([]);
    if (path === "/api/channel/community/getExploreProjects") {
      const body = m === "GET" ? Object.fromEntries(q.entries()) : await readJsonBody(rawBody);
      return ok((await loadPluginMarket()).listExploreProjects(body as never));
    }
    if (path === "/api/channel/community/getExploreProject") {
      const body = await readJsonBody(rawBody);
      return ok((await loadPluginMarket()).getExploreProjectById(String(body.id || body.projectId || q.get("id") || "")));
    }
    if (path === "/api/channel/community/getExploreProcess") {
      const body = await readJsonBody(rawBody);
      const proj = (await loadPluginMarket()).getExploreProjectById(String(body.id || body.projectId || q.get("id") || ""));
      return ok({ canvases: proj.canvases });
    }
    if (path === "/api/channel/community/getExploreDownload") {
      const body = await readJsonBody(rawBody);
      const p = (await loadPluginMarket()).getExploreProjectById(String(body.id || body.projectId || q.get("id") || ""));
      return ok({ downloadUrl: `explore://${p.id}`, url: `explore://${p.id}`, name: p.title });
    }
    if (path === "/api/channel/account/getPreviewData") {
      return ok({
        totalPoints: 0,
        bonusBalance: 0,
        totalConsumption: 0,
        daily: [],
      });
    }
    if (path === "/api/channel/model/getModelData") return ok([]);

    // -------------------- Browser FFmpeg, LocalModels, PluginServer --------------------
    if (path === "/api/ffmpeg/status") return ok((await loadBrowserMedia()).getBrowserFfmpegStatus());
    if (path === "/api/ffmpeg/events") return (await loadBrowserMedia()).createFfmpegEventsSse(signal);
    if (path === "/api/ffmpeg/execute") {
      const body = await readJsonBody(rawBody);
      return (await loadBrowserMedia()).handleBrowserFfmpegExecute(body as unknown as BrowserFfmpegRequest, signal);
    }
    if (path.startsWith("/api/ffmpeg/")) return ok((await loadBrowserMedia()).getBrowserFfmpegStatus());

    if (path === "/api/localModels/status") {
      if (headers.get("accept")?.includes("text/event-stream")) {
        return (await loadBrowserMedia()).createLocalModelsSse(signal);
      }
      return ok((await loadBrowserMedia()).getBrowserLocalModelsStatus());
    }
    if (path === "/api/localModels/processImage") {
      return (await loadBrowserMedia()).handleLocalModelMediaProcess("image", (await readJsonBody(rawBody)) as never);
    }
    if (path === "/api/localModels/processVideo") {
      return (await loadBrowserMedia()).handleLocalModelMediaProcess("video", (await readJsonBody(rawBody)) as never);
    }
    if (path === "/api/localModels/processAudio") {
      return (await loadBrowserMedia()).handleLocalModelMediaProcess("audio", (await readJsonBody(rawBody)) as never);
    }

    if (path === "/api/pluginServer/connect") return ok((await loadBrowserMedia()).connectPluginServer());
    if (path === "/api/pluginServer/events") {
      return (await loadBrowserMedia()).createPluginServerEventsSse(q.get("connectionId") || crypto.randomUUID(), signal);
    }
    if (path === "/api/pluginServer/message") {
      return ok((await loadBrowserMedia()).handlePluginServerMessage((await readJsonBody(rawBody)) as never));
    }

    // -------------------- Graceful Desktop / Mobile / Telemetry Stubs --------------------
    if (path.startsWith("/api/desktop/")) {
      if (path === "/api/desktop/clipboard/write") {
        const body = await readJsonBody(rawBody);
        if (typeof body.text === "string" && navigator.clipboard?.writeText) {
          await navigator.clipboard.writeText(body.text).catch(() => {});
        }
        return ok();
      }
      if (path === "/api/desktop/clipboard/read") {
        const text = (await navigator.clipboard?.readText?.().catch(() => "")) || "";
        return ok({ text, image: null, files: [] });
      }
      return ok({ ready: true, supported: false });
    }
    if (path.startsWith("/api/mobileLink/") || path.startsWith("/api/connection/")) {
      return ok({ enabled: false, connected: false, devices: [] });
    }

    // Default safe JSON response for any auxiliary telemetry/channel endpoint
    return ok(null);
  } catch (err) {
    const e = err as { status?: number; code?: string; message?: string };
    return fail(e.status || 500, e.message || "请求处理失败", e.code ? { code: e.code } : null);
  }
}

async function responseToAxios(config: InternalAxiosRequestConfig, resp: Response): Promise<AxiosResponse> {
  const responseType = config.responseType || "json";
  let data: unknown;
  if (responseType === "arraybuffer") {
    data = await resp.arrayBuffer();
  } else if (responseType === "blob") {
    data = await resp.blob();
  } else if (responseType === "text") {
    data = await resp.text();
  } else {
    const text = await resp.text();
    try {
      data = text ? JSON.parse(text) : null;
    } catch {
      data = text;
    }
  }
  const respHeaders: Record<string, string> = {};
  resp.headers.forEach((v, k) => {
    respHeaders[k] = v;
  });
  const axiosResp: AxiosResponse = {
    data,
    status: resp.status,
    statusText: resp.statusText,
    headers: respHeaders,
    config,
  };
  if (resp.status >= 400) {
    throw new axios.AxiosError(
      (data && typeof data === "object" && "message" in data ? String((data as { message?: string }).message) : null) ||
        `Request failed with status code ${resp.status}`,
      axios.AxiosError.ERR_BAD_REQUEST,
      config,
      null,
      axiosResp
    );
  }
  return axiosResp;
}

function buildAxiosUrl(config: InternalAxiosRequestConfig): URL {
  const base = config.baseURL || "";
  const raw = config.url || "";
  const full = raw.startsWith("http://") || raw.startsWith("https://")
    ? raw
    : base.startsWith("http://") || base.startsWith("https://")
      ? `${base.replace(/\/+$/, "")}/${raw.replace(/^\/+/, "")}`
      : `${window.location.origin}${base.replace(/\/+$/, "")}${raw.startsWith("/") ? raw : `/${raw}`}`;
  const url = new URL(full);
  if (config.params && typeof config.params === "object") {
    for (const [k, v] of Object.entries(config.params as Record<string, unknown>)) {
      if (v !== undefined && v !== null) url.searchParams.set(k, String(v));
    }
  }
  return url;
}

export function installBrowserRuntimeInterceptor(): void {
  if (installed) return;
  installed = true;

  nativeFetch = window.fetch.bind(window);

  // 1. Intercept window.fetch for internal /api/* endpoints and block external toonflow hosts
  window.fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const rawUrl =
      typeof input === "string"
        ? input
        : input instanceof URL
          ? input.href
          : input.url;
    const url = new URL(rawUrl, window.location.origin);
    if (isBlockedExternalHost(url)) {
      return ok(null);
    }
    if (!isToonflowInternalApi(url)) {
      return nativeFetch(input, init);
    }
    const method = init?.method || (input instanceof Request ? input.method : "GET");
    const hdrs = new Headers(input instanceof Request ? input.headers : undefined);
    if (init?.headers) {
      new Headers(init.headers).forEach((v, k) => hdrs.set(k, v));
    }
    const body = init?.body ?? (input instanceof Request && method !== "GET" && method !== "HEAD" ? await input.clone().arrayBuffer() : undefined);
    const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
    return routeToonflowApi(url, method, hdrs, body, signal ?? undefined);
  };

  // 2. Intercept Axios default adapter (applies to axios.* AND all axios.create() instances!)
  const defaultAdapter = axios.getAdapter(axios.defaults.adapter);
  axios.defaults.adapter = async (config: InternalAxiosRequestConfig): Promise<AxiosResponse> => {
    const url = buildAxiosUrl(config);
    if (isBlockedExternalHost(url)) {
      return responseToAxios(config, ok(null));
    }
    if (!isToonflowInternalApi(url)) {
      return defaultAdapter(config);
    }
    const hdrs = new Headers();
    if (config.headers instanceof AxiosHeaders) {
      for (const [k, v] of Object.entries(config.headers.toJSON())) {
        if (v !== undefined && v !== null) hdrs.set(k, String(v));
      }
    } else if (config.headers && typeof config.headers === "object") {
      for (const [k, v] of Object.entries(config.headers as Record<string, unknown>)) {
        if (v !== undefined && v !== null) hdrs.set(k, String(v));
      }
    }
    let body: BodyInit | undefined;
    if (config.data !== undefined && config.data !== null) {
      if (
        typeof config.data === "string" ||
        isBlobLike(config.data) ||
        isArrayBufferLike(config.data) ||
        ArrayBuffer.isView(config.data) ||
        isFormDataLike(config.data)
      ) {
        body = config.data as BodyInit;
      } else {
        body = JSON.stringify(config.data);
      }
    }
    const resp = await routeToonflowApi(url, config.method || "GET", hdrs, body, config.signal as AbortSignal | undefined);
    return responseToAxios(config, resp);
  };

  // 3. Intercept EventSource for /api/ffmpeg/events & /api/ai/media/balanceEvents
  const NativeEventSource = window.EventSource;
  if (typeof NativeEventSource === "function") {
    class BrowserEventSourceShim extends EventTarget {
      static readonly CONNECTING = 0;
      static readonly OPEN = 1;
      static readonly CLOSED = 2;
      readonly CONNECTING = 0;
      readonly OPEN = 1;
      readonly CLOSED = 2;
      readyState = 1;
      url: string;
      withCredentials = false;
      onopen: ((ev: Event) => unknown) | null = null;
      onmessage: ((ev: MessageEvent) => unknown) | null = null;
      onerror: ((ev: Event) => unknown) | null = null;
      private inner?: EventSource;

      constructor(url: string | URL, init?: EventSourceInit) {
        super();
        const parsed = new URL(String(url), window.location.origin);
        this.url = parsed.href;
        if (!isToonflowInternalApi(parsed)) {
          this.inner = new NativeEventSource(url, init);
          return this.inner as unknown as BrowserEventSourceShim;
        }
        queueMicrotask(() => {
          const ev = new Event("open");
          this.onopen?.(ev);
          this.dispatchEvent(ev);
        });
      }

      close() {
        this.readyState = 2;
        this.inner?.close();
      }
    }
    (window as unknown as { EventSource: unknown }).EventSource = BrowserEventSourceShim;
  }
}
