import { imageData, readBase64 } from "./imageData";
import type { ImageRequestPayload } from "../../../src/features/imagegen/types";
import { geminiSize } from "./imageProtocol";
import { translate } from "../../upstream/packages/i18n/src/index";

export function geminiImagePath(model: string): string {
  const name = model.replace(/^(?:models\/)+/, "");
  return `/v1beta/models/${encodeURIComponent(name)}:generateContent`;
}

export async function geminiImageBody({model, prompt, size}: ImageRequestPayload, files: File[], signal: AbortSignal) {
  const imageConfig = geminiSize(model, size);
  if (!imageConfig) throw new Error(translate("请选择支持的尺寸"));
  const parts: ({ text: string } | { inlineData: { mimeType: string; data: string } })[] = [{ text: prompt }];
  for (const file of files) {
    if (!file.size || !["image/jpeg", "image/png", "image/webp"].includes(file.type)) {
      throw new Error(translate("参考图格式不受支持"));
    }
    parts.push({ inlineData: { mimeType: file.type, data: await readBase64(file, signal) } });
  }
  return {
    contents: [{ role: "user", parts }],
    generationConfig: { responseModalities: ["TEXT", "IMAGE"], ...(size === "auto" ? {} : { imageConfig }) },
  };
}

interface InlineImage { mimeType?: string; mime_type?: string; data?: string }
interface GeminiResult {
  promptFeedback?: { blockReason?: string };
  prompt_feedback?: { block_reason?: string };
  candidates?: {
    finishReason?: string;
    finish_reason?: string;
    content?: { parts?: { inlineData?: InlineImage; inline_data?: InlineImage }[] };
  }[];
}

export function geminiImages(result: GeminiResult): string[] {
  const images: string[] = [];
  let reason = result.promptFeedback?.blockReason ?? result.prompt_feedback?.block_reason;
  for (const candidate of result.candidates ?? []) {
    const finish = candidate.finishReason ?? candidate.finish_reason;
    if (finish && finish !== "STOP") reason ??= finish;
    for (const part of candidate.content?.parts ?? []) {
      const inline = part.inlineData ?? part.inline_data;
      if (!(inline?.mimeType ?? inline?.mime_type)?.startsWith("image/")) continue;
      const src = imageData(inline?.data);
      if (src) images.push(src);
    }
  }
  if (!images.length) throw new Error([translate("未返回图片数据"), reason].filter(Boolean).join(": "));
  return images;
}
