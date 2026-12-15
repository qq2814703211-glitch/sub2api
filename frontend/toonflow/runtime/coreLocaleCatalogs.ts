import { registerCatalogLoader } from "../upstream/packages/i18n/src/index";
import { loadCoreLocaleCatalog } from "./pluginI18nLoader";

// Registers the browser build's lazy content-hashed core locale loader. In the Vite
// build "./pluginI18nLoader" resolves to the fetch-based virtual module; in tests it
// resolves to dynamic JSON chunks.
registerCatalogLoader((locale) => loadCoreLocaleCatalog(locale));

export { ensureLocaleCatalog, hasLocaleCatalog } from "../upstream/packages/i18n/src/index";
