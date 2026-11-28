import { createHash } from "node:crypto";
import { resolve } from "node:path";
import { build, type Plugin, type PluginOption } from "vite";
import { BUILTIN_EXTENSIONS } from "../runtime/builtinExtensions";

// The single-file .ext.js ABI from the pinned extScaffold: share the host's
// Vue/Tiptap instances (including ProseMirror), not second copies of them.
const globals: Record<string, string> = {
  vue: "toonflowExtHost.vue", "@vue/runtime-core": "toonflowExtHost.vue", "@vue/runtime-dom": "toonflowExtHost.vue",
  "element-plus": "toonflowExtHost.elementPlus", "@toonflow/i18n/vue": "toonflowExtHost.i18n",
  ...Object.fromEntries(Object.entries({
    "@tiptap/core": "core", "@tiptap/vue-3": "vue3", "@tiptap/starter-kit": "starterKit", "@tiptap/markdown": "markdown",
    "@tiptap/extension-find-and-replace": "findAndReplace", "@tiptap/extension-highlight": "highlight",
    "@tiptap/extension-image": "image", "@tiptap/extension-list": "list", "@tiptap/extension-subscript": "subscript",
    "@tiptap/extension-superscript": "superscript", "@tiptap/extension-table": "table", "@tiptap/extension-text-align": "textAlign",
    "@tiptap/pm/model": "model", "@tiptap/pm/state": "state", "@tiptap/pm/view": "view", marked: "marked", dompurify: "dompurify",
  }).map(([id, key]) => [id, `toonflowTiptapHost.${key}`])),
};

export function documentExtensionAssets(pkgsDir: string, plugins: () => PluginOption[]): Plugin {
  const assets = new Map<string, string>();
  return {
    name: "studio-document-extension-assets",
    async config(config) {
      const files: Record<string, string> = {};
      for (const { name, version, meta } of BUILTIN_EXTENSIONS) {
        const root = resolve(pkgsDir, "ext", name);
        const result = await build({
          configFile: false, root, publicDir: false, logLevel: "warn",
          resolve: config.resolve, css: config.css, plugins: plugins(),
          define: { "process.env.NODE_ENV": JSON.stringify("production") },
          build: { write: false, cssCodeSplit: false, lib: {
            entry: resolve(root, "src/index.ts"), name: `toonflowExts.${meta.id}`, formats: ["umd"],
          }, rollupOptions: { external: Object.keys(globals), output: { globals, exports: "default", inlineDynamicImports: true } } },
        });
        if ('on' in result) throw new Error(`意外的扩展构建监听器：${name}`);
        const output = (Array.isArray(result) ? result : [result]).flatMap(item => item.output);
        const scripts = output.filter(item => item.type === "chunk");
        if (scripts.length !== 1 || output.some(item => item.type === "asset" && !item.fileName.endsWith(".css"))) {
          throw new Error(`文件扩展必须生成单个脚本：${name}`);
        }
        const css = output.flatMap(item => item.type === "asset" ? [String(item.source)] : []).join("\n");
        const styleId = JSON.stringify(`toonflowExt-${meta.id}`);
        const style = css ? `{let s=document.getElementById(${styleId});if(!s){s=document.createElement('style');s.id=${styleId};document.head.append(s)}s.textContent=${JSON.stringify(css)}}\n` : "";
        const header = JSON.stringify({ ...meta, version }).replaceAll("/", "\\u002f");
        const source = `/*! toonflowExt:${header} */\n${style}${scripts[0]!.code}`;
        const hash = createHash("sha256").update(source).digest("hex").slice(0, 12);
        const file = `assets/ext/${name}-${hash}.ext.js`;
        files[name] = `${config.base || "/"}${file}`;
        assets.set(file, source);
      }
      return { define: { __STUDIO_EXT_FILES__: JSON.stringify(files) } };
    },
    generateBundle() {
      for (const [fileName, source] of assets) this.emitFile({ type: "asset", fileName, source });
    },
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
        const path = (req.url ?? "").split("?")[0] ?? "";
        const base = server.config.base;
        const source = path.startsWith(base) && assets.get(path.slice(base.length));
        if (!source) return next();
        res.setHeader("Content-Type", "text/javascript; charset=utf-8");
        res.end(source);
      });
    },
  };
}
