import { shallowRef } from "vue";
import * as core from "./index";
export { supportedLocales, normalizeLocale, detectLocale, msg, markMessages, ensureLocaleCatalog } from "./index";
export type { Catalogs, Locale, MessageDescriptor } from "./index";

export const locale = shallowRef<core.Locale>(core.getLocale());
const catalogRevision = shallowRef(0);
core.subscribeLocale(value => { locale.value = value; });
core.subscribeCatalogChange(() => { catalogRevision.value += 1; });
export function setLocale(value: core.Locale) { core.setLocale(value); }
export function translate(message: string | core.MessageDescriptor, values?: Record<string, unknown>) {
  void catalogRevision.value;
  return core.translate(message, values, locale.value);
}
export function t(strings: TemplateStringsArray, ...values: unknown[]) {
  return translate(core.msg(strings, ...values));
}
export function createTranslator(dictionaries: core.Catalogs) {
  return { locale, ...core.createTranslator(dictionaries, () => locale.value) };
}
