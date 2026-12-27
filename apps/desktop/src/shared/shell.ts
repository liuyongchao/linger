// Contract between the local title bar page (app://shell) and the main
// process. The title bar is desktop-owned UI; the SPA never sees this API.

// Only Linux has the title bar: the app name and the window controls.
export interface TitlebarState {
  readonly maximized: boolean;
  readonly focused: boolean;
}

export type ShellCommand = "minimize" | "maximize" | "close";

export interface LingerShellApi {
  getState(): Promise<TitlebarState>;
  onState(callback: (state: TitlebarState) => void): () => void;
  command(name: ShellCommand): void;
}

export const SHELL_IPC = {
  state: "shell.state",
  stateEvent: "shell.state.event",
  command: "shell.command",
} as const;
