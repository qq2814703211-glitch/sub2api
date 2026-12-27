// The requested format is not evidence of the encoded format (notably Grok JPEG).
export function imageData(data?: string): string | undefined {
  if (typeof data !== "string" || data.length < 16 || !/^[A-Za-z0-9+/]+={0,2}$/.test(data)) return;
  const mime = data.startsWith("/9j/") ? "image/jpeg" : data.startsWith("iVBORw0KGgo") ? "image/png"
    : data.startsWith("UklGR") && atob(data.slice(0, 16)).slice(8) === "WEBP" ? "image/webp" : null;
  if (mime) return `data:${mime};base64,${data}`;
}

export function imageFormat(src: string, fallback: string) {
  const type = /^data:image\/(jpeg|jpg|png|webp);/i.exec(src)?.[1] ?? /\.(jpeg|jpg|png|webp)(?:[?#]|$)/i.exec(src)?.[1];
  return type?.toLowerCase().replace(/^jpg$/, "jpeg") || fallback;
}

export function readBase64(file: Blob, signal: AbortSignal) {
  return new Promise<string>((resolve, reject) => {
    signal.throwIfAborted();
    const reader = new FileReader();
    const cancel = () => reader.abort();
    signal.addEventListener("abort", cancel, { once: true });
    reader.onloadend = () => signal.removeEventListener("abort", cancel);
    reader.onload = () => resolve(String(reader.result).split(",")[1]);
    reader.onerror = () => reject(reader.error);
    reader.onabort = () => reject(signal.reason);
    reader.readAsDataURL(file);
  });
}

// Signed URLs can expire before the user opens history. Pin readable pixels locally.
export async function localImage(src: string, signal: AbortSignal): Promise<string> {
  if (src.startsWith("data:")) return src;
  try {
    const response = await fetch(src, { signal, credentials: "omit", referrerPolicy: "no-referrer" });
    if (!response.ok) return src;
    const blob = new Blob([await response.arrayBuffer()]);
    return imageData(await readBase64(blob, signal)) ?? src;
  } catch {
    // Some remote images can be displayed but not fetched with CORS.
    return src;
  }
}
