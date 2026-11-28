import extCanvasNodeMeta from "../upstream/packages/ext/canvasNode/src/metadata";
import extImageMeta from "../upstream/packages/ext/image/src/metadata";
import extMdMeta from "../upstream/packages/ext/md/src/metadata";
import extMediaMeta from "../upstream/packages/ext/media/src/metadata";
import extTxtMeta from "../upstream/packages/ext/txt/src/metadata";

export const BUILTIN_EXTENSIONS = [
  { name: "canvasNode", version: "1.0.0", meta: extCanvasNodeMeta },
  { name: "image", version: "0.1.0", meta: extImageMeta },
  { name: "md", version: "0.1.0", meta: extMdMeta },
  { name: "media", version: "0.1.0", meta: extMediaMeta },
  { name: "txt", version: "0.1.0", meta: extTxtMeta },
];
