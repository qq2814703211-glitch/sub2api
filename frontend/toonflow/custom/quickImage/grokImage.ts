import { translate } from "../../upstream/packages/i18n/src/index";
import type { ImageRequestPayload } from "../../../src/features/imagegen/types";
import { geometry } from "./imageProtocol";

export function grokImageBody({ model, prompt, n, size }: ImageRequestPayload, referenceCount: number) {
  // The site's multipart handler converts image[] uploads into xAI image/images objects.
  if (referenceCount > 5) throw new Error(translate("Grok 最多支持 5 张参考图"));
  const config = geometry(size);
  if (!config || config.imageSize === "4K") throw new Error(translate("请选择支持的尺寸"));
  return { model, prompt, n, aspect_ratio: config.aspectRatio, resolution: config.imageSize?.toLowerCase() };
}
