import { ref, watchEffect } from "vue";
import { uiSettings } from "@/stores/settings";

export function registerAppearance() {
  const hostWindow = window as Window & {
    __electrobunSendToHost?: (message: { type: "appearance"; dark: boolean; backgroundColor: string; textColor: string }) => void;
    __sub2apiHostTheme?: "dark" | "light";
    __sub2apiHostSurface?: "cosmos" | "dark" | "light";
    __sub2apiHostAccent?: string;
    __toonflowAppearanceReady?: boolean;
  };
  hostWindow.__toonflowAppearanceReady = true;
  const systemTheme = window.matchMedia("(prefers-color-scheme: dark)");
  const systemDark = ref(systemTheme.matches);
  const hostTheme = ref<"dark" | "light" | null>(hostWindow.__sub2apiHostTheme ?? null);
  const hostSurface = ref<"cosmos" | "dark" | "light" | null>(hostWindow.__sub2apiHostSurface ?? null);
  const updateSystemTheme = (event: MediaQueryListEvent) => { systemDark.value = event.matches; };
  const updateHostTheme = (event: Event) => {
    const detail = (event as CustomEvent<"dark" | "light" | { theme?: "dark" | "light"; surface?: "cosmos" | "dark" | "light" }>).detail;
    if (detail === "dark" || detail === "light") {
      hostTheme.value = detail;
    } else if (detail && typeof detail === "object") {
      if (detail.theme === "dark" || detail.theme === "light") hostTheme.value = detail.theme;
      if (detail.surface === "cosmos" || detail.surface === "dark" || detail.surface === "light") hostSurface.value = detail.surface;
    }
  };
  systemTheme.addEventListener("change", updateSystemTheme);
  window.addEventListener("toonflow:host-theme-changed", updateHostTheme);
  const stop = watchEffect(() => {
    const { theme, primaryColor, fontScale, radius } = uiSettings.value;
    const dark = theme === "system"
      ? (hostTheme.value !== null ? hostTheme.value === "dark" : systemDark.value)
      : theme === "dark";
    const surface: "cosmos" | "dark" | "light" = !dark
      ? "light"
      : (theme === "system" && hostSurface.value === "cosmos") || hostSurface.value === "cosmos"
        ? "cosmos"
        : "dark";
    const root = document.documentElement;
    root.classList.toggle("dark", dark);
    root.setAttribute("theme-mode", dark ? "dark" : "light");
    root.setAttribute("data-theme", dark ? "dark" : "light");
    root.setAttribute("data-host-surface", surface);
    root.setAttribute("data-accent-default", primaryColor.toLowerCase() === "#ff6708" ? "true" : "false");
    root.style.colorScheme = dark ? "dark" : "light";
    root.style.fontSize = `${(16 * fontScale) / 100}px`;
    root.style.setProperty("--ui-radius", `${radius}px`);
    root.style.setProperty("--el-color-primary", primaryColor);
    const mixBase = dark ? "#0f1113" : "#ffffff";
    for (let level = 1; level <= 9; level++) {
      root.style.setProperty(
        `--el-color-primary-light-${level}`,
        level === 9 && dark
          ? `color-mix(in srgb, ${primaryColor} 14%, transparent)`
          : `color-mix(in srgb, ${primaryColor} ${100 - level * 10}%, ${mixBase})`,
      );
    }
    root.style.setProperty("--el-color-primary-dark-2", primaryColor.toLowerCase() === "#ff6708" ? "#c24a00" : `color-mix(in srgb, ${primaryColor} 80%, ${dark ? "#fff" : "#000"})`);
    if (window === window.top && hostWindow.__electrobunSendToHost) {
      const style = getComputedStyle(root);
      hostWindow.__electrobunSendToHost({
        type: "appearance",
        dark,
        backgroundColor: style.getPropertyValue("--el-bg-color").trim(),
        textColor: style.getPropertyValue("--el-text-color-primary").trim(),
      });
    }
  });
  return () => {
    stop();
    hostWindow.__toonflowAppearanceReady = false;
    systemTheme.removeEventListener("change", updateSystemTheme);
    window.removeEventListener("toonflow:host-theme-changed", updateHostTheme);
  };
}
