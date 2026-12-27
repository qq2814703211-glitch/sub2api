import { isImageProtocol, type DiscoveredModelMeta, type ImageProtocol } from "../../../src/features/creative/modelDiscovery";

export type ProtocolChoice = "auto" | ImageProtocol;

function nativeProtocol(model: string): ImageProtocol | undefined {
  const name = model.replace(/^(?:models\/)+/, "");
  if (/^gemini-(?:[\d.]+-[\w.-]*image\b|nano-banana(?:-|$))/i.test(name)) return "gemini";
  if (/^gpt-image-\d/i.test(name)) return "openai";
  if (/^grok-imagine(?:-edit$|-image(?:-|$)|$)/i.test(name)) return "grok";
}

export function imageRoute(model: string, choice: ProtocolChoice = "auto", meta?: DiscoveredModelMeta) {
  if (!model.trim()) return { error: "请重新选择图像模型" };
  const available = meta?.imageProtocols;
  const preferred = meta?.preferredImageProtocol;
  const native = nativeProtocol(model);
  if (meta && meta.id !== model) return { error: "请重新选择图像模型" };
  if (meta?.imageProtocolMetadata === "malformed") return { error: "图像协议元数据无效，请重新校验密钥" };
  if (meta?.imageProtocolMetadata === "unknown") return { error: "暂不支持该模型返回的图像协议" };
  if (available?.length === 0) return { error: "当前密钥不可使用此模型生图" };
  if (/^(?:models\/)*grok-imagine-video(?:-|$)/i.test(model)) return { error: "视频模型不支持生图" };
  if (choice !== "auto") {
    if (!isImageProtocol(choice) || (available !== undefined && !available.includes(choice))) {
      return { error: "当前模型不可使用所选协议" };
    }
    return { protocol: choice, hint: choice !== "gemini" };
  }
  let protocol: ImageProtocol | undefined;
  if (!available || (native && available.includes(native))) protocol = native;
  else if (preferred && available.includes(preferred)) protocol = preferred;
  else if (available.length === 1) protocol = available[0];
  if (!protocol) return { error: "请选择生图协议" };
  return { protocol, hint: protocol !== "gemini" && available?.includes("openai") && available.includes("grok") };
}

export function isGrokEditOnlyModel(model: string) {
  return /^(?:models\/)*grok-imagine-edit$/i.test(model.trim());
}

// Images generation and edits send n. No supported generateContent model
// advertises an image count field; each response can still include several parts.
export function maxImageRequests(protocol: ImageProtocol, imageCount: number) {
  return protocol === "gemini" ? imageCount : 1;
}

// Match the studio presets exactly. Never round unsupported custom dimensions.
export function geometry(size: string) {
  if (size === "auto") return {};
  const [w, h] = size.split("x").map(Number);
  const long = Math.max(w, h);
  const tier = long <= 1600 ? "1K" : long <= 2048 ? "2K" : "4K";
  const ratio = ["1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"].find(value => {
    const [a,b] = value.split(":").map(Number);
    return w * b === h * a;
  });
  if (!ratio || ![1024, 1536, 1600, 2048, 2880, 3840].includes(long)) return null;
  return { aspectRatio: ratio, imageSize: tier };
}

export function geminiSize(model: string, size: string) {
  if (size === "auto") return {};
  const config = geometry(size);
  if (!config) return null;
  if (/^(?:models\/)*gemini-(?:3[.-]|nano-banana-3(?:-|$))/i.test(model)) return config;
  // Legacy aliases do not advertise a resolution tier. Do not request a paid upsize.
  return config.imageSize === "1K" ? { aspectRatio: config.aspectRatio } : null;
}