import {
  WebContentsView,
  ipcMain,
  session,
  type BaseWindow,
  type BrowserWindow,
  type IpcMainInvokeEvent,
  type Session,
  type WebContents,
} from "electron";

import {
  IPC,
  type PreviewCommand,
  type PreviewLoadError,
  type PreviewLoadErrorKind,
  type PreviewViewState,
} from "../shared/api.js";
import { sameOrigin } from "./navigation.js";

// Previews keep their sign-ins across restarts, apart from the app's own
// session with the Linger server.
export const PREVIEW_PARTITION = "persist:linger-preview";
// A page asks for at most this many views; each is a renderer process.
const MAX_VIEWS = 8;
// Script popups, such as a sign-in window, one view may have open at once.
const MAX_POPUPS = 2;
// A view whose renderer died reloads once in this window, not in a loop.
const CRASH_RELOAD_MS = 10_000;
const COMMANDS = new Set<PreviewCommand>(["back", "forward", "reload"]);
// Permissions a previewed site gets without asking: none that reach the
// camera, microphone, location or notifications.
const PREVIEW_PERMISSIONS = new Set(["clipboard-sanitized-write"]);

export interface PreviewViewsHost {
  window(): BaseWindow | undefined;
  // The view holding the Linger page.
  content(): WebContentsView | undefined;
  serverUrl(): string | undefined;
  warn(event: string, fields: Record<string, unknown>): void;
}

interface Preview {
  readonly view: WebContentsView;
  readonly popups: Set<BrowserWindow>;
  requestedUrl?: string;
  loading: boolean;
  error: PreviewLoadError | null;
  crashedAt?: number;
}

/**
 * Removes Electron and Linger app product tokens from the preview session's
 * User-Agent so external sites see a standard desktop Chrome signature.
 */
export function sanitizePreviewUserAgent(userAgent: string): string {
  return userAgent
    .replace(
      /\s+(?:@linger\/desktop|Linger(?:(?:\s|%20|-)[A-Za-z0-9._-]+)?|Electron)\/[^\s]+/gi,
      "",
    )
    .replace(/\s{2,}/g, " ")
    .trim();
}

/** Classifies Chromium net error codes from `did-fail-load` for friendly UI copy. */
export function classifyPreviewLoadError(
  code: number,
  description = "",
): PreviewLoadErrorKind {
  const upper = description.toUpperCase();
  if (
    code === -105 ||
    code === -137 ||
    upper.includes("NAME_NOT_RESOLVED") ||
    upper.includes("NAME_RESOLUTION_FAILED")
  ) {
    return "dns";
  }
  if (
    (code <= -200 && code >= -299) ||
    code === -107 ||
    code === -113 ||
    code === -117 ||
    code === -126 ||
    upper.includes("CERT_") ||
    upper.includes("SSL_")
  ) {
    return "certificate";
  }
  if (code === -7 || code === -118 || upper.includes("TIMED_OUT")) {
    return "timeout";
  }
  if (
    code === -21 ||
    code === -100 ||
    code === -101 ||
    code === -102 ||
    code === -106 ||
    code === -109 ||
    code === -111 ||
    code === -130 ||
    upper.includes("INTERNET_DISCONNECTED") ||
    upper.includes("CONNECTION_") ||
    upper.includes("ADDRESS_UNREACHABLE") ||
    upper.includes("NETWORK_")
  ) {
    return "network";
  }
  return "unknown";
}

/** An http or https URL without credentials, as a view may load. */
export function previewUrl(value: unknown): string | undefined {
  if (typeof value !== "string" || value.length > 8192) return undefined;
  try {
    const url = new URL(value);
    if (url.protocol !== "http:" && url.protocol !== "https:") return undefined;
    if (url.username || url.password) return undefined;
    return url.href;
  } catch {
    return undefined;
  }
}

function previewId(value: unknown): string | undefined {
  return typeof value === "string" && value.length > 0 && value.length <= 128
    ? value
    : undefined;
}

/**
 * The page's CSS pixel rectangle in the window's coordinates: offset by where
 * the page's view sits and scaled by its zoom.
 */
export function windowBounds(
  value: unknown,
  page: { x: number; y: number },
  zoom: number,
): Electron.Rectangle | undefined {
  if (typeof value !== "object" || value === null) return undefined;
  const { x, y, width, height } = value as Record<string, unknown>;
  const numbers = [x, y, width, height];
  if (!numbers.every((n) => typeof n === "number" && Number.isFinite(n)))
    return undefined;
  const [left, top, w, h] = numbers as [number, number, number, number];
  if (w < 0 || h < 0) return undefined;
  const scale = Number.isFinite(zoom) && zoom > 0 ? zoom : 1;
  return {
    x: Math.round(page.x + left * scale),
    y: Math.round(page.y + top * scale),
    width: Math.round(w * scale),
    height: Math.round(h * scale),
  };
}

let previewSession: Session | undefined;

function ensurePreviewSession(): Session {
  if (previewSession) return previewSession;
  const target = session.fromPartition(PREVIEW_PARTITION);
  if (
    typeof target.getUserAgent === "function" &&
    typeof target.setUserAgent === "function"
  ) {
    const cleaned = sanitizePreviewUserAgent(target.getUserAgent());
    if (cleaned) target.setUserAgent(cleaned);
  }
  target.setPermissionRequestHandler((_contents, permission, done) =>
    done(PREVIEW_PERMISSIONS.has(permission)),
  );
  target.setPermissionCheckHandler((_contents, permission) =>
    PREVIEW_PERMISSIONS.has(permission),
  );
  previewSession = target;
  return target;
}

function applyPreviewUserAgent(contents: WebContents, target: Session): void {
  if (typeof contents.setUserAgent !== "function") return;
  const raw =
    typeof contents.getUserAgent === "function"
      ? contents.getUserAgent()
      : typeof target.getUserAgent === "function"
        ? target.getUserAgent()
        : "";
  const cleaned = sanitizePreviewUserAgent(raw);
  if (cleaned) contents.setUserAgent(cleaned);
}

/** A page, view or popup may load only http and https. */
function keepToWeb(contents: WebContents): void {
  const allowWeb = (event: { preventDefault(): void }, url: string) => {
    if (!previewUrl(url)) event.preventDefault();
  };
  contents.on("will-navigate", (event) => allowWeb(event, event.url));
  contents.on("will-redirect", (event) => allowWeb(event, event.url));
  contents.on("will-attach-webview", (event) => event.preventDefault());
}

/**
 * The link preview panel's native views. The Linger page lays each one over
 * its panel and hides it while a menu or dialog covers the panel. The page
 * learns each view's address and history, never its content.
 */
export class PreviewViews {
  readonly #host: PreviewViewsHost;
  readonly #previews = new Map<string, Preview>();

  constructor(host: PreviewViewsHost) {
    this.#host = host;
  }

  /** Registers the preload API handlers; returns their removal. */
  register(): () => void {
    const handle = (
      channel: string,
      run: (id: string, ...args: unknown[]) => unknown,
    ): void => {
      ipcMain.handle(channel, (event, id: unknown, ...args: unknown[]) => {
        const valid = previewId(id);
        if (!valid || !this.#fromPage(event)) throw new Error("Not allowed");
        return run(valid, ...args);
      });
    };
    handle(IPC.previewOpen, (id, url) => this.#open(id, url));
    handle(IPC.previewPlace, (id, bounds) => this.#place(id, bounds));
    handle(IPC.previewHide, (id) => this.#hide(id));
    handle(IPC.previewCommand, (id, command) => this.#command(id, command));
    handle(IPC.previewClose, (id) => this.#close(id));
    return () => {
      for (const channel of [
        IPC.previewOpen,
        IPC.previewPlace,
        IPC.previewHide,
        IPC.previewCommand,
        IPC.previewClose,
      ])
        ipcMain.removeHandler(channel);
      this.closeAll();
    };
  }

  /** The page that owns the views navigated away or its window closed. */
  closeAll(): void {
    for (const id of [...this.#previews.keys()]) this.#close(id);
  }

  #fromPage(event: IpcMainInvokeEvent): boolean {
    const contents = this.#host.content()?.webContents;
    const server = this.#host.serverUrl();
    return Boolean(
      contents &&
      server &&
      !contents.isDestroyed() &&
      event.sender === contents &&
      event.senderFrame === contents.mainFrame &&
      sameOrigin(contents.getURL(), server),
    );
  }

  #open(id: string, value: unknown): void {
    const url = previewUrl(value);
    if (!url) throw new Error("Invalid preview URL");
    let preview = this.#previews.get(id);
    if (!preview) {
      const window = this.#host.window();
      if (!window || window.isDestroyed()) throw new Error("No window");
      if (this.#previews.size >= MAX_VIEWS)
        throw new Error("Too many previews");
      const targetSession = ensurePreviewSession();
      const view = new WebContentsView({
        webPreferences: {
          session: targetSession,
          sandbox: true,
          contextIsolation: true,
          nodeIntegration: false,
          webSecurity: true,
          safeDialogs: true,
        },
      });
      applyPreviewUserAgent(view.webContents, targetSession);
      view.setBackgroundColor("#ffffff");
      view.setVisible(false);
      window.contentView.addChildView(view);
      preview = { view, popups: new Set(), loading: false, error: null };
      this.#previews.set(id, preview);
      this.#guard(id, preview);
    }
    this.#load(id, preview, url);
  }

  #place(id: string, value: unknown): void {
    const preview = this.#previews.get(id);
    const view = preview?.view;
    const page = this.#host.content();
    if (!preview || !view || !page) return;
    if (preview.error) {
      view.setVisible(false);
      return;
    }
    const bounds = windowBounds(
      value,
      page.getBounds(),
      page.webContents.getZoomFactor(),
    );
    if (!bounds) throw new Error("Invalid bounds");
    view.setBounds(bounds);
    view.setVisible(true);
  }

  #hide(id: string): void {
    this.#previews.get(id)?.view.setVisible(false);
  }

  #command(id: string, value: unknown): void {
    const preview = this.#previews.get(id);
    const contents = preview?.view.webContents;
    if (!preview || !contents || !COMMANDS.has(value as PreviewCommand)) return;
    const history = contents.navigationHistory;
    switch (value as PreviewCommand) {
      case "back":
        if (history.canGoBack()) history.goBack();
        break;
      case "forward":
        if (history.canGoForward()) history.goForward();
        break;
      case "reload": {
        const retryUrl =
          preview.error?.url ||
          (!previewUrl(contents.getURL()) ? preview.requestedUrl : undefined);
        if (retryUrl) {
          this.#load(id, preview, retryUrl);
          return;
        }
        preview.error = null;
        preview.loading = true;
        this.#report(id, preview);
        contents.reload();
        break;
      }
    }
  }

  #close(id: string): void {
    const preview = this.#previews.get(id);
    if (!preview) return;
    this.#previews.delete(id);
    for (const popup of preview.popups) if (!popup.isDestroyed()) popup.close();
    const window = this.#host.window();
    if (window && !window.isDestroyed())
      window.contentView.removeChildView(preview.view);
    if (!preview.view.webContents.isDestroyed())
      preview.view.webContents.close();
  }

  #load(id: string, preview: Preview, url: string): void {
    preview.requestedUrl = url;
    preview.error = null;
    preview.loading = true;
    this.#report(id, preview);
    preview.view.webContents.loadURL(url).catch(() => {
      // did-fail-load reports non-aborted load failures to the page.
    });
  }

  // Links that ask for a new tab load in place. Only script popups, such as
  // a sign-in window, open a window: at most MAX_POPUPS, titled with their
  // site so a page cannot pass one off as Linger, and closed with the view.
  #guard(id: string, preview: Preview): void {
    const contents = preview.view.webContents;
    keepToWeb(contents);
    contents.setWindowOpenHandler((details) => {
      const url = previewUrl(details.url);
      if (!url) return { action: "deny" };
      if (details.disposition !== "new-window") {
        this.#load(id, preview, url);
        return { action: "deny" };
      }
      const window = this.#host.window();
      if (preview.popups.size >= MAX_POPUPS || !window || window.isDestroyed())
        return { action: "deny" };
      return {
        action: "allow",
        overrideBrowserWindowOptions: {
          width: 520,
          height: 720,
          autoHideMenuBar: true,
          parent: window,
          title: new URL(url).host,
        },
      };
    });
    contents.on("did-create-window", (popup) => {
      preview.popups.add(popup);
      popup.on("closed", () => preview.popups.delete(popup));
      applyPreviewUserAgent(popup.webContents, ensurePreviewSession());
      keepToWeb(popup.webContents);
      popup.webContents.setWindowOpenHandler(() => ({ action: "deny" }));
      const titleWithHost = () => {
        const host = previewUrl(popup.webContents.getURL());
        if (host && !popup.isDestroyed()) popup.setTitle(new URL(host).host);
      };
      popup.on("page-title-updated", (event) => event.preventDefault());
      popup.webContents.on("did-navigate", titleWithHost);
    });
    contents.on(
      "did-start-navigation",
      (_event, url, _isInPlace, isMainFrame) => {
        if (!isMainFrame) return;
        const nextUrl = previewUrl(url);
        if (!nextUrl) return;
        preview.requestedUrl = nextUrl;
        preview.error = null;
        preview.loading = true;
        this.#report(id, preview);
      },
    );
    contents.on("did-start-loading", () => {
      if (preview.error) return;
      if (!preview.loading) {
        preview.loading = true;
        this.#report(id, preview);
      }
    });
    contents.on("did-stop-loading", () => {
      if (preview.loading) {
        preview.loading = false;
        this.#report(id, preview);
      }
    });
    const onNavigate = () => {
      const nextUrl = previewUrl(contents.getURL());
      if (!nextUrl) return;
      preview.requestedUrl = nextUrl;
      preview.error = null;
      this.#report(id, preview);
    };
    contents.on("did-navigate", onNavigate);
    contents.on("did-navigate-in-page", onNavigate);
    contents.on(
      "did-fail-load",
      (_event, errorCode, errorDescription, validatedURL, isMainFrame) => {
        // ERR_ABORTED (-3) occurs on normal redirects and superseded navigations.
        if (!isMainFrame || errorCode === -3) return;
        const failedUrl =
          previewUrl(validatedURL) ??
          preview.requestedUrl ??
          previewUrl(contents.getURL()) ??
          "";
        const description =
          typeof errorDescription === "string" ? errorDescription : "";
        preview.error = {
          code: errorCode,
          description,
          kind: classifyPreviewLoadError(errorCode, description),
          url: failedUrl,
        };
        preview.loading = false;
        preview.view.setVisible(false);
        this.#report(id, preview);
      },
    );
    contents.on("render-process-gone", (_event, details) => {
      this.#host.warn("preview.render_process_gone", {
        reason: details.reason,
      });
      const now = Date.now();
      if (
        details.reason === "clean-exit" ||
        (preview.crashedAt !== undefined &&
          now - preview.crashedAt < CRASH_RELOAD_MS)
      )
        return;
      preview.crashedAt = now;
      if (!contents.isDestroyed()) contents.reload();
    });
  }

  #report(id: string, preview: Preview): void {
    const contents = preview.view.webContents;
    const page = this.#host.content()?.webContents;
    if (!page || page.isDestroyed() || contents.isDestroyed()) return;
    const liveUrl = previewUrl(contents.getURL());
    const url = preview.error?.url
      ? preview.error.url
      : preview.loading && preview.requestedUrl
        ? preview.requestedUrl
        : liveUrl || preview.requestedUrl || "";
    const state: PreviewViewState = {
      url,
      canGoBack: contents.navigationHistory.canGoBack(),
      canGoForward: contents.navigationHistory.canGoForward(),
      loading: preview.loading,
      error: preview.error,
    };
    page.send(IPC.previewState, id, state);
  }
}
